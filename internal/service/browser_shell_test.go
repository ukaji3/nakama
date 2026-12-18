package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/session-manager-plugin/src/config"
	smplog "github.com/aws/session-manager-plugin/src/log"
	"github.com/aws/session-manager-plugin/src/message"
	smpsession "github.com/aws/session-manager-plugin/src/sessionmanagerplugin/session"

	"github.com/ukaji3/nakama/internal/awsx"
)

func TestBrowserFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	frames := []struct {
		kind    byte
		payload []byte
	}{
		{browserFrameInput, []byte("ls -la\r")},
		{browserFrameSize, sizePayload(120, 40)},
		{browserFrameInput, []byte("日本語\r")},
		{browserFrameInput, nil},
		{browserFrameInput, bytes.Repeat([]byte("x"), browserFrameMax)},
	}
	for _, f := range frames {
		if err := writeBrowserFrame(&buf, f.kind, f.payload); err != nil {
			t.Fatalf("writeBrowserFrame: %v", err)
		}
	}
	r := bufio.NewReader(&buf)
	for i, want := range frames {
		kind, payload, err := readBrowserFrame(r)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if kind != want.kind || !bytes.Equal(payload, want.payload) {
			t.Errorf("frame %d = %q %q, want %q %q", i, kind, payload, want.kind, want.payload)
		}
	}
	if _, _, err := readBrowserFrame(r); !errors.Is(err, io.EOF) {
		t.Errorf("after the last frame: %v, want io.EOF", err)
	}
}

func TestBrowserFrameLimitsAndTruncation(t *testing.T) {
	if err := writeBrowserFrame(io.Discard, browserFrameInput, make([]byte, browserFrameMax+1)); err == nil {
		t.Error("an oversized frame must not be written")
	}
	// A header that announces more than the limit is refused before
	// anything is allocated.
	head := []byte{browserFrameInput, 0x7f, 0xff, 0xff, 0xff}
	if _, _, err := readBrowserFrame(bufio.NewReader(bytes.NewReader(head))); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("oversized header: %v, want a size error", err)
	}
	var buf bytes.Buffer
	_ = writeBrowserFrame(&buf, browserFrameInput, []byte("abcdef"))
	cut := buf.Bytes()[:buf.Len()-2]
	if _, _, err := readBrowserFrame(bufio.NewReader(bytes.NewReader(cut))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated payload: %v, want io.ErrUnexpectedEOF", err)
	}
	if _, _, err := readBrowserFrame(bufio.NewReader(bytes.NewReader(cut[:3]))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated header: %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestClampSize(t *testing.T) {
	for in, want := range map[int]uint16{-5: 1, 0: 1, 1: 1, 80: 80, BrowserShellMaxSize: BrowserShellMaxSize, 5000: BrowserShellMaxSize} {
		if got := clampSize(in); got != want {
			t.Errorf("clampSize(%d) = %d, want %d", in, got, want)
		}
	}
}

func testBrowserSession(in io.Reader, out io.Writer) (*browserSession, *recordingDataChannel, *[]int, *int) {
	b := newBrowserSession(in, out)
	dc := newRecordingDataChannel()
	b.Session = smpsession.Session{DataChannel: dc}
	exits := &[]int{}
	paces := new(int)
	b.exit = func(code int) { *exits = append(*exits, code) }
	b.pace = func(time.Duration) { *paces++ }
	return b, dc, exits, paces
}

func TestBrowserSessionSendsInputAndSize(t *testing.T) {
	var in bytes.Buffer
	paste := bytes.Repeat([]byte("あ"), 900) // 2700 bytes: three data messages
	_ = writeBrowserFrame(&in, browserFrameSize, sizePayload(132, 43))
	_ = writeBrowserFrame(&in, browserFrameInput, []byte("echo 日本語\r"))
	_ = writeBrowserFrame(&in, browserFrameInput, paste)
	_ = writeBrowserFrame(&in, browserFrameSize, []byte{1, 2, 3}) // malformed: ignored
	_ = writeBrowserFrame(&in, 'z', []byte("?"))                  // unknown: ignored

	b, dc, exits, paces := testBrowserSession(&in, io.Discard)
	if err := b.SetSessionHandlers(smplog.Logger(false, "nakama-test")); err != nil {
		t.Fatalf("SetSessionHandlers: %v", err)
	}
	if want := append([]byte("echo 日本語\r"), paste...); !bytes.Equal(dc.sent(message.Output), want) {
		t.Errorf("input sent = %d bytes, want %d", len(dc.sent(message.Output)), len(want))
	}
	var outputs int
	for _, in := range dc.inputs {
		if in.payloadType == message.Output {
			outputs++
			if len(in.data) > browserInputChunk {
				t.Errorf("a data message of %d bytes exceeds %d", len(in.data), browserInputChunk)
			}
		}
	}
	if outputs != 4 || *paces != 2 {
		t.Errorf("data messages = %d, paces = %d; want 4 and 2 (the paste in three chunks)", outputs, *paces)
	}
	var size message.SizeData
	if err := json.Unmarshal(dc.sent(message.Size), &size); err != nil {
		t.Fatalf("size message %q: %v", dc.sent(message.Size), err)
	}
	if size.Cols != 132 || size.Rows != 43 {
		t.Errorf("size = %+v, want 132x43", size)
	}
	if len(*exits) != 1 || (*exits)[0] != 0 {
		t.Errorf("the end of the input must end the process with 0, exits = %v", *exits)
	}
}

func TestBrowserSessionTruncatedInputFails(t *testing.T) {
	var in bytes.Buffer
	_ = writeBrowserFrame(&in, browserFrameInput, []byte("abc"))
	cut := bytes.NewReader(in.Bytes()[:in.Len()-1])
	b, _, exits, _ := testBrowserSession(cut, io.Discard)
	if err := b.SetSessionHandlers(smplog.Logger(false, "nakama-test")); err == nil {
		t.Error("a frame cut short must be an error")
	}
	if len(*exits) != 1 || (*exits)[0] != 1 {
		t.Errorf("exits = %v, want [1]", *exits)
	}
}

func TestBrowserSessionWritesOutputAndStops(t *testing.T) {
	var out bytes.Buffer
	b, dc, exits, _ := testBrowserSession(strings.NewReader(""), &out)
	b.Initialize(smplog.Logger(false, "nakama-test"), &smpsession.Session{DataChannel: dc, SessionId: "s-1"})
	if len(dc.handlers) != 1 || dc.ws.onMessage == nil {
		t.Fatalf("Initialize must register an output handler and the websocket handler")
	}
	for _, p := range []string{"\x1b[32mgreen\x1b[0m ", "日本語\r\n"} {
		if ok, err := b.ProcessStreamMessagePayload(nil, message.ClientMessage{PayloadType: uint32(message.Output), Payload: []byte(p)}); !ok || err != nil {
			t.Fatalf("ProcessStreamMessagePayload = %v, %v", ok, err)
		}
	}
	if got, want := out.String(), "\x1b[32mgreen\x1b[0m 日本語\r\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	dc.ws.onMessage([]byte("raw"))
	if len(dc.stops) != 1 {
		t.Fatalf("incoming messages must reach OutputMessageHandler with a stop handler")
	}
	dc.stops[0]()
	if len(*exits) != 1 || (*exits)[0] != 0 {
		t.Errorf("Stop must end the process with 0, exits = %v", *exits)
	}
}

func TestInstallBrowserSessionTakesOverStandardStream(t *testing.T) {
	oldStdout := os.Stdout
	old := smpsession.SessionRegistry[config.ShellPluginName]
	t.Cleanup(func() {
		os.Stdout = oldStdout
		smpsession.SessionRegistry[config.ShellPluginName] = old
	})
	installBrowserSession(strings.NewReader(""), io.Discard)
	if _, ok := smpsession.SessionRegistry[config.ShellPluginName].(*browserSession); !ok {
		t.Errorf("Standard_Stream handler = %T, want *browserSession", smpsession.SessionRegistry[config.ShellPluginName])
	}
	if os.Stdout != os.Stderr {
		t.Error("the plugin's banners must go to stderr, not into the output stream")
	}
}

func TestCRLFWriter(t *testing.T) {
	var out bytes.Buffer
	w := &crlfWriter{w: &out}
	for _, p := range []string{"a\nb\r\nc\r", "\nd\n"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if got, want := out.String(), "a\r\nb\r\nc\r\nd\r\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// fakeShellChild is one scripted session-runner child of a browser
// shell: it records the frames it reads until its input ends (or until
// exitAfter frames), then returns code.
type fakeShellChild struct {
	code int
	// exitAfter > 0 returns after that many frames without waiting for
	// the end of the input.
	exitAfter int
	// output is written to stdout and stderr before reading.
	stdout, stderr string
}

type browserShellTestEnv struct {
	svc *Service
	ssm *fakeConnectSSM

	mu         sync.Mutex
	frames     [][]string // per child: "i:<input>" / "s:<cols>x<rows>"
	stdios     []sessionRunnerIO
	payloads   []sessionRunnerPayload
	terminated []string
	sleeps     []time.Duration
	started    chan int // receives the child's index once it reads
}

func newBrowserShellTestEnv(t *testing.T, children []fakeShellChild) *browserShellTestEnv {
	t.Helper()
	env := &browserShellTestEnv{
		ssm:     &fakeConnectSSM{instanceID: "i-0123456789abcdef0"},
		started: make(chan int, len(children)+1),
	}
	env.svc = NewService(&awsx.Clients{SSM: env.ssm, Region: "ap-northeast-1"})
	clock := &fakeClock{t: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)}
	env.svc.connect = &connectHooks{
		sleep: func(ctx context.Context, d time.Duration) error {
			env.mu.Lock()
			env.sleeps = append(env.sleeps, d)
			env.mu.Unlock()
			return ctx.Err()
		},
		now:         clock.now,
		notify:      io.Discard, // replaced by the shell's terminal
		stableAfter: time.Minute,
	}
	var n int
	env.svc.browserShell = &browserShellHooks{
		spawn: func(ctx context.Context, req sessionRunRequest, stdio sessionRunnerIO) (sessionRunResult, error) {
			var p sessionRunnerPayload
			if err := json.Unmarshal(req.payload, &p); err != nil {
				t.Errorf("payload: %v", err)
			}
			env.mu.Lock()
			i := n
			n++
			env.frames = append(env.frames, nil)
			env.stdios = append(env.stdios, stdio)
			env.payloads = append(env.payloads, p)
			env.mu.Unlock()
			if i >= len(children) {
				t.Errorf("child %d started; the script has %d", i+1, len(children))
				return sessionRunResult{code: 1}, nil
			}
			c := children[i]
			_, _ = io.WriteString(stdio.stdout, c.stdout)
			_, _ = io.WriteString(stdio.stderr, c.stderr)
			env.started <- i
			r := bufio.NewReader(stdio.stdin)
			for read := 0; c.exitAfter == 0 || read < c.exitAfter; read++ {
				kind, payload, err := readBrowserFrame(r)
				if err != nil {
					break
				}
				var f string
				switch kind {
				case browserFrameInput:
					f = "i:" + string(payload)
				case browserFrameSize:
					f = fmt.Sprintf("s:%dx%d", int(payload[0])<<8|int(payload[1]), int(payload[2])<<8|int(payload[3]))
				}
				env.mu.Lock()
				env.frames[i] = append(env.frames[i], f)
				env.mu.Unlock()
			}
			return sessionRunResult{code: c.code}, nil
		},
		terminate: func(sessionID string) {
			env.mu.Lock()
			env.terminated = append(env.terminated, sessionID)
			env.mu.Unlock()
		},
	}
	return env
}

func (env *browserShellTestEnv) childFrames(i int) []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	return append([]string(nil), env.frames[i]...)
}

// waitFrames waits until child i has read want frames.
func (env *browserShellTestEnv) waitFrames(t *testing.T, i, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := env.childFrames(i)
		if len(got) >= want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitDone(t *testing.T, b *BrowserShell) {
	t.Helper()
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the shell did not end")
	}
}

func TestOpenBrowserShellRunsTheShellLikeConnect(t *testing.T) {
	env := newBrowserShellTestEnv(t, []fakeShellChild{{stdout: "$ ", stderr: "\nStarting session with SessionId: sess-1\n"}})
	var out syncBuffer
	b, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01", Output: &out, Cols: 100, Rows: 30, MaxRetries: 5})
	if err != nil {
		t.Fatalf("OpenBrowserShell: %v", err)
	}
	<-env.started
	if err := b.Write([]byte("echo 日本語\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	b.Resize(120, 40)
	b.Resize(120, 40) // unchanged: not sent again
	b.Resize(0, 99999)
	got := env.waitFrames(t, 0, 4)
	want := []string{"s:100x30", "i:echo 日本語\r", "s:120x40", fmt.Sprintf("s:1x%d", BrowserShellMaxSize)}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("frames = %q, want %q", got, want)
	}
	b.Close()
	waitDone(t, b)
	if b.Err() != nil {
		t.Errorf("Err after Close = %v, want nil", b.Err())
	}
	if err := b.Write([]byte("x")); err == nil {
		t.Error("Write after Close must fail")
	}
	if env.ssm.lastCommand != "exec sudo su - ubuntu" {
		t.Errorf("remote command = %q, want the shell of `nakama aws shell`", env.ssm.lastCommand)
	}
	if p := env.payloads[0]; p.Mode != sessionModeBrowser || p.TokenValue != "token-secret" {
		t.Errorf("payload mode %q token %q, want browser mode with the session token", p.Mode, p.TokenValue)
	}
	if s := env.stdios[0]; !s.noConsole || s.guardTerminalSignals {
		t.Errorf("stdio = %+v, want no console and no terminal signal guard", s)
	}
	if !strings.Contains(out.String(), "$ ") || !strings.Contains(out.String(), "\r\nStarting session with SessionId: sess-1\r\n") {
		t.Errorf("output = %q, want the instance's output and the runner's messages with CRLF", out.String())
	}
	if len(env.terminated) != 1 || env.terminated[0] != "sess-1" {
		t.Errorf("terminated = %v, want the closed shell's session", env.terminated)
	}
}

func TestBrowserShellReconnectsWithTheLatestSize(t *testing.T) {
	env := newBrowserShellTestEnv(t, []fakeShellChild{
		{code: DisconnectExitCode, exitAfter: 2},
		{},
	})
	var out syncBuffer
	b, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01", Output: &out, MaxRetries: 5})
	if err != nil {
		t.Fatalf("OpenBrowserShell: %v", err)
	}
	<-env.started
	b.Resize(90, 20)
	_ = b.Write([]byte("a"))
	<-env.started // the second child
	if got := env.waitFrames(t, 1, 1); len(got) == 0 || got[0] != "s:90x20" {
		t.Errorf("the new session's first frame = %q, want the latest size", got)
	}
	if !strings.Contains(out.String(), "connection lost; reconnecting (attempt 1/5)...\r\n") ||
		!strings.Contains(out.String(), "previous shell state is lost\r\n") {
		t.Errorf("output = %q, want the reconnect notices of `shell` with CRLF", out.String())
	}
	b.Close()
	waitDone(t, b)
	if len(env.sleeps) != 1 {
		t.Errorf("sleeps = %v, want one backoff", env.sleeps)
	}
}

func TestBrowserShellExitOnTheInstance(t *testing.T) {
	env := newBrowserShellTestEnv(t, []fakeShellChild{{exitAfter: 1}})
	b, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01", Output: io.Discard, MaxRetries: 5})
	if err != nil {
		t.Fatalf("OpenBrowserShell: %v", err)
	}
	<-env.started
	_ = b.Write([]byte("exit\r"))
	waitDone(t, b)
	if b.Err() != nil {
		t.Errorf("Err = %v, want nil after exit", b.Err())
	}
	if len(env.terminated) != 0 {
		t.Errorf("terminated = %v: a session that ended on the instance needs no TerminateSession", env.terminated)
	}
}

func TestBrowserShellFailure(t *testing.T) {
	env := newBrowserShellTestEnv(t, []fakeShellChild{{code: 1, exitAfter: 1, stderr: "resolve credentials: expired\n"}})
	var out syncBuffer
	b, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01", Output: &out, MaxRetries: 5})
	if err != nil {
		t.Fatalf("OpenBrowserShell: %v", err)
	}
	<-env.started
	_ = b.Write([]byte("x"))
	waitDone(t, b)
	var ec *ExitCodeError
	if !errors.As(b.Err(), &ec) || ec.Code != 1 {
		t.Errorf("Err = %v, want the runner's exit code 1", b.Err())
	}
	if !strings.Contains(out.String(), "resolve credentials: expired\r\n") {
		t.Errorf("the runner's error must show in the terminal: %q", out.String())
	}
	if len(env.terminated) != 1 {
		t.Errorf("terminated = %v, want the failed session terminated", env.terminated)
	}
}

func TestOpenBrowserShellRefusals(t *testing.T) {
	env := newBrowserShellTestEnv(t, nil)
	if _, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "Bad Name", Output: io.Discard}); err == nil {
		t.Error("an invalid name must be refused")
	}
	if _, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01"}); err == nil {
		t.Error("a shell without output must be refused")
	}
	if _, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01", Output: io.Discard, MaxRetries: -1}); err == nil {
		t.Error("a negative retry count must be refused")
	}
	env.ssm.instanceID = ""
	_, err := env.svc.OpenBrowserShell(context.Background(), BrowserShellInput{Name: "dev01", Output: io.Discard})
	if err == nil || !strings.Contains(err.Error(), `nakama instance "dev01" not found`) {
		t.Errorf("unknown instance: %v", err)
	}
}

func TestBrowserShellOutlivesTheOpeningContext(t *testing.T) {
	env := newBrowserShellTestEnv(t, []fakeShellChild{{}})
	ctx, cancel := context.WithCancel(context.Background())
	b, err := env.svc.OpenBrowserShell(ctx, BrowserShellInput{Name: "dev01", Output: io.Discard})
	if err != nil {
		t.Fatalf("OpenBrowserShell: %v", err)
	}
	<-env.started
	cancel() // the HTTP request that opened it ended
	select {
	case <-b.Done():
		t.Fatal("the shell ended with the context of the request that opened it")
	case <-time.After(100 * time.Millisecond):
	}
	b.Close()
	waitDone(t, b)
}

// The real child: spawnSessionRunnerIO re-executes the test binary as
// a browser-mode session runner, which reads the frames from its stdin
// pipe and reports what browserSession sent to the data channel.
func TestBrowserSessionInAChildProcess(t *testing.T) {
	t.Setenv(testHelperEnv, helperBrowserSession)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = writeBrowserFrame(w, browserFrameSize, sizePayload(80, 24))
	_ = writeBrowserFrame(w, browserFrameInput, []byte("echo こんにちは\r"))
	_ = w.Close()
	var out bytes.Buffer
	res, err := spawnSessionRunnerIO(context.Background(), sessionRunRequest{payload: []byte("{}")},
		sessionRunnerIO{stdin: r, stdout: &out, stderr: &out, noConsole: true})
	_ = r.Close()
	if err != nil {
		t.Fatalf("spawnSessionRunnerIO: %v", err)
	}
	if res.code != 0 {
		t.Errorf("child exit = %d, want 0 at the end of its input\n%s", res.code, out.String())
	}
	want := "output=" + hex.EncodeToString([]byte("echo こんにちは\r")) + " size=" + `{"cols":80,"rows":24}`
	if !strings.Contains(out.String(), want) {
		t.Errorf("child reported %q, want %q", out.String(), want)
	}
}

// runBrowserSessionHelper runs browserSession on this process's stdin,
// as the session runner does in browser mode, and prints what it sent.
func runBrowserSessionHelper() int {
	f, err := OpenSessionPayload()
	if err != nil {
		fmt.Fprintln(os.Stderr, "payload:", err)
		return 90
	}
	_, _ = io.ReadAll(f)
	dc := newRecordingDataChannel()
	b := newBrowserSession(os.Stdin, io.Discard)
	b.Session = smpsession.Session{DataChannel: dc}
	code := -1
	b.exit = func(c int) { code = c }
	_ = b.SetSessionHandlers(smplog.Logger(false, "nakama-test"))
	fmt.Printf("output=%s size=%s\n", hex.EncodeToString(dc.sent(message.Output)), dc.sent(message.Size))
	return code
}
