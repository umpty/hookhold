package link

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/umpty/hookhold/internal/forward"
	"github.com/umpty/hookhold/internal/store"
)

const (
	atOnce     = 4
	checkEvery = 5 * time.Second
	writeTime  = 2 * time.Minute
	seenFor    = waitTime + checkEvery
	lost       = "the connection was lost before the program answered"
	longError  = 500
)

// Hub is the end of the connection in the server.
type Hub struct {
	store *store.Store
	log   *slog.Logger
	now   func() time.Time
	stop  chan struct{}

	mutex  sync.Mutex
	leases map[int64]lease
	seen   map[int64]time.Time
	paths  map[string]func(http.ResponseWriter, *http.Request, *store.Target)
}

type lease struct {
	target int64
	tries  int
	since  time.Time
	until  time.Time
}

// NewHub makes a hub.
func NewHub(storage *store.Store, log *slog.Logger, now func() time.Time) *Hub {
	hub := &Hub{
		store: storage, log: log, now: now, stop: make(chan struct{}), leases: map[int64]lease{}, seen: map[int64]time.Time{},
	}
	hub.paths = map[string]func(http.ResponseWriter, *http.Request, *store.Target){
		NextPath: hub.next, resultPath: hub.result, skipPath: hub.skip,
	}

	return hub
}

// Stop ends the requests that wait for a webhook.
func (h *Hub) Stop() { close(h.stop) }

// Connected tells whether a program asks for the webhooks of a target.
func (h *Hub) Connected(target int64) bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	at, found := h.seen[target]

	return found && h.now().Sub(at) < seenFor
}

// Run plans the webhooks again whose client did not report. It works until the context ends.
func (h *Hub) Run(ctx context.Context) {
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			h.expire(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (h *Hub) expire(ctx context.Context) {
	now := h.now()

	h.mutex.Lock()
	late := map[int64]lease{}

	for id, lease := range h.leases {
		if now.After(lease.until) {
			late[id] = lease
		}
	}
	h.mutex.Unlock()

	for id, lease := range late {
		attempt := &store.Attempt{StartedAt: lease.since, Duration: now.Sub(lease.since), Error: lost}
		if err := h.finish(ctx, id, lease.tries, attempt, 0); err != nil {
			h.log.Error("a lost connection is not written down", "target", lease.target, "error", err)
		}
	}
}

// finish notes the attempt before the lease ends. The webhook could be given out a second time otherwise.
func (h *Hub) finish(ctx context.Context, id int64, tries int, attempt *store.Attempt, after time.Duration) error {
	outcome := forward.Plan(h.now(), tries, attempt, after, rand.Float64()) //nolint:gosec // it only spreads the load
	if err := h.store.Finish(ctx, id, attempt, outcome); err != nil {
		return err //nolint:wrapcheck // the storage says what it was doing
	}

	h.release(id)

	return nil
}

func (h *Hub) release(id int64) {
	h.mutex.Lock()
	delete(h.leases, id)
	h.mutex.Unlock()

	h.store.Queued.Raise()
}

// Knows tells whether a request brings the token of a target. It looks at nothing but the head.
func (h *Hub) Knows(request *http.Request) bool {
	_, err := h.store.TargetByToken(request.Context(), tokenOf(request))
	if err != nil && !errors.Is(err, store.ErrNotFound) && request.Context().Err() == nil {
		h.log.Error("a token is not looked up", "error", err)
	}

	return err == nil
}

// ServeHTTP answers a client. The token decides which target it is.
func (h *Hub) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")

	do, found := h.paths[request.URL.Path]
	if !found {
		http.NotFound(writer, request)

		return
	}

	if request.Method != http.MethodPost {
		http.Error(writer, "only POST", http.StatusMethodNotAllowed)

		return
	}

	target, err := h.store.TargetByToken(request.Context(), tokenOf(request))

	switch {
	case errors.Is(err, store.ErrNotFound):
		http.Error(writer, "the token is not known", http.StatusUnauthorized)
	case err != nil:
		h.trouble(writer, request, err)
	default:
		do(writer, request, &target)
	}
}

func tokenOf(request *http.Request) string {
	token, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !found {
		return ""
	}

	return token
}

func (h *Hub) trouble(writer http.ResponseWriter, request *http.Request, err error) {
	if request.Context().Err() == nil {
		h.log.Error("a connection failed", "error", err)
	}

	http.Error(writer, "try again later", http.StatusServiceUnavailable)
}

func (h *Hub) next(writer http.ResponseWriter, request *http.Request, target *store.Target) {
	ctx, cancel := context.WithTimeout(request.Context(), waitTime)
	defer cancel()

	go func() {
		defer cancel()

		select {
		case <-h.stop:
		case <-ctx.Done():
		}
	}()

	h.note(target.ID)
	defer h.note(target.ID)

	delivery, err := h.wait(ctx, tokenOf(request))

	switch {
	case ctx.Err() != nil && delivery == nil:
		writer.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNotFound):
		http.Error(writer, "the token is not known any more", http.StatusUnauthorized)
	case err != nil:
		h.trouble(writer, request, err)
	default:
		if err := send(writer, delivery); err != nil {
			h.log.Info("a client went away while it got a webhook", "target", target.ID, "error", err)
			h.release(delivery.ID)
		}
	}
}

func (h *Hub) note(target int64) {
	h.mutex.Lock()
	known := h.now().Sub(h.seen[target]) < seenFor
	h.seen[target] = h.now()
	h.mutex.Unlock()

	if !known {
		h.store.Changed.Raise()
	}
}

// wait returns the next webhook for a token, already leased, or an error when the context ends first.
// The token is looked up every time, because it can be replaced while somebody waits.
func (h *Hub) wait(ctx context.Context, token string) (*store.Delivery, error) {
	for {
		queued := h.store.Queued.Next()

		target, err := h.store.TargetByToken(ctx, token)
		if err != nil {
			return nil, err //nolint:wrapcheck // the storage says what it was doing
		}

		delivery, next, err := h.take(ctx, &target)
		if delivery != nil || err != nil {
			return delivery, err
		}

		wait := waitTime
		if !next.IsZero() {
			wait = min(wait, next.Sub(h.now()))
		}

		timer := time.NewTimer(max(wait, 0))

		select {
		case <-queued:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err() //nolint:wrapcheck // the caller looks at the context
		}

		timer.Stop()
	}
}

func (h *Hub) take(ctx context.Context, target *store.Target) (*store.Delivery, time.Time, error) {
	if target.Paused {
		return nil, time.Time{}, nil
	}

	limit := atOnce
	if target.KeepOrder {
		limit = 1
	}

	if err := h.forget(ctx, target.ID); err != nil {
		return nil, time.Time{}, err
	}

	due, next, err := h.store.Due(ctx, target, atOnce+1)
	if err != nil {
		return nil, next, err //nolint:wrapcheck // the storage says what it was doing
	}

	for _, one := range due {
		if !h.lease(one.ID, target.ID, limit) {
			continue
		}

		delivery, err := h.store.Delivery(ctx, one.ID)
		if err == nil {
			h.extend(&delivery)

			return &delivery, next, nil
		}

		h.release(one.ID)

		if !errors.Is(err, store.ErrNotFound) {
			return nil, next, err //nolint:wrapcheck // the storage says what it was doing
		}
	}

	return nil, next, nil
}

// forget ends the leases of webhooks that were deleted, because nobody will report about them.
func (h *Hub) forget(ctx context.Context, target int64) error {
	h.mutex.Lock()

	var ids []int64

	for id, lease := range h.leases {
		if lease.target == target {
			ids = append(ids, id)
		}
	}

	h.mutex.Unlock()

	for _, id := range ids {
		found, err := h.store.Exists(ctx, id)
		if err != nil {
			return err //nolint:wrapcheck // the storage says what it was doing
		}

		if !found {
			h.drop(id, target)
		}
	}

	return nil
}

// drop ends a lease without a result, when it belongs to the target. It tells whether there was one.
func (h *Hub) drop(id, target int64) bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	if h.leases[id].target != target {
		return false
	}

	delete(h.leases, id)

	return true
}

func (h *Hub) lease(id, target int64, limit int) bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	if _, taken := h.leases[id]; taken {
		return false
	}

	count := 0

	for _, lease := range h.leases {
		if lease.target == target {
			count++
		}
	}

	if count >= limit {
		return false
	}

	now := h.now()
	h.leases[id] = lease{target: target, since: now, until: now.Add(leaseTime)}

	return true
}

func (h *Hub) extend(delivery *store.Delivery) {
	h.mutex.Lock()
	defer h.mutex.Unlock()

	now := h.now()
	h.leases[delivery.ID] = lease{target: delivery.TargetID, tries: delivery.Tries, since: now, until: now.Add(writeTime + leaseTime)}
}

func send(writer http.ResponseWriter, delivery *store.Delivery) error {
	line, err := json.Marshal(message{
		Delivery: delivery.ID, UID: delivery.UID, Method: delivery.Method, Path: delivery.Path, ReceivedAt: delivery.ReceivedAt,
		Attempt: delivery.Attempt, Replay: delivery.Replay, Head: delivery.Head, Size: int64(len(delivery.Body)),
	})
	if err != nil {
		return err //nolint:wrapcheck // it is only logged
	}

	control := http.NewResponseController(writer)
	if err := control.SetWriteDeadline(time.Now().Add(writeTime)); err != nil {
		return err //nolint:wrapcheck // it is only logged
	}

	writer.Header().Set("Content-Type", "application/octet-stream")

	for _, part := range [][]byte{line, []byte("\n"), delivery.Body} {
		if _, err := writer.Write(part); err != nil { //nolint:gosec // it is for a program, and the type and nosniff say so
			return err //nolint:wrapcheck // it is only logged
		}
	}

	return control.Flush() //nolint:wrapcheck // it is only logged
}

// result takes the report of a client. The lease may be gone, because the server was started again meanwhile.
func (h *Hub) result(writer http.ResponseWriter, request *http.Request, target *store.Target) {
	var report result

	if err := json.NewDecoder(io.LimitReader(request.Body, answerLimit)).Decode(&report); err != nil {
		http.Error(writer, "the report is not readable", http.StatusBadRequest)

		return
	}

	delivery, err := h.store.Delivery(request.Context(), report.Delivery)

	switch {
	case errors.Is(err, store.ErrNotFound), err == nil && delivery.TargetID != target.ID:
		if h.drop(report.Delivery, target.ID) {
			h.store.Queued.Raise()
		}

		http.Error(writer, "this webhook does not wait for a report", http.StatusGone)

		return
	case err != nil:
		h.trouble(writer, request, err)

		return
	}

	duration := min(max(time.Duration(report.Duration)*time.Millisecond, 0), leaseTime)
	attempt := &store.Attempt{
		StartedAt: h.now().Add(-duration), Duration: duration, Status: report.Status,
		Error: report.Error[:min(len(report.Error), longError)], Answer: report.Answer,
	}
	if attempt.Error == "" {
		attempt.Error = forward.Judge(report.Status)
	}

	after := time.Duration(report.RetryAfter) * time.Millisecond
	if err := h.finish(context.WithoutCancel(request.Context()), delivery.ID, delivery.Tries, attempt, after); err != nil {
		h.trouble(writer, request, err)

		return
	}

	writer.WriteHeader(http.StatusNoContent)
}

func (h *Hub) skip(writer http.ResponseWriter, request *http.Request, target *store.Target) {
	if err := h.store.SkipWaiting(request.Context(), target.ID); err != nil {
		h.trouble(writer, request, err)

		return
	}

	writer.WriteHeader(http.StatusNoContent)
}
