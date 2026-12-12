package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// cdpConn speaks the Chrome DevTools Protocol over the pipe Chrome opens
// with --remote-debugging-pipe: Chrome reads commands from its file
// descriptor 3 and writes replies and events to descriptor 4, each
// message one JSON object ended by a NUL byte. No WebSocket and no
// listening port are involved, so nothing else on the machine can drive
// the browser.
type cdpConn struct {
	w       io.Writer
	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan cdpMessage
	waiters []*cdpWaiter
	// err is why the read loop ended (nil while it runs).
	err    error
	closed chan struct{}
}

// cdpMessage is a reply (ID set) or an event (Method set).
type cdpMessage struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
}

// cdpError is the error of a failed command.
type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

func (e *cdpError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("%s (%d): %s", e.Message, e.Code, e.Data)
	}
	return fmt.Sprintf("%s (%d)", e.Message, e.Code)
}

// cdpWaiter waits for the next event of one method in one session.
type cdpWaiter struct {
	sessionID, method string
	ch                chan json.RawMessage
}

// errBrowserGone is the error of every call once the browser closed the
// pipe.
var errBrowserGone = errors.New("devtools: the browser closed the connection")

func newCDPConn(r io.Reader, w io.Writer) *cdpConn {
	c := &cdpConn{w: w, pending: map[int64]chan cdpMessage{}, closed: make(chan struct{})}
	go c.readLoop(r)
	return c
}

func (c *cdpConn) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	var err error
	for {
		var b []byte
		if b, err = br.ReadBytes(0); err != nil {
			break
		}
		var m cdpMessage
		if err = json.Unmarshal(b[:len(b)-1], &m); err != nil {
			err = fmt.Errorf("devtools: unreadable message: %w", err)
			break
		}
		c.dispatch(m)
	}
	if errors.Is(err, io.EOF) {
		err = errBrowserGone
	}
	c.mu.Lock()
	c.err = err
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	close(c.closed)
}

func (c *cdpConn) dispatch(m cdpMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.ID != 0 {
		if ch, ok := c.pending[m.ID]; ok {
			delete(c.pending, m.ID)
			ch <- m // buffered: never blocks the read loop
		}
		return
	}
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if w.method == m.Method && w.sessionID == m.SessionID {
			w.ch <- m.Params // buffered, and each waiter gets one event
			continue
		}
		kept = append(kept, w)
	}
	c.waiters = kept
}

// readErr is why the connection ended.
func (c *cdpConn) readErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return errBrowserGone
}

// call sends a command and decodes its result into result (when not
// nil). sessionID is empty for the browser itself.
func (c *cdpConn) call(ctx context.Context, sessionID, method string, params, result any) error {
	if params == nil {
		params = struct{}{}
	}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return c.err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpMessage, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	msg, err := json.Marshal(struct {
		ID        int64  `json:"id"`
		Method    string `json:"method"`
		Params    any    `json:"params"`
		SessionID string `json:"sessionId,omitempty"`
	}{id, method, params, sessionID})
	if err != nil {
		c.forget(id)
		return fmt.Errorf("devtools: %s: %w", method, err)
	}
	c.writeMu.Lock()
	_, err = c.w.Write(append(msg, 0))
	c.writeMu.Unlock()
	if err != nil {
		c.forget(id)
		return fmt.Errorf("devtools: %s: %w", method, err)
	}
	select {
	case <-ctx.Done():
		c.forget(id)
		return fmt.Errorf("devtools: %s: %w", method, ctx.Err())
	case m, ok := <-ch:
		if !ok {
			return c.readErr()
		}
		if m.Error != nil {
			return fmt.Errorf("devtools: %s: %w", method, m.Error)
		}
		if result != nil {
			if err := json.Unmarshal(m.Result, result); err != nil {
				return fmt.Errorf("devtools: %s: %w", method, err)
			}
		}
		return nil
	}
}

func (c *cdpConn) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, id)
}

// expect registers a wait for the next event method of the session.
// Register it before the command that causes the event, then await it.
func (c *cdpConn) expect(sessionID, method string) *cdpWaiter {
	w := &cdpWaiter{sessionID: sessionID, method: method, ch: make(chan json.RawMessage, 1)}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiters = append(c.waiters, w)
	return w
}

// await returns the parameters of the event w waits for.
func (c *cdpConn) await(ctx context.Context, w *cdpWaiter) (json.RawMessage, error) {
	select {
	case p := <-w.ch:
		return p, nil
	case <-ctx.Done():
		c.drop(w)
		return nil, fmt.Errorf("devtools: waiting for %s: %w", w.method, ctx.Err())
	case <-c.closed:
		return nil, c.readErr()
	}
}

// drop removes a waiter that is no longer needed.
func (c *cdpConn) drop(w *cdpWaiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, x := range c.waiters {
		if x == w {
			c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
			return
		}
	}
}
