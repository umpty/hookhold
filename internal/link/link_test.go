package link_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/link"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const patience = time.Minute

type clock struct {
	mutex sync.Mutex
	ahead time.Duration
}

func (c *clock) now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return time.Now().Add(c.ahead)
}

func (c *clock) move(by time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.ahead += by
}

type fixture struct {
	*store.Store

	clock  *clock
	hub    *link.Hub
	server *httptest.Server
	target store.Target
	token  string
	stop   func()
}

func start(t *testing.T, change ...func(*store.Target)) *fixture {
	t.Helper()

	fixture := &fixture{clock: &clock{}}
	fixture.Store = assert.Must(store.Open(t.Context(), store.Options{Directory: t.TempDir(), Now: fixture.clock.now}))(t)
	inbox := assert.Must(fixture.CreateInbox(t.Context(), "Shop", signature.Scheme{}))(t)

	target := store.Target{InboxID: inbox.ID, Name: "Laptop", Kind: store.Connection}
	for _, one := range change {
		one(&target)
	}

	fixture.target = assert.Must(fixture.CreateTarget(t.Context(), &target))(t)
	fixture.token = assert.Must(fixture.NewToken(t.Context(), fixture.target.ID))(t)
	fixture.hub = link.NewHub(fixture.Store, slog.New(slog.DiscardHandler), fixture.clock.now)
	fixture.server = httptest.NewServer(fixture.hub)

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))

	var work sync.WaitGroup

	work.Go(func() { fixture.hub.Run(ctx) })

	fixture.stop = sync.OnceFunc(fixture.hub.Stop)

	t.Cleanup(func() {
		fixture.stop()
		fixture.server.Close()
		cancel()
		work.Wait()
		assert.Close(t, fixture)
	})

	return fixture
}

func (f *fixture) add(t *testing.T, path, body string) string {
	t.Helper()

	return assert.Must(f.Add(&store.Arrival{
		InboxID: f.target.InboxID, ReceivedAt: f.clock.now(), Method: http.MethodPost, Path: path,
		Head: []byte("POST /in/key" + path + " HTTP/1.1\r\nHost: x\r\nx-Test: 1\r\n\r\n"), Body: []byte(body), Signature: signature.Unchecked,
	}))(t)
}

func (f *fixture) delivery(t *testing.T, uid string) store.DeliveryState {
	t.Helper()

	request := assert.Must(f.Request(t.Context(), uid))(t)

	return assert.Must(f.Deliveries(t.Context(), request.ID))(t)[0]
}

type program struct {
	*httptest.Server

	mutex  sync.Mutex
	got    []string
	answer http.HandlerFunc
}

func (p *program) calls() []string {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	return slices.Clone(p.got)
}

func newProgram(t *testing.T, answer http.HandlerFunc) *program {
	t.Helper()

	program := &program{answer: answer}
	program.Server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body := assert.Must(io.ReadAll(request.Body))(t)

		program.mutex.Lock()
		program.got = append(program.got, request.RequestURI+" "+request.Header.Get("X-Test")+request.Header.Get("Hookhold-Attempt")+" "+string(body))
		program.mutex.Unlock()

		if program.answer != nil {
			program.answer(writer, request)
		}
	}))
	t.Cleanup(program.Close)

	return program
}

type session struct {
	mutex  sync.Mutex
	events []*link.Event
	notes  []string
	stop   func() error
}

func (s *session) seen() []*link.Event {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return slices.Clone(s.events)
}

func (s *session) noted() string {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return strings.Join(s.notes, "\n")
}

func connect(t *testing.T, server, token, target string, change ...func(*link.Client)) *session {
	t.Helper()

	session := &session{}
	client := &link.Client{
		Server: assert.Must(url.Parse(server))(t), Token: token, Target: assert.Must(url.Parse(target))(t),
		Done: func(event *link.Event) {
			session.mutex.Lock()
			defer session.mutex.Unlock()

			session.events = append(session.events, event)
		},
		Note: func(text string) {
			session.mutex.Lock()
			defer session.mutex.Unlock()

			session.notes = append(session.notes, text)
		},
	}

	for _, one := range change {
		one(client)
	}

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	ended := make(chan error, 1)

	go func() { ended <- client.Run(ctx) }()

	session.stop = sync.OnceValue(func() error {
		cancel()

		return <-ended
	})
	t.Cleanup(func() { assert.Is(t, "the client", session.stop(), context.Canceled) })

	return session
}

func wait(t *testing.T, what string, holds func() bool) {
	t.Helper()

	for deadline := time.Now().Add(patience); !holds(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func TestPassesWebhooksOn(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	program := newProgram(t, nil)
	early := fixture.add(t, "/a?x=1", "early\xff\x00\n")
	assert.True(t, "nothing is connected", !fixture.hub.Connected(fixture.target.ID))

	session := connect(t, fixture.server.URL+"/", fixture.token, program.URL+"/hooks")
	wait(t, "the first", func() bool { return len(session.seen()) == 1 })
	assert.True(t, "it is connected", fixture.hub.Connected(fixture.target.ID))

	large := strings.Repeat("large", 1<<20)
	late := fixture.add(t, "", large)
	wait(t, "the second", func() bool { return fixture.delivery(t, late).State == store.Delivered })

	assert.Equal(t, "calls", program.calls(), []string{"/hooks?x=1 11 early\xff\x00\n", "/hooks 11 " + large})
	assert.Equal(t, "state of the first", fixture.delivery(t, early).State, store.Delivered)

	event := session.seen()[0]
	assert.Equal(t, "event", &link.Event{
		Time: event.Time, UID: early, Method: http.MethodPost, Path: "/a?x=1", Attempt: 1, Status: http.StatusOK, Duration: event.Duration,
	}, event)
}

func TestReportsWhatFailed(t *testing.T) {
	t.Parallel()

	fixture := start(t)

	var broken sync.Map

	broken.Store("", true)

	program := newProgram(t, func(writer http.ResponseWriter, _ *http.Request) {
		if _, found := broken.Load(""); found {
			writer.Header().Set("Retry-After", "3600")
			writer.WriteHeader(http.StatusServiceUnavailable)
			assert.Must(io.WriteString(writer, "no"))(t)
		}
	})
	connect(t, fixture.server.URL, fixture.token, program.URL)

	uid := fixture.add(t, "", "x")
	wait(t, "an attempt", func() bool { return len(fixture.delivery(t, uid).Attempts) == 1 })

	state := fixture.delivery(t, uid)
	assert.Equal(t, "state", state.State, store.Waiting)
	assert.True(t, "it waits as long as the program asks", time.Until(state.NextAt) > 50*time.Minute)
	assert.Equal(t, "attempt", strconv.Itoa(state.Attempts[0].Status)+state.Attempts[0].Error+string(state.Attempts[0].Answer), "503Service Unavailableno")

	broken.Clear()
	assert.OK(t, fixture.RetryNow(t.Context(), fixture.target.ID))
	wait(t, "a success", func() bool { return fixture.delivery(t, uid).State == store.Delivered })
	assert.Equal(t, "calls", program.calls(), []string{"/ 11 x", "/ 12 x"})
}

func TestReportsAProgramThatIsNotThere(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	program := newProgram(t, nil)
	program.Close()

	session := connect(t, fixture.server.URL, fixture.token, program.URL)
	uid := fixture.add(t, "", "x")
	wait(t, "an attempt", func() bool { return len(fixture.delivery(t, uid).Attempts) == 1 })
	assert.Contains(t, fixture.delivery(t, uid).Attempts[0].Error, "refused")
	assert.Equal(t, "status", session.seen()[0].Status, 0)
}

func TestKeepsOrderOverTheConnection(t *testing.T) {
	t.Parallel()

	fixture := start(t, func(target *store.Target) { target.KeepOrder = true })
	program := newProgram(t, func(http.ResponseWriter, *http.Request) { time.Sleep(time.Millisecond) })

	want := make([]string, 0, 20)
	for number := range 20 {
		fixture.add(t, "", strconv.Itoa(number))
		want = append(want, "/ 11 "+strconv.Itoa(number))
	}

	connect(t, fixture.server.URL, fixture.token, program.URL)
	wait(t, "all", func() bool { return len(program.calls()) == 20 })
	assert.Equal(t, "calls", program.calls(), want)
}

func TestSkipsWhatWaited(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	program := newProgram(t, nil)
	old := fixture.add(t, "", "old")

	connect(t, fixture.server.URL, fixture.token, program.URL, func(client *link.Client) { client.SkipWaiting, client.PassPath = true, true })
	wait(t, "the skip", func() bool { return fixture.delivery(t, old).State == store.Skipped })

	uid := fixture.add(t, "/below", "new")
	wait(t, "the new one", func() bool { return fixture.delivery(t, uid).State == store.Delivered })
	assert.Equal(t, "calls", program.calls(), []string{"/below 11 new"})
}

func TestPausedTargetsGetNothing(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	program := newProgram(t, nil)
	fixture.target.Paused = true
	assert.OK(t, fixture.UpdateTarget(t.Context(), &fixture.target))
	connect(t, fixture.server.URL, fixture.token, program.URL)
	fixture.add(t, "", "x")
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, "calls", len(program.calls()), 0)

	fixture.target.Paused = false
	assert.OK(t, fixture.UpdateTarget(t.Context(), &fixture.target))
	wait(t, "the call", func() bool { return len(program.calls()) == 1 })
}

func (f *fixture) ask(t *testing.T, path, token, body string) (status int, text string) {
	t.Helper()

	request := assert.Must(http.NewRequestWithContext(t.Context(), http.MethodPost, f.server.URL+path, strings.NewReader(body)))(t)
	request.Header.Set("Authorization", "Bearer "+token)

	response, err := http.DefaultClient.Do(request)
	assert.OK(t, err)

	content, err := io.ReadAll(response.Body)
	assert.OK(t, errors.Join(err, response.Body.Close()))

	return response.StatusCode, string(content)
}

func TestALostClientDoesNotLoseTheWebhook(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	uid := fixture.add(t, "", "x")
	status, _ := fixture.ask(t, link.NextPath, fixture.token, "")
	assert.Equal(t, "status", status, http.StatusOK)
	fixture.clock.move(5 * time.Minute)
	wait(t, "the end of the lease", func() bool { return len(fixture.delivery(t, uid).Attempts) == 1 })

	state := fixture.delivery(t, uid)
	assert.Equal(t, "state", state.State, store.Waiting)
	assert.Contains(t, state.Attempts[0].Error, "connection was lost")

	program := newProgram(t, nil)
	connect(t, fixture.server.URL, fixture.token, program.URL)
	fixture.clock.move(time.Minute)
	assert.OK(t, fixture.RetryNow(t.Context(), fixture.target.ID))
	wait(t, "the next attempt", func() bool { return fixture.delivery(t, uid).State == store.Delivered })
}

func TestTellsTokensApart(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	uid := fixture.add(t, "", "secret payload")
	other := assert.Must(fixture.CreateTarget(t.Context(), &store.Target{InboxID: fixture.target.InboxID, Name: "Other", Kind: store.Connection}))(t)
	foreign := assert.Must(fixture.NewToken(t.Context(), other.ID))(t)

	for _, token := range []string{"", "x", fixture.token[1:], strings.ToUpper(fixture.token)} {
		for _, path := range []string{link.NextPath, "/link/result", "/link/skip"} {
			status, text := fixture.ask(t, path, token, "{}")
			assert.Equal(t, path, status, http.StatusUnauthorized)
			assert.Lacks(t, text, "payload")
		}
	}

	_, line := fixture.ask(t, link.NextPath, fixture.token, "")
	assert.Contains(t, line, uid, "secret payload")

	status, _ := fixture.ask(t, "/link/result", foreign, `{"delivery":1,"status":200}`)
	assert.Equal(t, "the result of another target", status, http.StatusGone)
	assert.Equal(t, "state", fixture.delivery(t, uid).State, store.Waiting)

	status, _ = fixture.ask(t, "/link/result", fixture.token, "nonsense")
	assert.Equal(t, "nonsense", status, http.StatusBadRequest)

	status, _ = fixture.ask(t, "/link/result", fixture.token, `{"delivery":1,"status":302}`)
	assert.Equal(t, "a result", status, http.StatusNoContent)
	assert.Equal(t, "a status without success and without reason", fixture.delivery(t, uid).Attempts[0].Error, "redirects are not followed")

	status, _ = fixture.ask(t, "/link/else", fixture.token, "")
	assert.Equal(t, "another path", status, http.StatusNotFound)
}

func TestSaysWhenTheDatabaseIsGone(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	assert.OK(t, fixture.Close())

	status, _ := fixture.ask(t, link.NextPath, fixture.token, "")
	assert.Equal(t, "status", status, http.StatusServiceUnavailable)
}

func TestStopEndsTheWait(t *testing.T) {
	t.Parallel()

	fixture := start(t)

	go func() {
		wait(t, "the connection", func() bool { return fixture.hub.Connected(fixture.target.ID) })
		fixture.stop()
	}()

	status, _ := fixture.ask(t, link.NextPath, fixture.token, "")
	assert.Equal(t, "status", status, http.StatusNoContent)
}

func TestAReplacedTokenGetsNothing(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	answers := make(chan string, 1)

	go func() {
		status, text := fixture.ask(t, link.NextPath, fixture.token, "")
		answers <- strconv.Itoa(status) + text
	}()

	wait(t, "the connection", func() bool { return fixture.hub.Connected(fixture.target.ID) })
	time.Sleep(100 * time.Millisecond)

	second := assert.Must(fixture.NewToken(t.Context(), fixture.target.ID))(t)
	fixture.add(t, "", "secret payload")

	answer := <-answers
	assert.Contains(t, answer, "401")
	assert.Lacks(t, answer, "payload")

	status, text := fixture.ask(t, link.NextPath, second, "")
	assert.Equal(t, "status", status, http.StatusOK)
	assert.Contains(t, text, "secret payload")
}

// Nothing arrives here, so only the new token can end the wait.
func TestANewTokenWakesWhoWaitsWithTheOldOne(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	answers := make(chan int, 1)

	go func() {
		status, _ := fixture.ask(t, link.NextPath, fixture.token, "")
		answers <- status
	}()

	wait(t, "the connection", func() bool { return fixture.hub.Connected(fixture.target.ID) })
	time.Sleep(100 * time.Millisecond)

	started := time.Now()

	assert.Must(fixture.NewToken(t.Context(), fixture.target.ID))(t)
	assert.Equal(t, "status", <-answers, http.StatusUnauthorized)
	assert.True(t, "it is told at once and not after the usual wait", time.Since(started) < 10*time.Second)
}

func TestADeletedWebhookDoesNotHoldTheNext(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		end  func(*testing.T, *fixture, string)
	}{
		{"deleted", func(t *testing.T, fixture *fixture, uid string) {
			t.Helper()
			assert.Must(fixture.Delete(t.Context(), &store.Filter{UIDs: []string{uid}}, 1))(t)
		}},
		{"skipped and reported", func(t *testing.T, fixture *fixture, _ string) {
			t.Helper()
			assert.OK(t, fixture.SkipWaiting(t.Context(), fixture.target.ID))

			status, _ := fixture.ask(t, "/link/result", fixture.token, `{"delivery":1,"status":200}`)
			assert.Equal(t, "report", status, http.StatusGone)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			fixture := start(t, func(target *store.Target) { target.KeepOrder = true })
			first := fixture.add(t, "", "first")
			_, text := fixture.ask(t, link.NextPath, fixture.token, "")
			assert.Contains(t, text, "first")

			test.end(t, fixture, first)
			fixture.add(t, "", "second")

			started := time.Now()
			_, text = fixture.ask(t, link.NextPath, fixture.token, "")
			assert.Contains(t, text, "second")
			assert.True(t, "it comes at once", time.Since(started) < 10*time.Second)
		})
	}
}

func TestGivesOutFourAtOnce(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	for range 6 {
		fixture.add(t, "", "x")
	}

	for range 4 {
		status, _ := fixture.ask(t, link.NextPath, fixture.token, "")
		assert.Equal(t, "status", status, http.StatusOK)
	}

	go func() {
		time.Sleep(200 * time.Millisecond)
		fixture.stop()
	}()

	status, _ := fixture.ask(t, link.NextPath, fixture.token, "")
	assert.Equal(t, "the fifth waits", status, http.StatusNoContent)
}

func TestClientGivesUpOnlyWithAReason(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	target := assert.Must(url.Parse("http://127.0.0.1:1"))(t)
	elsewhere := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(elsewhere.Close)

	for server, want := range map[string]error{fixture.server.URL: link.ErrToken, elsewhere.URL: link.ErrServer} {
		client := &link.Client{Server: assert.Must(url.Parse(server))(t), Token: "x", Target: target, Done: func(*link.Event) {}, Note: func(string) {}}
		assert.Is(t, server, client.Run(t.Context()), want)
	}
}

func TestClientWaitsForTheServer(t *testing.T) {
	t.Parallel()

	fixture := start(t)

	var broken sync.Map

	broken.Store("", true)

	between := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if _, found := broken.Load(""); found {
			writer.WriteHeader(http.StatusBadGateway)

			return
		}

		fixture.hub.ServeHTTP(writer, request)
	}))
	t.Cleanup(between.Close)

	program := newProgram(t, nil)
	session := connect(t, between.URL, fixture.token, program.URL)
	uid := fixture.add(t, "", "x")
	wait(t, "a note", func() bool { return strings.Contains(session.noted(), "no connection, trying again") })
	broken.Clear()
	wait(t, "the webhook", func() bool { return fixture.delivery(t, uid).State == store.Delivered })
	assert.Contains(t, session.noted(), "connected again")
	assert.Is(t, "the end", session.stop(), context.Canceled)
}
