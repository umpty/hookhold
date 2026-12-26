package intake_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/intake"
	"github.com/umpty/hookhold/internal/share"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
	"github.com/umpty/hookhold/internal/wire"
)

const patience = time.Minute

var errDisk = errors.New("the disk is broken")

type memory struct {
	mutex   sync.Mutex
	inbox   store.Inbox
	second  store.Inbox
	stored  []*store.Arrival
	refused map[string]int64
	find    error
	add     error
	refuse  error
	entered chan struct{}
	hold    chan struct{}
}

func (m *memory) InboxByKey(_ context.Context, key string) (store.Inbox, error) {
	if m.find != nil {
		return store.Inbox{}, m.find
	}

	for _, inbox := range []store.Inbox{m.inbox, m.second} {
		if key == inbox.Key {
			return inbox, nil
		}
	}

	return store.Inbox{}, store.ErrNotFound
}

func (m *memory) Add(arrival *store.Arrival) (string, error) {
	if m.hold != nil {
		m.entered <- struct{}{}

		<-m.hold
	}

	m.mutex.Lock()
	defer m.mutex.Unlock()

	if m.add != nil {
		return "", m.add
	}

	m.stored = append(m.stored, arrival)

	return "stored", nil
}

func (m *memory) Refuse(_ context.Context, _ int64, reason string, count int64) error {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if m.refuse != nil {
		err := m.refuse
		m.refuse = nil

		return err
	}

	m.refused[reason] += count

	return nil
}

func (m *memory) last(t *testing.T) *store.Arrival {
	t.Helper()

	m.mutex.Lock()
	defer m.mutex.Unlock()

	if len(m.stored) == 0 {
		t.Fatal("nothing is stored")
	}

	return m.stored[len(m.stored)-1]
}

type fixture struct {
	*memory

	address string
	stop    func() map[string]int64
}

func start(t *testing.T, scheme signature.Scheme, limits *intake.Limits) *fixture {
	t.Helper()

	memory := &memory{
		inbox: store.Inbox{ID: 1, Key: "key", Scheme: scheme}, second: store.Inbox{ID: 2, Key: "second", Scheme: scheme}, refused: map[string]int64{},
	}
	log := slog.New(slog.DiscardHandler)
	now := time.Now()
	handler := intake.New(memory, limits, log, func() time.Time { return now })

	inner := assert.Must((&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0"))(t)

	server := &http.Server{Handler: wire.Keep(handler), ConnContext: wire.Context, ReadHeaderTimeout: patience}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	var work sync.WaitGroup

	work.Go(func() { assert.Is(t, "serve", server.Serve(wire.Listen(inner, 100)), http.ErrServerClosed) })
	work.Go(func() { handler.Run(ctx) })

	stop := sync.OnceValue(func() map[string]int64 {
		if err := server.Shutdown(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("shutdown: %v", err)
		}

		cancel()
		work.Wait()

		return memory.refused
	})
	t.Cleanup(func() { stop() })

	return &fixture{memory: memory, address: inner.Addr().String(), stop: stop}
}

func usual() *intake.Limits { return &intake.Limits{Body: 1000, Rate: 1000, Share: room(1 << 20)} }

// room gives a visitor a half and an inbox three quarters. Nothing goes because of the time, unless a test wants it.
func room(memory int64) share.Limits {
	return share.Limits{
		Small: 1 << 10, Least: 2 << 10, Memory: memory, Each: memory / 4 * 3, Visitor: memory / 2,
		Time: patience, Wait: patience, Start: patience, Speed: 1 << 10, Pause: patience,
	}
}

func (f *fixture) raw(t *testing.T, request string) (status int, body string, header http.Header) {
	t.Helper()

	conn := assert.Must((&net.Dialer{}).DialContext(t.Context(), "tcp", f.address))(t)
	defer assert.Close(t, conn)

	assert.OK(t, conn.SetDeadline(time.Now().Add(patience)))
	assert.Must(io.WriteString(conn, request))(t)

	method, _, _ := strings.Cut(request, " ")

	answer, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	assert.OK(t, err)

	text, err := io.ReadAll(answer.Body)
	assert.OK(t, errors.Join(err, answer.Body.Close()))

	return answer.StatusCode, string(text), answer.Header
}

func post(path, body string, headers ...string) string {
	lines := append([]string{"POST " + path + " HTTP/1.1", "Host: x", fmt.Sprintf("Content-Length: %d", len(body))}, headers...)

	return strings.Join(lines, "\r\n") + "\r\n\r\n" + body
}

func TestStoresTheRequestAsItCame(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())
	body := "{\"a\": 1,  \"a\":2}\xff\x00"

	for _, test := range []struct{ target, path string }{
		{"/in/key", ""},
		{"/in/key?a=1&a=2;b", "?a=1&a=2;b"},
		{"/in/key/a%2Fb/../c//d?x", "/a%2Fb/../c//d?x"},
		{"/in/key/", "/"},
		{"http://hooks.example.com/in/key/x", "/x"},
	} {
		request := post(test.target, body, "x-Twice: 1", "X-TWICE:   2", "Authorization: Bearer x")

		status, answer, header := fixture.raw(t, request)
		assert.Equal(t, "status", status, http.StatusOK)
		assert.Equal(t, "answer", answer+header.Get("Hookhold-Id"), "ok\nstored")

		got := fixture.last(t)
		assert.Equal(t, test.target, got, &store.Arrival{
			InboxID: 1, ReceivedAt: got.ReceivedAt, Sender: "127.0.0.1", Method: http.MethodPost, Path: test.path,
			Head: []byte(strings.TrimSuffix(request, body)), Body: []byte(body), Signature: signature.Unchecked,
		})
	}
}

func TestTakesEveryMethod(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())

	for _, method := range []string{"GET", "HEAD", "PUT", "PATCH", "DELETE", "OPTIONS", "PURGE"} {
		if status, _, _ := fixture.raw(t, method+" /in/key HTTP/1.0\r\n\r\n"); status != http.StatusOK {
			t.Errorf("%s: %d", method, status)
		}

		if got := fixture.last(t).Method; got != method {
			t.Errorf("method = %q, want %q", got, method)
		}
	}
}

func TestReadsChunks(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())
	head := "POST /in/key HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"

	if status, answer, _ := fixture.raw(t, head+"3\r\nabc\r\n2;x=y\r\nde\r\n0\r\n\r\n"); status != http.StatusOK {
		t.Fatalf("%d %q", status, answer)
	}

	if got := fixture.last(t); string(got.Body) != "abcde" || string(got.Head) != head {
		t.Errorf("stored %+v", got)
	}
}

func TestAnswersOnlyAfterStoring(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())
	fixture.hold, fixture.entered = make(chan struct{}), make(chan struct{}, 1)

	answered := make(chan int, 1)

	go func() {
		status, _, _ := fixture.raw(t, post("/in/key", "x"))
		answered <- status
	}()

	<-fixture.entered

	select {
	case status := <-answered:
		t.Fatalf("answered %d while the request was not stored", status)
	case <-time.After(200 * time.Millisecond):
	}

	close(fixture.hold)

	if status := <-answered; status != http.StatusOK {
		t.Errorf("status = %d", status)
	}
}

func TestSaysWhenItIsNotStored(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		change func(*memory)
		status int
		reason string
	}{
		{"part", func(m *memory) { m.add = store.ErrPart }, http.StatusServiceUnavailable, intake.Part},
		{"full", func(m *memory) { m.add = store.ErrFull }, http.StatusServiceUnavailable, intake.Full},
		{"broken", func(m *memory) { m.add = errDisk }, http.StatusServiceUnavailable, intake.Broken},
		{"cannot look up", func(m *memory) { m.find = errDisk }, http.StatusServiceUnavailable, ""},
		{"unknown", func(m *memory) { m.inbox.Key = "other" }, http.StatusNotFound, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			fixture := start(t, signature.Scheme{}, usual())
			test.change(fixture.memory)

			status, _, header := fixture.raw(t, post("/in/key", "x"))
			if status != test.status {
				t.Errorf("status = %d, want %d", status, test.status)
			}

			if test.reason != "" && header.Get("Retry-After") == "" {
				t.Error("nothing says when to try again")
			}

			if refused := fixture.stop(); test.reason != "" && refused[test.reason] != 1 {
				t.Errorf("refused = %v, want %q", refused, test.reason)
			}
		})
	}
}

func TestLimitsTheBody(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())
	largest := strings.Repeat("x", 1000)
	chunked := "POST /in/key HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n"

	for _, test := range []struct {
		name, request string
		status        int
	}{
		{"largest", post("/in/key", largest), http.StatusOK},
		{"one more", post("/in/key", largest+"x"), http.StatusRequestEntityTooLarge},
		{"largest in chunks", chunked + "3e8\r\n" + largest + "\r\n0\r\n\r\n", http.StatusOK},
		{"one more in chunks", chunked + "3e9\r\n" + largest + "x\r\n0\r\n\r\n", http.StatusRequestEntityTooLarge},
		{"broken chunks", chunked + "zz\r\n", http.StatusBadRequest},
	} {
		if status, answer, _ := fixture.raw(t, test.request); status != test.status {
			t.Errorf("%s: %d %q, want %d", test.name, status, answer, test.status)
		}
	}

	if refused := fixture.stop(); refused[intake.TooLarge] != 2 || refused[intake.Incomplete] != 1 {
		t.Errorf("refused = %v", refused)
	}
}

func TestDoesNotStoreHalfARequest(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())
	fixture.sendAll(t, []byte("POST /in/key HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nhalf"))

	refused := fixture.stop()
	assert.Equal(t, "stored", len(fixture.stored), 0)
	assert.Equal(t, "refused", refused[intake.Incomplete], 1)
}

// sendAll sends bytes, says that nothing more comes, and returns every answer.
func (f *fixture) sendAll(t *testing.T, data []byte) []byte {
	t.Helper()

	address := assert.Must(net.ResolveTCPAddr("tcp", f.address))(t)

	conn := assert.Must(net.DialTCP("tcp", nil, address))(t)
	defer assert.Close(t, conn)

	assert.OK(t, conn.SetDeadline(time.Now().Add(patience)))
	assert.Must(conn.Write(data))(t)

	if err := conn.CloseWrite(); err != nil {
		t.Logf("the server closed first: %v", err)
	}

	answers, err := io.ReadAll(conn)
	if err != nil {
		t.Logf("the server cut the connection: %v", err)
	}

	return answers
}

func TestLimitsTheRate(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, &intake.Limits{Body: 1000, Rate: 1, Share: room(1 << 20)})
	got := map[int]int{}

	for range 15 {
		status, _, _ := fixture.raw(t, post("/in/key", "x"))
		got[status]++
	}

	if got[http.StatusOK] != 10 || got[http.StatusTooManyRequests] != 5 {
		t.Errorf("answers = %v, want 10 taken and 5 refused", got)
	}

	if refused := fixture.stop(); refused[intake.TooFast] != 5 {
		t.Errorf("refused = %v", refused)
	}
}

func TestLimitsTheMemory(t *testing.T) {
	t.Parallel()

	limits := &intake.Limits{Body: 1 << 20, Rate: 1000, Share: room(2 << 20)}
	limits.Share.Wait = 200 * time.Millisecond
	fixture := start(t, signature.Scheme{}, limits)
	fixture.hold, fixture.entered = make(chan struct{}), make(chan struct{}, 9)

	body := strings.Repeat("x", 700<<10)
	first := make(chan int, 1)

	go func() {
		status, _, _ := fixture.raw(t, post("/in/key", body))
		first <- status
	}()

	<-fixture.entered

	// The answer comes while the body is still being sent.
	if status, _, _ := fixture.raw(t, "POST /in/key HTTP/1.1\r\nHost: x\r\nContent-Length: 716800\r\n\r\n"+body[:40<<10]); status != http.StatusServiceUnavailable {
		t.Errorf("the second got %d, want %d", status, http.StatusServiceUnavailable)
	}

	close(fixture.hold)

	if status := <-first; status != http.StatusOK {
		t.Errorf("the first got %d", status)
	}

	if status, _, _ := fixture.raw(t, post("/in/key", body)); status != http.StatusOK {
		t.Errorf("after the first was done: %d", status)
	}
}

// unfinished sends all of a request but the last byte.
func (f *fixture) unfinished(t *testing.T, path string, size int, headers ...string) net.Conn {
	t.Helper()

	conn := assert.Must((&net.Dialer{}).DialContext(t.Context(), "tcp", f.address))(t)
	t.Cleanup(func() { assert.Close(t, conn) })

	request := post(path, strings.Repeat("x", size), headers...)

	// The server stops to read when there is no room, and then not all of it can be sent.
	assert.OK(t, conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))

	if _, err := io.WriteString(conn, request[:len(request)-1]); err != nil {
		t.Logf("not all was taken: %v", err)
	}

	return conn
}

func TestStrangersDoNotTakeTheRoomOfOthers(t *testing.T) {
	t.Parallel()

	for _, test := range []struct{ name, path, from string }{
		{"another inbox", "/in/second", "192.0.2.1"},
		{"another visitor", "/in/key", "192.0.2.2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			fixture := start(t, signature.Scheme{}, &intake.Limits{Body: 1 << 20, Rate: 1000, Share: room(1 << 20)})

			slow := make([]net.Conn, 0, 12)
			for range 12 {
				slow = append(slow, fixture.unfinished(t, "/in/key", 200<<10, "X-Forwarded-For: 192.0.2.1"))
			}

			time.Sleep(200 * time.Millisecond)

			for range 5 {
				status, _, _ := fixture.raw(t, post(test.path, strings.Repeat("x", 200<<10), "X-Forwarded-For: "+test.from))
				assert.Equal(t, test.name, status, http.StatusOK)
			}

			for _, conn := range slow {
				assert.Close(t, conn)
			}
		})
	}
}

func TestSmallBodiesNeedNoRoom(t *testing.T) {
	t.Parallel()

	limits := usual()
	limits.Share.Memory = 1

	fixture := start(t, signature.Scheme{}, limits)
	status, _, _ := fixture.raw(t, post("/in/key", strings.Repeat("x", 1000)))
	assert.Equal(t, "status", status, http.StatusOK)
}

func TestABodyNeedsSomeSpeed(t *testing.T) {
	t.Parallel()

	limits := usual()
	limits.Share.Start = 200 * time.Millisecond

	fixture := start(t, signature.Scheme{}, limits)
	conn := fixture.unfinished(t, "/in/key", 10)
	assert.OK(t, conn.SetReadDeadline(time.Now().Add(patience)))

	answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
	assert.OK(t, err)
	assert.OK(t, answer.Body.Close())
	assert.Equal(t, "status", answer.StatusCode, http.StatusBadRequest)
	assert.Equal(t, "refused", fixture.stop()[intake.Incomplete], 1)
}

func TestJunkDoesNotSpendTheRateOfTheSender(t *testing.T) {
	t.Parallel()

	const secret = "It's a Secret to Everybody"

	fixture := start(t, signature.Scheme{Provider: signature.GitHub, Secrets: []string{secret}}, &intake.Limits{Body: 1000, Rate: 1, Share: room(1 << 20)})
	mac := hmac.New(sha256.New, []byte(secret))
	assert.Must(io.WriteString(mac, "x"))(t)

	good := "X-Hub-Signature-256: sha256=" + hex.EncodeToString(mac.Sum(nil))
	send := func(header string, count int) map[int]int {
		got := map[int]int{}

		for range count {
			status, _, _ := fixture.raw(t, post("/in/key", "x", header))
			got[status]++
		}

		return got
	}

	assert.Equal(t, "junk", send("X-Hub-Signature-256: sha256=00", 30), map[int]int{http.StatusUnauthorized: 30})
	assert.Equal(t, "signed", send(good, 12), map[int]int{http.StatusOK: 10, http.StatusTooManyRequests: 2})
	assert.Equal(t, "stored", len(fixture.stored), 20)

	refused := fixture.stop()
	assert.Equal(t, "junk that was only counted", refused[intake.Unsigned], 20)
	assert.Equal(t, "signed ones over the rate", refused[intake.TooFast], 2)
}

func TestStoresWhatIsSignedBadly(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{Provider: signature.GitHub, Secrets: []string{"It's a Secret to Everybody"}}, usual())
	good := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"

	for _, test := range []struct {
		headers []string
		status  int
		result  signature.Result
	}{
		{[]string{"X-Hub-Signature-256: " + good, "X-GitHub-Delivery: a"}, http.StatusOK, signature.Valid},
		{nil, http.StatusUnauthorized, signature.Missing},
		{[]string{"X-Hub-Signature-256: sha256=00"}, http.StatusUnauthorized, signature.Wrong},
	} {
		if status, _, _ := fixture.raw(t, post("/in/key", "Hello, World!", test.headers...)); status != test.status {
			t.Errorf("%s: %d, want %d", test.result, status, test.status)
		}

		if got := fixture.last(t); got.Signature != test.result || string(got.Body) != "Hello, World!" {
			t.Errorf("stored %+v, want %s", got, test.result)
		}
	}

	if got := fixture.stored[0].Event; got != "a" {
		t.Errorf("event = %q", got)
	}
}

func TestCountsRefusalsAgainWhenTheyCannotBeWritten(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{}, usual())
	fixture.refuse = errDisk
	fixture.raw(t, post("/in/key", strings.Repeat("x", 2000)))

	deadline := time.Now().Add(patience)
	for time.Now().Before(deadline) {
		fixture.mutex.Lock()
		count := fixture.refused[intake.TooLarge]
		fixture.mutex.Unlock()

		if count == 1 {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Error("a refusal was forgotten")
}

func FuzzAnyRequestIsStoredOrRefused(f *testing.F) {
	f.Add([]byte("POST /in/key HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\n\r\nabc"))
	f.Add([]byte("GET /in/key/%zz HTTP/1.1\r\nHost: x\r\n\r\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if _, err := http.ReadRequest(bufio.NewReader(iotest.OneByteReader(bytes.NewReader(data)))); err != nil {
			t.Skip()
		}

		fixture := start(t, signature.Scheme{}, usual())

		answers := fixture.sendAll(t, data)
		fixture.stop()

		if accepted := bytes.Count(answers, []byte("Hookhold-Id: ")); accepted != len(fixture.stored) {
			t.Errorf("%d answers for %d stored requests", accepted, len(fixture.stored))
		}

		for _, one := range fixture.stored {
			if !bytes.Contains(data, one.Head) {
				t.Errorf("the head %q is not what came in", one.Head)
			}
		}
	})
}

func TestRepeatsTheChallengeOnlyWhenItIsSigned(t *testing.T) {
	t.Parallel()

	fixture := start(t, signature.Scheme{Provider: signature.Slack, Secrets: []string{"slack_example"}}, usual())
	body := `{"type":"url_verification","challenge":"abc"}`

	status, answer, _ := fixture.raw(t, post("/in/key", body))
	assert.Equal(t, "without a signature", status, http.StatusUnauthorized)
	assert.Lacks(t, answer, "abc")

	mac := hmac.New(sha256.New, []byte("slack_example"))
	assert.Must(fmt.Fprintf(mac, "v0:%d:%s", time.Now().Unix(), body))(t)

	status, answer, _ = fixture.raw(t, post("/in/key", body,
		fmt.Sprintf("X-Slack-Request-Timestamp: %d", time.Now().Unix()), "X-Slack-Signature: v0="+hex.EncodeToString(mac.Sum(nil))))
	assert.Equal(t, "signed", status, http.StatusOK)
	assert.Equal(t, "answer", answer, "abc")

	mac.Reset()
	assert.Must(fmt.Fprintf(mac, "v0:%d:%s", 1000, body))(t)

	status, _, _ = fixture.raw(t, post("/in/key", body, "X-Slack-Request-Timestamp: 1000", "X-Slack-Signature: v0="+hex.EncodeToString(mac.Sum(nil))))
	assert.Equal(t, "too old", status, http.StatusUnauthorized)
	assert.Equal(t, "stored as", fixture.last(t).Signature, signature.Expired)
}
