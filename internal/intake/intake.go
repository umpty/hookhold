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

	"github.com/umpty/hookhold/internal/share"
	"github.com/umpty/hookhold/internal/signature"
	"github.com/umpty/hookhold/internal/store"
	"github.com/umpty/hookhold/internal/wire"
)

// Prefix is the start of the path of every inbox.
const Prefix = "/in/"

const (
	flushTime  = 5 * time.Second
	restTime   = time.Second
	burstOf    = 10
	checks     = 2
	retryAfter = "30"
)

// The reasons to refuse a webhook, as the pages show them.
const (
	TooLarge   = "too large"
	TooMany    = "too many at once"
	TooFast    = "too many per second"
	Full       = "storage full"
	Part       = "part of the storage full"
	Incomplete = "cut off"
	Broken     = "not stored"
	Unsigned   = "too many bad signatures"
)

var errRate = errors.New("too many webhooks per second")

// Limits say how much is accepted.
type Limits struct {
	// Body is the largest body in bytes.
	Body int64
	// Rate is how many webhooks per second an inbox takes in the long run, and how many with a bad signature on top.
	Rate int
	// Share divides the memory and the places among the inboxes.
	Share share.Limits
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

	room    *share.Room
	mutex   sync.Mutex
	doors   map[int64]*door
	refused map[refusal]int64
}

// door is what one inbox may use. What strangers use is counted apart, so that they take nothing from a verified sender.
type door struct {
	accepted *rate.Limiter
	bad      *rate.Limiter
	// checking has a place for every signature that is checked at once.
	checking chan struct{}
}

type refusal struct {
	inbox  int64
	reason string
}

// New makes an intake.
func New(storage Store, limits *Limits, log *slog.Logger, now func() time.Time) *Intake {
	return &Intake{
		store: storage, limits: *limits, log: log, now: now, room: share.New(limits.Share),
		doors: map[int64]*door{}, refused: map[refusal]int64{},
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

	head := wire.Head(request.Context())
	if head == nil {
		i.log.Error("the head of a request was lost", "inbox", inbox.ID)
		i.refuse(writer, request, &inbox, Broken)

		return
	}

	place, err := i.room.Enter(writer, inbox.ID, int64(len(head)))
	if err != nil {
		i.refuse(writer, request, &inbox, i.reasonOf(err, Broken))

		return
	}

	defer place.Leave()

	wire.Claim(request.Context())

	body, err := i.read(writer, request, place)
	if err != nil {
		i.refuse(writer, request, &inbox, i.reasonOf(err, Incomplete))

		return
	}

	i.keep(writer, request, &inbox, i.door(inbox.ID), &store.Arrival{
		InboxID: inbox.ID, ReceivedAt: i.now(), Sender: sender(request.RemoteAddr), Method: request.Method, Path: path, Head: head, Body: body,
	})
}

// read takes the body. Without a valid length the sender announces nothing.
func (i *Intake) read(writer http.ResponseWriter, request *http.Request, place *share.Body) ([]byte, error) {
	if request.ContentLength > i.limits.Body {
		return nil, &http.MaxBytesError{Limit: i.limits.Body}
	}

	return place.Read(http.MaxBytesReader(writer, request.Body, i.limits.Body), request.ContentLength, i.limits.Body) //nolint:wrapcheck // reasonOf looks into it
}

func (i *Intake) reasonOf(err error, otherwise string) string {
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		return TooLarge
	}

	if errors.Is(err, share.ErrBusy) {
		return TooMany
	}

	if otherwise == Broken {
		i.log.Error("a request is not read", "error", err)
	}

	return otherwise
}

// check looks at the signature. Few are checked at once for one inbox, so that junk does not take the whole processor.
func (d *door) check(inbox *store.Inbox, request *http.Request, arrival *store.Arrival) {
	d.checking <- struct{}{}

	defer func() { <-d.checking }()

	arrival.Signature = inbox.Scheme.Check(request.Header, arrival.Body, arrival.ReceivedAt)
	if arrival.Signature == signature.Valid {
		arrival.Event = inbox.Scheme.Event(request.Header, arrival.Body)
	}
}

// add stores a webhook when its door is still open. Who signs well and who does not never wait for each other.
func (i *Intake) add(door *door, arrival *store.Arrival) (string, error) {
	switch arrival.Signature {
	case signature.Valid, signature.Unchecked:
		if !door.accepted.AllowN(i.now(), 1) {
			return "", errRate
		}
	case signature.Missing, signature.Wrong, signature.Expired:
		if !door.bad.AllowN(i.now(), 1) {
			return "", store.ErrUnsigned
		}
	}

	return i.store.Add(arrival) //nolint:wrapcheck // keep tells the errors apart
}

func (i *Intake) keep(writer http.ResponseWriter, request *http.Request, inbox *store.Inbox, door *door, arrival *store.Arrival) {
	door.check(inbox, request, arrival)

	uid, err := i.add(door, arrival)

	switch {
	case errors.Is(err, store.ErrUnsigned):
		i.count(refusal{inbox.ID, Unsigned}, 1)
		i.confirm(writer, inbox, arrival)
	case errors.Is(err, errRate):
		i.refuse(writer, request, inbox, TooFast)
	case errors.Is(err, store.ErrPart):
		i.refuse(writer, request, inbox, Part)
	case errors.Is(err, store.ErrFull):
		i.refuse(writer, request, inbox, Full)
	case err != nil:
		i.log.Error("a webhook is not stored", "inbox", inbox.ID, "error", err)
		i.refuse(writer, request, inbox, Broken)
	default:
		writer.Header().Set("Hookhold-Id", uid)
		i.confirm(writer, inbox, arrival)
	}
}

func (*Intake) confirm(writer http.ResponseWriter, inbox *store.Inbox, arrival *store.Arrival) {
	switch arrival.Signature {
	case signature.Valid, signature.Unchecked:
		if challenge, found := inbox.Scheme.Challenge(arrival.Body); found {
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

func (i *Intake) refuse(writer http.ResponseWriter, request *http.Request, inbox *store.Inbox, reason string) {
	i.count(refusal{inbox.ID, reason}, 1)
	hurry(writer)
	wire.Unclaim(request.Context())

	status := http.StatusServiceUnavailable

	switch reason {
	case TooLarge:
		status = http.StatusRequestEntityTooLarge
	case TooFast:
		status = http.StatusTooManyRequests
	case Incomplete:
		status = http.StatusBadRequest
	default:
	}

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

func (i *Intake) door(inbox int64) *door {
	i.mutex.Lock()
	defer i.mutex.Unlock()

	found, known := i.doors[inbox]
	if !known {
		limiter := func() *rate.Limiter { return rate.NewLimiter(rate.Limit(i.limits.Rate), i.limits.Rate*burstOf) }
		found = &door{accepted: limiter(), bad: limiter(), checking: make(chan struct{}, checks)}
		i.doors[inbox] = found
	}

	return found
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
