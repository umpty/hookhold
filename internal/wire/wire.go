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
	// youth is the age that a connection gets at most when it asks for something. Whoever only asks for things that are
	// open to all stays older than somebody who just came.
	youth = 500 * time.Millisecond
	look  = 50 * time.Millisecond
	// headMemory is how many bytes of heads that nobody has looked at yet are kept over all connections.
	headMemory = 32 << 20
)

var errHeads = errors.New("too many heads at once")

type contextKey int

const (
	connectionKey contextKey = iota
	headKey
)

// Listener accepts connections that keep request heads, and only so many at once.
type Listener struct {
	net.Listener

	limit int

	mutex  sync.Mutex
	open   map[*connection]*place
	heads  int64
	left   chan struct{}
	closed chan struct{}
	once   sync.Once
}

type place struct {
	// since is when the connection came or when its latest claim ended. It is zero while it is claimed.
	since time.Time
	head  int64
}

// Listen wraps a listener. Beyond the limit a new connection takes the place of the one that nobody has claimed for the
// longest time. Otherwise somebody could hold every place, by saying nothing or by asking for things that are open to all.
func Listen(inner net.Listener, limit int) *Listener {
	return &Listener{
		Listener: inner, limit: limit, open: map[*connection]*place{}, left: make(chan struct{}, 1), closed: make(chan struct{}),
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
		stranger := l.longestStranger()
		if stranger == nil || !l.end(stranger) {
			return false
		}
	}

	l.open[conn] = &place{since: time.Now()}

	return true
}

func (l *Listener) longestStranger() *connection {
	var longest *connection

	for conn, place := range l.open {
		if !place.since.IsZero() && (longest == nil || place.since.Before(l.open[longest].since)) {
			longest = conn
		}
	}

	return longest
}

// end closes a connection to make room. The caller holds the lock.
func (l *Listener) end(conn *connection) bool {
	l.remove(conn)

	err := conn.Conn.Close()

	return err == nil || errors.Is(err, net.ErrClosed)
}

func (l *Listener) remove(conn *connection) {
	if place, found := l.open[conn]; found {
		l.heads -= place.head
		delete(l.open, conn)
	}
}

// mark notes when the claim of a connection ended, or that somebody claimed it when the time is zero.
func (l *Listener) mark(conn *connection, since time.Time) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	if place, found := l.open[conn]; found && (since.IsZero() || place.since.IsZero()) {
		place.since = since
	}

	l.wake()
}

// asks notes the start of a request. On a connection that was open for long it would be the first to go otherwise.
func (l *Listener) asks(conn *connection) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	youngest := time.Now().Add(-youth)
	if place, found := l.open[conn]; found && !place.since.IsZero() && place.since.Before(youngest) {
		place.since = youngest
	}
}

// weigh notes how many bytes of a head a connection holds. When all of them hold too much, the one with the most ends.
func (l *Listener) weigh(conn *connection, head int64) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	own, found := l.open[conn]
	if !found {
		return errHeads
	}

	l.heads += head - own.head
	own.head = head

	for l.heads > headMemory {
		largest := conn

		for other, place := range l.open {
			if place.head > l.open[largest].head {
				largest = other
			}
		}

		l.end(largest)

		if largest == conn {
			return errHeads
		}
	}

	return nil
}

func (l *Listener) leave(conn *connection) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	l.remove(conn)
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

	before := cap(c.kept)
	c.keep(into[:count])

	if cap(c.kept) != before {
		if failure := c.listener.weigh(c, int64(cap(c.kept))); failure != nil {
			return 0, failure
		}
	}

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

	if err := c.listener.weigh(c, int64(cap(c.kept))); err != nil {
		// The connection is closed, which the next read or the answer will find out.
		return head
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

// Claim keeps the connection of a request open until its answer is sent. It is for whoever is known, or got a share.
func Claim(ctx context.Context) { markContext(ctx, time.Time{}) }

// Unclaim ends a claim early, because the request turned out to deserve none.
func Unclaim(ctx context.Context) { markContext(ctx, time.Now()) }

func markContext(ctx context.Context, since time.Time) {
	if conn, ok := ctx.Value(connectionKey).(*connection); ok {
		conn.listener.mark(conn, since)
	}
}

// Keep makes the head of each request available to the handler. It has to see every request of a connection.
func Keep(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if conn, ok := request.Context().Value(connectionKey).(*connection); ok {
			conn.listener.asks(conn)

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
