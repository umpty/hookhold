package wire_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/wire"
)

const patience = time.Minute

func TestKeepsHeadsOfOneConnection(t *testing.T) {
	t.Parallel()

	heads := []string{
		"POST /a%2Fb?x=1&x=2;y HTTP/1.1\r\nhost: x\r\nX-Twice: 1\r\nx-lower: v\r\nX-TWICE:   2 \r\nContent-Length: 5\r\n\r\n",
		"GET /empty HTTP/1.1\r\nHost: x\r\n\r\n",
		"POST /zero HTTP/1.1\r\nHost: x\r\ncontent-length: 0\r\n\r\n",
		"PUT /bare HTTP/1.1\nHost: x\nContent-Length: 4\n\n",
		"POST /chunks HTTP/1.1\r\nHost: x\r\ntransfer-encoding: chunked\r\nConnection: close\r\n\r\n",
	}
	bodies := []string{"\r\n\r\nx", "", "", "GET ", "3\r\nabc\r\n0\r\n\r\n"}
	read := []string{"\r\n\r\nx", "", "", "GET ", "abc"}

	for _, test := range []struct {
		name  string
		piece int
	}{{"at once", 1 << 20}, {"in pieces", 7}, {"byte by byte", 1}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stream strings.Builder
			for index := range heads {
				stream.WriteString(heads[index] + bodies[index])
			}

			got := serve(t, stream.String(), test.piece, len(heads))
			for index := range heads {
				if want := heads[index] + "|" + read[index]; got[index] != want {
					t.Errorf("request %d = %q, want %q", index, got[index], want)
				}
			}
		})
	}
}

func TestKeepsNothingAfterChunks(t *testing.T) {
	t.Parallel()

	stream := "POST /1 HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1\r\na\r\n0\r\n\r\nGET /2 HTTP/1.1\r\nHost: x\r\n\r\n"
	server := start(t, 1, nil)
	answers := exchange(t, server, stream, len(stream))

	if count := strings.Count(answers, "HTTP/1.1 200"); count != 1 {
		t.Errorf("%d answers, want 1 and a closed connection:\n%s", count, answers)
	}
}

func TestMakesRoomForNewConnections(t *testing.T) {
	t.Parallel()

	server := start(t, 3, nil)
	oldest := dial(t, server)

	for range 2 {
		dial(t, server)
		time.Sleep(20 * time.Millisecond)
	}

	for range 5 {
		fresh := dial(t, server)
		send(t, fresh, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		readAnswer(t, fresh)
	}

	_, err := oldest.Read(make([]byte, 1))
	assert.True(t, "the oldest silent connection was closed", err != nil)
}

func TestLeavesClaimedConnectionsAlone(t *testing.T) {
	t.Parallel()

	server := start(t, 1, nil)
	first := dial(t, server)
	send(t, first, "POST /claimed HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbo")
	time.Sleep(1500 * time.Millisecond)

	second := dial(t, server)
	send(t, second, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	assert.OK(t, second.SetReadDeadline(time.Now().Add(100*time.Millisecond)))

	_, err := second.Read(make([]byte, 1))
	assert.True(t, "the second waits", err != nil)

	send(t, first, "dy")
	readAnswer(t, first)
	assert.OK(t, second.SetReadDeadline(time.Now().Add(patience)))
	readAnswer(t, second)
}

// Asking for something does not keep a place, or a stranger could hold all of them with half a request or many small ones.
func TestStrangersGiveTheirPlacesAway(t *testing.T) {
	t.Parallel()

	server := start(t, 2, nil)
	half := dial(t, server)
	send(t, half, "POST /claimed/not HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbo")
	time.Sleep(100 * time.Millisecond)

	busy := dial(t, server)

	const ping = "GET / HTTP/1.1\r\nHost: x\r\n\r\n"

	for range 8 {
		send(t, busy, ping)
		readAnswer(t, busy)
		time.Sleep(200 * time.Millisecond)
	}

	fresh := dial(t, server)
	send(t, fresh, ping)
	readAnswer(t, fresh)

	_, err := half.Read(make([]byte, 1))
	assert.True(t, "half a request gave its place away", err != nil && !errors.Is(err, os.ErrDeadlineExceeded))

	send(t, dial(t, server), ping)

	// Whoever asks all the time does not become younger by that.
	for range 30 {
		_, err = io.WriteString(busy, ping)
		if err == nil {
			_, err = busy.Read(make([]byte, 1000))
		}

		if err != nil {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	assert.True(t, "small requests gave their place away", err != nil && !errors.Is(err, os.ErrDeadlineExceeded))
}

func TestARequestMakesAConnectionYounger(t *testing.T) {
	t.Parallel()

	const half = "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\n\r\nbo"

	for _, test := range []struct {
		name  string
		pause time.Duration
		stays bool
	}{{"after a long time", 1500 * time.Millisecond, true}, {"but not than one that just came", 0, false}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := start(t, 2, nil)
			first := dial(t, server)

			time.Sleep(50 * time.Millisecond)

			second := dial(t, server)

			time.Sleep(50*time.Millisecond + test.pause)
			send(t, first, half)
			time.Sleep(50 * time.Millisecond)
			dial(t, server)

			gone, stays := second, first
			if !test.stays {
				gone, stays = first, second
			}

			_, err := gone.Read(make([]byte, 1))
			assert.True(t, "one was closed", err != nil && !errors.Is(err, os.ErrDeadlineExceeded))
			assert.OK(t, stays.SetReadDeadline(time.Now().Add(50*time.Millisecond)))

			_, err = stays.Read(make([]byte, 1))
			assert.Is(t, "the other one is still there", err, os.ErrDeadlineExceeded)
		})
	}
}

func TestLimitsTheMemoryOfHeads(t *testing.T) {
	t.Parallel()

	server := start(t, 100, nil)
	small := dial(t, server)
	send(t, small, "GET / HTTP/1.1\r\nHost: x\r\n")

	head := "GET / HTTP/1.1\r\nHost: x\r\nX: " + strings.Repeat("x", 900<<10)
	large := make([]net.Conn, 0, 50)

	for range cap(large) {
		conn := dial(t, server)
		large = append(large, conn)

		if _, err := io.WriteString(conn, head); err != nil {
			t.Logf("cut while it was sent: %v", err)
		}
	}

	cut := 0

	for _, conn := range large {
		assert.OK(t, conn.SetReadDeadline(time.Now().Add(50*time.Millisecond)))

		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
			cut++
		}
	}

	assert.True(t, fmt.Sprintf("%d of %d were cut", cut, len(large)), cut >= 10 && cut < len(large))

	send(t, small, "\r\n")
	readAnswer(t, small)
}

func TestHasNoHeadWithoutListener(t *testing.T) {
	t.Parallel()

	handler := wire.Keep(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if head := wire.Head(request.Context()); head != nil {
			t.Errorf("head = %q, want none", head)
		}
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
}

func FuzzHeadIsWhatTheServerParsed(f *testing.F) {
	f.Add([]byte("POST /x HTTP/1.1\r\nHost: x\r\nA: b\r\n c\r\n\r\nrest"))
	f.Add([]byte("GET / HTTP/1.1\nHost: x\n\n"))
	f.Add([]byte("GET / HTTP/1.1\r\nHost: x\r\nA:\r\n \r\n\r\n"))

	f.Fuzz(func(t *testing.T, stream []byte) {
		if bytes.HasPrefix(stream, []byte("\r")) || bytes.HasPrefix(stream, []byte("\n")) {
			t.Skip()
		}

		reader := bufio.NewReader(bytes.NewReader(stream))

		request, err := http.ReadRequest(reader)
		if err != nil || request.ContentLength < 0 {
			t.Skip()
		}

		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}

		head := capture(t, stream, request.ContentLength)
		if want := stream[:len(stream)-len(rest)]; !bytes.Equal(head, want) {
			t.Errorf("head = %q, want %q", head, want)
		}
	})
}

func capture(t *testing.T, stream []byte, length int64) []byte {
	t.Helper()

	inner, outer := net.Pipe()
	t.Cleanup(func() { closeAll(t, inner, outer) })

	listener := wire.Listen(&single{conn: inner}, 1)

	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		if _, err := outer.Write(stream); err != nil {
			t.Errorf("write: %v", err)
		}

		assert.Close(t, outer)
	}()

	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatal(err)
	}

	var head []byte

	request := httptest.NewRequestWithContext(wire.Context(t.Context(), conn), http.MethodGet, "/", http.NoBody)
	request.ContentLength = length
	wire.Keep(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		head = wire.Head(request.Context())
	})).ServeHTTP(httptest.NewRecorder(), request)

	return head
}

type single struct {
	net.Listener

	conn net.Conn
}

func (s *single) Accept() (net.Conn, error) { return s.conn, nil }

func serve(t *testing.T, stream string, piece, count int) []string {
	t.Helper()

	seen := make(chan string, count)
	exchange(t, start(t, 1, seen), stream, piece)

	got := make([]string, 0, count)
	for range count {
		select {
		case one := <-seen:
			got = append(got, one)
		default:
			t.Fatalf("got %d requests, want %d", len(got), count)
		}
	}

	return got
}

func start(t *testing.T, limit int, seen chan<- string) net.Addr {
	t.Helper()

	inner, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	server := &http.Server{
		ReadHeaderTimeout: patience,
		ConnContext:       wire.Context,
		ConnState:         wire.State,
		Handler: wire.Keep(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/claimed":
				wire.Claim(request.Context())
			case "/claimed/not":
				wire.Claim(request.Context())
				wire.Unclaim(request.Context())
			default:
			}

			head := slices.Clone(wire.Head(request.Context()))

			body, err := io.ReadAll(request.Body)
			if err != nil && request.URL.Path == "/claimed" {
				t.Errorf("body: %v", err)
			}

			if seen != nil {
				seen <- string(head) + "|" + string(body)
			}
		})),
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		assert.Is(t, "serve", server.Serve(wire.Listen(inner, limit)), http.ErrServerClosed)
	}()

	t.Cleanup(func() {
		if err := server.Shutdown(context.WithoutCancel(t.Context())); err != nil {
			t.Errorf("shutdown: %v", err)
		}

		<-done
	})

	return inner.Addr()
}

func exchange(t *testing.T, server net.Addr, stream string, piece int) string {
	t.Helper()

	conn := dial(t, server)

	for part := range slices.Chunk([]byte(stream), piece) {
		send(t, conn, string(part))
	}

	answers, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}

	return string(answers)
}

func dial(t *testing.T, server net.Addr) net.Conn {
	t.Helper()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.String())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { assert.Close(t, conn) })

	if err := conn.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}

	return conn
}

func send(t *testing.T, conn net.Conn, text string) {
	t.Helper()

	if _, err := io.WriteString(conn, text); err != nil {
		t.Fatal(err)
	}
}

func readAnswer(t *testing.T, conn net.Conn) {
	t.Helper()

	answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := answer.Body.Close(); err != nil {
		t.Fatal(err)
	}
}

func closeAll(t *testing.T, conns ...net.Conn) {
	t.Helper()

	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	}
}
