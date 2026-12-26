package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/server"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const patience = time.Minute

type output struct {
	mutex sync.Mutex
	text  bytes.Buffer
}

func (o *output) Write(data []byte) (int, error) {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.text.Write(data) //nolint:wrapcheck // it never fails
}

func (o *output) String() string {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.text.String()
}

// addresses returns where the server listens, once it says so.
func (o *output) addresses(t *testing.T, count int) []string {
	t.Helper()

	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var found []string

		for line := range strings.Lines(o.String()) {
			var entry struct {
				Message string `json:"msg"`
				Address string `json:"address"`
			}

			if json.Unmarshal([]byte(line), &entry) == nil && entry.Message == "listening" {
				found = append(found, "http://"+entry.Address)
			}
		}

		if len(found) == count {
			return found
		}
	}

	t.Fatalf("the server does not listen: %s", o)

	return nil
}

func run(t *testing.T, changes ...string) (log *output, stop func()) {
	t.Helper()

	return runWith(t, assert.Must(parse(append(changes, "listen=127.0.0.1:0", "data="+t.TempDir())...))(t))
}

func runWith(t *testing.T, settings *server.Settings) (log *output, stop func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	log = &output{}

	var work sync.WaitGroup

	work.Go(func() {
		assert.OK(t, server.Run(ctx, settings, "v1", slog.New(slog.NewJSONHandler(log, nil)), io.Discard))
	})

	stop = sync.OnceFunc(func() {
		cancel()
		work.Wait()
	})
	t.Cleanup(stop)

	return log, stop
}

func answers(t *testing.T, address string) (status int, body string) {
	t.Helper()

	request := assert.Must(http.NewRequestWithContext(t.Context(), http.MethodGet, address, http.NoBody))(t)

	response, err := http.DefaultClient.Do(request)
	assert.OK(t, err)

	content, err := io.ReadAll(response.Body)
	assert.OK(t, errors.Join(err, response.Body.Close()))

	return response.StatusCode, string(content)
}

func TestServesUntilItIsStopped(t *testing.T) {
	t.Parallel()

	log, stop := run(t, "min-free=1M")
	address := log.addresses(t, 1)[0]

	for path, want := range map[string]int{
		"/healthz": http.StatusOK, "/readyz": http.StatusOK, "/setup": http.StatusOK, "/in/unknown": http.StatusNotFound, "//in/unknown/../x": http.StatusNotFound,
	} {
		status, _ := answers(t, address+path)
		assert.Equal(t, path, status, want)
	}

	stop()
	assert.Lacks(t, log.String(), "ERROR")
}

func TestListensTwice(t *testing.T) {
	t.Parallel()

	log, _ := run(t, "min-free=1M", "admin-listen=127.0.0.1:0")
	addresses := log.addresses(t, 2)

	public, _ := answers(t, addresses[0]+"/setup")
	pages, _ := answers(t, addresses[1]+"/setup")
	assert.Equal(t, "pages on both", []int{public, pages}, []int{http.StatusNotFound, http.StatusOK})
}

// A stranger who sends almost nothing on many connections must not keep webhooks out.
func TestSlowStrangersDoNotStopWebhooks(t *testing.T) {
	t.Parallel()

	for name, head := range map[string]string{
		"slow form":     "POST /login HTTP/1.1\r\nHost: HOST\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 100\r\n\r\npassw",
		"slow program":  "POST /link/next HTTP/1.1\r\nHost: HOST\r\nContent-Length: 100\r\n\r\nx",
		"slow head":     "POST /login HTTP/1.1\r\nHost: HO",
		"nothing":       "",
		"slow health":   "GET /healthz HTTP/1.1\r\nHost: HOST\r\nContent-Length: 100\r\n\r\nx",
		"unknown inbox": "POST /in/unknown HTTP/1.1\r\nHost: HOST\r\nContent-Length: 100\r\n\r\nx",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			const places = 12

			directory := t.TempDir()
			opened := assert.Must(store.Open(t.Context(), store.Options{Directory: directory}))(t)
			inbox := assert.Must(opened.CreateInbox(t.Context(), "Shop", signature.Scheme{}))(t)
			assert.OK(t, opened.Close())

			settings := assert.Must(parse("listen=127.0.0.1:0", "data="+directory, "min-free=1M"))(t)
			settings.Connections = places
			log, _ := runWith(t, settings)
			address := log.addresses(t, 1)[0]
			host := strings.TrimPrefix(address, "http://")

			for range 2 * places {
				conn := assert.Must((&net.Dialer{}).DialContext(t.Context(), "tcp", host))(t)
				t.Cleanup(func() { assert.Close(t, conn) })
				assert.Must(io.WriteString(conn, strings.ReplaceAll(head, "HOST", host)))(t)
			}

			client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

			for range 5 {
				request := assert.Must(http.NewRequestWithContext(t.Context(), http.MethodPost, address+"/in/"+inbox.Key, strings.NewReader("x")))(t)

				response, err := client.Do(request)
				assert.OK(t, err)
				assert.OK(t, response.Body.Close())
				assert.Equal(t, "status", response.StatusCode, http.StatusOK)
			}
		})
	}
}

type known struct {
	host, cookie, token, inbox string
}

// small starts a server with so few places that a few strangers fill them.
func small(t *testing.T) *known {
	t.Helper()

	directory := t.TempDir()
	opened := assert.Must(store.Open(t.Context(), store.Options{Directory: directory}))(t)
	inbox := assert.Must(opened.CreateInbox(t.Context(), "Shop", signature.Scheme{}))(t)
	target := assert.Must(opened.CreateTarget(t.Context(), &store.Target{InboxID: inbox.ID, Name: "Laptop", Kind: store.Connection}))(t)
	token := assert.Must(opened.NewToken(t.Context(), target.ID))(t)

	assert.OK(t, opened.SetPassword(t.Context(), "x"))
	session := assert.Must(opened.NewSession(t.Context()))(t)
	assert.Must(opened.Add(&store.Arrival{InboxID: inbox.ID, ReceivedAt: time.Now(), Signature: signature.Unchecked}))(t)
	assert.OK(t, opened.Close())

	settings := assert.Must(parse("listen=127.0.0.1:0", "data="+directory, "min-free=1M"))(t)
	settings.Connections = 16
	log, _ := runWith(t, settings)

	return &known{host: strings.TrimPrefix(log.addresses(t, 1)[0], "http://"), cookie: "hookhold=" + session, token: token, inbox: "/in/" + inbox.Key}
}

// open sends the start of a request and leaves the connection open.
func (k *known) open(t *testing.T, line, header, body string) net.Conn {
	t.Helper()

	conn := assert.Must((&net.Dialer{}).DialContext(t.Context(), "tcp", k.host))(t)
	t.Cleanup(func() { assert.Close(t, conn) })
	assert.OK(t, conn.SetDeadline(time.Now().Add(patience)))
	assert.Must(io.WriteString(conn, line+" HTTP/1.1\r\nHost: "+k.host+"\r\n"+header+"\r\n\r\n"+body))(t)

	return conn
}

func status(t *testing.T, conn net.Conn) int {
	t.Helper()

	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	assert.OK(t, err)
	assert.OK(t, response.Body.Close())

	return response.StatusCode
}

func TestStrangersTakeNoPlaceOfThoseWhoAreKnown(t *testing.T) {
	t.Parallel()

	for _, test := range []struct{ name, slow, line, header string }{
		{"pages", "POST /login", "GET /settings", "Cookie: "},
		{"visitors", "POST /login", "GET /login", "X-Nobody: "},
		{"programs", "POST /link/next", "POST /link/next", "Content-Length: 0\r\nAuthorization: Bearer "},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			known := small(t)
			header := test.header + known.cookie

			if test.name == "programs" {
				header = test.header + known.token
			}

			for range 4 {
				known.open(t, test.slow, "Content-Length: 100", "x")
			}

			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, "status", status(t, known.open(t, test.line, header, "")), http.StatusOK)
		})
	}
}

func TestAnUnknownTokenIsRefusedBeforeTheBody(t *testing.T) {
	t.Parallel()

	known := small(t)
	started := time.Now()
	assert.Equal(t, "status", status(t, known.open(t, "POST /link/next", "Content-Length: 1000", "x")), http.StatusUnauthorized)
	assert.True(t, "at once", time.Since(started) < 8*time.Second)
}

func TestStrangersDoNotPushOthersOut(t *testing.T) {
	t.Parallel()

	known := small(t)
	live := known.open(t, "GET /live", "Cookie: "+known.cookie, "")
	assert.Must(live.Read(make([]byte, 1<<10)))(t)

	webhook := known.open(t, "POST "+known.inbox, "Content-Length: 20001", strings.Repeat("a", 20000))

	// It has to get its memory first.
	time.Sleep(time.Second)

	for range 3 {
		for range 20 {
			known.open(t, "GET /healthz", "Content-Length: 100", "x")
		}

		time.Sleep(1200 * time.Millisecond)
	}

	assert.OK(t, live.SetReadDeadline(time.Now().Add(100*time.Millisecond)))

	_, err := io.Copy(io.Discard, live)
	assert.Is(t, "the page is still connected", err, os.ErrDeadlineExceeded)

	assert.Must(io.WriteString(webhook, "b"))(t)
	assert.Equal(t, "the webhook", status(t, webhook), http.StatusOK)
}

func TestPagesHaveToBeAskedForInTime(t *testing.T) {
	t.Parallel()

	log, _ := run(t, "min-free=1M")
	host := strings.TrimPrefix(log.addresses(t, 1)[0], "http://")

	for _, path := range []string{"/login", "/link/next", "/in/unknown"} {
		conn := assert.Must((&net.Dialer{}).DialContext(t.Context(), "tcp", host))(t)
		started := time.Now()
		assert.Must(io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: "+host+"\r\nContent-Length: 100\r\n\r\nx"))(t)

		if _, err := io.Copy(io.Discard, conn); err != nil {
			t.Logf("%s: %v", path, err)
		}

		assert.True(t, path+" ends after about ten seconds", time.Since(started) < 40*time.Second)
		assert.Close(t, conn)
	}

	request := assert.Must(http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+host+"/login", strings.NewReader(strings.Repeat("x", 65<<10))))(t)

	response, err := http.DefaultClient.Do(request)
	assert.OK(t, err)
	assert.OK(t, response.Body.Close())
	assert.Equal(t, "too large", response.StatusCode, http.StatusRequestEntityTooLarge)
}

func TestIsNotReadyWhenFull(t *testing.T) {
	t.Parallel()

	log, _ := run(t, "max-storage=1")
	status, body := answers(t, log.addresses(t, 1)[0]+"/readyz")
	assert.Equal(t, "status", status, http.StatusServiceUnavailable)
	assert.Contains(t, body, "the storage is full")
}

func TestDeletesWhatIsOldAndSaysWhatNeverArrived(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	opened := assert.Must(store.Open(t.Context(), store.Options{Directory: directory}))(t)
	inbox := assert.Must(opened.CreateInbox(t.Context(), "Shop", signature.Scheme{}))(t)
	assert.Must(opened.CreateTarget(t.Context(), &store.Target{InboxID: inbox.ID, Name: "Laptop", Kind: store.Connection}))(t)

	uid := assert.Must(opened.Add(&store.Arrival{InboxID: inbox.ID, ReceivedAt: time.Now(), Signature: signature.Unchecked}))(t)
	assert.OK(t, opened.Close())

	settings := assert.Must(parse("listen=127.0.0.1:0", "data="+directory))(t)
	settings.CleanEvery, settings.Keep = 10*time.Millisecond, 300*time.Millisecond
	log, _ := runWith(t, settings)
	log.addresses(t, 1)

	beside := assert.Must(store.Open(t.Context(), store.Options{Directory: directory, Beside: true}))(t)
	defer assert.Close(t, beside)

	for deadline := time.Now().Add(patience); time.Now().Before(deadline) && !strings.Contains(log.String(), "before they reached"); {
		time.Sleep(10 * time.Millisecond)
	}

	assert.Contains(t, log.String(), "webhooks were deleted by age before they reached their target")

	_, err := beside.Request(t.Context(), uid)
	assert.Is(t, "the old one", err, store.ErrNotFound)
}

func TestSaysWhatKeepsItFromStarting(t *testing.T) {
	t.Parallel()

	taken, _ := run(t, "min-free=1M")
	port := strings.TrimPrefix(taken.addresses(t, 1)[0], "http://")

	for _, change := range []string{"listen=" + port, "admin-listen=" + port} {
		settings := assert.Must(parse(change, "data="+t.TempDir()))(t)
		if change != "listen="+port {
			settings.Listen = "127.0.0.1:0"
		}

		err := server.Run(t.Context(), settings, "v1", slog.New(slog.DiscardHandler), io.Discard)
		assert.True(t, "the port is taken", err != nil && strings.HasPrefix(err.Error(), "listen: "))
	}
}
