package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

// browser is a headless Chrome driven over the DevTools pipe.
type browser struct {
	cmd     *exec.Cmd
	conn    *cdpConn
	pipes   []*os.File
	exited  chan struct{}
	logPath string
}

// findChrome returns the browser to run: the -chrome flag, $CHROME, or
// the first Chrome / Chromium found on the PATH or in the usual macOS
// places.
func findChrome(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv("CHROME"); v != "" {
		return v, nil
	}
	for _, name := range []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	for _, p := range []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no Chrome or Chromium found: give its path with -chrome (or $CHROME)")
}

// browserEnv is the environment of Chrome: the caller's, with the home,
// temporary, configuration and cache directories moved into work, so
// that Chrome and fontconfig write nothing outside it, and without the
// display and session bus, which headless Chrome does not need. TMPDIR
// is work itself: Chrome puts a Unix socket there, and socket paths are
// limited to about 100 bytes.
func browserEnv(work string) ([]string, error) {
	dirs := map[string]string{
		"HOME":            filepath.Join(work, "home"),
		"TMPDIR":          work,
		"XDG_CONFIG_HOME": filepath.Join(work, "config"),
		"XDG_CACHE_HOME":  filepath.Join(work, "xdg-cache"),
		"XDG_DATA_HOME":   filepath.Join(work, "data"),
	}
	drop := map[string]bool{"DISPLAY": true, "WAYLAND_DISPLAY": true, "DBUS_SESSION_BUS_ADDRESS": true, "XDG_RUNTIME_DIR": true}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, moved := dirs[k]; moved || drop[k] {
			continue
		}
		env = append(env, kv)
	}
	for k, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		env = append(env, k+"="+dir)
	}
	return env, nil
}

// startBrowser starts headless Chrome with its profile and cache in
// work. extraArgs are added to the command line (e.g. the host resolver
// rules).
func startBrowser(ctx context.Context, bin, work string, extraArgs []string) (*browser, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("the DevTools pipe (--remote-debugging-pipe) needs file descriptors 3 and 4, which Windows processes do not inherit: run this tool on Linux or macOS")
	}
	env, err := browserEnv(work)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--headless=new",
		"--remote-debugging-pipe",
		"--user-data-dir=" + filepath.Join(work, "profile"),
		"--disk-cache-dir=" + filepath.Join(work, "cache"),
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-default-apps",
		"--disable-extensions",
		"--disable-sync",
		"--disable-dev-shm-usage",
		"--metrics-recording-only",
		"--mute-audio",
		"--hide-scrollbars",
		"--no-proxy-server",
		"--force-color-profile=srgb",
		"--lang=ja",
		"--accept-lang=ja",
	}
	args = append(args, extraArgs...)
	args = append(args, "about:blank")

	// Chrome reads commands from fd 3 and writes to fd 4.
	cmdR, cmdW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = cmdR.Close()
		_ = cmdW.Close()
		return nil, err
	}
	logPath := filepath.Join(work, "chrome.log")
	logFile, err := os.Create(logPath) // #nosec G304 -- a file in the tool's own temporary directory
	if err != nil {
		for _, f := range []*os.File{cmdR, cmdW, outR, outW} {
			_ = f.Close()
		}
		return nil, err
	}
	cmd := exec.Command(bin, args...) // #nosec G204 G702 -- the browser the user named (or found on the PATH)
	cmd.Env = env
	cmd.Dir = work
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.ExtraFiles = []*os.File{cmdR, outW}
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{cmdR, cmdW, outR, outW, logFile} {
			_ = f.Close()
		}
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}
	// The child holds its own copies now.
	_ = cmdR.Close()
	_ = outW.Close()
	b := &browser{cmd: cmd, pipes: []*os.File{cmdW, outR}, exited: make(chan struct{}), logPath: logPath}
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
		close(b.exited)
	}()
	b.conn = newCDPConn(outR, cmdW)
	var version struct {
		Product string `json:"product"`
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := b.conn.call(vctx, "", "Browser.getVersion", nil, &version); err != nil {
		b.close()
		return nil, fmt.Errorf("%s did not answer on the DevTools pipe: %w (its output: %s)", bin, err, b.logTail())
	}
	return b, nil
}

// logTailBytes bounds the part of Chrome's output an error message
// quotes.
const logTailBytes = 2000

// logTail is the end of Chrome's own output, for error messages: at
// most logTailBytes, cut at the start of a character so that a
// multi-byte one (Japanese messages or paths) is never split.
func (b *browser) logTail() string {
	data, err := os.ReadFile(b.logPath)
	if err != nil {
		return "unreadable"
	}
	s := strings.TrimSpace(string(data))
	if len(s) > logTailBytes {
		cut := len(s) - logTailBytes
		for cut < len(s) && !utf8.RuneStart(s[cut]) {
			cut++
		}
		s = "…" + s[cut:]
	}
	if s == "" {
		return "none"
	}
	return s
}

// close ends Chrome: politely first, then by force.
func (b *browser) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = b.conn.call(ctx, "", "Browser.close", nil, nil)
	select {
	case <-b.exited:
	case <-time.After(10 * time.Second):
		_ = b.cmd.Process.Kill()
		<-b.exited
	}
	for _, f := range b.pipes {
		_ = f.Close()
	}
}

// tab is one page of the browser.
type tab struct {
	c       *cdpConn
	session string
	width   int
	// wait bounds every wait for a page or an element.
	wait time.Duration
}

// openTab opens a page with the given viewport (CSS pixels, scale is the
// device pixel ratio), the light color scheme and Japanese as the
// browser's language.
func (b *browser) openTab(ctx context.Context, width, height int, scale float64, wait time.Duration) (*tab, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var target struct {
		TargetID string `json:"targetId"`
	}
	if err := b.conn.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &target); err != nil {
		return nil, err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.conn.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached); err != nil {
		return nil, err
	}
	t := &tab{c: b.conn, session: attached.SessionID, width: width, wait: wait}
	for _, step := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Network.enable", nil},
		{"Network.setExtraHTTPHeaders", map[string]any{"headers": map[string]string{"Accept-Language": "ja"}}},
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": scale, "mobile": false}},
		{"Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}}},
	} {
		if err := t.c.call(ctx, t.session, step.method, step.params, nil); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// navigate loads url and waits for its load event.
func (t *tab) navigate(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, t.wait)
	defer cancel()
	w := t.c.expect(t.session, "Page.loadEventFired")
	var res struct {
		ErrorText string `json:"errorText"`
	}
	if err := t.c.call(ctx, t.session, "Page.navigate", map[string]any{"url": url}, &res); err != nil {
		t.c.drop(w)
		return err
	}
	if res.ErrorText != "" {
		t.c.drop(w)
		return fmt.Errorf("open %s: %s", url, res.ErrorText)
	}
	_, err := t.c.await(ctx, w)
	return err
}

// eval runs a JavaScript expression in the page (awaiting a promise) and
// decodes its value into out (when not nil).
func (t *tab) eval(ctx context.Context, expr string, out any) error {
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	params := map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true}
	ctx, cancel := context.WithTimeout(ctx, t.wait)
	defer cancel()
	if err := t.c.call(ctx, t.session, "Runtime.evaluate", params, &res); err != nil {
		return err
	}
	if d := res.ExceptionDetails; d != nil {
		msg := d.Text
		if d.Exception != nil && d.Exception.Description != "" {
			msg = d.Exception.Description
		}
		return fmt.Errorf("script failed: %s", msg)
	}
	if out != nil && len(res.Result.Value) > 0 {
		return json.Unmarshal(res.Result.Value, out)
	}
	return nil
}

// waitUntil polls a JavaScript condition until it is true. Errors while
// polling (a page being replaced) count as false.
func (t *tab) waitUntil(ctx context.Context, what, cond string) error {
	ctx, cancel := context.WithTimeout(ctx, t.wait)
	defer cancel()
	var lastErr error
	for {
		var ok bool
		err := t.eval(ctx, cond, &ok)
		if err == nil && ok {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("waiting for %s: %w (last error: %v)", what, ctx.Err(), lastErr)
			}
			return fmt.Errorf("waiting for %s: %w", what, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// jsString quotes s as a JavaScript string literal.
func jsString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err) // a Go string always marshals
	}
	return string(b)
}

// waitText waits until the page shows text. complete also waits for the
// page to finish loading (not for a page that is still streaming).
func (t *tab) waitText(ctx context.Context, text string, complete bool) error {
	cond := "document.body !== null && document.body.innerText.includes(" + jsString(text) + ")"
	if complete {
		cond = "document.readyState === 'complete' && " + cond
	}
	return t.waitUntil(ctx, fmt.Sprintf("the text %q", text), cond)
}

// waitPath waits until the page at a path starting with prefix has
// loaded (after a form was sent).
func (t *tab) waitPath(ctx context.Context, prefix string) error {
	return t.waitUntil(ctx, "a page under "+prefix,
		"location.pathname.startsWith("+jsString(prefix)+") && document.readyState === 'complete'")
}

// click clicks the first element matching selector. A form that would
// open a new tab (target=_blank) is submitted in this tab instead.
func (t *tab) click(ctx context.Context, selector string) error {
	return t.eval(ctx, `(() => {
  const sel = `+jsString(selector)+`;
  const el = document.querySelector(sel);
  if (!el) throw new Error("no element matches " + sel);
  const form = el.form || el.closest("form");
  if (form) form.removeAttribute("target");
  el.click();
  return true;
})()`, nil)
}

// fill sets the value of an input like typing would.
func (t *tab) fill(ctx context.Context, selector, value string) error {
	return t.eval(ctx, `(() => {
  const sel = `+jsString(selector)+`;
  const el = document.querySelector(sel);
  if (!el) throw new Error("no element matches " + sel);
  el.value = `+jsString(value)+`;
  el.dispatchEvent(new Event("input", {bubbles: true}));
  el.dispatchEvent(new Event("change", {bubbles: true}));
  return true;
})()`, nil)
}

// settle waits for the fonts and two more frames, so the capture shows
// the final layout. document.fonts.ready only resolves once the page
// has finished loading, so a page that is still streaming waits for at
// most two seconds.
func (t *tab) settle(ctx context.Context) error {
	if err := t.eval(ctx, `Promise.race([document.fonts.ready, new Promise(r => setTimeout(r, 2000))])
  .then(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(() => r(true)))))`, nil); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

// capturePage takes the page from the top of the element top matches
// (the top of the page when empty) down to the bottom of the element
// bottom matches (the page footer when empty, or main when the page has
// none). It is as wide as the viewport, or as the page when that is
// wider.
func (t *tab) capturePage(ctx context.Context, top, bottom string) ([]byte, error) {
	if err := t.settle(ctx); err != nil {
		return nil, err
	}
	var box struct {
		Top    float64 `json:"top"`
		Bottom float64 `json:"bottom"`
		Width  float64 `json:"width"`
	}
	if err := t.eval(ctx, `(() => {
  const find = (sel, fallback) => {
    const el = sel ? document.querySelector(sel) : fallback();
    if (!el) throw new Error("no element matches " + sel);
    return el.getBoundingClientRect();
  };
  const topSel = `+jsString(top)+`, bottomSel = `+jsString(bottom)+`;
  const y = topSel ? Math.max(0, Math.floor(find(topSel).top + window.scrollY - 24)) : 0;
  const end = find(bottomSel, () => document.querySelector("body > footer") || document.querySelector("main") || document.body);
  return {top: y, bottom: Math.ceil(end.bottom + window.scrollY + 16), width: document.documentElement.scrollWidth};
})()`, &box); err != nil {
		return nil, err
	}
	if box.Bottom <= box.Top {
		return nil, fmt.Errorf("the crop from %q to %q is empty", top, bottom)
	}
	width := max(float64(t.width), box.Width)
	return t.screenshot(ctx, map[string]any{
		"format":                "png",
		"captureBeyondViewport": true,
		"clip":                  map[string]any{"x": 0, "y": box.Top, "width": width, "height": box.Bottom - box.Top, "scale": 1},
	})
}

// captureViewport takes what the viewport shows.
func (t *tab) captureViewport(ctx context.Context) ([]byte, error) {
	if err := t.settle(ctx); err != nil {
		return nil, err
	}
	return t.screenshot(ctx, map[string]any{"format": "png"})
}

func (t *tab) screenshot(ctx context.Context, params map[string]any) ([]byte, error) {
	var res struct {
		Data string `json:"data"`
	}
	ctx, cancel := context.WithTimeout(ctx, t.wait)
	defer cancel()
	if err := t.c.call(ctx, t.session, "Page.captureScreenshot", params, &res); err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	return recompress(raw)
}

// recompress re-encodes a PNG at the best compression (Chrome favors
// speed), keeping the smaller of the two. An opaque image loses its
// alpha channel, which Go's encoder leaves out.
func recompress(data []byte) ([]byte, error) {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("screenshot is not a PNG: %w", err)
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	if buf.Len() >= len(data) {
		return data, nil
	}
	return buf.Bytes(), nil
}
