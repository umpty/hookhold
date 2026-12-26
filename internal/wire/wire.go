// Package wire keeps the head of a request as the bytes that came in.
//
// The HTTP server of the standard library changes the case of header names and
// forgets their order. A connection of this package copies the bytes while the
// server reads them, and cuts them into requests by the length the server found.
package wire

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	// grace is how long a connection may take to ask for something before its place can be given away.
	grace = time.Second
	look  = 50 * time.Millisecond
)

type contextKey int

const (
	connectionKey contextKey = iota
	headKey
)

// Listener accepts connections that keep request heads, and only so many at once.
type Listener struct {
	net.Listener

	limit int

	mutex sync.Mutex
	// open holds the connections. The time is when one stopped to work on a request, or zero while it does.
	open   map[*connection]time.Time
	left   chan struct{}
	closed chan struct{}
	once   sync.Once
}

// Listen wraps a listener. Beyond the limit a new connection takes the place of the one that has been without a request
// for the longest time. Otherwise somebody could hold every place by saying nothing.
func Listen(inner net.Listener, limit int) *Listener {
	return &Listener{
		Listener: inner, limit: limit, open: map[*connection]time.Time{}, left: make(chan struct{}, 1), closed: make(chan struct{}),
	}
}

// Accept waits for a connection and makes room for it.
func (l *Listener) Accept() (net.Conn, error) {
	inner, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck // the HTTP server compares it and looks for Temporary
	}

	conn := &connection{Conn: inner, listener: l}

	for !l.enter(conn) {
		select {
		case <-l.left:
		case <-time.After(look):
		case <-l.closed:
			return nil, errors.Join(net.ErrClosed, inner.Close())
		}
	}

	return conn, nil
}

func (l *Listener) enter(conn *connection) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	if len(l.open) >= l.limit {
		idle := l.longestIdle()
		if idle == nil {
			return false
		}

		delete(l.open, idle)

		if err := idle.Conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return false
		}
	}

	l.open[conn] = time.Now()

	return true
}

func (l *Listener) longestIdle() *connection {
	var longest *connection

	since := time.Now().Add(-grace)

	for conn, at := range l.open {
		if !at.IsZero() && at.Before(since) {
			longest, since = conn, at
		}
	}

	return longest
}

// mark notes when a connection became idle, or that it works when the time is zero.
func (l *Listener) mark(conn *connection, idle time.Time) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	if _, found := l.open[conn]; found {
		l.open[conn] = idle
	}

	l.wake()
}

func (l *Listener) leave(conn *connection) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	delete(l.open, conn)
	l.wake()
}

func (l *Listener) wake() {
	select {
	case l.left <- struct{}{}:
	default:
	}
}

// Close stops accepting.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.closed) })

	return l.Listener.Close() //nolint:wrapcheck // passed through unchanged
}

type connection struct {
	net.Conn

	listener *Listener

	mutex sync.Mutex
	kept  []byte
	skip  int64
	lost  bool
}

func (c *connection) Read(into []byte) (int, error) {
	count, err := c.Conn.Read(into)

	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.keep(into[:count])

	return count, err //nolint:wrapcheck // the HTTP server compares it
}

func (c *connection) Close() error {
	defer c.listener.leave(c)

	return c.Conn.Close() //nolint:wrapcheck // passed through unchanged
}

func (c *connection) keep(data []byte) {
	if c.lost {
		return
	}

	body := min(c.skip, int64(len(data)))
	c.skip -= body
	c.kept = append(c.kept, data[body:]...)
}

// take returns the head of the request that the server just parsed and moves on to the next.
// A negative length means that only the server knows where the body ends. Then nothing after it can be kept.
func (c *connection) take(length int64) []byte {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if c.lost {
		return nil
	}

	start, end := bounds(c.kept)
	if end < 0 || length < 0 {
		c.lost = true
	}

	if end < 0 {
		c.kept = nil

		return nil
	}

	head := slices.Clone(c.kept[start:end])
	rest := c.kept[end:]
	c.kept = nil

	if !c.lost {
		c.skip = length
		c.keep(rest)
	}

	return head
}

// bounds finds a head after the empty lines that servers forgive. The end is after the empty line, or -1.
func bounds(data []byte) (start, end int) {
	start = len(data) - len(bytes.TrimLeft(data, "\r\n"))

	for position := start; ; {
		length := bytes.IndexByte(data[position:], '\n')
		if length < 0 {
			return start, -1
		}

		if len(bytes.TrimSuffix(data[position:position+length], []byte("\r"))) == 0 {
			return start, position + length + 1
		}

		position += length + 1
	}
}

// Context puts the connection of a listener of this package into the context of its requests.
// It is meant for the field ConnContext of an http.Server.
func Context(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, connectionKey, conn)
}

// State notes when a connection waits for its next request. It is meant for the field ConnState of an http.Server.
// The end of a handler would be too early, because the answer is not sent then.
func State(conn net.Conn, state http.ConnState) {
	if kept, ok := conn.(*connection); ok && state == http.StateIdle {
		kept.listener.mark(kept, time.Now())
	}
}

// Keep makes the head of each request available to the handler. It has to see every request of a connection.
func Keep(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if conn, ok := request.Context().Value(connectionKey).(*connection); ok {
			conn.listener.mark(conn, time.Time{})

			if request.ContentLength < 0 {
				writer.Header().Set("Connection", "close")
			}

			head := conn.take(request.ContentLength)
			request = request.WithContext(context.WithValue(request.Context(), headKey, head))
		}

		next.ServeHTTP(writer, request)
	})
}

// Head returns the request line and the headers as they came in, with the empty line at the end.
// It returns nothing when they were not kept.
func Head(ctx context.Context) []byte {
	head, found := ctx.Value(headKey).([]byte)
	if !found {
		return nil
	}

	return head
}
