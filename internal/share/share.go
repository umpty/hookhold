// Package share divides the memory for bodies that are on their way, so that nobody can take all of it.
//
// Nobody knows who sends a request before its body is there. A small body needs nothing from anybody: it is read into
// a small buffer, and the connection is not worth more than any other. Only a body that really sent more than that
// takes memory, from the part of its visitor in the part of its key, such as an inbox.
package share

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// again is how often somebody who waits looks whether another one stopped to send.
const again = 50 * time.Millisecond

// ErrBusy says that there was no room in time, or that the body stopped while others needed the room.
var ErrBusy = errors.New("too much at once")

// Limits say how much there is.
type Limits struct {
	// Small is how many bytes a body may have without taking anything.
	Small int64
	// Least is what a larger body counts for at least, which limits their number.
	Least int64
	// Memory is for all bodies, Each for those with the same key, and Visitor for those of one visitor among them.
	Memory, Each, Visitor int64
	// Time is the longest that a body may take, and Wait the longest that it waits for room.
	Time, Wait time.Duration
	// Start is the time without a demand on the speed, and Speed the bytes per second that are demanded after it.
	Start time.Duration
	Speed int64
	// Pause is how long a body may stand still or be too slow while others wait.
	Pause time.Duration
}

// Owner says whose parts a body takes from.
type Owner struct {
	Key     int64
	Visitor string
}

// Room is what is divided.
type Room struct {
	limits Limits

	mutex    sync.Mutex
	holders  map[*Body]struct{}
	waiters  map[*Body]struct{}
	keys     map[int64]int64
	visitors map[Owner]int64
	all      int64
	looked   time.Time
}

// New makes a room.
func New(limits *Limits) *Room {
	return &Room{
		limits: *limits, holders: map[*Body]struct{}{}, waiters: map[*Body]struct{}{}, keys: map[int64]int64{}, visitors: map[Owner]int64{},
	}
}

// Body is a body on its way.
type Body struct {
	room    *Room
	control *http.ResponseController
	owner   Owner
	started time.Time
	arrived int64

	// The mutex of the room guards the rest.
	size  int64
	ready chan struct{}
	whole bool
	gone  bool
	// paid is until when the bytes that came are enough.
	paid time.Time
}

// Body prepares to read the body of a request. Leave has to be called at the end.
func (r *Room) Body(writer http.ResponseWriter, owner Owner) *Body {
	return &Body{room: r, control: http.NewResponseController(writer), owner: owner, started: time.Now(), ready: make(chan struct{})}
}

// Read takes a body into memory. Expected is the length that the sender announced, or negative, and no more than the
// limit. Held is called when the body got its memory, or when all of it is there.
func (b *Body) Read(reader io.Reader, expected, limit int64, held func()) ([]byte, error) {
	if err := b.note(0); err != nil {
		return nil, err
	}

	if expected < 0 {
		expected = limit
	}

	content, err := b.fill(reader, make([]byte, 0, min(expected, b.room.limits.Small)+1))
	if err == nil {
		// There is more than fits into the small buffer.
		if failure := b.wait(expected + 1); failure != nil {
			return nil, failure
		}

		held()

		content, err = b.fill(reader, append(make([]byte, 0, expected+1), content...))
	}

	if err == nil {
		// Only a reader that gives more than the limit gets here.
		return nil, io.ErrShortBuffer
	}

	if !errors.Is(err, io.EOF) {
		return nil, b.reason(err)
	}

	held()

	return content, b.finish(int64(len(content)))
}

// fill reads until the buffer is full or an error comes, which is the end of the body when all went well.
func (b *Body) fill(reader io.Reader, content []byte) ([]byte, error) {
	for len(content) < cap(content) {
		count, err := reader.Read(content[len(content):cap(content)])
		content = content[:len(content)+count]

		if err != nil {
			return content, err //nolint:wrapcheck // the caller compares it
		}

		if err := b.note(count); err != nil {
			return content, err
		}
	}

	return content, nil
}

// note counts what came, and sets when the next bytes have to be there. Whoever sent more gets more time.
func (b *Body) note(count int) error {
	limits := &b.room.limits

	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return ErrBusy
	}

	now := time.Now()
	b.arrived += int64(count)

	// Whoever takes much memory has to be so fast that all of it is there in time.
	needed := max(limits.Speed, int64(float64(b.size)/limits.Time.Seconds()))
	b.paid = now.Add(min(max(b.paid.Sub(now), 0)+lasting(int64(count), needed), limits.Pause))

	if err := b.control.SetReadDeadline(b.started.Add(min(limits.Start+lasting(b.arrived, limits.Speed), limits.Time))); err != nil {
		return fmt.Errorf("the time for a body has no limit: %w", err)
	}

	return nil
}

func lasting(bytes, speed int64) time.Duration {
	return time.Duration(float64(bytes) / float64(speed) * float64(time.Second))
}

// wait returns when the body got memory, or an error when there was none in time.
func (b *Body) wait(size int64) error {
	b.room.join(b, size)

	began := time.Now()

	ticker := time.NewTicker(again)
	defer ticker.Stop()

	for {
		select {
		case <-b.ready:
			// The sender could not send in the meantime, so it does not count.
			b.started = b.started.Add(time.Since(began))

			return b.note(0)
		case now := <-ticker.C:
			if now.Sub(began) > b.room.limits.Wait {
				return ErrBusy
			}

			b.room.look(now)
		}
	}
}

// finish keeps the body from being sent away, takes the limit in time off the connection, and gives back what was
// announced and did not come.
func (b *Body) finish(size int64) error {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return ErrBusy
	}

	b.whole = true

	if _, holds := b.room.holders[b]; holds {
		size = max(size, b.room.limits.Least)
		b.room.count(b.owner, size-b.size)
		b.size = size
		b.room.share(time.Now())
	}

	return b.control.SetReadDeadline(time.Time{}) //nolint:wrapcheck // the caller treats it like a broken connection
}

// Leave gives back what the body took.
func (b *Body) Leave() {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	b.room.remove(b)
	b.room.share(time.Now())
}

func (b *Body) reason(err error) error {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return ErrBusy
	}

	return err
}

func (r *Room) join(body *Body, size int64) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	body.size = max(size, r.limits.Least)
	r.waiters[body] = struct{}{}
	r.share(time.Now())
}

// look shares again, because somebody may have stopped to send. Many wait, and one of them is enough to look.
func (r *Room) look(now time.Time) {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	if now.Sub(r.looked) >= again {
		r.looked = now
		r.share(now)
	}
}

// share gives memory to those who wait, as long as there is any. For the others it sends away who stands still.
func (r *Room) share(now time.Time) {
	for {
		next, missing := r.next()
		if next != nil {
			delete(r.waiters, next)

			r.holders[next] = struct{}{}
			r.count(next.owner, next.size)
			next.paid = now.Add(r.limits.Pause)
			close(next.ready)

			continue
		}

		still := r.standing(now, missing)
		if still == nil {
			return
		}

		r.remove(still)
		still.wake()
	}
}

// wake ends the read of a body that was sent away. A connection that takes no deadline is closed, and its read ended.
func (b *Body) wake() {
	if err := b.control.SetReadDeadline(time.Unix(1, 0)); err != nil {
		return
	}
}

// shortage names the parts that are too small for somebody who waits.
type shortage struct {
	all      bool
	keys     map[int64]bool
	visitors map[Owner]bool
}

// next finds who gets memory: the visitor that holds the least, and of one visitor the smallest body.
// When nobody fits, it tells what is missing.
func (r *Room) next() (*Body, shortage) {
	var first *Body

	missing := shortage{keys: map[int64]bool{}, visitors: map[Owner]bool{}}

	for body := range r.waiters {
		all := r.all+body.size > r.limits.Memory
		key := r.keys[body.owner.Key]+body.size > r.limits.Each
		visitor := r.visitors[body.owner]+body.size > r.limits.Visitor

		switch {
		case visitor:
			missing.visitors[body.owner] = true
		case key:
			missing.keys[body.owner.Key] = true
		case all:
			missing.all = true
		case first == nil || r.before(body, first):
			first = body
		}
	}

	return first, missing
}

func (r *Room) before(one, other *Body) bool {
	return cmp.Or(
		cmp.Compare(r.visitors[one.owner], r.visitors[other.owner]),
		cmp.Compare(one.size, other.size),
		one.started.Compare(other.started),
	) < 0
}

// standing finds a body that stands still and is in the way of one that waits, of several the one that does so for the
// longest time. Whoever keeps some speed stays.
func (r *Room) standing(now time.Time, missing shortage) *Body {
	var longest *Body

	for body := range r.holders {
		inTheWay := missing.all || missing.keys[body.owner.Key] || missing.visitors[body.owner]
		if !inTheWay || body.whole || !body.paid.Before(now) {
			continue
		}

		if longest == nil || body.paid.Before(longest.paid) {
			longest = body
		}
	}

	return longest
}

func (r *Room) remove(body *Body) {
	if body.gone {
		return
	}

	body.gone = true

	delete(r.waiters, body)

	if _, holds := r.holders[body]; holds {
		delete(r.holders, body)
		r.count(body.owner, -body.size)
	}
}

func (r *Room) count(owner Owner, size int64) {
	r.all += size
	r.keys[owner.Key] += size
	r.visitors[owner] += size

	if r.keys[owner.Key] == 0 {
		delete(r.keys, owner.Key)
	}

	if r.visitors[owner] == 0 {
		delete(r.visitors, owner)
	}
}
