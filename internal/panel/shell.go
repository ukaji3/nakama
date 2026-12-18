package panel

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ukaji3/nakama/internal/service"
)

// The browser shell (Issue #167, ADR 0032). The shell button posts a
// form with target=_blank to /open/shell/<name>, which records a shell
// for this session and sends the new tab to /shell/<id>. That page draws
// the terminal with xterm.js and opens a WebSocket to /shell/<id>/ws;
// the first connection starts the shell (Backend.OpenShell: the same
// shell as `nakama aws shell`, run by this process). The panel keeps the
// last shellBufferMax bytes of output, so the tab can reconnect after a
// dropped connection (the router was replaced, say) and get what it
// missed.
//
// Lifetime: the tab's own close or reload (WebSocket close 1001, after
// the page's "leave this page?" prompt) ends the shell; any other loss
// of the connection keeps it for shellDetachGrace. Signing out, the end
// of the panel session and the panel's own end (Close) end it too.

// Shell is a running shell (service.BrowserShell in the CLI's Backend).
type Shell interface {
	// Write sends keystrokes or pasted text.
	Write(p []byte) error
	// Resize sets the terminal size.
	Resize(cols, rows int)
	// Close ends the shell without waiting.
	Close()
	// Done is closed when the shell has ended; Err is why (nil: it
	// exited on the instance or was closed).
	Done() <-chan struct{}
	Err() error
}

const (
	// maxShells bounds the shells of the panel (each runs a Session
	// Manager session and a process).
	maxShells = 16
	// shellBufferMax is how much output a shell keeps for a tab that
	// reconnects; a tab that falls further behind while connected slows
	// the shell down instead of losing output.
	shellBufferMax = 1 << 20
	// shellUnusedTTL removes a shell whose page never connected, and
	// shellEndedTTL an ended one (its page can still learn how it ended).
	shellUnusedTTL = 60 * time.Second
	shellEndedTTL  = 60 * time.Second
	// shellSessionCheck is how often a running shell checks that its
	// panel session still exists.
	shellSessionCheck = time.Minute
	// shellFrameMax bounds a WebSocket message in either direction.
	shellFrameMax = 64 << 10
	// shellWriteTimeout bounds one WebSocket write.
	shellWriteTimeout = 30 * time.Second
	// shellCloseWait bounds how long Close waits for the shells to end
	// (each terminates its Session Manager session).
	shellCloseWait = 10 * time.Second
)

// shellDetachGrace is how long a shell waits for its tab after the
// connection was lost (a variable for tests).
var shellDetachGrace = 60 * time.Second

// shellState is where a shell is in its life.
type shellState int

const (
	shellNew     shellState = iota // recorded; its page has not connected yet
	shellRunning                   // started
	shellEnded                     // ended (endMsg says how)
)

// shellControl is a text message to or from the page.
type shellControl struct {
	Type string `json:"type"`
	// To the page: "exit" (the shell ended), "error" (Message says
	// why), "gap" (output was lost before the replay), "replaced"
	// (another connection of the same page took over).
	Message string `json:"message,omitempty"`
	// From the page: "resize".
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
}

// shellTerm is one shell of the panel and its output buffer.
type shellTerm struct {
	id, name, owner string
	created         time.Time
	now             func() time.Time

	mu   sync.Mutex
	cond *sync.Cond
	// buf holds the output from offset start to end.
	buf        []byte
	start, end int64
	state      shellState
	shell      Shell
	endErr     string
	ended      time.Time
	// conn is the attached page's connection; gen counts attachments,
	// so a writer can tell it was replaced; sent is how far the
	// attached page got.
	conn   *websocket.Conn
	gen    int
	sent   int64
	detach *time.Timer
}

// Write appends the shell's output. While a page is attached and more
// than shellBufferMax behind, it waits (back pressure), so the page
// never misses output it is connected for.
func (t *shellTerm) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.conn != nil && t.state != shellEnded && t.end-t.sent > shellBufferMax {
		t.cond.Wait()
	}
	t.buf = append(t.buf, p...)
	t.end += int64(len(p))
	if len(t.buf) > 2*shellBufferMax {
		drop := len(t.buf) - shellBufferMax
		t.buf = append([]byte(nil), t.buf[drop:]...)
		t.start += int64(drop)
	}
	t.cond.Broadcast()
	return len(p), nil
}

// shells is the panel's set of shells.
type shells struct {
	mu   sync.Mutex
	byID map[string]*shellTerm
	// closed is set by Close: no shell starts afterwards.
	closed bool
	// starting counts the shells being started (Backend.OpenShell runs
	// outside the locks), so Close can wait for them too.
	starting sync.WaitGroup
}

func newShellID() (string, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// add records a new shell of name for owner, unless the panel has
// maxShells shells that have not ended.
func (s *Server) addShell(owner, name string) (*shellTerm, error) {
	id, err := newShellID()
	if err != nil {
		return nil, err
	}
	now := s.now()
	s.shells.mu.Lock()
	defer s.shells.mu.Unlock()
	live := 0
	for _, t := range s.shells.byID {
		t.mu.Lock()
		state, ended, created := t.state, t.ended, t.created
		t.mu.Unlock()
		switch {
		case state == shellEnded && now.Sub(ended) >= shellEndedTTL,
			state == shellNew && now.Sub(created) >= shellUnusedTTL:
			delete(s.shells.byID, t.id)
		case state != shellEnded:
			live++
		}
	}
	if live >= maxShells {
		return nil, errTooManyShells
	}
	t := &shellTerm{id: id, name: name, owner: owner, created: now, now: s.now}
	t.cond = sync.NewCond(&t.mu)
	s.shells.byID[id] = t
	return t, nil
}

var errTooManyShells = errors.New("too many shells")

// shell returns the shell id of owner.
func (s *Server) shell(id, owner string) (*shellTerm, bool) {
	s.shells.mu.Lock()
	defer s.shells.mu.Unlock()
	t, ok := s.shells.byID[id]
	if !ok || t.owner != owner {
		return nil, false
	}
	return t, true
}

// closeShellsOf ends the shells of a panel session (sign-out).
func (s *Server) closeShellsOf(owner string) {
	s.shells.mu.Lock()
	var mine []*shellTerm
	for _, t := range s.shells.byID {
		if t.owner == owner {
			mine = append(mine, t)
		}
	}
	s.shells.mu.Unlock()
	for _, t := range mine {
		t.finish("")
	}
}

// Close ends every shell and waits (up to shellCloseWait) until they
// have ended, so their Session Manager sessions are terminated before
// the process exits. The panel calls it when it stops.
func (s *Server) Close() {
	s.shells.mu.Lock()
	s.shells.closed = true
	all := make([]*shellTerm, 0, len(s.shells.byID))
	for _, t := range s.shells.byID {
		all = append(all, t)
	}
	s.shells.mu.Unlock()
	for _, t := range all {
		t.finish("")
	}
	deadline := time.After(shellCloseWait)
	// A shell still starting is closed by startShell once it exists
	// (it finds its term ended); wait for that before collecting.
	started := make(chan struct{})
	go func() {
		s.shells.starting.Wait()
		close(started)
	}()
	select {
	case <-started:
	case <-deadline:
		return
	}
	for _, t := range all {
		t.mu.Lock()
		sh := t.shell
		t.mu.Unlock()
		if sh == nil {
			continue
		}
		select {
		case <-sh.Done():
		case <-deadline:
			return
		}
	}
}

// finish ends the shell (if it runs) and marks it ended with msg (""
// for a normal end).
func (t *shellTerm) finish(msg string) {
	t.mu.Lock()
	sh := t.shell
	if t.state != shellEnded {
		t.state, t.endErr, t.ended = shellEnded, msg, t.now()
	}
	if t.detach != nil {
		t.detach.Stop()
		t.detach = nil
	}
	t.cond.Broadcast()
	t.mu.Unlock()
	if sh != nil {
		sh.Close()
	}
}

// openShellPage records a shell and sends the tab to its page.
func (s *Server) openShellPage(w http.ResponseWriter, r *http.Request, sess *session, name string) {
	t, err := s.addShell(sess.id, name)
	if errors.Is(err, errTooManyShells) {
		s.logf("control panel: refused a shell of %s: %d shells are open", name, maxShells)
		s.message(w, r, http.StatusTooManyRequests, "shellTooManyTitle", "shellTooManyBody", false)
		return
	}
	if err != nil {
		s.logf("control panel: shell of %s: %v", name, err)
		s.message(w, r, http.StatusInternalServerError, "internalErrorTitle", "internalErrorBody", false)
		return
	}
	http.Redirect(w, r, "/shell/"+url.PathEscape(t.id), http.StatusSeeOther)
}

// shellContentSecurityPolicy is the shell page's policy: xterm.js adds
// <style> elements at run time (6.0.0 does in four places), so styles
// may be inline here; scripts stay 'self' only. connect-src names the
// WebSocket origin, as 'self' did not cover ws: in older browsers; the
// wss: form matches shell.js, which uses it for a page served over
// HTTPS (the panel itself is plain HTTP on loopback).
func (s *Server) shellContentSecurityPolicy() string {
	return "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self'; " +
		"connect-src 'self' ws://" + s.host + " wss://" + s.host + "; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
}

var shellPage = template.Must(template.ParseFS(templateFS, "templates/shell.html"))

// handleShellPage serves the terminal page of a shell.
func (s *Server) handleShellPage(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.check(w, r, accessPage)
	if !ok {
		return
	}
	t, ok := s.shell(r.PathValue("id"), sess.id)
	if !ok {
		s.message(w, r, http.StatusNotFound, "shellGoneTitle", "shellGoneBody", false)
		return
	}
	l := pickLang(r.Header.Get("Accept-Language"))
	w.Header().Set("Content-Security-Policy", s.shellContentSecurityPolicy())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", string(l))
	w.Header().Add("Vary", "Accept-Language")
	if err := shellPage.Execute(w, map[string]any{
		"Lang": l, "T": messages[l], "Name": t.name, "ID": t.id, "CSRF": sess.csrf,
	}); err != nil {
		s.logf("control panel: render the shell page: %v", err)
	}
}

var shellUpgrader = websocket.Upgrader{
	ReadBufferSize:  32 << 10,
	WriteBufferSize: 32 << 10,
	// The origin was checked before the upgrade (handleShellSocket).
	CheckOrigin: func(*http.Request) bool { return true },
}

// handleShellSocket connects a shell page. Besides the session, it
// needs the panel's own Origin (a WebSocket is not bound by CORS, and
// every *.nakama.localhost page is same-site) and, when the browser
// sends it, Sec-Fetch-Site: same-origin.
func (s *Server) handleShellSocket(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.check(w, r, accessPage)
	if !ok {
		return
	}
	if r.Header.Get("Origin") != s.origin {
		s.logf("control panel: refused a shell connection (Origin %q)", r.Header.Get("Origin"))
		s.refuse(w, r, http.StatusForbidden, "refusedTitle", "refusedBody", "cross-origin request")
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		s.logf("control panel: refused a shell connection (Sec-Fetch-Site %q)", site)
		s.refuse(w, r, http.StatusForbidden, "refusedTitle", "refusedBody", "cross-origin request")
		return
	}
	t, ok := s.shell(r.PathValue("id"), sess.id)
	if !ok {
		s.message(w, r, http.StatusNotFound, "shellGoneTitle", "shellGoneBody", false)
		return
	}
	q := r.URL.Query()
	offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		offset = 0
	}
	cols, _ := strconv.Atoi(q.Get("cols"))
	rows, _ := strconv.Atoi(q.Get("rows"))
	conn, err := shellUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return // the upgrader answered the request
	}
	conn.SetReadLimit(shellFrameMax)
	gen := t.attach(conn, offset)
	if err := s.startShell(t, cols, rows); err != nil {
		s.logf("control panel: shell of %s: %v", t.name, err)
		t.finish(err.Error())
	}
	go t.writeLoop(conn, gen)
	s.readLoop(t, conn, gen, sess.id)
}

// attach makes conn the shell's page connection, from output offset
// on; a previous connection is told it was replaced and closed.
func (t *shellTerm) attach(conn *websocket.Conn, offset int64) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old := t.conn; old != nil {
		// The writer of old sees the new gen and sends "replaced".
		_ = old.SetReadDeadline(time.Now())
	}
	if t.detach != nil {
		t.detach.Stop()
		t.detach = nil
	}
	t.gen++
	t.conn = conn
	if offset > t.end {
		offset = t.end
	}
	t.sent = offset
	t.cond.Broadcast()
	return t.gen
}

// startShell starts the shell on its page's first connection.
func (s *Server) startShell(t *shellTerm, cols, rows int) error {
	s.shells.mu.Lock()
	if s.shells.closed {
		s.shells.mu.Unlock()
		return errors.New("the control panel is stopping")
	}
	s.shells.starting.Add(1)
	s.shells.mu.Unlock()
	defer s.shells.starting.Done()
	t.mu.Lock()
	if t.state != shellNew {
		t.mu.Unlock()
		return nil
	}
	t.state = shellRunning
	t.mu.Unlock()
	if s.backend == nil {
		return errors.New("the control panel has no backend")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sh, err := s.backend.OpenShell(ctx, t.name, t, cols, rows)
	if err != nil {
		return err
	}
	s.logf("control panel: opened a shell of %s", t.name)
	t.mu.Lock()
	t.shell = sh
	ended := t.state == shellEnded
	t.mu.Unlock()
	if ended {
		// Ended (signed out, the panel stopping) while it started.
		sh.Close()
	}
	go s.watchShell(t, sh)
	return nil
}

// watchShell marks the shell ended when it ends, and ends it when its
// panel session is gone.
func (s *Server) watchShell(t *shellTerm, sh Shell) {
	tick := time.NewTicker(shellSessionCheck)
	defer tick.Stop()
	for {
		select {
		case <-sh.Done():
			msg := ""
			if err := sh.Err(); err != nil {
				msg = err.Error()
				s.logf("control panel: the shell of %s ended: %v", t.name, err)
			} else {
				s.logf("control panel: the shell of %s ended", t.name)
			}
			t.finish(msg)
			return
		case <-tick.C:
			if !s.store.alive(t.owner) {
				s.logf("control panel: closing the shell of %s: the panel session ended", t.name)
				t.finish("")
			}
		}
	}
}

// writeLoop sends the output to conn, then how the shell ended.
func (t *shellTerm) writeLoop(conn *websocket.Conn, gen int) {
	send := func(mt int, data []byte) error {
		_ = conn.SetWriteDeadline(time.Now().Add(shellWriteTimeout))
		return conn.WriteMessage(mt, data)
	}
	control := func(c shellControl) error {
		b, _ := json.Marshal(c)
		return send(websocket.TextMessage, b)
	}
	defer func() { _ = conn.Close() }()
	t.mu.Lock()
	for {
		for t.gen == gen && t.sent == t.end && t.state != shellEnded {
			t.cond.Wait()
		}
		if t.gen != gen {
			t.mu.Unlock()
			_ = control(shellControl{Type: "replaced"})
			return
		}
		if t.sent < t.start {
			t.sent = t.start
			t.mu.Unlock()
			if control(shellControl{Type: "gap"}) != nil {
				t.lost(gen)
				return
			}
			t.mu.Lock()
			continue
		}
		if t.sent == t.end { // and ended
			state, msg := t.state, t.endErr
			t.mu.Unlock()
			if state == shellEnded {
				if msg != "" {
					_ = control(shellControl{Type: "error", Message: msg})
				} else {
					_ = control(shellControl{Type: "exit"})
				}
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			}
			return
		}
		from := t.sent - t.start
		n := min(t.end-t.sent, shellFrameMax)
		chunk := append([]byte(nil), t.buf[from:from+n]...)
		t.mu.Unlock()
		if err := send(websocket.BinaryMessage, chunk); err != nil {
			t.lost(gen)
			return
		}
		t.mu.Lock()
		if t.gen == gen {
			t.sent += n
			t.cond.Broadcast()
		}
	}
}

// readLoop passes the page's input to the shell until the connection
// ends: a close by the page itself (going away: the tab was closed or
// reloaded) ends the shell, anything else leaves it for the page to
// reconnect.
func (s *Server) readLoop(t *shellTerm, conn *websocket.Conn, gen int, owner string) {
	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && (ce.Code == websocket.CloseGoingAway || ce.Code == websocket.CloseNormalClosure) {
				t.mu.Lock()
				mine := t.gen == gen
				t.mu.Unlock()
				if mine {
					t.finish("")
				}
				return
			}
			t.lost(gen)
			return
		}
		// Typing in the shell is using the panel.
		if _, ok := s.store.lookup(owner); !ok {
			t.finish("")
			return
		}
		t.mu.Lock()
		sh := t.shell
		t.mu.Unlock()
		if sh == nil {
			continue
		}
		switch mt {
		case websocket.BinaryMessage:
			_ = sh.Write(data)
		case websocket.TextMessage:
			var c shellControl
			if json.Unmarshal(data, &c) == nil && c.Type == "resize" {
				sh.Resize(c.Cols, c.Rows)
			}
		}
	}
}

// lost detaches the connection gen after it failed; the shell waits
// shellDetachGrace for its page to come back.
func (t *shellTerm) lost(gen int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gen != gen || t.conn == nil {
		return
	}
	_ = t.conn.Close()
	t.conn = nil
	t.cond.Broadcast()
	if t.state == shellEnded || t.detach != nil {
		return
	}
	t.detach = time.AfterFunc(shellDetachGrace, func() {
		t.mu.Lock()
		stillGone := t.conn == nil
		t.mu.Unlock()
		if stillGone {
			t.finish("")
		}
	})
}

var _ io.Writer = (*shellTerm)(nil)

// The CLI's Backend opens service.BrowserShell, which is a Shell.
var _ Shell = (*service.BrowserShell)(nil)
