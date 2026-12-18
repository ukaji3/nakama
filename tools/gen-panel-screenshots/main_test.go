package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

func TestShotsAreWellFormed(t *testing.T) {
	t.Parallel()
	name := regexp.MustCompile(`^browser-[a-z0-9]+(-[a-z0-9]+)*$`)
	seen := map[string]bool{}
	for _, sh := range shots {
		if !name.MatchString(sh.name) {
			t.Errorf("shot name %q is not browser-<words>", sh.name)
		}
		if seen[sh.name] {
			t.Errorf("shot name %q is used twice", sh.name)
		}
		seen[sh.name] = true
		if sh.expect == "" || sh.do == nil {
			t.Errorf("shot %q needs an expected text and a step", sh.name)
		}
	}
}

// panelClient talks to the demo panel like the browser does: with the
// panel's Host, the session cookie, Fetch Metadata and the CSRF token.
type panelClient struct {
	t      *testing.T
	srv    *httptest.Server
	p      *demoPanel
	cookie *http.Cookie
	csrf   string
	hc     *http.Client
}

var csrfMeta = regexp.MustCompile(`<meta name="nakama-csrf" content="([^"]+)">`)

func newPanelClient(t *testing.T) *panelClient {
	t.Helper()
	p := newDemoPanel("v9.9.9", 18888)
	srv := httptest.NewServer(p.app.Handler())
	t.Cleanup(srv.Close)
	c := &panelClient{t: t, srv: srv, p: p, hc: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	signIn, err := p.signInURL()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(signIn)
	if err != nil {
		t.Fatal(err)
	}
	resp := c.do(c.request(http.MethodGet, u.RequestURI(), nil))
	if resp.status != http.StatusSeeOther {
		t.Fatalf("sign-in: status %d", resp.status)
	}
	for _, ck := range resp.cookies {
		if ck.Name == "__Host-nakama-panel" {
			c.cookie = ck
		}
	}
	if c.cookie == nil {
		t.Fatal("sign-in set no session cookie")
	}
	return c
}

type panelResponse struct {
	status   int
	location string
	body     string
	cookies  []*http.Cookie
}

func (c *panelClient) request(method, path string, form url.Values) *http.Request {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, c.srv.URL+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Host = "control.nakama.localhost:18888"
	req.Header.Set("Accept-Language", "ja")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if c.cookie != nil {
		req.AddCookie(&http.Cookie{Name: c.cookie.Name, Value: c.cookie.Value})
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://control.nakama.localhost:18888")
	}
	return req
}

func (c *panelClient) do(req *http.Request) panelResponse {
	c.t.Helper()
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	if m := csrfMeta.FindSubmatch(b); m != nil {
		c.csrf = string(m[1])
	}
	return panelResponse{status: resp.StatusCode, location: resp.Header.Get("Location"), body: string(b), cookies: resp.Cookies()}
}

func (c *panelClient) get(path string) panelResponse {
	c.t.Helper()
	return c.do(c.request(http.MethodGet, path, nil))
}

func (c *panelClient) post(path string, form url.Values) panelResponse {
	c.t.Helper()
	form.Set("csrf", c.csrf)
	return c.do(c.request(http.MethodPost, path, form))
}

// page GETs path, follows the panel's own redirects and returns the
// final page, which must be 200.
func (c *panelClient) page(path string) string {
	c.t.Helper()
	for range 5 {
		r := c.get(path)
		if r.status == http.StatusSeeOther {
			path = r.location
			continue
		}
		if r.status != http.StatusOK {
			c.t.Fatalf("GET %s: status %d: %s", path, r.status, r.body)
		}
		return r.body
	}
	c.t.Fatalf("GET %s: too many redirects", path)
	return ""
}

// TestScreensOverHTTP walks the scenario of the shots over plain HTTP,
// without a browser, and checks that every screen shows what its shot
// waits for and has the elements its steps and crops use. It keeps the
// tool working when the panel changes (CI has no Chrome).
func TestScreensOverHTTP(t *testing.T) {
	t.Parallel()
	c := newPanelClient(t)
	checked := map[string]bool{}
	expectShot := func(name, body string, more ...string) {
		t.Helper()
		var sh *shot
		for i := range shots {
			if shots[i].name == name {
				sh = &shots[i]
			}
		}
		if sh == nil {
			t.Fatalf("no shot is named %s", name)
		}
		checked[name] = true
		for _, want := range append([]string{sh.expect}, more...) {
			if !strings.Contains(body, want) {
				t.Errorf("%s: the page does not contain %q", name, want)
			}
		}
	}

	// A new account: the sign-in, the AWS login and its wait.
	expectShot("browser-signin", c.page("/"), `name="alias"`, `action="/login"`)
	r := c.post("/login", url.Values{"alias": {demoAlias}})
	if r.status != http.StatusSeeOther || r.location != demoSignInURL {
		t.Fatalf("login: status %d to %q, want 303 to the AWS sign-in", r.status, r.location)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.p.demo.waitLoginStarted(ctx); err != nil {
		t.Fatal(err)
	}
	expectShot("browser-login-waiting", c.page("/login/done?login=ok"))
	c.p.demo.releaseLogin()
	var home string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r := c.get("/login/done?login=ok"); r.status == http.StatusSeeOther {
			home = c.page(r.location)
			break
		}
	}
	expectShot("browser-first-home", home, "インスタンスはまだありません")

	// init, then create.
	expectShot("browser-confirm-init", c.post("/run", url.Values{"action": {"init"}, "back": {"/system"}}).body,
		"nakama aws init --yes -o json")
	if !strings.Contains(c.page("/system"), `name="action" value="init"`) {
		t.Error("the system page has no init form")
	}
	r = c.post("/run", url.Values{"action": {"init"}, "back": {"/system"}, "confirmed": {"1"}})
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.location, "/ops/") {
		t.Fatalf("init: status %d to %q", r.status, r.location)
	}
	c.p.demo.finishOperations()
	expectShot("browser-create", c.page("/create"), `name="name"`, `name="instance_type"`, `class="primary"`)
	r = c.post("/run", url.Values{"action": {"create"}, "back": {"/create"}, "name": {"dev01"}, "instance_type": {"t3.medium"}})
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.location, "/ops/") {
		t.Fatalf("create: status %d to %q", r.status, r.location)
	}
	expectShot("browser-op-running", c.page(r.location), "instance: launched", "running")

	// An account in use.
	c.p.demo.populate()
	expectShot("browser-home", c.page("/"), `action="/open/code/dev01"`, "box01")
	expectShot("browser-opening", c.openingPage("/open/code/dev01"), "接続を準備しています")
	instance := c.page("/instances/dev01")
	expectShot("browser-instance", instance, `value="tunnel_restart"`, "4.150.0")
	expectShot("browser-instance-backups", instance, `name="action" value="backup_create"`, `name="action" value="delete"`, "before-update")
	if !strings.Contains(c.page("/instances/dev02"), `name="action" value="delete"`) {
		t.Error("the page of dev02 has no delete form")
	}
	expectShot("browser-confirm-delete", c.post("/run", url.Values{"action": {"delete"}, "name": {"dev02"}, "back": {"/instances/dev02"}}).body,
		"dev02", "nakama aws delete dev02 --yes -o json")
	expectShot("browser-backups", c.page("/backups"), "old01")
	expectShot("browser-acl", c.page("/acl"), "203.0.113.10/32")
	expectShot("browser-profiles", c.page("/profiles"), demoOtherAlias, "expired")
	expectShot("browser-system", c.page("/system"), "http://code-server.dev01.nakama.localhost:18888/")
	expectShot("browser-doctor", c.page("/doctor"), "ok 13")
	expectShot("browser-ops", c.page("/ops"), "update dev01")
	r = c.post("/open/shell/dev01", url.Values{})
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.location, "/shell/") {
		t.Fatalf("open shell: status %d to %q", r.status, r.location)
	}
	expectShot("browser-shell", c.page(r.location), `data-ws="`+r.location+`/ws"`, "接続しています")
	if out := c.shellOutput(r.location+"/ws", "docs/メモ.md"); !strings.Contains(out, "こんにちは、nakama") {
		t.Errorf("the demo shell's transcript = %q", out)
	}

	for _, sh := range shots {
		if !checked[sh.name] {
			t.Errorf("shot %s is not checked by this test: add it", sh.name)
		}
	}
}

// shellOutput connects to a shell page's WebSocket as the page does and
// returns its output once it contains until.
func (c *panelClient) shellOutput(path, until string) string {
	c.t.Helper()
	addr := strings.TrimPrefix(c.srv.URL, "http://")
	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		HandshakeTimeout: 5 * time.Second,
	}
	h := http.Header{}
	h.Set("Origin", "http://control.nakama.localhost:18888")
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Cookie", c.cookie.Name+"="+c.cookie.Value)
	conn, resp, err := d.Dial("ws://control.nakama.localhost:18888"+path+"?offset=0&cols=100&rows=30", h)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		c.t.Fatalf("shell connection: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var got strings.Builder
	for !strings.Contains(got.String(), until) {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			c.t.Fatalf("shell output %q: %v", got.String(), err)
		}
		if mt == websocket.BinaryMessage {
			got.Write(data)
		}
	}
	return got.String()
}

// openingPage posts the code button's form and returns what the page
// streamed once both steps are shown; the demo backend then waits until
// the request ends, as the browser leaves.
func (c *panelClient) openingPage(path string) string {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	form := url.Values{"csrf": {c.csrf}}
	req := c.request(http.MethodPost, path, form).WithContext(ctx)
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got strings.Builder
	br := bufio.NewReader(resp.Body)
	for strings.Count(got.String(), "<li>") < 2 {
		line, err := br.ReadString('\n')
		got.WriteString(line)
		if err != nil {
			c.t.Fatalf("the opening page ended early: %v: %s", err, got.String())
		}
	}
	return got.String()
}

// documentationAddress reports an address the documentation may show:
// the RFC 5737 ranges and loopback.
func documentationAddress(a netip.Addr) bool {
	for _, p := range []string{"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "127.0.0.0/8"} {
		if netip.MustParsePrefix(p).Contains(a) {
			return true
		}
	}
	return false
}

// TestDemoDataUsesPlaceholders fails when something that could be real
// (an account ID, an address, a resource ID) gets into the demo data:
// the images are published.
func TestDemoDataUsesPlaceholders(t *testing.T) {
	t.Parallel()
	d := newDemoBackend("v9.9.9")
	d.populate()
	ctx := context.Background()
	var parts []any
	add := func(v any, err error) {
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, v)
	}
	add(d.Account(ctx))
	add(d.Instances(ctx, true))
	for _, n := range []string{"dev01", "dev02", "box01"} {
		add(d.Instance(ctx, n, true))
	}
	add(d.Backups(ctx, ""))
	add(d.ACL(ctx))
	add(d.Profiles(ctx))
	add(d.Tunnels(ctx))
	add(d.SuggestTunnel(ctx, "dev01"))
	add(d.Operations(ctx))
	parts = append(parts, d.Doctor(ctx), d.CheckVersion(ctx), demoLog([]string{"aws", "create", "dev01", "--instance-type=t3.medium"}, demoTime),
		demoSignInURL, demoNoCredential, demoShellTranscript)
	blob, err := json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	text := string(blob)

	for _, id := range regexp.MustCompile(`\b[0-9]{12}\b`).FindAllString(text, -1) {
		if id != demoAccount && id != demoOtherAccount {
			t.Errorf("account-like number %s is not one of the documentation's", id)
		}
	}
	for _, s := range regexp.MustCompile(`\b[0-9]{1,3}(\.[0-9]{1,3}){3}\b`).FindAllString(text, -1) {
		if a, err := netip.ParseAddr(s); err != nil || !documentationAddress(a) {
			t.Errorf("address %s is not from a documentation range", s)
		}
	}
	// EC2's host names (ip-10-0-1-23) carry the private address.
	for _, m := range regexp.MustCompile(`\bip-([0-9]{1,3}(?:-[0-9]{1,3}){3})\b`).FindAllStringSubmatch(text, -1) {
		if a, err := netip.ParseAddr(strings.ReplaceAll(m[1], "-", ".")); err != nil || !documentationAddress(a) {
			t.Errorf("host name %s is not from a documentation range", m[0])
		}
	}
	allowedIDs := map[string]bool{
		"0123456789abcdef0": true, "0123456789abcdef1": true, "0123456789abcdef2": true,
		"0fedcba9876543210": true, "0a1b2c3d4e5f60718": true,
	}
	for _, m := range regexp.MustCompile(`\b(?:i|eni|sg|nat|ami|snap|vol|vpc|subnet|igw|eipalloc)-([0-9a-f]{8,17})\b`).FindAllStringSubmatch(text, -1) {
		if !allowedIDs[m[1]] {
			t.Errorf("resource ID %s is not one of the placeholders", m[0])
		}
	}
}

func TestSelectedShots(t *testing.T) {
	t.Parallel()
	if got, err := selectedShots(""); err != nil || got != nil {
		t.Errorf(`selectedShots("") = %v, %v; want all`, got, err)
	}
	got, err := selectedShots(" browser-home.png ,browser-acl")
	if err != nil || len(got) != 2 || !got["browser-home"] || !got["browser-acl"] {
		t.Errorf("selectedShots = %v, %v", got, err)
	}
	if _, err := selectedShots("browser-nothing"); err == nil {
		t.Error("an unknown shot name was accepted")
	}
}

func TestParseFlags(t *testing.T) {
	t.Parallel()
	o, rest, err := parseFlags([]string{"-version", "v1.2.3", "-capture", "x.png", "http://localhost:1/"}, io.Discard)
	if err != nil || o.version != "v1.2.3" || o.capture != "x.png" || len(rest) != 1 {
		t.Errorf("parseFlags = %+v, %v, %v", o, rest, err)
	}
	for _, args := range [][]string{{"-scale", "0.5"}, {"-width", "100"}, {"-height", "10"}} {
		if _, _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("parseFlags(%v) accepted a bad viewport", args)
		}
	}
}

func TestBrowserEnvKeepsChromeInItsDirectory(t *testing.T) {
	t.Setenv("DISPLAY", ":0")
	t.Setenv("HOME", "/somewhere/else")
	t.Setenv("GPS_TEST_KEPT", "yes")
	work := t.TempDir()
	env, err := browserEnv(work)
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := vars[k]; dup {
			t.Errorf("%s is set twice", k)
		}
		vars[k] = v
	}
	if _, ok := vars["DISPLAY"]; ok {
		t.Error("DISPLAY was passed to headless Chrome")
	}
	if vars["GPS_TEST_KEPT"] != "yes" {
		t.Error("an unrelated variable was dropped")
	}
	for _, k := range []string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME"} {
		if v := vars[k]; v != work && !strings.HasPrefix(v, work+string(filepath.Separator)) {
			t.Errorf("%s = %q, want a directory in %s", k, v, work)
		}
		if st, err := os.Stat(vars[k]); err != nil || !st.IsDir() {
			t.Errorf("%s does not exist: %v", k, err)
		}
	}
}

func TestLogTailKeepsWholeCharacters(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, text string) *browser {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return &browser{logPath: p}
	}
	// 3-byte characters, so most cut points fall inside one.
	for _, prefix := range []string{"", "a", "ab"} {
		long := prefix + strings.Repeat("ログ", 700) + "最後の行"
		got := write("long"+prefix, long).logTail()
		if !utf8.ValidString(got) {
			t.Errorf("prefix %q: the tail is not valid UTF-8", prefix)
		}
		body := strings.TrimPrefix(got, "…")
		if body == got || len(body) > logTailBytes || len(body) < logTailBytes-utf8.UTFMax || !strings.HasSuffix(long, body) {
			t.Errorf("prefix %q: tail of %d bytes is not the end of the log", prefix, len(body))
		}
	}
	if got := write("short", "  started\n").logTail(); got != "started" {
		t.Errorf("short log: %q", got)
	}
	if got := write("empty", "\n").logTail(); got != "none" {
		t.Errorf("empty log: %q", got)
	}
	if got := (&browser{logPath: filepath.Join(dir, "missing")}).logTail(); got != "unreadable" {
		t.Errorf("missing log: %q", got)
	}
}

func TestRecompressKeepsThePixels(t *testing.T) {
	t.Parallel()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 32))
	for y := range 32 {
		for x := range 64 {
			img.Set(x, y, color.NRGBA{R: uint8(x * 4), G: uint8(y * 8), B: 200, A: 255})
		}
	}
	var raw bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&raw, img); err != nil {
		t.Fatal(err)
	}
	out, err := recompress(raw.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(out) >= raw.Len() {
		t.Errorf("recompress: %d bytes, not smaller than %d", len(out), raw.Len())
	}
	back, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	for y := range 32 {
		for x := range 64 {
			r1, g1, b1, a1 := img.At(x, y).RGBA()
			r2, g2, b2, a2 := back.At(x, y).RGBA()
			if r1 != r2 || g1 != g2 || b1 != b2 || a1 != a2 {
				t.Fatalf("pixel (%d, %d) changed", x, y)
			}
		}
	}
	if _, err := recompress([]byte("not a png")); err == nil {
		t.Error("recompress accepted data that is not a PNG")
	}
}

// fakeBrowser answers DevTools messages on the other end of a pipe.
type fakeBrowser struct {
	in  *bufio.Reader // what the client sent
	out io.Writer     // what the client reads
}

func newFakeConn(t *testing.T) (*cdpConn, *fakeBrowser, func()) {
	t.Helper()
	toBrowserR, toBrowserW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	c := newCDPConn(toClientR, toBrowserW)
	stop := func() {
		_ = toClientW.Close()
		_ = toBrowserR.Close()
	}
	t.Cleanup(stop)
	return c, &fakeBrowser{in: bufio.NewReader(toBrowserR), out: toClientW}, stop
}

func (f *fakeBrowser) next(t *testing.T) cdpMessage {
	t.Helper()
	b, err := f.in.ReadBytes(0)
	if err != nil {
		t.Fatal(err)
	}
	var m cdpMessage
	if err := json.Unmarshal(b[:len(b)-1], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *fakeBrowser) send(t *testing.T, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.out.Write(append(b, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestCDPConnCallsAndEvents(t *testing.T) {
	t.Parallel()
	c, f, stop := newFakeConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// A reply goes to its call; an error reply is an error.
	done := make(chan error, 1)
	var got struct {
		Product string `json:"product"`
	}
	go func() { done <- c.call(ctx, "", "Browser.getVersion", nil, &got) }()
	m := f.next(t)
	if m.Method != "Browser.getVersion" || m.ID == 0 || m.SessionID != "" {
		t.Fatalf("sent %+v", m)
	}
	f.send(t, map[string]any{"id": m.ID, "result": map[string]string{"product": "HeadlessChrome/1.0"}})
	if err := <-done; err != nil || got.Product != "HeadlessChrome/1.0" {
		t.Fatalf("call = %v, %+v", err, got)
	}
	go func() { done <- c.call(ctx, "S1", "Page.navigate", map[string]string{"url": "x"}, nil) }()
	m = f.next(t)
	if m.SessionID != "S1" {
		t.Fatalf("the session was not sent: %+v", m)
	}
	f.send(t, map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "Cannot navigate"}})
	if err := <-done; err == nil || !strings.Contains(err.Error(), "Cannot navigate") {
		t.Fatalf("error reply: %v", err)
	}

	// An event reaches the waiter of its session and method only.
	w := c.expect("S1", "Page.loadEventFired")
	f.send(t, map[string]any{"method": "Page.loadEventFired", "sessionId": "S2", "params": map[string]int{"timestamp": 1}})
	f.send(t, map[string]any{"method": "Page.frameNavigated", "sessionId": "S1", "params": map[string]int{}})
	f.send(t, map[string]any{"method": "Page.loadEventFired", "sessionId": "S1", "params": map[string]int{"timestamp": 2}})
	p, err := c.await(ctx, w)
	if err != nil || !strings.Contains(string(p), `"timestamp":2`) {
		t.Fatalf("await = %s, %v", p, err)
	}

	// A call whose context ends returns; then the browser goes away.
	short, cancelShort := context.WithCancel(ctx)
	go func() { done <- c.call(short, "", "Browser.close", nil, nil) }()
	_ = f.next(t)
	cancelShort()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled call: %v", err)
	}
	w = c.expect("S1", "Page.loadEventFired")
	stop()
	if _, err := c.await(ctx, w); !errors.Is(err, errBrowserGone) {
		t.Fatalf("await after the browser closed: %v", err)
	}
	if err := c.call(ctx, "", "Browser.getVersion", nil, nil); !errors.Is(err, errBrowserGone) {
		t.Fatalf("call after the browser closed: %v", err)
	}
}
