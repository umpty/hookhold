// Package intake takes webhooks from the internet and answers when they are stored.
package intake

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
	"github.com/umpty/hookhold/internal/wire"
)

// Prefix is the start of the path of every inbox.
const Prefix = "/in/"

const (
	bodyTime    = 60 * time.Second
	flushTime   = 5 * time.Second
	restTime    = time.Second
	burstOf     = 10
	firstBuffer = 64 << 10
	growth      = 2
	retryAfter  = "30"
)

// The reasons to refuse a webhook, as the pages show them.
const (
	TooLarge   = "too large"
	TooMany    = "too many at once"
	Full       = "storage full"
	Incomplete = "cut off"
	Broken     = "not stored"
	Unsigned   = "too many bad signatures"
)

var errMemory = errors.New("too many bodies at once")

// Limits say how much is accepted.
type Limits struct {
	// Body is the largest body in bytes.
	Body int64
	// Rate is how many webhooks per second an inbox takes in the long run.
	Rate int
	// Memory is how many bytes of bodies are held at once, over all inboxes.
	Memory int64
}

// Store is what the intake needs of the storage.
type Store interface {
	InboxByKey(ctx context.Context, key string) (store.Inbox, error)
	Add(arrival *store.Arrival) (string, error)
	Refuse(ctx context.Context, inboxID int64, reason string, count int64) error
}

// Intake is the public side of the server.
type Intake struct {
	store  Store
	limits Limits
	log    *slog.Logger
	now    func() time.Time

	mutex   sync.Mutex
	buckets map[int64]*rate.Limiter
	refused map[refusal]int64
	held    int64
}

type refusal struct {
	inbox  int64
	reason string
}

// New makes an intake.
func New(storage Store, limits Limits, log *slog.Logger, now func() time.Time) *Intake {
	return &Intake{
		store: storage, limits: limits, log: log, now: now,
		buckets: map[int64]*rate.Limiter{}, refused: map[refusal]int64{},
	}
}

// Run writes down what was refused, every few seconds and at the end.
// An attacker could otherwise cause a write to the disk with every request.
func (i *Intake) Run(ctx context.Context) {
	ticker := time.NewTicker(flushTime)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			i.flush(ctx)
		case <-ctx.Done():
			i.flush(context.WithoutCancel(ctx))

			return
		}
	}
}

func (i *Intake) flush(ctx context.Context) {
	i.mutex.Lock()
	refused := i.refused
	i.refused = map[refusal]int64{}
	i.mutex.Unlock()

	for one, count := range refused {
		i.log.Warn("webhooks were refused", "inbox", one.inbox, "reason", one.reason, "count", count)

		if err := i.store.Refuse(ctx, one.inbox, one.reason, count); err != nil {
			i.log.Error("refusals are not written down", "inbox", one.inbox, "reason", one.reason, "error", err)
			i.count(one, count)
		}
	}
}

func (i *Intake) count(one refusal, count int64) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.refused[one] += count
}

// ServeHTTP takes one webhook.
func (i *Intake) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	header := writer.Header()
	header.Set("Content-Type", "text/plain; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")

	key, path := split(request.RequestURI)

	inbox, err := i.store.InboxByKey(request.Context(), key)
	if errors.Is(err, store.ErrNotFound) {
		hurry(writer)
		answer(writer, http.StatusNotFound, "no inbox at this address")

		return
	}

	if err != nil {
		i.log.Error("inbox is not found", "error", err)
		answer(writer, http.StatusServiceUnavailable, "try again later")

		return
	}

	if !i.allow(inbox.ID) {
		i.refuse(writer, &inbox, TooMany, http.StatusTooManyRequests)

		return
	}

	body, reason, status := i.read(writer, request)
	defer i.release(int64(cap(body)))

	if reason != "" {
		i.refuse(writer, &inbox, reason, status)

		return
	}

	i.keep(writer, request, &inbox, path, body)
}

func (i *Intake) keep(writer http.ResponseWriter, request *http.Request, inbox *store.Inbox, path string, body []byte) {
	now := i.now()
	result := inbox.Scheme.Check(request.Header, body, now)
	head := wire.Head(request.Context())

	if head == nil {
		i.log.Error("the head of a request was lost", "inbox", inbox.ID)
		i.refuse(writer, inbox, Broken, http.StatusServiceUnavailable)

		return
	}

	uid, err := i.store.Add(&store.Arrival{
		InboxID: inbox.ID, ReceivedAt: now, Sender: sender(request.RemoteAddr), Method: request.Method, Path: path,
		Head: head, Body: body, Signature: result, Event: inbox.Scheme.Event(request.Header, body),
	})

	switch {
	case errors.Is(err, store.ErrUnsigned):
		i.count(refusal{inbox.ID, Unsigned}, 1)
		i.confirm(writer, inbox, result, body)
	case errors.Is(err, store.ErrFull):
		i.refuse(writer, inbox, Full, http.StatusServiceUnavailable)
	case err != nil:
		i.log.Error("a webhook is not stored", "inbox", inbox.ID, "error", err)
		i.refuse(writer, inbox, Broken, http.StatusServiceUnavailable)
	default:
		writer.Header().Set("Hookhold-Id", uid)
		i.confirm(writer, inbox, result, body)
	}
}

func (*Intake) confirm(writer http.ResponseWriter, inbox *store.Inbox, result signature.Result, body []byte) {
	switch result {
	case signature.Valid, signature.Unchecked:
		if challenge, found := inbox.Scheme.Challenge(body); found {
			answer(writer, http.StatusOK, challenge)

			return
		}

		answer(writer, http.StatusOK, "ok\n")
	case signature.Missing:
		answer(writer, http.StatusUnauthorized, "the signature is missing\n")
	case signature.Expired:
		answer(writer, http.StatusUnauthorized, "the time of the signature is too far from now\n")
	case signature.Wrong:
		answer(writer, http.StatusUnauthorized, "the signature is wrong\n")
	default:
		answer(writer, http.StatusUnauthorized, "the signature is not accepted\n")
	}
}

func (i *Intake) refuse(writer http.ResponseWriter, inbox *store.Inbox, reason string, status int) {
	i.count(refusal{inbox.ID, reason}, 1)
	hurry(writer)

	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		writer.Header().Set("Retry-After", retryAfter)
	}

	answer(writer, status, reason+"\n")
}

// hurry leaves little time for a body that nobody wants. The HTTP server reads it after the answer.
func hurry(writer http.ResponseWriter) {
	if err := http.NewResponseController(writer).SetReadDeadline(time.Now().Add(restTime)); err != nil {
		writer.Header().Set("Connection", "close")
	}
}

func answer(writer http.ResponseWriter, status int, text string) {
	writer.WriteHeader(status)

	//nolint:gosec // it is plain text, and the type and nosniff say so
	if _, err := io.WriteString(writer, text); err != nil {
		// The sender is gone and will send again, which is what it does with any answer it did not get.
		return
	}
}

func (i *Intake) allow(inbox int64) bool {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	bucket, found := i.buckets[inbox]
	if !found {
		bucket = rate.NewLimiter(rate.Limit(i.limits.Rate), i.limits.Rate*burstOf)
		i.buckets[inbox] = bucket
	}

	return bucket.AllowN(i.now(), 1)
}

// read takes the body into memory, a little more each time, so that a sender pays for the memory with bytes.
func (i *Intake) read(writer http.ResponseWriter, request *http.Request) (body []byte, reason string, status int) {
	if request.ContentLength > i.limits.Body {
		return nil, TooLarge, http.StatusRequestEntityTooLarge
	}

	if err := http.NewResponseController(writer).SetReadDeadline(time.Now().Add(bodyTime)); err != nil {
		i.log.Error("the time for a body has no limit", "error", err)

		return nil, Broken, http.StatusServiceUnavailable
	}

	reader := http.MaxBytesReader(writer, request.Body, i.limits.Body)

	for {
		if len(body) == cap(body) {
			larger, err := i.grow(body, request.ContentLength)
			if err != nil {
				return body, TooMany, http.StatusServiceUnavailable
			}

			body = larger
		}

		count, err := reader.Read(body[len(body):cap(body)])
		body = body[:len(body)+count]

		if errors.Is(err, io.EOF) {
			return body, "", 0
		}

		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			return body, TooLarge, http.StatusRequestEntityTooLarge
		}

		if err != nil {
			return body, Incomplete, http.StatusBadRequest
		}
	}
}

func (i *Intake) grow(body []byte, expected int64) ([]byte, error) {
	size := max(int64(cap(body))*growth, firstBuffer)
	if expected >= 0 {
		size = min(size, expected+1)
	}

	size = max(min(size, i.limits.Body+1), int64(cap(body))+1)

	i.mutex.Lock()
	defer i.mutex.Unlock()

	if i.held+size-int64(cap(body)) > i.limits.Memory {
		return nil, errMemory
	}

	i.held += size - int64(cap(body))
	larger := make([]byte, len(body), size)
	copy(larger, body)

	return larger, nil
}

func (i *Intake) release(size int64) {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	i.held -= size
}

// split takes the key out of the request target and leaves the rest as it came.
func split(target string) (key, path string) {
	if _, absolute, found := strings.Cut(target, "://"); found && !strings.HasPrefix(target, "/") {
		target = absolute[max(strings.IndexByte(absolute, '/'), 0):]
	}

	rest, found := strings.CutPrefix(target, Prefix)
	if !found {
		return "", ""
	}

	if end := strings.IndexAny(rest, "/?"); end >= 0 {
		return rest[:end], rest[end:]
	}

	return rest, ""
}

func sender(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}

	return host
}
