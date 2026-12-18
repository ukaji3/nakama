package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Tests of the browser shell (Issue #167, ADR 0032): the button, the
// page and its policy, the WebSocket's checks, and the shell's life
// across connections, against the fake backend over a real HTTP server.

func TestShellButtonsOnRunningInstances(t *testing.T) {
	p := newTestPanel(t)
	id, _ := p.signIn(t)
	_, body, _ := get(t, p, id, "/", "en")
	if !strings.Contains(body, `action="/open/shell/dev01" target="_blank"`) {
		t.Error("a running instance must have a shell button")
	}
	if strings.Contains(body, `action="/open/shell/box01"`) {
		t.Error("a stopped instance has no shell button")
	}
	_, body, _ = get(t, p, id, "/instances/dev01", "ja")
	if !strings.Contains(body, `action="/open/shell/dev01" target="_blank"`) || !strings.Contains(body, messages[langJapanese]["shellLead"]) {
		t.Errorf("the instance page must offer the shell:\n%s", body)
	}
}

// openShell posts the shell button's form and returns the shell's id.
func openShell(t *testing.T, p *testPanel, id, csrf, name string) string {
	t.Helper()
	code, body, h := post(t, p, id, csrf, "/open/shell/"+name, nil)
	loc := h.Get("Location")
	if code != http.StatusSeeOther || !strings.HasPrefix(loc, "/shell/") {
		t.Fatalf("open shell = %d, Location %q\n%s", code, loc, body)
	}
	return strings.TrimPrefix(loc, "/shell/")
}

func TestOpenShellRecordsAShellAndServesItsPage(t *testing.T) {
	p := newTestPanel(t)
	id, csrf := p.signIn(t)
	shellID := openShell(t, p, id, csrf, "dev01")
	if len(shellID) < 20 {
		t.Errorf("shell id %q: want 128 random bits", shellID)
	}
	if len(p.fake.opened) != 0 {
		t.Errorf("the shell starts when its page connects, not on the button: %v", p.fake.opened)
	}
	code, body, h := get(t, p, id, "/shell/"+shellID, "ja")
	if code != http.StatusOK {
		t.Fatalf("shell page = %d\n%s", code, body)
	}
	for _, want := range []string{`<title>shell dev01</title>`, `data-ws="/shell/` + shellID + `/ws"`,
		`<script type="module" src="/assets/shell.js"></script>`, `href="/assets/vendor/xterm/xterm.css"`,
		`action="/open/shell/dev01"`, `name="csrf" value="` + csrf + `"`, messages[langJapanese]["shellConnecting"]} {
		if !strings.Contains(body, want) {
			t.Errorf("the shell page lacks %s", want)
		}
	}
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"script-src 'self';", "style-src 'self' 'unsafe-inline';",
		"connect-src 'self' ws://control.nakama.localhost:18888 wss://control.nakama.localhost:18888;", "frame-ancestors 'none'", "form-action 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("shell page CSP %q lacks %q", csp, want)
		}
	}
	if h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("the shell page must keep the other security headers: %v", h)
	}
	// Other pages keep the strict policy.
	_, _, home := get(t, p, id, "/", "en")
	if strings.Contains(home.Get("Content-Security-Policy"), "unsafe-inline") {
		t.Error("only the shell page may allow inline styles")
	}

	other, _ := p.signIn(t)
	if code, _, _ := get(t, p, other, "/shell/"+shellID, "en"); code != http.StatusNotFound {
		t.Errorf("another session's shell page = %d, want 404", code)
	}
	if code, _, _ := get(t, p, id, "/shell/nosuchshell", "en"); code != http.StatusNotFound {
		t.Errorf("an unknown shell = %d, want 404", code)
	}
	if code, _, _ := get(t, p, "", "/shell/"+shellID, "en"); code != http.StatusUnauthorized {
		t.Errorf("without a session = %d, want 401", code)
	}
}

func TestOpenShellNeedsTheSessionChecks(t *testing.T) {
	p := newTestPanel(t)
	id, csrf := p.signIn(t)
	w := p.do(t, browserRequest{method: http.MethodPost, path: "/open/shell/dev01", cookie: id, form: url.Values{"csrf": {"wrong"}}})
	if w.Code != http.StatusForbidden {
		t.Errorf("a wrong CSRF token = %d, want 403", w.Code)
	}
	w = p.do(t, browserRequest{method: http.MethodPost, path: "/open/shell/dev01", cookie: id, site: "same-site",
		origin: "http://code-server.dev01.nakama.localhost:18888", form: url.Values{"csrf": {csrf}}})
	if w.Code != http.StatusForbidden {
		t.Errorf("a post from a sibling host = %d, want 403", w.Code)
	}
	if code, _, _ := post(t, p, id, csrf, "/open/shell/Not_A_Name", nil); code != http.StatusNotFound {
		t.Errorf("an invalid instance name = %d, want 404", code)
	}
}

func TestShellLimit(t *testing.T) {
	p := newTestPanel(t)
	id, csrf := p.signIn(t)
	for range maxShells {
		openShell(t, p, id, csrf, "dev01")
	}
	code, body, _ := post(t, p, id, csrf, "/open/shell/dev01", nil)
	if code != http.StatusTooManyRequests || !strings.Contains(body, messages[langEnglish]["shellTooManyTitle"]) {
		t.Errorf("shell %d = %d, want 429 with the explanation\n%s", maxShells+1, code, body)
	}
	// Shells whose page never connected go after shellUnusedTTL.
	p.clock.advance(shellUnusedTTL)
	openShell(t, p, id, csrf, "dev01")
}

func TestShellAssetsAreServed(t *testing.T) {
	p := newTestPanel(t)
	for path, ctype := range map[string]string{
		"/assets/shell.js":                         "text/javascript; charset=utf-8",
		"/assets/shell.css":                        "text/css; charset=utf-8",
		"/assets/vendor/xterm/xterm.mjs":           "text/javascript; charset=utf-8",
		"/assets/vendor/xterm/addon-fit.mjs":       "text/javascript; charset=utf-8",
		"/assets/vendor/xterm/xterm.css":           "text/css; charset=utf-8",
		"/assets/panel.css":                        "text/css; charset=utf-8",
		"/assets/vendor/xterm/addon-unicode11.mjs": "text/javascript; charset=utf-8",
	} {
		w := p.do(t, browserRequest{method: http.MethodGet, path: path})
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != ctype {
			t.Errorf("%s = %d %q, want 200 %q", path, w.Code, w.Header().Get("Content-Type"), ctype)
		}
	}
	for _, path := range []string{"/assets/vendor/xterm/LICENSE-xterm", "/assets/vendor/xterm/PINNED.md",
		"/assets/vendor/xterm/", "/assets/vendor/", "/assets/../templates/shell.html"} {
		if w := p.do(t, browserRequest{method: http.MethodGet, path: path}); w.Code == http.StatusOK {
			t.Errorf("%s = 200; only stylesheets and scripts are served", path)
		}
	}
}

// shellServer serves the test panel over HTTP for WebSocket tests.
type shellServer struct {
	*testPanel
	srv *httptest.Server
}

func newShellServer(t *testing.T) *shellServer {
	t.Helper()
	p := newTestPanel(t)
	srv := httptest.NewServer(p.h)
	t.Cleanup(srv.Close)
	t.Cleanup(p.Close)
	return &shellServer{testPanel: p, srv: srv}
}

type dialOpts struct {
	cookie, origin, site, host string
	query                      string
}

// dial opens the shell's WebSocket the way the page does: to the
// panel's own name (sent to the test server), with the session cookie,
// the panel's Origin and Sec-Fetch-Site: same-origin.
// The second result is the HTTP status of a refused handshake (0 when
// there was no answer).
func (s *shellServer) dial(shellID string, o dialOpts) (*websocket.Conn, int, error) {
	host := o.host
	if host == "" {
		host = testHost
	}
	origin := o.origin
	if origin == "" {
		origin = testOrigin
	}
	site := o.site
	if site == "" {
		site = "same-origin"
	}
	addr := s.srv.Listener.Addr().String()
	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		HandshakeTimeout: 5 * time.Second,
	}
	h := http.Header{}
	if o.cookie != "" {
		h.Set("Cookie", cookieName+"="+o.cookie)
	}
	if origin != "-" {
		h.Set("Origin", origin)
	}
	if site != "-" {
		h.Set("Sec-Fetch-Site", site)
	}
	h.Set("Sec-Fetch-Mode", "websocket")
	q := o.query
	if q == "" {
		q = "offset=0&cols=100&rows=30"
	}
	c, resp, err := d.Dial("ws://"+host+"/shell/"+shellID+"/ws?"+q, h)
	status := 0
	if resp != nil {
		status = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	return c, status, err
}

// readUntil reads binary output until it contains want, and returns the
// output read (control messages go to controls).
func readUntil(t *testing.T, c *websocket.Conn, want string) string {
	t.Helper()
	var got strings.Builder
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !strings.Contains(got.String(), want) {
		mt, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for %q (got %q): %v", want, got.String(), err)
		}
		if mt == websocket.BinaryMessage {
			got.Write(data)
		}
	}
	return got.String()
}

// readControl reads until a control message arrives.
func readControl(t *testing.T, c *websocket.Conn) shellControl {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		mt, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for a control message: %v", err)
		}
		if mt == websocket.TextMessage {
			var m shellControl
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatalf("control message %q: %v", data, err)
			}
			return m
		}
	}
}

// waitFor polls cond for up to 5 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestShellSocketChecks(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	other, _ := s.signIn(t)
	for name, tc := range map[string]struct {
		o    dialOpts
		want int
	}{
		"no session":           {dialOpts{}, http.StatusUnauthorized},
		"another origin":       {dialOpts{cookie: id, origin: "http://code-server.dev01.nakama.localhost:18888"}, http.StatusForbidden},
		"no origin":            {dialOpts{cookie: id, origin: "-"}, http.StatusForbidden},
		"cross-site":           {dialOpts{cookie: id, site: "cross-site"}, http.StatusForbidden},
		"same-site":            {dialOpts{cookie: id, site: "same-site"}, http.StatusForbidden},
		"another session":      {dialOpts{cookie: other}, http.StatusNotFound},
		"another host (DNS)":   {dialOpts{cookie: id, host: "evil.example:18888"}, http.StatusMisdirectedRequest},
		"another panel's port": {dialOpts{cookie: id, host: "control.nakama.localhost:18889"}, http.StatusMisdirectedRequest},
	} {
		c, code, err := s.dial(shellID, tc.o)
		if err == nil {
			_ = c.Close()
			t.Errorf("%s: the connection was accepted", name)
			continue
		}
		if code != tc.want {
			t.Errorf("%s: status %d (%v), want %d", name, code, err, tc.want)
		}
	}
	if len(s.fake.opened) != 0 {
		t.Errorf("a refused connection must not start the shell: %v", s.fake.opened)
	}
	// Without Sec-Fetch-Site (a browser that does not send it) the
	// Origin and the session are enough.
	c, _, err := s.dial(shellID, dialOpts{cookie: id, site: "-"})
	if err != nil {
		t.Fatalf("dial without Sec-Fetch-Site: %v", err)
	}
	_ = c.Close()
}

func TestShellSocketRunsTheShell(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id, query: "offset=0&cols=120&rows=40"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	if got := s.fake.opened; len(got) != 1 || got[0] != "shell dev01 120x40" {
		t.Errorf("opened = %v, want the shell of dev01 at the page's size", got)
	}
	sh := s.fake.lastShell()
	if err := c.WriteMessage(websocket.BinaryMessage, []byte("echo 日本語\r")); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":90,"rows":25}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the input and the size", func() bool {
		in, sizes, _ := sh.state()
		return in == "echo 日本語\r" && len(sizes) == 1 && sizes[0] == "90x25"
	})
	sh.print("\x1b[32m日本語\x1b[0m\r\n$ ")
	readUntil(t, c, "\x1b[32m日本語\x1b[0m\r\n$ ")
	sh.exit(nil)
	if m := readControl(t, c); m.Type != "exit" {
		t.Errorf("after the shell exited: %+v, want exit", m)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err = c.ReadMessage()
	var ce *websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.CloseNormalClosure {
		t.Errorf("the panel must close the connection normally after the end: %v", err)
	}
	if code, _, _ := get(t, s.testPanel, id, "/shell/"+shellID, "en"); code != http.StatusOK {
		t.Errorf("an ended shell's page = %d, want 200 (it shows how it ended)", code)
	}
}

func TestShellOpenFailureIsShownInTheTab(t *testing.T) {
	s := newShellServer(t)
	s.fake.shellErr = errors.New(`nakama instance "dev01" not found`)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if m := readControl(t, c); m.Type != "error" || !strings.Contains(m.Message, "not found") {
		t.Errorf("control = %+v, want the error", m)
	}
}

func TestShellReconnectGetsTheMissedOutput(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	sh := s.fake.lastShell()
	sh.print("first ")
	got := readUntil(t, c, "first ")
	// The connection drops without a close message (the router was
	// replaced, say): the shell stays.
	_ = c.UnderlyingConn().Close()
	sh.print("while away")
	time.Sleep(50 * time.Millisecond)
	if _, _, closed := sh.state(); closed {
		t.Fatal("a lost connection must not end the shell")
	}
	c2, _, err := s.dial(shellID, dialOpts{cookie: id, query: fmt.Sprintf("offset=%d&cols=100&rows=30", len(got))})
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	defer func() { _ = c2.Close() }()
	if out := readUntil(t, c2, "while away"); out != "while away" {
		t.Errorf("after reconnecting = %q, want only the missed output", out)
	}
	if len(s.fake.shells) != 1 {
		t.Errorf("reconnecting must not start another shell: %d", len(s.fake.shells))
	}
}

func TestShellTabCloseEndsTheShell(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	// What a browser sends when the tab is closed or reloaded.
	_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
	_ = c.Close()
	waitFor(t, "the shell to close", func() bool { _, _, closed := s.fake.lastShell().state(); return closed })
}

func TestShellEndsWhenThePageDoesNotComeBack(t *testing.T) {
	old := shellDetachGrace
	shellDetachGrace = 50 * time.Millisecond
	t.Cleanup(func() { shellDetachGrace = old })
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	_ = c.UnderlyingConn().Close()
	waitFor(t, "the shell to close", func() bool { _, _, closed := s.fake.lastShell().state(); return closed })
}

func TestShellSecondConnectionReplacesTheFirst(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c1, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c1.Close() }()
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	c2, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("second dial: %v", err)
	}
	defer func() { _ = c2.Close() }()
	if m := readControl(t, c1); m.Type != "replaced" {
		t.Errorf("the first connection got %+v, want replaced", m)
	}
	s.fake.lastShell().print("to the second")
	readUntil(t, c2, "to the second")
	if _, _, closed := s.fake.lastShell().state(); closed {
		t.Error("a replaced connection must not end the shell")
	}
}

func TestSignOutClosesTheSessionsShells(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	if code, _, _ := post(t, s.testPanel, id, csrf, "/logout", nil); code != http.StatusSeeOther {
		t.Fatalf("logout = %d", code)
	}
	waitFor(t, "the shell to close", func() bool { _, _, closed := s.fake.lastShell().state(); return closed })
	if m := readControl(t, c); m.Type != "exit" {
		t.Errorf("after the sign-out the page got %+v, want exit", m)
	}
}

func TestCloseEndsEveryShell(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	for range 2 {
		shellID := openShell(t, s.testPanel, id, csrf, "dev01")
		c, _, err := s.dial(shellID, dialOpts{cookie: id})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = c.Close() }()
	}
	waitFor(t, "two shells", func() bool {
		s.fake.mu.Lock()
		defer s.fake.mu.Unlock()
		return len(s.fake.shells) == 2
	})
	s.Close()
	for i, sh := range s.fake.shells {
		if _, _, closed := sh.state(); !closed {
			t.Errorf("shell %d still runs after Close", i)
		}
	}
}

func TestShellOutputBufferAndGap(t *testing.T) {
	s := newShellServer(t)
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	waitFor(t, "the shell to start", func() bool { return s.fake.lastShell() != nil })
	_ = c.UnderlyingConn().Close()
	term, _ := s.shell(shellID, id)
	waitFor(t, "the detach", func() bool { term.mu.Lock(); defer term.mu.Unlock(); return term.conn == nil })
	// More than the buffer keeps while nobody is connected.
	chunk := strings.Repeat("x", 64<<10)
	for range (2*shellBufferMax)/len(chunk) + 1 {
		s.fake.lastShell().print(chunk)
	}
	s.fake.lastShell().print("END")
	c2, _, err := s.dial(shellID, dialOpts{cookie: id, query: "offset=0&cols=80&rows=24"})
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	defer func() { _ = c2.Close() }()
	_ = c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	mt, data, err := c2.ReadMessage()
	if err != nil || mt != websocket.TextMessage || !strings.Contains(string(data), `"gap"`) {
		t.Fatalf("first message = %d %q %v, want the gap notice", mt, data, err)
	}
	out := readUntil(t, c2, "END")
	if len(out) > 2*shellBufferMax+3 || len(out) < shellBufferMax {
		t.Errorf("replayed %d bytes; want the kept tail (%d..%d)", len(out), shellBufferMax, 2*shellBufferMax)
	}
}

// While a page is connected the shell waits for it rather than drop
// output it has not sent yet.
func TestShellTermBackPressure(t *testing.T) {
	term := &shellTerm{now: time.Now}
	term.cond = sync.NewCond(&term.mu)
	term.conn = &websocket.Conn{} // attached (only compared with nil here)
	if _, err := term.Write(make([]byte, shellBufferMax)); err != nil {
		t.Fatal(err)
	}
	wrote := make(chan struct{})
	go func() {
		_, _ = term.Write([]byte("more"))
		_, _ = term.Write([]byte("blocked"))
		close(wrote)
	}()
	select {
	case <-wrote:
		t.Fatal("the shell's output must wait while the page is more than the buffer behind")
	case <-time.After(100 * time.Millisecond):
	}
	term.mu.Lock()
	term.sent = term.end - 10
	term.cond.Broadcast()
	term.mu.Unlock()
	select {
	case <-wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("the output did not continue once the page caught up")
	}
}

// Review of #168 (Amazon Q): a shell whose Backend.OpenShell is still
// running when the panel stops must be closed, and Close must wait for
// it like for the others.
func TestCloseWaitsForAStartingShell(t *testing.T) {
	s := newShellServer(t)
	s.fake.shellGate = make(chan struct{})
	id, csrf := s.signIn(t)
	shellID := openShell(t, s.testPanel, id, csrf, "dev01")
	c, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	<-s.fake.shellGate // OpenShell has begun
	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while a shell was still starting")
	case <-time.After(100 * time.Millisecond):
	}
	s.fake.shellGate <- struct{}{} // OpenShell returns
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the shell started")
	}
	if sh := s.fake.lastShell(); sh == nil {
		t.Fatal("the shell did not start")
	} else if _, _, done := sh.state(); !done {
		t.Error("the shell that started during Close still runs")
	}
	// No shell starts after Close.
	shellID = openShell(t, s.testPanel, id, csrf, "dev01")
	s.fake.mu.Lock()
	s.fake.shellGate = nil
	s.fake.mu.Unlock()
	c2, _, err := s.dial(shellID, dialOpts{cookie: id})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c2.Close() }()
	if m := readControl(t, c2); m.Type != "error" {
		t.Errorf("a shell opened after Close: %+v, want an error", m)
	}
}
