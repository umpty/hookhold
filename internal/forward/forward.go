// Package forward sends stored webhooks to the targets that have an address.
package forward

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/umpty/hookhold/internal/guard"
	"github.com/umpty/hookhold/internal/store"
)

const (
	atOnce         = 4
	bodyMemory     = 128 << 20
	inboxMemory    = bodyMemory / 2
	attemptTime    = 30 * time.Second
	stopTime       = 5 * time.Second
	noteEvery      = time.Second
	recheck        = time.Minute
	afterTrouble   = time.Second
	answerBytes    = 4 << 10
	answerHeader   = 64 << 10
	idleTime       = 30 * time.Second
	idlePerHost    = atOnce
	handshakeTime  = 10 * time.Second
	continuingTime = time.Second
)

// Forwarder calls targets.
type Forwarder struct {
	store   *store.Store
	log     *slog.Logger
	now     func() time.Time
	memory  *semaphore.Weighted
	clients map[bool]*Client

	mutex sync.Mutex
	// inboxes holds the part of the memory that each inbox may use, so that a slow target does not hold up the others.
	inboxes map[int64]*semaphore.Weighted
}

// New makes a forwarder.
func New(storage *store.Store, log *slog.Logger, now func() time.Time) *Forwarder {
	return &Forwarder{
		store: storage, log: log, now: now, memory: semaphore.NewWeighted(bodyMemory), inboxes: map[int64]*semaphore.Weighted{},
		clients: map[bool]*Client{false: NewClient(guard.Dialer(guard.Public)), true: NewClient(guard.Dialer(guard.Internal))},
	}
}

// Client calls targets. It reports what a target says, redirects included, and does nothing beyond that.
type Client struct {
	// lasting keeps connections for the next webhook.
	lasting *http.Client
	// fresh makes a connection for every call. The transport sends a request without a body again by itself
	// when a connection that it used before breaks, and there is no other way to stop that.
	fresh *http.Client
}

// NewClient makes a client that connects with the dialer.
func NewClient(dialer *net.Dialer) *Client {
	fresh := transport(dialer)
	fresh.DisableKeepAlives = true

	return &Client{lasting: plain(transport(dialer)), fresh: plain(fresh)}
}

func (c *Client) do(request *http.Request) (*http.Response, error) {
	if request.Body == nil || request.Body == http.NoBody {
		return c.fresh.Do(request) //nolint:wrapcheck // Reason looks into it
	}

	return c.lasting.Do(request) //nolint:wrapcheck // Reason looks into it
}

func plain(transport *http.Transport) *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     transport,
	}
}

func transport(dialer *net.Dialer) *http.Transport {
	return &http.Transport{
		// A proxy from the environment would connect in our place, and nobody would check where to.
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		DisableCompression:     true,
		MaxIdleConnsPerHost:    idlePerHost,
		IdleConnTimeout:        idleTime,
		TLSHandshakeTimeout:    handshakeTime,
		ExpectContinueTimeout:  continuingTime,
		MaxResponseHeaderBytes: answerHeader,
	}
}

// Run works until the context ends. What is on its way then gets a few seconds to arrive.
func (f *Forwarder) Run(ctx context.Context) {
	var workers sync.WaitGroup

	defer workers.Wait()

	known := map[int64]bool{}

	for {
		queued := f.store.Queued.Next()

		targets, err := f.store.ActiveTargets(ctx)
		if err != nil && ctx.Err() == nil {
			f.log.Error("targets are not read", "error", err)
		}

		for index := range targets {
			id := targets[index].ID
			if !known[id] {
				known[id] = true

				workers.Go(func() { f.work(ctx, id) })
			}
		}

		if !sleep(ctx, recheck, queued) {
			return
		}
	}
}

// sleep waits for a time or for one of the signals. It returns false when the context ends first.
func sleep(ctx context.Context, duration time.Duration, signal <-chan struct{}) bool {
	timer := time.NewTimer(max(duration, 0))
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-signal:
	case <-ctx.Done():
		return false
	}

	return ctx.Err() == nil
}

// line is the queue of one target. Only its worker changes it.
type line struct {
	id      int64
	running map[int64]bool
	ended   chan int64
	calls   sync.WaitGroup
}

// work looks after one target until it is deleted.
func (f *Forwarder) work(ctx context.Context, id int64) {
	line := &line{id: id, running: map[int64]bool{}, ended: make(chan int64)}
	calling, cut := context.WithCancel(context.WithoutCancel(ctx))

	defer cut()
	defer func() { f.finish(line, cut) }()

	for {
		queued := f.store.Queued.Next()

		next, err := f.startDue(ctx, calling, line)

		switch {
		case errors.Is(err, store.ErrNotFound):
			return
		case err != nil && ctx.Err() == nil:
			f.log.Error("the queue is not read", "target", id, "error", err)

			next = f.now().Add(afterTrouble)
		}

		wait := recheck
		if !next.IsZero() {
			wait = min(wait, next.Sub(f.now()))
		}

		timer := time.NewTimer(max(wait, 0))

		select {
		case <-ctx.Done():
			timer.Stop()

			return
		case ended := <-line.ended:
			delete(line.running, ended)
		case <-queued:
		case <-timer.C:
		}

		timer.Stop()
	}
}

// finish waits for the calls that are under way, and cuts them when they take too long.
func (*Forwarder) finish(line *line, cut context.CancelFunc) {
	timer := time.AfterFunc(stopTime, cut)
	defer timer.Stop()

	done := make(chan struct{})

	go func() {
		line.calls.Wait()
		close(done)
	}()

	for {
		select {
		case <-line.ended:
		case <-done:
			return
		}
	}
}

// startDue starts what is due and returns when the next one is.
func (f *Forwarder) startDue(ctx, calling context.Context, line *line) (time.Time, error) {
	target, err := f.store.Target(ctx, line.id)
	if err != nil || target.Paused {
		return time.Time{}, err //nolint:wrapcheck // the storage says what it was doing
	}

	limit := atOnce
	if target.KeepOrder {
		limit = 1
	}

	if len(line.running) >= limit {
		return time.Time{}, nil
	}

	due, next, err := f.store.Due(ctx, &target, atOnce+len(line.running))

	for _, one := range due {
		if len(line.running) >= limit {
			return time.Time{}, nil
		}

		if line.running[one.ID] {
			continue
		}

		line.running[one.ID] = true

		line.calls.Go(func() {
			f.deliver(calling, &target, one)
			line.ended <- one.ID
		})
	}

	return next, err //nolint:wrapcheck // the storage says what it was doing
}

func (f *Forwarder) part(inbox int64) *semaphore.Weighted {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	found, known := f.inboxes[inbox]
	if !known {
		found = semaphore.NewWeighted(inboxMemory)
		f.inboxes[inbox] = found
	}

	return found
}

func (f *Forwarder) deliver(ctx context.Context, target *store.Target, pending store.Pending) {
	weight := min(pending.Size, inboxMemory)

	for _, memory := range []*semaphore.Weighted{f.part(target.InboxID), f.memory} {
		if err := memory.Acquire(ctx, weight); err != nil {
			return
		}

		defer memory.Release(weight) //nolint:revive // there are two of them, and both are needed until the end
	}

	delivery, err := f.store.Delivery(ctx, pending.ID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			f.log.Error("a webhook is not read", "target", target.ID, "error", err)
		}

		return
	}

	attempt, after := Send(ctx, f.clients[target.Internal], target, &delivery)

	if ctx.Err() != nil && attempt.Error != "" {
		// The server stops. The webhook still waits and is sent again after the next start.
		return
	}

	f.note(ctx, target, &delivery, attempt, after)
}

// note writes the result down, and does not give up. The webhook would be sent again and again otherwise.
func (f *Forwarder) note(ctx context.Context, target *store.Target, delivery *store.Delivery, attempt *store.Attempt, after time.Duration) {
	outcome := Plan(f.now(), delivery.Tries, attempt, after, rand.Float64()) //nolint:gosec // it only spreads the load
	if outcome.State == store.Failed {
		f.log.Warn("a webhook was given up", "target", target.ID, "request", delivery.UID, "reason", attempt.Error)
	}

	for {
		err := f.store.Finish(context.WithoutCancel(ctx), delivery.ID, attempt, outcome)
		if err == nil {
			return
		}

		f.log.Error("the result of an attempt is not written down", "target", target.ID, "request", delivery.UID, "error", err)

		if !sleep(ctx, noteEvery, nil) {
			return
		}
	}
}

// Send calls a target once and returns what happened, and how long the target wants to be left alone.
func Send(ctx context.Context, client *Client, target *store.Target, delivery *store.Delivery) (*store.Attempt, time.Duration) {
	started := time.Now()
	attempt := &store.Attempt{StartedAt: started}

	ctx, cancel := context.WithTimeout(ctx, attemptTime)
	defer cancel()

	request, err := build(ctx, target, delivery)
	if err != nil {
		attempt.Error = err.Error()

		return attempt, 0
	}

	response, err := client.do(request)
	attempt.Duration = time.Since(started)

	if err != nil {
		attempt.Error = Reason(err)

		return attempt, 0
	}

	attempt.Status = response.StatusCode
	attempt.Error = Judge(response.StatusCode)

	// A target that took the webhook has it, also when its answer breaks off.
	attempt.Answer, err = io.ReadAll(io.LimitReader(response.Body, answerBytes))
	if err = errors.Join(err, response.Body.Close()); err != nil && len(attempt.Answer) == 0 {
		attempt.Answer = []byte("(the answer broke off)")
	}

	return attempt, retryAfter(response.Header, started)
}

// Reason says why a call failed, without the address, because that can hold a secret.
func Reason(err error) string {
	if outer, ok := errors.AsType[*url.Error](err); ok {
		err = outer.Err
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "no answer in time"
	}

	if inner, ok := errors.AsType[*net.OpError](err); ok && (errors.Is(err, guard.ErrInternal) || errors.Is(err, guard.ErrNever)) {
		return inner.Err.Error()
	}

	return err.Error()
}
