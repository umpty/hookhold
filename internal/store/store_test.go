package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
)

const (
	samplePath   = "/x?y"
	sampleTarget = "App"
	rare         = "needle"
)

type clock struct {
	mutex  sync.Mutex
	now    time.Time
	passed time.Duration
}

func (c *clock) Now() time.Time {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return c.now
}

func (c *clock) Passed() time.Duration {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return c.passed
}

// Move lets time pass.
func (c *clock) Move(by time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.now = c.now.Add(by)
	c.passed += by
}

// Set turns the hands of the clock while no time passes.
func (c *clock) Set(by time.Duration) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	c.now = c.now.Add(by)
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

type fixture struct {
	*store.Store

	clock     *clock
	directory string
	inbox     store.Inbox
}

func open(t *testing.T) *fixture {
	t.Helper()

	fixture := &fixture{clock: newClock(), directory: t.TempDir()}
	fixture.Store = openAt(t, store.Options{Directory: fixture.directory, Now: fixture.clock.Now, Passed: fixture.clock.Passed})
	fixture.inbox = assert.Must(fixture.CreateInbox(t.Context(), "Shop", signature.Scheme{Provider: signature.Stripe, Secrets: []string{"x"}}))(t)

	return fixture
}

func openAt(t *testing.T, options store.Options) *store.Store {
	t.Helper()

	opened, err := store.Open(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { assert.Close(t, opened) })

	return opened
}

func (f *fixture) add(t *testing.T, body string, change ...func(*store.Arrival)) string {
	t.Helper()

	arrival := store.Arrival{
		InboxID: f.inbox.ID, ReceivedAt: f.clock.Now(), Sender: "192.0.2.1", Method: http.MethodPost, Path: samplePath,
		Head: []byte("POST " + samplePath + " HTTP/1.1\r\nA: b\r\n\r\n"), Body: []byte(body), Signature: signature.Valid,
	}
	for _, one := range change {
		one(&arrival)
	}

	return assert.Must(f.Add(&arrival))(t)
}

func event(id string) func(*store.Arrival) {
	return func(arrival *store.Arrival) { arrival.Event = id }
}

func signed(result signature.Result) func(*store.Arrival) {
	return func(arrival *store.Arrival) { arrival.Signature = result }
}

func (f *fixture) target(t *testing.T, change ...func(*store.Target)) store.Target {
	t.Helper()

	target := store.Target{InboxID: f.inbox.ID, Name: sampleTarget, Kind: store.Address, URL: "https://example.com"}
	for _, one := range change {
		one(&target)
	}

	return assert.Must(f.CreateTarget(t.Context(), &target))(t)
}

func (f *fixture) list(t *testing.T, filter *store.Filter) []store.Request {
	t.Helper()

	return assert.Must(f.List(t.Context(), filter, 0, 1000))(t).Requests
}

func (f *fixture) due(t *testing.T, target *store.Target) []int64 {
	t.Helper()

	due, _, err := f.Due(t.Context(), target, 1000)
	assert.OK(t, err)

	ids := make([]int64, 0, len(due))
	for _, one := range due {
		ids = append(ids, one.ID)
	}

	return ids
}

func (f *fixture) finish(t *testing.T, id int64, state store.State, after time.Duration) {
	t.Helper()

	assert.OK(t, f.Finish(t.Context(), id, &store.Attempt{StartedAt: f.clock.Now(), Status: 500, Error: "no", Answer: []byte("a")},
		store.Outcome{State: state, NextAt: f.clock.Now().Add(after)}))
}

func TestKeepsEveryByte(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	every := make([]byte, 0, 512)

	for value := range 256 {
		every = append(every, byte(value))
	}

	head := append([]byte("POST / HTTP/1.1\r\nx-A: "), every...)
	bodies := map[string][]byte{}

	for _, body := range [][]byte{nil, every, bytes.Repeat(every, 1<<13)} {
		uid := fixture.add(t, string(body), func(arrival *store.Arrival) { arrival.Head = head })
		bodies[uid] = body
	}

	assert.OK(t, fixture.Close())
	reopened := openAt(t, store.Options{Directory: fixture.directory})

	for uid, body := range bodies {
		request := assert.Must(reopened.Request(t.Context(), uid))(t)
		content := assert.Must(reopened.Content(t.Context(), request.ID))(t)
		assert.True(t, "the bytes are the same", bytes.Equal(content.Head, head) && bytes.Equal(content.Body, body))
		assert.Equal(t, "request", request, store.Request{
			ID: request.ID, UID: uid, InboxID: fixture.inbox.ID, InboxName: "Shop", ReceivedAt: fixture.clock.Now(), Sender: "192.0.2.1",
			Method: http.MethodPost, Path: samplePath, Size: int64(len(body)), Signature: signature.Valid,
		})
	}
}

func TestStoresWhatArrivesAtOnce(t *testing.T) {
	t.Parallel()

	const senders, each = 40, 10

	fixture := open(t)
	target := fixture.target(t)

	var wait sync.WaitGroup

	for sender := range senders {
		wait.Go(func() {
			for number := range each {
				fixture.add(t, fmt.Sprintf("%d-%d", sender, number))
			}
		})
	}

	wait.Wait()

	if count := len(fixture.list(t, &store.Filter{})); count != senders*each {
		t.Errorf("%d requests, want %d", count, senders*each)
	}

	if count := len(fixture.due(t, &target)); count != senders*each {
		t.Errorf("%d deliveries, want %d", count, senders*each)
	}
}

func TestOneBadArrivalDoesNotHarmTheOthers(t *testing.T) {
	t.Parallel()

	fixture := open(t)

	var wait sync.WaitGroup

	for number := range 60 {
		wait.Go(func() {
			if number%3 == 0 {
				if _, err := fixture.Add(&store.Arrival{InboxID: 99, ReceivedAt: fixture.clock.Now()}); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("unknown inbox: %v, want %v", err, store.ErrNotFound)
				}

				return
			}

			fixture.add(t, "x")
		})
	}

	wait.Wait()

	if count := len(fixture.list(t, &store.Filter{})); count != 40 {
		t.Errorf("%d requests, want 40", count)
	}
}

func TestRefusesWhenFull(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		options store.Options
	}{
		{"too much data", store.Options{MaxStorage: 1}},
		{"too little free", store.Options{MinFree: 1 << 62}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			test.options.Directory = t.TempDir()
			opened := openAt(t, test.options)
			inbox := assert.Must(opened.CreateInbox(t.Context(), "x", signature.Scheme{}))(t)

			if _, err := opened.Add(&store.Arrival{InboxID: inbox.ID}); !errors.Is(err, store.ErrFull) {
				t.Errorf("error = %v, want %v", err, store.ErrFull)
			}

			if usage := assert.Must(opened.Usage(t.Context()))(t); !usage.Full {
				t.Errorf("usage = %+v, want full", usage)
			}
		})
	}
}

func TestClosedStoreTakesNothing(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	assert.OK(t, fixture.Close())

	if _, err := fixture.Add(&store.Arrival{InboxID: fixture.inbox.ID}); !errors.Is(err, store.ErrClosed) {
		t.Errorf("error = %v, want %v", err, store.ErrClosed)
	}
}

func TestQueuesOnlyWhatIsSignedWell(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	fixture.target(t, func(target *store.Target) {
		target.InboxID = assert.Must(fixture.CreateInbox(t.Context(), "Other", signature.Scheme{}))(t).ID
	})

	for result, want := range map[signature.Result]int{
		signature.Valid: 1, signature.Unchecked: 1, signature.Wrong: 0, signature.Missing: 0, signature.Expired: 0,
	} {
		uid := fixture.add(t, "x", signed(result))
		if got := assert.Must(fixture.Request(t.Context(), uid))(t).Waiting; got != want {
			t.Errorf("%s: %d deliveries, want %d", result, got, want)
		}
	}

	if unsigned := fixture.list(t, &store.Filter{Show: store.ShowUnsigned}); len(unsigned) != 3 {
		t.Errorf("%d in the list of bad signatures, want 3", len(unsigned))
	}

	if count := len(fixture.due(t, &target)); count != 2 {
		t.Errorf("%d due, want 2", count)
	}
}

func TestMarksRepeats(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	all := fixture.target(t)
	once := fixture.target(t, func(target *store.Target) { target.SkipRepeats = true })

	forged := fixture.add(t, "x", event("a"), signed(signature.Wrong))
	one := fixture.add(t, "x", event("a"))
	two := fixture.add(t, "x", event("a"))
	fixture.add(t, "x", event("b"))
	fixture.add(t, "x")
	fixture.add(t, "x")

	for uid, want := range map[string]string{forged: "", one: "", two: one} {
		if got := assert.Must(fixture.Request(t.Context(), uid))(t).Repeats; got != want {
			t.Errorf("repeats = %q, want %q", got, want)
		}
	}

	if got := len(fixture.due(t, &all)); got != 5 {
		t.Errorf("%d for the target that takes all, want 5", got)
	}

	if got := len(fixture.due(t, &once)); got != 4 {
		t.Errorf("%d for the target without repeats, want 4", got)
	}
}

func TestRepeatReachesATargetThatMissedTheFirst(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	skip := func(target *store.Target) { target.SkipRepeats = true }
	failed := fixture.target(t, skip)
	fixture.add(t, "x", event("a"))
	fixture.finish(t, fixture.due(t, &failed)[0], store.Failed, 0)

	late := fixture.target(t, skip)
	fixture.add(t, "x", event("a"))

	if len(fixture.due(t, &failed)) != 1 || len(fixture.due(t, &late)) != 1 {
		t.Error("a repeat was skipped for a target that never got the first one")
	}

	fixture.add(t, "x", event("a"))

	if len(fixture.due(t, &failed)) != 1 || len(fixture.due(t, &late)) != 1 {
		t.Error("a repeat was not skipped although another one is on its way")
	}
}

func TestListsInPages(t *testing.T) {
	t.Parallel()

	fixture := open(t)

	want := make([]string, 0, 25)
	for number := range 25 {
		want = append(want, fixture.add(t, fmt.Sprintf("needle %d", number)))
	}

	slices.Reverse(want)

	for _, filter := range []*store.Filter{{}, {InboxID: fixture.inbox.ID}, {Text: rare}, {Text: "A: b"}} {
		assert.Equal(t, fmt.Sprintf("%+v", filter), fixture.pages(t, filter), want)
	}

	assert.Equal(t, "search", uids(fixture.list(t, &store.Filter{Text: "needle 7"})), []string{want[17]})

	for _, filter := range []*store.Filter{{InboxID: 99}, {Text: "nothing"}, {Show: "other"}, {Show: store.ShowFailed}, {Show: store.ShowWaiting}} {
		assert.Equal(t, fmt.Sprintf("%+v", filter), len(fixture.list(t, filter)), 0)
	}
}

func (f *fixture) pages(t *testing.T, filter *store.Filter) []string {
	t.Helper()

	var got []string

	for before := int64(0); ; {
		page := assert.Must(f.List(t.Context(), filter, before, 10))(t)
		got = append(got, uids(page.Requests)...)

		if before = page.Before; before == 0 {
			return got
		}
	}
}

func uids(requests []store.Request) []string {
	list := make([]string, 0, len(requests))
	for index := range requests {
		list = append(list, requests[index].UID)
	}

	return list
}

func TestSearchCrossesWindows(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	first := fixture.add(t, rare)

	var wait sync.WaitGroup

	for range 100 {
		wait.Go(func() {
			for range 21 {
				fixture.add(t, "hay")
			}
		})
	}

	wait.Wait()

	found := assert.Must(fixture.List(t.Context(), &store.Filter{Text: rare}, 0, 5))(t)
	if len(found.Requests) != 1 || found.Requests[0].UID != first || found.Before != 0 {
		t.Errorf("found %d, next %d", len(found.Requests), found.Before)
	}
}

func TestSearchStopsInTimeAndGoesOn(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	first := fixture.add(t, rare)
	fixture.clock.Move(time.Hour)

	var wait sync.WaitGroup

	for range 50 {
		wait.Go(func() {
			for range 45 {
				fixture.add(t, "hay")
			}
		})
	}

	wait.Wait()
	assert.OK(t, fixture.Close())

	slow := newClock()
	reopened := openAt(t, store.Options{Directory: fixture.directory, Now: func() time.Time {
		slow.Move(3 * time.Second)

		return slow.Now()
	}})
	filter := &store.Filter{Text: rare}

	page := assert.Must(reopened.List(t.Context(), filter, 0, 10))(t)
	assert.Equal(t, "found at first", len(page.Requests), 0)
	assert.True(t, "it says how far it looked", page.Before > 0 && page.SearchedTo.Equal(fixture.clock.Now()))

	for page.Before > 0 {
		page = assert.Must(reopened.List(t.Context(), filter, page.Before, 10))(t)
	}

	assert.Equal(t, "found in the end", uids(page.Requests), []string{first})
}

func TestDeliversInOrder(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	loose := fixture.target(t)
	strict := fixture.target(t, func(target *store.Target) { target.KeepOrder = true })

	for _, body := range []string{"1", "2", "3"} {
		fixture.add(t, body)
	}

	due := fixture.due(t, &loose)
	if len(due) != 3 || !slices.IsSorted(due) {
		t.Fatalf("due = %v, want three in order", due)
	}

	fixture.finish(t, due[0], store.Waiting, time.Minute)

	if got := fixture.due(t, &loose); !slices.Equal(got, due[1:]) {
		t.Errorf("due = %v, want %v", got, due[1:])
	}

	held := fixture.due(t, &strict)
	if len(held) != 1 {
		t.Fatalf("due = %v, want one", held)
	}

	fixture.finish(t, held[0], store.Waiting, time.Minute)

	pending, next, err := fixture.Due(t.Context(), &strict, 10)
	assert.OK(t, err)

	if len(pending) != 0 || !next.Equal(fixture.clock.Now().Add(time.Minute)) {
		t.Errorf("due = %v, next %v: a failing one has to hold the others", pending, next)
	}

	fixture.clock.Move(time.Minute)

	if got := fixture.due(t, &strict); !slices.Equal(got, held) {
		t.Errorf("due = %v, want %v", got, held)
	}
}

func TestNotesAttempts(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	uid := fixture.add(t, "body")
	id := fixture.due(t, &target)[0]

	fixture.finish(t, id, store.Waiting, 0)

	delivery := assert.Must(fixture.Delivery(t.Context(), id))(t)
	assert.Equal(t, "delivery", delivery, store.Delivery{
		ID: id, TargetID: target.ID, UID: uid, Method: http.MethodPost, Path: samplePath, ReceivedAt: fixture.clock.Now(), Tries: 1, Attempt: 2,
		Head: delivery.Head, Body: []byte("body"),
	})

	fixture.finish(t, id, store.Failed, 0)

	_, err := fixture.Delivery(t.Context(), id)
	assert.Is(t, "a failed delivery", err, store.ErrNotFound)

	failed := fixture.list(t, &store.Filter{Show: store.ShowFailed})
	assert.Equal(t, "failed", uids(failed), []string{uid})
	assert.Equal(t, "failed", failed[0].Failed, 1)

	attempt := store.Attempt{StartedAt: fixture.clock.Now(), Status: 500, Error: "no", Answer: []byte("a")}
	states := assert.Must(fixture.Deliveries(t.Context(), failed[0].ID))(t)
	assert.Equal(t, "deliveries", states, []store.DeliveryState{{
		ID: id, Target: sampleTarget, TargetID: target.ID, Kind: store.Address, State: store.Failed,
		NextAt: fixture.clock.Now(), CreatedAt: fixture.clock.Now(), Attempts: []store.Attempt{attempt, attempt},
	}})
}

func TestReplaysChosenRequests(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	chosen := []string{fixture.add(t, "1"), fixture.add(t, "2"), fixture.add(t, "3")}

	for _, id := range fixture.due(t, &target)[:2] {
		fixture.finish(t, id, store.Failed, 0)
	}

	assert.Equal(t, "replayed", assert.Must(fixture.Replay(t.Context(), &store.Filter{UIDs: chosen}, 99, target.ID))(t), 3)
	assert.Equal(t, "due, one that waits is not sent twice", len(fixture.due(t, &target)), 3)
	assert.Equal(t, "still failed", len(fixture.list(t, &store.Filter{Show: store.ShowFailed})), 0)

	other := assert.Must(fixture.CreateInbox(t.Context(), "Other", signature.Scheme{}))(t)
	foreign := fixture.target(t, func(target *store.Target) { target.InboxID = other.ID })
	assert.Equal(t, "to a target of another inbox", assert.Must(fixture.Replay(t.Context(), &store.Filter{UIDs: chosen}, 99, foreign.ID))(t), 0)
	assert.Equal(t, "nothing chosen", assert.Must(fixture.Replay(t.Context(), &store.Filter{UIDs: []string{}}, 99, target.ID))(t), 0)
}

func TestReplaysWhatAFilterFinds(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	ctx := t.Context()

	for range 3 {
		fixture.add(t, "x")
	}

	for _, id := range fixture.due(t, &target) {
		fixture.finish(t, id, store.Failed, 0)
	}

	newest := assert.Must(fixture.Newest(ctx))(t)
	fixture.add(t, "4")

	filter := &store.Filter{Show: store.ShowFailed}
	assert.Equal(t, "count", assert.Must(fixture.Count(ctx, filter, newest))(t), 3)
	assert.Equal(t, "replayed", assert.Must(fixture.Replay(ctx, filter, newest, target.ID))(t), 3)

	other := assert.Must(fixture.CreateInbox(ctx, "Other", signature.Scheme{}))(t)
	foreign := fixture.target(t, func(target *store.Target) { target.InboxID = other.ID })
	assert.Equal(t, "replayed to a target of another inbox", assert.Must(fixture.Replay(ctx, &store.Filter{}, newest, foreign.ID))(t), 0)

	_, err := fixture.Replay(ctx, filter, newest, 99)
	assert.Is(t, "no target", err, store.ErrNotFound)
}

func TestReplaysMoreThanOneBatch(t *testing.T) {
	t.Parallel()

	fixture := open(t)

	var wait sync.WaitGroup

	for range 100 {
		wait.Go(func() {
			for range 21 {
				fixture.add(t, "x")
			}
		})
	}

	wait.Wait()

	target := fixture.target(t)
	newest := assert.Must(fixture.Newest(t.Context()))(t)

	if count := assert.Must(fixture.Replay(t.Context(), &store.Filter{}, newest, target.ID))(t); count != 2100 {
		t.Errorf("replayed %d, want 2100", count)
	}

	due, _, err := fixture.Due(t.Context(), &target, 5000)
	assert.OK(t, err)

	if len(due) != 2100 {
		t.Errorf("%d due, want 2100", len(due))
	}
}

func TestChangesTargets(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	target := fixture.target(t)
	fixture.add(t, "1")
	fixture.finish(t, fixture.due(t, &target)[0], store.Waiting, time.Hour)

	assert.OK(t, fixture.RetryNow(ctx, target.ID))
	assert.Equal(t, "due after a retry", len(fixture.due(t, &target)), 1)

	target.Name, target.Paused, target.Internal, target.PassPath, target.KeepOrder, target.SkipRepeats = "Changed", true, true, true, true, true
	assert.OK(t, fixture.UpdateTarget(ctx, &target))
	assert.Equal(t, "target", assert.Must(fixture.Target(ctx, target.ID))(t), target)
	assert.Equal(t, "active targets, one is paused", len(assert.Must(fixture.ActiveTargets(ctx))(t)), 0)
	assert.Equal(t, "states", assert.Must(fixture.Targets(ctx, fixture.inbox.ID))(t),
		[]store.TargetState{{Target: target, Waiting: 1, NextAt: fixture.clock.Now(), LastAt: fixture.clock.Now(), LastError: "no"}})

	assert.OK(t, fixture.SkipWaiting(ctx, target.ID))
	assert.Equal(t, "due after skipping", len(fixture.due(t, &target)), 0)
}

func TestDeletedTargetsKeepTheirHistory(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	target := fixture.target(t)
	uid := fixture.add(t, "2")
	assert.OK(t, fixture.DeleteTarget(ctx, target.ID))

	_, err := fixture.Target(ctx, target.ID)
	assert.Is(t, "a deleted target", err, store.ErrNotFound)
	assert.Is(t, "changing a deleted target", fixture.UpdateTarget(ctx, &target), store.ErrNotFound)

	request := assert.Must(fixture.Request(ctx, uid))(t)
	history := assert.Must(fixture.Deliveries(ctx, request.ID))(t)
	assert.Equal(t, "deliveries", len(history), 1)
	assert.True(t, "it was skipped and the target is gone", history[0].State == store.Skipped && history[0].TargetGone)
}

func TestFindsConnectionsByToken(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	target := fixture.target(t, func(target *store.Target) { target.Kind = store.Connection })
	token := assert.Must(fixture.NewToken(ctx, target.ID))(t)

	if got := assert.Must(fixture.TargetByToken(ctx, token))(t); got.ID != target.ID {
		t.Errorf("target = %d, want %d", got.ID, target.ID)
	}

	second := assert.Must(fixture.NewToken(ctx, target.ID))(t)

	for _, wrong := range []string{token, "", second[1:]} {
		if _, err := fixture.TargetByToken(ctx, wrong); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("token %q: %v, want %v", wrong, err, store.ErrNotFound)
		}
	}

	address := fixture.target(t)
	if _, err := fixture.NewToken(ctx, address.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a target with an address got a token: %v", err)
	}

	assert.OK(t, fixture.DeleteTarget(ctx, target.ID))

	if _, err := fixture.TargetByToken(ctx, second); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the token of a deleted target works: %v", err)
	}
}

func TestChangesInboxes(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	inbox := fixture.inbox
	inbox.Name = "Changed"
	inbox.Scheme = signature.Scheme{Provider: signature.Slack, Secrets: []string{"a", "b"}}
	assert.OK(t, fixture.UpdateInbox(ctx, &inbox))
	assert.Equal(t, "by key", assert.Must(fixture.InboxByKey(ctx, inbox.Key))(t), inbox)
	assert.Equal(t, "by number", assert.Must(fixture.Inbox(ctx, inbox.ID))(t), inbox)
}

func TestShowsTheStateOfInboxes(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	target := fixture.target(t)
	fixture.add(t, "1")
	fixture.finish(t, fixture.due(t, &target)[0], store.Failed, 0)
	fixture.add(t, "2", signed(signature.Wrong))
	fixture.clock.Move(time.Minute)
	fixture.add(t, "3")
	assert.OK(t, fixture.Refuse(ctx, fixture.inbox.ID, "too large", 2))
	assert.OK(t, fixture.Refuse(ctx, fixture.inbox.ID, "too large", 1))

	want := store.InboxState{
		Inbox: fixture.inbox, LastAt: fixture.clock.Now(), Waiting: 1, Failed: 1, Unsigned: 1,
		Refused: []store.Refusal{{Reason: "too large", Count: 3, LastAt: fixture.clock.Now()}},
	}
	assert.Equal(t, "states", assert.Must(fixture.Inboxes(ctx))(t), []store.InboxState{want})

	assert.OK(t, fixture.ForgetRefusals(ctx, fixture.inbox.ID))

	want.Refused = nil
	assert.Equal(t, "states", assert.Must(fixture.Inboxes(ctx))(t), []store.InboxState{want})
}

func TestDeletesInboxes(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	fixture.target(t)

	uid := fixture.add(t, "x")
	kept := assert.Must(fixture.CreateInbox(ctx, "Kept", signature.Scheme{}))(t)
	stays := fixture.add(t, "x", func(arrival *store.Arrival) { arrival.InboxID = kept.ID })

	assert.OK(t, fixture.DeleteInbox(ctx, fixture.inbox.ID))

	if _, err := fixture.InboxByKey(ctx, fixture.inbox.Key); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the address still works: %v", err)
	}

	if _, err := fixture.Add(&store.Arrival{InboxID: fixture.inbox.ID}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a deleted inbox takes requests: %v", err)
	}

	clean(t, fixture, time.Hour)

	if _, err := fixture.Request(ctx, uid); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the request of the deleted inbox is still there: %v", err)
	}

	assert.Must(fixture.Request(ctx, stays))(t)
}

func clean(t *testing.T, fixture *fixture, keep time.Duration) (undelivered int64) {
	t.Helper()

	for {
		cleaned := assert.Must(fixture.Clean(t.Context(), keep))(t)
		undelivered += cleaned.Undelivered

		if !cleaned.More {
			return undelivered
		}
	}
}

func TestRemovesWhatIsOld(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	payload := strings.Repeat("secret payload ", 1<<16)

	var last string
	for range 20 {
		last = fixture.add(t, payload, event("a"))
	}

	fixture.finish(t, fixture.due(t, &target)[0], store.Delivered, 0)

	before := assert.Must(fixture.Usage(t.Context()))(t).Used
	fixture.clock.Move(time.Hour)

	young := fixture.add(t, "young", event("a"))
	assert.Equal(t, "undelivered", clean(t, fixture, time.Minute), 19)

	assert.OK(t, fixture.Exec(t.Context(), "PRAGMA wal_checkpoint(TRUNCATE)"))

	if after := assert.Must(fixture.Usage(t.Context()))(t).Used; after > before/10 {
		t.Errorf("%d bytes used after cleaning, %d before", after, before)
	}

	info, err := os.Stat(filepath.Join(fixture.directory, "hookhold.db"))
	assert.OK(t, err)

	if info.Size() > before/10 {
		t.Errorf("the file has %d bytes after cleaning, %d before", info.Size(), before)
	}

	if _, err := fixture.Request(t.Context(), last); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an old request is still there: %v", err)
	}

	if request := assert.Must(fixture.Request(t.Context(), young))(t); request.Repeats != "" {
		t.Errorf("repeats = %q, want nothing after the first is gone", request.Repeats)
	}

	states := assert.Must(fixture.Inboxes(t.Context()))(t)
	if len(states[0].Refused) != 1 || states[0].Refused[0].Reason != "expired" || states[0].Refused[0].Count != 19 {
		t.Errorf("refused = %+v, want the 19 that never arrived", states[0].Refused)
	}
}

const day = 24 * time.Hour

func (f *fixture) reopen(t *testing.T) {
	t.Helper()
	assert.OK(t, f.Close())

	f.clock.mutex.Lock()
	f.clock.passed = 0
	f.clock.mutex.Unlock()

	f.Store = openAt(t, store.Options{Directory: f.directory, Now: f.clock.Now, Passed: f.clock.Passed})
}

func TestAClockThatJumpsAheadDeletesNothing(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	uid := fixture.add(t, "x")
	assert.Equal(t, "drift", assert.Must(fixture.KeepTime(t.Context()))(t), 0)

	fixture.clock.Set(31 * day)
	assert.Equal(t, "drift", assert.Must(fixture.KeepTime(t.Context()))(t), 31*day)
	clean(t, fixture, 30*day)
	assert.Must(fixture.Request(t.Context(), uid))(t)

	fixture.reopen(t)
	clean(t, fixture, 30*day)
	fixture.clock.Set(31 * day)
	fixture.reopen(t)
	clean(t, fixture, 30*day)
	assert.Must(fixture.Request(t.Context(), uid))(t)
	assert.Equal(t, "due", len(fixture.due(t, &target)), 1)

	for range 30 {
		fixture.clock.Move(day)
	}

	clean(t, fixture, 30*day)

	_, err := fixture.Request(t.Context(), uid)
	assert.Is(t, "after the time has really passed", err, store.ErrNotFound)
}

func TestTheAgeGoesOnAfterARestart(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	uid := fixture.add(t, "x")

	for range 3 {
		fixture.clock.Move(10 * time.Hour)
		assert.Must(fixture.KeepTime(t.Context()))(t)
		fixture.reopen(t)
	}

	clean(t, fixture, 31*time.Hour)
	assert.Must(fixture.Request(t.Context(), uid))(t)
	clean(t, fixture, 29*time.Hour)

	_, err := fixture.Request(t.Context(), uid)
	assert.Is(t, "after 30 hours in three runs", err, store.ErrNotFound)
}

func TestPlansAgainWhenTheClockGoesBack(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		notice func(*testing.T, *fixture)
	}{
		{"while it runs", func(t *testing.T, fixture *fixture) {
			t.Helper()
			assert.Equal(t, "drift", assert.Must(fixture.KeepTime(t.Context()))(t), -5*time.Hour)
		}},
		{"while it was stopped", func(t *testing.T, fixture *fixture) {
			t.Helper()
			fixture.reopen(t)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			fixture := open(t)
			target := fixture.target(t)
			fixture.add(t, "x")
			assert.Must(fixture.KeepTime(t.Context()))(t)
			fixture.finish(t, fixture.due(t, &target)[0], store.Waiting, time.Minute)
			fixture.clock.Set(-5 * time.Hour)
			test.notice(t, fixture)

			_, next, err := fixture.Due(t.Context(), &target, 1)
			assert.OK(t, err)
			assert.Equal(t, "next attempt", next.Sub(fixture.clock.Now()), time.Minute)
			fixture.clock.Move(time.Minute)
			assert.Equal(t, "due after a minute", len(fixture.due(t, &target)), 1)
		})
	}
}

func TestBadSignaturesDoNotFillTheStorage(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	opened := openAt(t, store.Options{Directory: directory, MaxStorage: 40 << 20})
	fixture := &fixture{Store: opened, clock: newClock(), directory: directory}
	fixture.inbox = assert.Must(opened.CreateInbox(t.Context(), "x", signature.Scheme{}))(t)

	refused := 0

	for range 28 {
		_, err := opened.Add(&store.Arrival{
			InboxID: fixture.inbox.ID, ReceivedAt: fixture.clock.Now(), Signature: signature.Wrong, Body: make([]byte, 900<<10),
		})
		if errors.Is(err, store.ErrUnsigned) {
			refused++
		} else {
			assert.OK(t, err)
		}
	}

	assert.Equal(t, "refused", refused, 26)

	// What was refused has not taken anything from the others either.

	for range 10 {
		fixture.add(t, strings.Repeat("x", 1<<20))
	}
}

func TestKnowsWhatTheInboxesHold(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	other := assert.Must(fixture.CreateInbox(t.Context(), "Other", signature.Scheme{}))(t)

	uids := make([]string, 0, 30)

	for _, result := range []signature.Result{signature.Valid, signature.Wrong, signature.Missing, signature.Unchecked, signature.Expired} {
		for _, inbox := range []int64{fixture.inbox.ID, other.ID} {
			for range 3 {
				uids = append(uids, fixture.add(t, "x", signed(result), event("\u00fc"), func(one *store.Arrival) { one.InboxID, one.Path = inbox, "/\u00fc" }))
			}
		}
	}

	held(t, fixture.Store)
	assert.Must(fixture.Delete(t.Context(), &store.Filter{UIDs: uids[4:20]}, 1000))(t)
	held(t, fixture.Store)

	assert.OK(t, fixture.DeleteInbox(t.Context(), other.ID))
	fixture.clock.Move(day)
	clean(t, fixture, 2*day)
	held(t, fixture.Store)
}

// Everything of a request takes room, not only its body.
func TestCountsTheWholeRequest(t *testing.T) {
	t.Parallel()

	const long = 60 << 10

	opened := openAt(t, store.Options{Directory: t.TempDir(), MaxStorage: 40 << 20})
	inbox := assert.Must(opened.CreateInbox(t.Context(), "x", signature.Scheme{}))(t)
	text := strings.Repeat("x", long)

	for name, one := range map[string]store.Arrival{"path": {Path: text}, "head": {Head: []byte(text)}, "event": {Event: text}, "method": {Method: text}} {
		one.InboxID, one.Signature = inbox.ID, signature.Wrong
		stored := 0

		for range 60 {
			_, err := opened.Add(&one)
			if err == nil {
				stored++
			} else {
				assert.Is(t, name, err, store.ErrUnsigned)
			}
		}

		assert.True(t, fmt.Sprintf("%s: %d fill 2 MB", name, stored), stored > 20 && stored <= (2<<20)/long)

		newest := assert.Must(opened.Newest(t.Context()))(t)
		assert.Must(opened.Delete(t.Context(), &store.Filter{}, newest))(t)
	}
}

// An inbox that checks nothing stores what anybody sends, so it gets a part, and leaves room for what is signed.
func TestStrangersGetAPartOfTheStorage(t *testing.T) {
	t.Parallel()

	opened := openAt(t, store.Options{Directory: t.TempDir(), MaxStorage: 40 << 20})
	add := func(inbox int64, result signature.Result) (stored int) {
		for range 40 {
			_, err := opened.Add(&store.Arrival{InboxID: inbox, Signature: result, Body: make([]byte, 1<<20)})
			if err == nil {
				stored++

				continue
			}

			if result == signature.Unchecked {
				assert.Is(t, "refused", err, store.ErrPart)

				break
			}

			assert.Is(t, "refused", err, store.ErrFull)
		}

		return stored
	}

	inboxes := make([]int64, 0, 3)
	for range 3 {
		inboxes = append(inboxes, assert.Must(opened.CreateInbox(t.Context(), "x", signature.Scheme{}))(t).ID)
	}

	assert.Equal(t, "the first gets a half", add(inboxes[0], signature.Unchecked), 19)
	assert.Equal(t, "the second gets what makes three quarters", add(inboxes[1], signature.Unchecked), 10)

	signed := add(inboxes[2], signature.Valid)
	assert.True(t, fmt.Sprintf("signed ones get the rest: %d", signed), signed >= 8 && signed <= 10)
}

// The server was killed before it noted that its clock was wrong, or before it noted any time at all.
func TestPlansAgainWhatIsImpossiblyFarAway(t *testing.T) {
	t.Parallel()

	t.Run("later", func(t *testing.T) {
		t.Parallel()
		plansAgain(t, func(fixture *fixture) { assert.Must(fixture.KeepTime(t.Context()))(t) })
	})
	t.Run("in the first minute", func(t *testing.T) {
		t.Parallel()
		plansAgain(t, func(*fixture) {})
	})
}

func plansAgain(t *testing.T, before func(*fixture)) {
	t.Helper()

	fixture := open(t)
	target := fixture.target(t)
	fixture.add(t, "late")
	fixture.add(t, "in time")
	before(fixture)

	due := fixture.due(t, &target)
	fixture.finish(t, due[1], store.Waiting, 12*time.Hour)
	fixture.clock.Set(10 * 365 * 24 * time.Hour)
	fixture.finish(t, due[0], store.Waiting, time.Hour)
	fixture.clock.Set(-10 * 365 * 24 * time.Hour)

	assert.OK(t, fixture.Close())
	fixture.Store = openAt(t, store.Options{Directory: fixture.directory, Now: fixture.clock.Now, Passed: fixture.clock.Passed})

	assert.Equal(t, "the late one is due", fixture.due(t, &target), due[:1])

	_, next, err := fixture.Due(t.Context(), &target, 2)
	assert.OK(t, err)
	assert.Equal(t, "the other one keeps its time", next.Sub(fixture.clock.Now()), 12*time.Hour)
}

func TestLimitsTheNumberOfBadSignatures(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	fixture.addAtOnce(t, 1000, signed(signature.Missing))

	_, err := fixture.Add(&store.Arrival{InboxID: fixture.inbox.ID, Signature: signature.Wrong})
	assert.Is(t, "one more", err, store.ErrUnsigned)
	fixture.add(t, "x")
}

func (f *fixture) addAtOnce(t *testing.T, count int, change ...func(*store.Arrival)) {
	t.Helper()

	var wait sync.WaitGroup

	for range 100 {
		wait.Go(func() {
			for range count / 100 {
				f.add(t, "x", change...)
			}
		})
	}

	wait.Wait()
}

func TestNeverGoesOverTheLimit(t *testing.T) {
	t.Parallel()

	const limit = 20 << 20

	opened := openAt(t, store.Options{Directory: t.TempDir(), MaxStorage: limit})
	inbox := assert.Must(opened.CreateInbox(t.Context(), "x", signature.Scheme{}))(t)

	var wait sync.WaitGroup

	for range 28 {
		wait.Go(func() {
			_, err := opened.Add(&store.Arrival{InboxID: inbox.ID, Signature: signature.Valid, Body: make([]byte, 4<<20)})
			assert.True(t, "it is stored or refused because the storage is full", err == nil || errors.Is(err, store.ErrFull))
		})
	}

	wait.Wait()

	used := assert.Must(opened.Usage(t.Context()))(t).Used
	assert.True(t, fmt.Sprintf("%d bytes are within the limit and use most of it", used), used <= limit && used > limit/2)

	_, err := opened.Add(&store.Arrival{InboxID: inbox.ID, Signature: signature.Valid, Body: []byte("small")})
	assert.Is(t, "a small one still fits", err, nil)
}

func TestDeletesWhatTheOwnerChooses(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	fixture.target(t)

	first, second := fixture.add(t, "1"), fixture.add(t, "2")
	kept := fixture.add(t, "3")

	assert.Equal(t, "deleted", assert.Must(fixture.Delete(ctx, &store.Filter{UIDs: []string{first, second, "unknown"}}, 99))(t), 2)
	assert.Equal(t, "left", uids(fixture.list(t, &store.Filter{})), []string{kept})

	fixture.addAtOnce(t, 500, signed(signature.Wrong))
	newest := assert.Must(fixture.Newest(ctx))(t)
	late := fixture.add(t, "late", signed(signature.Wrong))

	assert.Equal(t, "deleted", assert.Must(fixture.Delete(ctx, &store.Filter{Show: store.ShowUnsigned}, newest))(t), 500)
	assert.Equal(t, "left", uids(fixture.list(t, &store.Filter{})), []string{late, kept})
	assert.Equal(t, "counted as lost", len(assert.Must(fixture.Inboxes(ctx))(t)[0].Refused), 0)
}

func TestReplaysOnlyWhatFailedThere(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	good, bad := fixture.target(t), fixture.target(t)
	uid := fixture.add(t, "x")
	fixture.finish(t, fixture.due(t, &good)[0], store.Delivered, 0)
	fixture.finish(t, fixture.due(t, &bad)[0], store.Failed, 0)
	fixture.add(t, "forged", signed(signature.Wrong))

	newest := assert.Must(fixture.Newest(ctx))(t)

	for target, want := range map[int64]int{good.ID: 0, bad.ID: 1} {
		filter := &store.Filter{Show: store.ShowFailed, TargetID: target}
		assert.Equal(t, "count", assert.Must(fixture.Count(ctx, filter, newest))(t), want)
		assert.Equal(t, "replayed", assert.Must(fixture.Replay(ctx, filter, newest, target))(t), want)
	}

	assert.Equal(t, "at the good one", len(fixture.due(t, &good)), 0)
	assert.Equal(t, "with a good signature", assert.Must(fixture.Replay(ctx, &store.Filter{Signed: true}, newest, good.ID))(t), 1)
	assert.Equal(t, "what waits now", uids(fixture.list(t, &store.Filter{Show: store.ShowWaiting, TargetID: good.ID})), []string{uid})
}

func (f *fixture) valid(t *testing.T, secret string) bool {
	t.Helper()

	return assert.Must(f.UseSession(t.Context(), secret))(t)
}

func TestTellsSessionsApart(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	first := assert.Must(fixture.NewSession(t.Context()))(t)
	second := assert.Must(fixture.NewSession(t.Context()))(t)

	assert.True(t, "both are valid", fixture.valid(t, first) && fixture.valid(t, second))
	assert.True(t, "nothing else is valid", !fixture.valid(t, "") && !fixture.valid(t, first[1:]))
	assert.OK(t, fixture.EndSession(t.Context(), first))
	assert.True(t, "only the first ended", !fixture.valid(t, first) && fixture.valid(t, second))
}

func TestSessionsEnd(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	used := assert.Must(fixture.NewSession(t.Context()))(t)

	for range 5 {
		fixture.clock.Move(6 * day)
		assert.True(t, "a session that is used lasts 30 days", fixture.valid(t, used))
	}

	fixture.clock.Move(time.Hour)
	assert.True(t, "a session ends after 30 days", !fixture.valid(t, used))

	idle := assert.Must(fixture.NewSession(t.Context()))(t)
	fixture.clock.Move(7*day + time.Second)
	assert.True(t, "a session ends after a week without use", !fixture.valid(t, idle))
}

func TestNewPasswordEndsSessions(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	ctx := t.Context()
	assert.Equal(t, "password", assert.Must(fixture.Password(ctx))(t), "")
	assert.OK(t, fixture.SetPassword(ctx, "one"))

	session := assert.Must(fixture.NewSession(ctx))(t)
	assert.OK(t, fixture.SetPassword(ctx, "two"))
	assert.Equal(t, "password", assert.Must(fixture.Password(ctx))(t), "two")
	assert.True(t, "the session ended", !fixture.valid(t, session))
}

func TestRunsOnlyOnce(t *testing.T) {
	t.Parallel()

	fixture := open(t)

	if _, err := store.Open(t.Context(), store.Options{Directory: fixture.directory}); !errors.Is(err, store.ErrInUse) {
		t.Errorf("error = %v, want %v", err, store.ErrInUse)
	}

	beside := openAt(t, store.Options{Directory: fixture.directory, Beside: true})
	assert.OK(t, beside.Ready(t.Context()))

	if inbox := assert.Must(beside.Inbox(t.Context(), fixture.inbox.ID))(t); inbox.Name != "Shop" {
		t.Errorf("inbox = %+v", inbox)
	}
}

func TestBacksUpWhileRunning(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	uid := fixture.add(t, "x")
	copied := t.TempDir()
	path := filepath.Join(copied, "hookhold.db")
	assert.OK(t, fixture.Backup(t.Context(), path))

	if err := fixture.Backup(t.Context(), path); !errors.Is(err, store.ErrExists) {
		t.Errorf("error = %v, want %v", err, store.ErrExists)
	}

	onlyOwner(t, path)
	assert.Must(openAt(t, store.Options{Directory: copied}).Request(t.Context(), uid))(t)
}

type closedWriter struct{ before func() }

func (c closedWriter) Write([]byte) (int, error) {
	c.before()

	return 0, io.ErrClosedPipe
}

func TestLeavesNoCopyOfABackupBehind(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	fixture.add(t, "x")

	copies := func() []string {
		return assert.Must(filepath.Glob(filepath.Join(fixture.directory, "unfinished-*")))(t)
	}
	left := filepath.Join(fixture.directory, "unfinished-"+strings.Repeat("a", 26)+".db")
	own := filepath.Join(fixture.directory, "unfinished-mine.db")

	for _, path := range []string{left, left + ".part", own} {
		assert.OK(t, os.WriteFile(path, []byte("x"), 0o600))
	}

	during := closedWriter{func() {
		assert.Equal(t, "the copy and the file of the owner", len(copies()), 2)

		// A server that starts now leaves the copy alone, because it is in use.
		var whole bytes.Buffer

		assert.OK(t, fixture.StreamBackup(t.Context(), &whole))
		assert.True(t, "another backup at the same time is complete", whole.Len() > 0)
		assert.Equal(t, "the first copy is still there", len(copies()), 2)
	}}
	assert.Is(t, "the reader went away", fixture.StreamBackup(t.Context(), during), io.ErrClosedPipe)
	assert.Equal(t, "after a backup", copies(), []string{own})

	assert.OK(t, os.WriteFile(left, []byte("x"), 0o600))
	fixture.reopen(t)
	assert.Equal(t, "after a start", copies(), []string{own})

	assert.OK(t, os.WriteFile(left, []byte("x"), 0o600))
	clean(t, fixture, day)
	assert.Equal(t, "while it runs", copies(), []string{own})

	// A reader that takes nothing does not keep the program from ending.
	ctx, cancel := context.WithCancel(t.Context())
	reader, writer := io.Pipe()

	go func() {
		assert.Must(reader.Read(make([]byte, 1)))(t)
		cancel()
	}()

	assert.Is(t, "stopped", fixture.StreamBackup(ctx, writer), context.Canceled)
	assert.Close(t, reader)
	assert.Equal(t, "after a stop", copies(), []string{own})
}

func onlyOwner(t *testing.T, path string) {
	t.Helper()

	info, err := os.Stat(path)
	assert.OK(t, err)

	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Errorf("%s has mode %v", filepath.Base(path), info.Mode())
	}
}

func TestOnlyTheOwnerCanRead(t *testing.T) {
	t.Parallel()

	directory := filepath.Join(t.TempDir(), "a", "b")
	opened := openAt(t, store.Options{Directory: directory})
	assert.Must(opened.CreateInbox(t.Context(), "x", signature.Scheme{}))(t)
	onlyOwner(t, directory)

	entries, err := os.ReadDir(directory)
	assert.OK(t, err)

	if len(entries) < 3 {
		t.Errorf("%d files, want the database, its journal and the lock", len(entries))
	}

	for _, entry := range entries {
		onlyOwner(t, filepath.Join(directory, entry.Name()))
	}
}

const step = "ALTER TABLE inboxes ADD COLUMN extra TEXT NOT NULL DEFAULT 'new'"

func TestFailedMigrationKeepsTheData(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	uid := fixture.add(t, "x")
	assert.OK(t, fixture.Close())

	options := store.Options{Directory: fixture.directory}

	broken, err := store.OpenWith(t.Context(), options, step, "nonsense")
	assert.True(t, "the message names the copy", err != nil && strings.Contains(err.Error(), "hookhold-format-2.db"))
	assert.OK(t, broken.Close())
	assert.Must(openAt(t, options).Request(t.Context(), uid))(t)
}

func TestMigratesAndRefusesTheOlderProgram(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	uid := fixture.add(t, "x")
	assert.OK(t, fixture.Close())

	options := store.Options{Directory: fixture.directory}
	next := assert.Must(store.OpenWith(t.Context(), options, step))(t)
	assert.Must(next.Request(t.Context(), uid))(t)
	assert.OK(t, next.Exec(t.Context(), "UPDATE inboxes SET extra = 'x'"))
	assert.OK(t, next.Close())

	files := os.DirFS(fixture.directory)
	before := assert.Must(fs.ReadFile(files, "hookhold.db"))(t)

	_, err := store.Open(t.Context(), options)
	assert.Is(t, "a newer database", err, store.ErrNewer)
	assert.True(t, "a newer database is not changed", bytes.Equal(before, assert.Must(fs.ReadFile(files, "hookhold.db"))(t)))

	older := t.TempDir()
	copied := assert.Must(fs.ReadFile(files, "hookhold-format-2.db"))(t)
	assert.OK(t, os.WriteFile(filepath.Join(older, "hookhold.db"), copied, 0o600))
	assert.Must(openAt(t, store.Options{Directory: older}).Request(t.Context(), uid))(t)
}

func TestRefusesOtherFiles(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		make func(*testing.T, string)
	}{
		{"text", func(t *testing.T, directory string) {
			t.Helper()
			assert.OK(t, os.WriteFile(filepath.Join(directory, "hookhold.db"), []byte(strings.Repeat("text ", 1000)), 0o600))
		}},
		{"another database", func(t *testing.T, directory string) {
			t.Helper()

			opened, err := store.Open(t.Context(), store.Options{Directory: directory})
			assert.OK(t, err)
			assert.OK(t, opened.Exec(t.Context(), "PRAGMA application_id = 7"))
			assert.OK(t, opened.Close())
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			directory := t.TempDir()
			test.make(t, directory)

			if _, err := store.Open(t.Context(), store.Options{Directory: directory}); !errors.Is(err, store.ErrForeign) {
				t.Errorf("error = %v, want %v", err, store.ErrForeign)
			}
		})
	}
}

func TestSaysWhenTheDirectoryCannotBeUsed(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file")
	assert.OK(t, os.WriteFile(file, nil, 0o600))

	if _, err := store.Open(t.Context(), store.Options{Directory: filepath.Join(file, "data")}); err == nil {
		t.Error("a directory below a file was opened")
	}
}

func TestEveryCallSaysWhenTheDatabaseIsGone(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	target := fixture.target(t)
	ctx := t.Context()
	assert.OK(t, fixture.Close())

	for name, err := range map[string]error{
		"Ready":          fixture.Ready(ctx),
		"Usage":          only(fixture.Usage(ctx)),
		"Backup":         fixture.Backup(ctx, filepath.Join(t.TempDir(), "x")),
		"CreateInbox":    only(fixture.CreateInbox(ctx, "x", signature.Scheme{})),
		"UpdateInbox":    fixture.UpdateInbox(ctx, &fixture.inbox),
		"DeleteInbox":    fixture.DeleteInbox(ctx, 1),
		"InboxByKey":     only(fixture.InboxByKey(ctx, "x")),
		"Inboxes":        only(fixture.Inboxes(ctx)),
		"Refuse":         fixture.Refuse(ctx, 1, "x", 1),
		"ForgetRefusals": fixture.ForgetRefusals(ctx, 1),
		"CreateTarget":   only(fixture.CreateTarget(ctx, &target)),
		"UpdateTarget":   fixture.UpdateTarget(ctx, &target),
		"DeleteTarget":   fixture.DeleteTarget(ctx, 1),
		"Target":         only(fixture.Target(ctx, 1)),
		"TargetByToken":  only(fixture.TargetByToken(ctx, "x")),
		"NewToken":       only(fixture.NewToken(ctx, 1)),
		"Targets":        only(fixture.Targets(ctx, 1)),
		"ActiveTargets":  only(fixture.ActiveTargets(ctx)),
		"List":           only(fixture.List(ctx, &store.Filter{}, 0, 1)),
		"search":         only(fixture.List(ctx, &store.Filter{Text: "x"}, 9, 1)),
		"Request":        only(fixture.Request(ctx, "x")),
		"Content":        only(fixture.Content(ctx, 1)),
		"Newest":         only(fixture.Newest(ctx)),
		"Due":            last(fixture.Due(ctx, &target, 1)),
		"Delivery":       only(fixture.Delivery(ctx, 1)),
		"Finish":         fixture.Finish(ctx, 1, &store.Attempt{}, store.Outcome{}),
		"RetryNow":       fixture.RetryNow(ctx, 1),
		"SkipWaiting":    fixture.SkipWaiting(ctx, 1),
		"Replay":         only(fixture.Replay(ctx, &store.Filter{}, 1, 1)),
		"Count":          only(fixture.Count(ctx, &store.Filter{}, 1)),
		"Deliveries":     only(fixture.Deliveries(ctx, 1)),
		"Clean":          only(fixture.Clean(ctx, time.Hour)),
		"KeepTime":       only(fixture.KeepTime(ctx)),
		"Delete":         only(fixture.Delete(ctx, &store.Filter{}, 1)),
		"Password":       only(fixture.Password(ctx)),
		"SetPassword":    fixture.SetPassword(ctx, "x"),
		"NewSession":     only(fixture.NewSession(ctx)),
		"UseSession":     only(fixture.UseSession(ctx, "x")),
		"EndSession":     fixture.EndSession(ctx, "x"),
	} {
		assert.True(t, name+" fails", err != nil && !errors.Is(err, store.ErrNotFound))
	}
}

// Nothing but a cut of the power would show that one of these is missing.
func TestFlushesTheDiskBeforeItAnswers(t *testing.T) {
	t.Parallel()

	fixture := open(t)
	assert.OK(t, fixture.Close())

	reopened := openAt(t, store.Options{Directory: fixture.directory})

	for name, want := range map[string]string{
		"journal_mode": "wal", "synchronous": "2", "fullfsync": "1", "checkpoint_fullfsync": "1", "foreign_keys": "1", "auto_vacuum": "2", "secure_delete": "2",
	} {
		assert.Equal(t, name, assert.Must(reopened.Pragma(t.Context(), name))(t), want)
	}
}

// Every format that was ever released has a file in testdata. HOOKHOLD_WRITE_FORMAT=1 writes the one of the present format.
func TestOpensEveryFormat(t *testing.T) {
	t.Parallel()

	const present = "testdata/format-2.db"

	if os.Getenv("HOOKHOLD_WRITE_FORMAT") != "" {
		writeFormat(t, present)
	}

	for _, file := range assert.Must(filepath.Glob("testdata/format-*.db"))(t) {
		directory := t.TempDir()
		content := assert.Must(os.ReadFile(filepath.Clean(file)))(t)
		assert.OK(t, os.WriteFile(filepath.Join(directory, "hookhold.db"), content, 0o600))

		for range 2 {
			opened := openAt(t, store.Options{Directory: directory})
			inbox := assert.Must(opened.InboxByKey(t.Context(), "example-inbox"))(t)
			assert.Equal(t, "scheme", inbox.Scheme, signature.Scheme{Provider: signature.Stripe, Secrets: []string{"example"}})

			request := assert.Must(opened.Request(t.Context(), "example-request"))(t)
			assert.Equal(t, "content", assert.Must(opened.Content(t.Context(), request.ID))(t), store.Content{Head: []byte("POST / HTTP/1.1\r\n\r\n"), Body: []byte("example body")})

			deliveries := assert.Must(opened.Deliveries(t.Context(), request.ID))(t)
			assert.True(t, "the delivery failed once and still waits",
				len(deliveries) == 1 && deliveries[0].State == store.Waiting && len(deliveries[0].Attempts) == 1 && deliveries[0].Target == sampleTarget)
			assert.Equal(t, "password", assert.Must(opened.Password(t.Context()))(t), "example")
			held(t, opened)
			assert.OK(t, opened.Close())
		}
	}
}

func held(t *testing.T, opened *store.Store) {
	t.Helper()

	noted, found, err := opened.Held(t.Context())
	assert.OK(t, err)
	assert.Equal(t, "what the inboxes hold", noted, found)
}

func writeFormat(t *testing.T, path string) {
	t.Helper()

	fixture := open(t)
	ctx := t.Context()
	fixture.inbox.Scheme.Secrets = []string{"example"}
	assert.OK(t, fixture.UpdateInbox(ctx, &fixture.inbox))

	target := fixture.target(t)
	fixture.add(t, "example body", event("example"), func(arrival *store.Arrival) { arrival.Head = []byte("POST / HTTP/1.1\r\n\r\n") })
	fixture.finish(t, fixture.due(t, &target)[0], store.Waiting, time.Hour)
	assert.OK(t, fixture.SetPassword(ctx, "example"))
	assert.OK(t, fixture.Exec(ctx, "UPDATE inboxes SET key = 'example-inbox'; UPDATE requests SET uid = 'example-request'"))
	assert.OK(t, os.MkdirAll(filepath.Dir(path), 0o750))
	assert.OK(t, os.RemoveAll(path))
	assert.OK(t, fixture.Backup(ctx, path))
}

func only[T any](_ T, err error) error { return err }

func last[A, B any](_ A, _ B, err error) error { return err }
