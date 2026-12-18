package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/session-manager-plugin/src/config"
	smplog "github.com/aws/session-manager-plugin/src/log"
	"github.com/aws/session-manager-plugin/src/message"
	smpsession "github.com/aws/session-manager-plugin/src/sessionmanagerplugin/session"
)

// The browser shell of the control panel (Issue #167, ADR 0032): the
// same shell as `nakama aws shell` (AWS-StartInteractiveCommand with
// "exec sudo su - ubuntu", supervised and reconnected as in ADR 0014),
// with the terminal in a browser tab instead of the local one.
//
// The panel's process runs the supervisor (OpenBrowserShell). Each
// session runs, as for `shell`, in a `nakama aws session-runner` child,
// in browser mode: the vendored plugin's ShellSession reads a terminal
// (on Windows through the console API) and polls its size, so the child
// registers browserSession instead, which reads frames from stdin:
//
//	kind (1 byte) | length (4 bytes, big endian) | payload
//
// with kind browserFrameInput (keystrokes and pastes, sent to the
// instance as they are) or browserFrameSize (columns and rows, two
// big-endian uint16). The instance's output goes to stdout unchanged.
// When stdin ends, the child ends: that is how the panel closes a
// shell, and the supervisor then terminates the Session Manager session
// through the API (the plugin's own TerminateSession uses the default
// credential chain, which nakama does not rely on).

const (
	browserFrameInput byte = 'i'
	browserFrameSize  byte = 's'

	// browserFrameMax bounds one frame's payload; larger input is split.
	browserFrameMax = 64 << 10

	// browserInputChunk is how much input one data message carries, as
	// the plugin's ShellSession reads at most StdinBufferLimit (1024)
	// bytes at a time from the terminal.
	browserInputChunk = 1024
	// browserInputPace separates the chunks of a large paste, as
	// ShellSession sleeps 1 ms between reads to limit the rate.
	browserInputPace = time.Millisecond

	// BrowserShellMaxSize bounds the columns and rows a browser can ask
	// for (larger values are clamped).
	BrowserShellMaxSize = 1000
)

// writeBrowserFrame writes one frame; payload must fit browserFrameMax.
func writeBrowserFrame(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > browserFrameMax {
		return fmt.Errorf("browser shell frame of %d bytes exceeds %d", len(payload), browserFrameMax)
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload))) // #nosec G115 -- bounded by browserFrameMax above
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

// readBrowserFrame reads one frame. io.EOF means the input ended
// between frames; a frame cut short is io.ErrUnexpectedEOF.
func readBrowserFrame(r *bufio.Reader) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:5])
	if n > browserFrameMax {
		return 0, nil, fmt.Errorf("browser shell frame of %d bytes exceeds %d", n, browserFrameMax)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return head[0], payload, nil
}

// sizePayload encodes columns and rows for browserFrameSize.
func sizePayload(cols, rows uint16) []byte {
	var b [4]byte
	binary.BigEndian.PutUint16(b[0:2], cols)
	binary.BigEndian.PutUint16(b[2:4], rows)
	return b[:]
}

// clampSize keeps a requested terminal size within 1..BrowserShellMaxSize.
func clampSize(n int) uint16 {
	switch {
	case n < 1:
		return 1
	case n > BrowserShellMaxSize:
		return BrowserShellMaxSize
	default:
		return uint16(n) // #nosec G115 -- clamped to 1..BrowserShellMaxSize
	}
}

// browserSession is the Standard_Stream handler of browser mode, in the
// session-runner child.
type browserSession struct {
	smpsession.Session

	in io.Reader

	mu  sync.Mutex
	out io.Writer

	// exit and pace are os.Exit and time.Sleep outside tests.
	exit func(code int)
	pace func(time.Duration)
}

var _ smpsession.ISessionPlugin = (*browserSession)(nil)

func newBrowserSession(in io.Reader, out io.Writer) *browserSession {
	return &browserSession{in: in, out: out, exit: os.Exit, pace: time.Sleep}
}

// installBrowserSession makes browser mode take over Standard_Stream in
// this process. The plugin prints its banners ("Starting session with
// SessionId: ...") to os.Stdout; pointing os.Stdout at stderr keeps
// them out of the output stream (the supervisor shows stderr in the
// terminal too, as `shell` does, but never inside the instance's
// output).
func installBrowserSession(in io.Reader, out io.Writer) {
	smpsession.Register(newBrowserSession(in, out))
	os.Stdout = os.Stderr
}

// Name registers the handler under Standard_Stream, the name the plugin
// maps InteractiveCommands sessions to.
func (*browserSession) Name() string { return config.ShellPluginName }

// Initialize wires the handler into the data channel, as
// ShellSession.Initialize does.
func (b *browserSession) Initialize(log smplog.T, sessionVar *smpsession.Session) {
	b.Session = *sessionVar
	b.DataChannel.RegisterOutputStreamHandler(b.ProcessStreamMessagePayload, true)
	b.DataChannel.GetWsChannel().SetOnMessage(func(input []byte) {
		_ = b.DataChannel.OutputMessageHandler(log, b.Stop, b.SessionId, input)
	})
}

// SetSessionHandlers sends the frames from stdin to the instance until
// stdin ends, which ends the process (the supervisor closed the shell).
func (b *browserSession) SetSessionHandlers(log smplog.T) error {
	r := bufio.NewReaderSize(b.in, browserFrameMax+5)
	for {
		kind, payload, err := readBrowserFrame(r)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = log.Errorf("browser shell input: %v", err)
				_, _ = fmt.Fprintf(os.Stderr, "nakama: browser shell input: %v\n", err)
				b.exit(1)
				return err
			}
			b.exit(0)
			return nil
		}
		switch kind {
		case browserFrameInput:
			for len(payload) > 0 {
				n := min(len(payload), browserInputChunk)
				if err := b.DataChannel.SendInputDataMessage(log, message.Output, payload[:n]); err != nil {
					_ = log.Errorf("Failed to send input: %v", err)
				}
				payload = payload[n:]
				if len(payload) > 0 {
					b.pace(browserInputPace)
				}
			}
		case browserFrameSize:
			if len(payload) != 4 {
				_ = log.Errorf("browser shell size frame of %d bytes", len(payload))
				continue
			}
			size, err := json.Marshal(message.SizeData{
				Cols: uint32(binary.BigEndian.Uint16(payload[0:2])),
				Rows: uint32(binary.BigEndian.Uint16(payload[2:4])),
			})
			if err != nil {
				return err
			}
			if err := b.DataChannel.SendInputDataMessage(log, message.Size, size); err != nil {
				_ = log.Errorf("Failed to send size data: %v", err)
			}
		default:
			_ = log.Errorf("browser shell frame of unknown kind %q", kind)
		}
	}
}

// ProcessStreamMessagePayload writes what the instance sent to stdout,
// as ShellSession displays every payload.
func (b *browserSession) ProcessStreamMessagePayload(_ smplog.T, msg message.ClientMessage) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.out.Write(msg.Payload); err != nil {
		// The supervisor is gone; nothing can show the output.
		b.exit(0)
	}
	return true, nil
}

// Stop runs when the channel is closed (the shell exited on the
// instance): it ends the process, as the plugin's handlers do.
func (b *browserSession) Stop() { b.exit(0) }

// BrowserShellInput opens a browser shell.
type BrowserShellInput struct {
	// Name is the nakama instance.
	Name string
	// Output receives the terminal's output: the instance's, the
	// session-runner's messages and the reconnect notices (with CRLF
	// line ends). Writes come from several goroutines, one at a time.
	// A slow Write slows the session down, as a slow terminal does.
	Output io.Writer
	// Cols and Rows are the initial terminal size (0: let the instance
	// decide until the first Resize).
	Cols, Rows int
	// MaxRetries is the reconnect budget (ADR 0014; `shell` uses 5).
	MaxRetries int
}

// BrowserShell is one running browser shell.
type BrowserShell struct {
	out    io.Writer
	cancel context.CancelFunc
	done   chan struct{}

	// writeMu orders the frames written to the child.
	writeMu sync.Mutex

	mu sync.Mutex
	// input is the current child's stdin, nil between children.
	input      *os.File
	cols, rows uint16
	closed     bool
	err        error
	// sessionID is the latest Session Manager session.
	sessionID string
}

// browserShellHooks are the side effects of a browser shell that tests
// replace (nil fields: production defaults).
type browserShellHooks struct {
	// spawn runs one session-runner child (spawnSessionRunnerIO).
	spawn func(ctx context.Context, req sessionRunRequest, stdio sessionRunnerIO) (sessionRunResult, error)
	// terminate ends a Session Manager session (best effort).
	terminate func(sessionID string)
}

// browserShellTerminateTimeout bounds the TerminateSession when a shell
// closes.
const browserShellTerminateTimeout = 10 * time.Second

// OpenBrowserShell starts the shell of in.Name for the control panel.
// It returns once the instance was found; connecting, reconnecting and
// the session itself run in the background until the shell exits on the
// instance, the reconnect budget runs out, or Close. The shell does not
// end with ctx (only the lookup uses it).
func (s *Service) OpenBrowserShell(ctx context.Context, in BrowserShellInput) (*BrowserShell, error) {
	if err := ValidateInstanceName(in.Name); err != nil {
		return nil, err
	}
	if in.Output == nil {
		return nil, errors.New("browser shell needs an output")
	}
	if in.MaxRetries < 0 {
		return nil, fmt.Errorf("invalid retry count %d: must be >= 0", in.MaxRetries)
	}
	instanceID, err := s.ssmGetOptional(ctx, ssmInstanceIDPath(in.Name))
	if err != nil {
		return nil, err
	}
	if instanceID == "" {
		return nil, fmt.Errorf("nakama instance %q not found", in.Name)
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b := &BrowserShell{out: &lockedWriter{w: in.Output}, cancel: cancel, done: make(chan struct{})}
	if in.Cols > 0 && in.Rows > 0 {
		b.cols, b.rows = clampSize(in.Cols), clampSize(in.Rows)
	}
	h := s.browserShellHooksOrDefault()
	hooks := *s.connectHooksOrDefault()
	hooks.notify = &crlfWriter{w: b.out}
	hooks.runSession = func(ctx context.Context, req sessionRunRequest) (sessionRunResult, error) {
		return b.runChild(ctx, req, h.spawn)
	}
	docName, params := connectDocument(ConnectInput{Name: in.Name}, "")
	go func() {
		defer close(b.done)
		err := s.superviseSessionWith(runCtx, superviseSessionInput{
			InstanceID:         instanceID,
			DocumentName:       docName,
			Parameters:         params,
			Mode:               sessionModeBrowser,
			MaxRetries:         in.MaxRetries,
			ShellReconnectNote: true,
		}, &hooks)
		b.mu.Lock()
		closed, sessionID := b.closed, b.sessionID
		if closed || errors.Is(err, context.Canceled) {
			err = nil
		}
		b.err = err
		b.mu.Unlock()
		cancel()
		// A shell that exited on the instance has ended its session;
		// one the panel closed or that failed may still be open there.
		if sessionID != "" && (closed || err != nil) {
			h.terminate(sessionID)
		}
	}()
	return b, nil
}

func (s *Service) browserShellHooksOrDefault() browserShellHooks {
	h := browserShellHooks{}
	if s.browserShell != nil {
		h = *s.browserShell
	}
	if h.spawn == nil {
		h.spawn = spawnSessionRunnerIO
	}
	if h.terminate == nil {
		h.terminate = func(sessionID string) {
			ctx, cancel := context.WithTimeout(context.Background(), browserShellTerminateTimeout)
			defer cancel()
			_, _ = s.clients.SSM.TerminateSession(ctx, &ssm.TerminateSessionInput{SessionId: aws.String(sessionID)})
		}
	}
	return h
}

// runChild runs one session-runner child with a fresh stdin pipe, which
// Write and Resize use while it runs.
func (b *BrowserShell) runChild(ctx context.Context, req sessionRunRequest,
	spawn func(context.Context, sessionRunRequest, sessionRunnerIO) (sessionRunResult, error)) (sessionRunResult, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return sessionRunResult{code: -1}, fmt.Errorf("create browser shell input pipe: %w", err)
	}
	defer func() { _ = r.Close() }()
	b.writeMu.Lock()
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.writeMu.Unlock()
		_ = w.Close()
		return sessionRunResult{}, nil
	}
	b.input, b.sessionID = w, req.sessionID
	cols, rows := b.cols, b.rows
	b.mu.Unlock()
	// The size goes first, so the instance's shell starts with it; the
	// pipe buffer holds it until the child reads.
	if cols > 0 && rows > 0 {
		_ = writeBrowserFrame(w, browserFrameSize, sizePayload(cols, rows))
	}
	b.writeMu.Unlock()

	res, err := spawn(ctx, req, sessionRunnerIO{
		stdin:  r,
		stdout: b.out,
		stderr: &crlfWriter{w: b.out},
		// No console: the child does not need one, and on Windows it
		// would otherwise share the panel's (or get its own window,
		// Issue #126).
		noConsole: true,
	})

	b.mu.Lock()
	if b.input == w {
		b.input = nil
	}
	b.mu.Unlock()
	_ = w.Close()
	return res, err
}

// Write sends keystrokes or pasted text to the instance. Input while
// the shell is reconnecting is dropped, as a terminal's would be.
func (b *BrowserShell) Write(p []byte) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	w, closed := b.input, b.closed
	b.mu.Unlock()
	if closed {
		return errors.New("the shell is closed")
	}
	if w == nil {
		return nil
	}
	for len(p) > 0 {
		n := min(len(p), browserFrameMax)
		if err := writeBrowserFrame(w, browserFrameInput, p[:n]); err != nil {
			return nil // the child ended; the supervisor reports why
		}
		p = p[n:]
	}
	return nil
}

// Resize sets the terminal size (clamped to 1..BrowserShellMaxSize).
// A new session after a reconnect starts with the latest size.
func (b *BrowserShell) Resize(cols, rows int) {
	c, r := clampSize(cols), clampSize(rows)
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	if b.cols == c && b.rows == r {
		b.mu.Unlock()
		return
	}
	b.cols, b.rows = c, r
	w := b.input
	b.mu.Unlock()
	if w != nil {
		_ = writeBrowserFrame(w, browserFrameSize, sizePayload(c, r))
	}
}

// Close ends the shell: the child stops and the Session Manager session
// is terminated. It does not wait; see Done.
func (b *BrowserShell) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	w := b.input
	b.mu.Unlock()
	if w != nil {
		_ = w.Close() // the child sees the end of its input and exits
	}
	b.cancel()
}

// Done is closed when the shell has ended.
func (b *BrowserShell) Done() <-chan struct{} { return b.done }

// Err is why the shell ended, once Done is closed: nil when it exited
// on the instance or was closed.
func (b *BrowserShell) Err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// lockedWriter serializes writes from several goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// crlfWriter turns LF into CRLF for text written into a raw terminal
// (the session-runner's own messages and the reconnect notices; the
// instance's output already has CRLF).
type crlfWriter struct {
	w      io.Writer
	lastCR bool
}

func (c *crlfWriter) Write(p []byte) (int, error) {
	var out bytes.Buffer
	for _, ch := range p {
		if ch == '\n' && !c.lastCR {
			out.WriteByte('\r')
		}
		out.WriteByte(ch)
		c.lastCR = ch == '\r'
	}
	if _, err := c.w.Write(out.Bytes()); err != nil {
		return 0, err
	}
	return len(p), nil
}
