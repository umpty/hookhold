package forward_test

import (
	"bufio"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/forward"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const (
	patience = time.Minute
	inside   = "internal network"
	never    = "never allowed"
)

type call struct {
	method string
	target string
	host   string
	header http.Header
	body   string
}

// app is a program that gets webhooks.
type app struct {
	*httptest.Server

	mutex  sync.Mutex
	calls  []call
	answer func(http.ResponseWriter, *http.Request, string)
}

func newApp(t *testing.T, answer func(http.ResponseWriter, *http.Request, string)) *app {
	t.Helper()

	app := &app{answer: answer}
	app.Server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		assert.OK(t, err)

		app.mutex.Lock()
		app.calls = append(app.calls, call{request.Method, request.RequestURI, request.Host, request.Header, string(body)})
		app.mutex.Unlock()

		if app.answer != nil {
			app.answer(writer, request, string(body))
		}
	}))
	t.Cleanup(app.Close)

	return app
}

func (a *app) got() []call {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	return slices.Clone(a.calls)
}

func (a *app) bodies() string {
	var bodies strings.Builder
	for _, call := range a.got() {
		bodies.WriteString(call.body)
	}

	return bodies.String()
}

type fixture struct {
	*store.Store

	directory string

	inbox store.Inbox
	stop  func()
}

func start(t *testing.T) *fixture {
	t.Helper()

	directory := t.TempDir()
	opened := assert.Must(store.Open(t.Context(), store.Options{Directory: directory}))(t)
	inbox := assert.Must(opened.CreateInbox(t.Context(), "Shop", signature.Scheme{}))(t)
	forwarder := forward.New(opened, slog.New(slog.DiscardHandler), time.Now)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	var work sync.WaitGroup

	work.Go(func() { forwarder.Run(ctx) })

	stop := sync.OnceFunc(func() {
		cancel()
		work.Wait()
	})
	t.Cleanup(func() {
		stop()
		assert.Close(t, opened)
	})

	return &fixture{Store: opened, directory: directory, inbox: inbox, stop: stop}
}

func (f *fixture) target(t *testing.T, address string, change ...func(*store.Target)) store.Target {
	t.Helper()

	target := store.Target{InboxID: f.inbox.ID, Name: "App", Kind: store.Address, URL: address, Internal: true}
	for _, one := range change {
		one(&target)
	}

	return assert.Must(f.CreateTarget(t.Context(), &target))(t)
}

func (f *fixture) add(t *testing.T, path, body string, headers ...string) string {
	t.Helper()

	head := "POST /in/key" + path + " HTTP/1.1\r\n" + strings.Join(append(headers, "Host: hooks.example.com"), "\r\n") + "\r\n\r\n"

	return assert.Must(f.Add(&store.Arrival{
		InboxID: f.inbox.ID, ReceivedAt: time.Now(), Method: http.MethodPost, Path: path,
		Head: []byte(head), Body: []byte(body), Signature: signature.Unchecked,
	}))(t)
}

// attempts waits until a webhook was tried so many times and returns the latest delivery.
func (f *fixture) attempts(t *testing.T, uid string, count int) store.DeliveryState {
	t.Helper()

	request := assert.Must(f.Request(t.Context(), uid))(t)

	var latest store.DeliveryState

	wait(t, "attempts", func() bool {
		states := assert.Must(f.Deliveries(t.Context(), request.ID))(t)
		latest = states[0]

		return len(latest.Attempts) >= count
	})

	return latest
}

func wait(t *testing.T, what string, holds func() bool) {
	t.Helper()

	for deadline := time.Now().Add(patience); !holds(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func TestSendsWhatCame(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, func(writer http.ResponseWriter, _ *http.Request, _ string) {
		assert.Must(io.WriteString(writer, "thanks"+strings.Repeat("!", 10000)))(t)
	})
	fixture.target(t, app.URL+"/hooks?own=1")

	body := "{\"a\": 1,  \"a\":2}\xff\x00"
	uid := fixture.add(t, "/below?x=1&y=%20;z", body,
		"x-twice: 1", "X-Twice: 2", "Authorization: Bearer x", "Content-Type: a/b", "Transfer-Encoding: chunked", "Connection: close, X-Hop",
		"X-Hop: 1", "X-Forwarded-For: 10.0.0.1", "X-Real-IP: 10.0.0.1", "Forwarded: for=10.0.0.1", "Proxy-Authorization: x",
		"Hookhold-Id: forged", "Hookhold-Replay: forged", "User-Agent: Sender/1", "Accept-Encoding: br")

	state := fixture.attempts(t, uid, 1)
	assert.Equal(t, "state", state.State, store.Delivered)
	assert.Equal(t, "status", state.Attempts[0].Status, http.StatusOK)
	assert.Equal(t, "answer, cut", len(state.Attempts[0].Answer), 4096)

	got := app.got()[0]
	assert.Equal(t, "request", got.method+" "+got.target+" "+got.body, "POST /hooks?own=1&x=1&y=%20;z "+body)
	assert.Equal(t, "host", "http://"+got.host, app.URL)
	assert.Equal(t, "headers", got.header, http.Header{
		"X-Twice": {"1", "2"}, "Authorization": {"Bearer x"}, "Content-Type": {"a/b"}, "User-Agent": {"Sender/1"},
		"Content-Length": {"18"}, "Hookhold-Id": {uid}, "Hookhold-Attempt": {"1"},
	})
}

func TestSignsInWhereTheAddressSaysSo(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	fixture.target(t, strings.Replace(app.URL, "http://", "http://me:geheim@", 1))
	fixture.attempts(t, fixture.add(t, "", "x", "Authorization: Bearer stranger"), 1)

	assert.Equal(t, "header", app.got()[0].header.Get("Authorization"), "Basic bWU6Z2VoZWlt")
}

func TestTriesAgain(t *testing.T) {
	t.Parallel()

	fixture := start(t)

	var tries int

	app := newApp(t, func(writer http.ResponseWriter, _ *http.Request, _ string) {
		tries++
		if tries < 3 {
			writer.WriteHeader(http.StatusBadGateway)
		}
	})
	target := fixture.target(t, app.URL)
	uid := fixture.add(t, "", "x")

	for count := 1; count < 3; count++ {
		state := fixture.attempts(t, uid, count)
		assert.Equal(t, "state", state.State, store.Waiting)
		assert.Equal(t, "reason", state.Attempts[0].Error, "Bad Gateway")
		assert.True(t, "the next attempt is later", state.NextAt.After(state.Attempts[0].StartedAt.Add(time.Second)))
		assert.OK(t, fixture.RetryNow(t.Context(), target.ID))
	}

	assert.Equal(t, "state", fixture.attempts(t, uid, 3).State, store.Delivered)

	calls := app.got()
	numbers := make([]string, 0, len(calls))

	for _, call := range calls {
		numbers = append(numbers, call.header.Get("Hookhold-Attempt")+call.header.Get("Hookhold-Id"))
	}

	assert.Equal(t, "attempts", numbers, []string{"1" + uid, "2" + uid, "3" + uid})
}

func TestSaysThatItIsAReplay(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	target := fixture.target(t, app.URL)
	uid := fixture.add(t, "", "x")
	fixture.attempts(t, uid, 1)
	assert.Must(fixture.Replay(t.Context(), &store.Filter{UIDs: []string{uid}}, 99, target.ID))(t)
	wait(t, "the replay", func() bool { return len(app.got()) == 2 })

	assert.Equal(t, "first", app.got()[0].header.Get("Hookhold-Replay"), "")
	assert.Equal(t, "second", app.got()[1].header.Get("Hookhold-Replay"), "true")
}

func TestStaysOutOfTheInternalNetwork(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	port := app.URL[strings.LastIndex(app.URL, ":"):]
	outside := func(target *store.Target) { target.Internal = false }

	for address, want := range map[string]string{
		app.URL:                            inside,
		"http://localhost" + port:          inside,
		"http://[::ffff:127.0.0.1]" + port: inside,
		// Windows turns this one into the loopback address.
		"http://0.0.0.0" + port: "this address is",
	} {
		fixture.target(t, address, outside, func(target *store.Target) { target.Name = want })
	}

	for _, address := range []string{"http://169.254.169.254", "http://[fd00:ec2::254]", "http://100.100.100.200"} {
		fixture.target(t, address, func(target *store.Target) { target.Name = never })
	}

	request := assert.Must(fixture.Request(t.Context(), fixture.add(t, "", "x")))(t)

	var states []store.DeliveryState

	wait(t, "seven attempts", func() bool {
		states = assert.Must(fixture.Deliveries(t.Context(), request.ID))(t)

		return !slices.ContainsFunc(states, func(state store.DeliveryState) bool { return len(state.Attempts) == 0 })
	})

	for index := range states {
		assert.Contains(t, states[index].Attempts[0].Error, states[index].Target)
	}

	assert.Equal(t, "calls", len(app.got()), 0)
}

func TestDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	hidden := newApp(t, nil)

	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		app := newApp(t, func(writer http.ResponseWriter, request *http.Request, _ string) {
			http.Redirect(writer, request, hidden.URL, code)
		})
		target := fixture.target(t, app.URL)
		state := fixture.attempts(t, fixture.add(t, "", "x"), 1)
		assert.Equal(t, "reason", state.Attempts[0].Error, "redirects are not followed")
		assert.Equal(t, "state", state.State, store.Waiting)
		assert.OK(t, fixture.DeleteTarget(t.Context(), target.ID))
	}

	assert.Equal(t, "calls", len(hidden.got()), 0)
}

func TestKeepsTheOrder(t *testing.T) {
	t.Parallel()

	fixture := start(t)

	var broken sync.Map

	broken.Store("b", true)

	app := newApp(t, func(writer http.ResponseWriter, _ *http.Request, body string) {
		if _, found := broken.Load(body); found {
			writer.WriteHeader(http.StatusInternalServerError)
		}
	})
	target := fixture.target(t, app.URL, func(target *store.Target) { target.KeepOrder = true })

	var second string

	for _, body := range []string{"a", "b", "c", "d"} {
		if uid := fixture.add(t, "", body); body == "b" {
			second = uid
		}
	}

	fixture.attempts(t, second, 1)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, "while the second fails", app.bodies(), "ab")

	broken.Clear()
	assert.OK(t, fixture.RetryNow(t.Context(), target.ID))
	wait(t, "the rest", func() bool { return len(app.got()) == 5 })
	assert.Equal(t, "in the end", app.bodies(), "abbcd")
}

func TestOneThatFailsDoesNotHoldTheOthers(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, func(writer http.ResponseWriter, _ *http.Request, body string) {
		if body == "a" {
			writer.WriteHeader(http.StatusInternalServerError)
		}
	})
	fixture.target(t, app.URL)
	fixture.add(t, "", "a")
	assert.Equal(t, "state", fixture.attempts(t, fixture.add(t, "", "b"), 1).State, store.Delivered)
}

func TestSendsFourAtOnce(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	enter, leave := make(chan struct{}, 20), make(chan struct{})
	app := newApp(t, func(http.ResponseWriter, *http.Request, string) {
		enter <- struct{}{}

		<-leave
	})
	fixture.target(t, app.URL)

	for range 10 {
		fixture.add(t, "", "x")
	}

	for range 4 {
		<-enter
	}

	select {
	case <-enter:
		t.Error("more than four calls at once")
	case <-time.After(100 * time.Millisecond):
	}

	close(leave)
	wait(t, "all", func() bool { return len(app.got()) == 10 })
}

// The memory for bodies is shared, and a target that never answers must not keep that of other inboxes.
func TestASlowTargetDoesNotHoldOtherInboxes(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	leave := make(chan struct{})
	slow := newApp(t, func(http.ResponseWriter, *http.Request, string) { <-leave })

	defer close(leave)

	for range 3 {
		fixture.target(t, slow.URL)
	}

	for range 2 {
		fixture.add(t, "", strings.Repeat("x", 24<<20))
	}

	wait(t, "the slow target", func() bool { return len(slow.got()) >= 2 })
	time.Sleep(200 * time.Millisecond)

	other := assert.Must(fixture.CreateInbox(t.Context(), "Other", signature.Scheme{}))(t)
	app := newApp(t, nil)
	fixture.target(t, app.URL, func(target *store.Target) { target.InboxID = other.ID })
	assert.Must(fixture.Add(&store.Arrival{
		InboxID: other.ID, ReceivedAt: time.Now(), Method: http.MethodPost, Head: []byte("POST / HTTP/1.1\r\nHost: x\r\n\r\n"),
		Body: make([]byte, 24<<20), Signature: signature.Unchecked,
	}))(t)

	started := time.Now()

	wait(t, "the other inbox", func() bool { return len(app.got()) == 1 })
	assert.True(t, "it did not wait for the slow one", time.Since(started) < 20*time.Second)
}

func TestPassesThePathOnWhenAsked(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	target := fixture.target(t, app.URL+"/hooks/", func(target *store.Target) { target.PassPath = true })

	for path, want := range map[string]string{
		"": "/hooks/", "/a": "/hooks/a", "/a%2Fb/?x": "/hooks/a%2Fb/?x", "/a//b": "/hooks/a//b", "/...": "/hooks/...", "/%0d%0a%1b": "/hooks/%0d%0a%1b", "?x=../y": "/hooks/?x=../y",
	} {
		before := len(app.got())
		assert.Equal(t, path, fixture.attempts(t, fixture.add(t, path, "x"), 1).Attempts[0].Error, "")
		assert.Equal(t, path, app.got()[before].target, want)
	}

	calls := len(app.got())

	for _, path := range []string{
		"/..", "/../admin", "/a/../../admin", "/./a", "/%2e%2e/admin", "/%2E./admin", "/%252e%252e/admin", "/..%2fadmin", `/..\admin`, "/..%5cadmin",
		"/..;/admin", "/a/..;x=1/admin", "/%",
	} {
		state := fixture.attempts(t, fixture.add(t, path, "x"), 1)
		assert.Equal(t, path, state.Attempts[0].Error, "the path climbs out of the address of the target")
	}

	assert.Equal(t, "calls", len(app.got()), calls)
	assert.OK(t, fixture.DeleteTarget(t.Context(), target.ID))
}

func TestWaitsForPausedTargets(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	target := fixture.target(t, app.URL)
	fixture.attempts(t, fixture.add(t, "", "a"), 1)

	target.Paused = true
	assert.OK(t, fixture.UpdateTarget(t.Context(), &target))

	uid := fixture.add(t, "", "b")

	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, "while it is paused", app.bodies(), "a")

	target.Paused = false
	assert.OK(t, fixture.UpdateTarget(t.Context(), &target))
	fixture.attempts(t, uid, 1)
	assert.Equal(t, "after the pause", app.bodies(), "ab")
}

func TestStopFinishesWhatIsUnderWay(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	enter, leave := make(chan struct{}), make(chan struct{})
	app := newApp(t, func(http.ResponseWriter, *http.Request, string) {
		enter <- struct{}{}

		<-leave
	})
	fixture.target(t, app.URL)

	uid := fixture.add(t, "", "x")

	<-enter

	go func() {
		time.Sleep(50 * time.Millisecond)
		close(leave)
	}()

	fixture.stop()
	assert.Equal(t, "state", fixture.attempts(t, uid, 1).State, store.Delivered)
}

func TestStopCutsWhatTakesTooLong(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	enter, leave := make(chan struct{}), make(chan struct{})
	app := newApp(t, func(http.ResponseWriter, *http.Request, string) {
		enter <- struct{}{}

		<-leave
	})
	fixture.target(t, app.URL)

	uid := fixture.add(t, "", "x")

	<-enter
	fixture.stop()
	close(leave)

	state := fixture.attempts(t, uid, 0)
	assert.Equal(t, "state", state.State, store.Waiting)
	assert.Equal(t, "attempts", len(state.Attempts), 0)
}

// flaky answers the first request on a connection and hangs up on the next one after it was read.
func flaky(t *testing.T) (address string, requests func() []string) {
	t.Helper()

	listener := assert.Must((&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0"))(t)

	var (
		mutex sync.Mutex
		lines []string
		work  sync.WaitGroup
	)

	serve := func(conn net.Conn) {
		defer assert.Close(t, conn)

		reader := bufio.NewReader(conn)

		for number := 0; ; number++ {
			request, err := http.ReadRequest(reader)
			if err != nil {
				return
			}

			body, err := io.ReadAll(request.Body)
			if err != nil {
				return
			}

			mutex.Lock()
			lines = append(lines, request.Method+" "+string(body))
			mutex.Unlock()

			if number > 0 {
				return
			}

			if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"); err != nil {
				return
			}
		}
	}

	work.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			work.Go(func() { serve(conn) })
		}
	})
	t.Cleanup(func() { assert.Close(t, listener) })

	return "http://" + listener.Addr().String(), func() []string {
		mutex.Lock()
		defer mutex.Unlock()

		return slices.Clone(lines)
	}
}

// The transport of Go sends some requests again by itself, and the page would show one attempt for two calls.
func TestSendsOncePerAttempt(t *testing.T) {
	t.Parallel()

	for _, test := range []struct{ name, method, body, header string }{
		{"key and body", http.MethodPost, "x", "Idempotency-Key: 1"},
		{"other key and body", http.MethodPost, "x", "X-Idempotency-Key: 1"},
		{"key without body", http.MethodPost, "", "Idempotency-Key: 1"},
		{"no body", http.MethodGet, "", "X-Any: 1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			fixture := start(t)
			address, requests := flaky(t)
			fixture.target(t, address, func(target *store.Target) { target.KeepOrder = true })

			attempts := 0

			for range 4 {
				uid := assert.Must(fixture.Add(&store.Arrival{
					InboxID: fixture.inbox.ID, ReceivedAt: time.Now(), Method: test.method, Signature: signature.Unchecked,
					Head: []byte(test.method + " /in/key HTTP/1.1\r\nHost: x\r\n" + test.header + "\r\n\r\n"), Body: []byte(test.body),
				}))(t)

				state := fixture.attempts(t, uid, 1)
				attempts += len(state.Attempts)

				if state.State == store.Waiting {
					assert.OK(t, fixture.SkipWaiting(t.Context(), state.TargetID))
				}
			}

			assert.Equal(t, "calls for as many attempts", len(requests()), attempts)
		})
	}
}

func TestKeepsTheQueryAsItCame(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	bare := fixture.target(t, app.URL+"/x")

	for _, query := range []string{"", "?", "?&", "?a=1&", "?&a==1&&b;c&"} {
		fixture.attempts(t, fixture.add(t, query, "x"), 1)
		calls := app.got()
		assert.Equal(t, query, calls[len(calls)-1].target, "/x"+query)
	}

	assert.OK(t, fixture.DeleteTarget(t.Context(), bare.ID))
	fixture.target(t, app.URL+"/x?own=1&")

	for query, want := range map[string]string{"": "?own=1&", "?": "?own=1&", "?a=1&": "?own=1&&a=1&"} {
		fixture.attempts(t, fixture.add(t, query, "x"), 1)
		calls := app.got()
		assert.Equal(t, query, calls[len(calls)-1].target, "/x"+want)
	}
}

// The webhook would otherwise be sent again and again, for as long as the disk is full.
func TestDoesNotSendAgainWhatItCannotWriteDown(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	database := assert.Must(sql.Open("sqlite", store.File(fixture.directory)))(t)

	defer assert.Close(t, database)

	change := func(query string) {
		t.Helper()

		_, err := database.ExecContext(t.Context(), "PRAGMA busy_timeout = 10000; "+query)
		assert.OK(t, err)
	}

	change("CREATE TRIGGER broken BEFORE INSERT ON attempts BEGIN SELECT RAISE(ABORT, 'the disk is broken'); END")

	target := fixture.target(t, app.URL)
	uid := fixture.add(t, "", "x")
	wait(t, "the call", func() bool { return len(app.got()) == 1 })

	for range 20 {
		assert.OK(t, fixture.RetryNow(t.Context(), target.ID))
		time.Sleep(10 * time.Millisecond)
	}

	change("DROP TRIGGER broken")
	assert.Equal(t, "state", fixture.attempts(t, uid, 1).State, store.Delivered)
	assert.Equal(t, "calls", len(app.got()), 1)
}

func TestSaysWhyItFailedWithoutTheAddress(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, nil)
	app.Close()
	fixture.target(t, strings.Replace(app.URL, "http://", "http://me:geheim@", 1)+"/geheim?token=geheim")

	state := fixture.attempts(t, fixture.add(t, "", "x"), 1)
	assert.Contains(t, state.Attempts[0].Error, "refused")
	assert.Lacks(t, state.Attempts[0].Error, "geheim")
}
