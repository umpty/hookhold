// Package share divides the memory and the places for bodies that are on their way, so that nobody can take them all.
//
// Nobody knows who sends a request before its body is there. So everybody who shares a key, such as an address,
// gets no more than a part together. When that is used up, the slowest body has to go, and not the next one.
package share

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	firstBuffer = 64 << 10
	growth      = 2
)

// ErrBusy says that there was no room, or that the body was too slow while others needed the room.
var ErrBusy = errors.New("too much at once")

// Limits say how much there is.
type Limits struct {
	// Places is how many bodies are on their way at once, and Each how many of them with the same key.
	Places, Each int
	// Memory is how many bytes they take at once, and EachMemory how many with the same key.
	Memory, EachMemory int64
	// Time is the longest that one may take.
	Time time.Duration
	// Start is the time without a demand on the speed, and Speed the bytes per second that are demanded after it.
	Start time.Duration
	Speed int64
	// Grace is how long nobody has to go for others.
	Grace time.Duration
}

// Room is what is divided.
type Room struct {
	limits Limits

	mutex  sync.Mutex
	bodies map[*Body]struct{}
	taken  map[int64]use
	all    use
}

type use struct {
	places int
	memory int64
}

// New makes a room.
func New(limits Limits) *Room {
	return &Room{limits: limits, bodies: map[*Body]struct{}{}, taken: map[int64]use{}}
}

// Body is a body on its way.
type Body struct {
	room    *Room
	control *http.ResponseController
	key     int64
	started time.Time

	// The mutex of the room guards the rest.
	memory  int64
	arrived int64
	whole   bool
	gone    bool
}

// Enter takes a place and some memory. Leave has to be called at the end.
func (r *Room) Enter(writer http.ResponseWriter, key, memory int64) (*Body, error) {
	body := &Body{room: r, control: http.NewResponseController(writer), key: key, started: time.Now()}

	r.mutex.Lock()
	defer r.mutex.Unlock()

	if err := r.take(body, use{places: 1, memory: memory}); err != nil {
		return nil, err
	}

	r.bodies[body] = struct{}{}

	if err := body.control.SetReadDeadline(body.deadline()); err != nil {
		r.remove(body)

		return nil, fmt.Errorf("the time for a body has no limit: %w", err)
	}

	return body, nil
}

// Leave gives back what the body took.
func (b *Body) Leave() {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	b.room.remove(b)
}

// Read takes a body into memory, a little more each time, so that a sender pays for the memory with bytes.
// Expected is the length that the sender announced, or negative.
func (b *Body) Read(reader io.Reader, expected, limit int64) ([]byte, error) {
	var content []byte

	for {
		if len(content) == cap(content) {
			larger, err := b.grow(content, expected, limit)
			if err != nil {
				return nil, err
			}

			content = larger
		}

		count, err := reader.Read(content[len(content):cap(content)])
		content = content[:len(content)+count]

		if errors.Is(err, io.EOF) {
			return content, b.finish()
		}

		if err != nil {
			return nil, b.reason(err)
		}

		if err := b.note(int64(count)); err != nil {
			return nil, err
		}
	}
}

func (b *Body) grow(content []byte, expected, limit int64) ([]byte, error) {
	size := max(int64(cap(content))*growth, firstBuffer)
	if expected >= 0 {
		size = min(size, expected+1)
	}

	size = max(min(size, limit+1), int64(cap(content))+1)

	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return nil, ErrBusy
	}

	if err := b.room.take(b, use{memory: size - int64(cap(content))}); err != nil {
		return nil, err
	}

	larger := make([]byte, len(content), size)
	copy(larger, content)

	return larger, nil
}

// deadline is when the next bytes have to be there. Whoever sent more gets more time.
func (b *Body) deadline() time.Time {
	limits := &b.room.limits
	earned := limits.Start

	if limits.Speed > 0 {
		earned += time.Duration(float64(b.arrived) / float64(limits.Speed) * float64(time.Second))
	}

	return b.started.Add(min(earned, limits.Time))
}

func (b *Body) note(count int64) error {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return ErrBusy
	}

	b.arrived += count

	return b.control.SetReadDeadline(b.deadline()) //nolint:wrapcheck // the caller treats it like a broken connection
}

// finish keeps the body from being sent away, and takes the limit in time off the connection.
func (b *Body) finish() error {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return ErrBusy
	}

	b.whole = true

	return b.control.SetReadDeadline(time.Time{}) //nolint:wrapcheck // the caller treats it like a broken connection
}

func (b *Body) reason(err error) error {
	b.room.mutex.Lock()
	defer b.room.mutex.Unlock()

	if b.gone {
		return ErrBusy
	}

	return err
}

// take notes what a body needs and sends slower ones away until it fits.
func (r *Room) take(body *Body, more use) error {
	for {
		key, fits := r.crowded(body.key, more)
		if fits {
			break
		}

		slowest := r.slowest(key)
		if slowest == nil {
			return ErrBusy
		}

		r.remove(slowest)

		if err := slowest.control.SetReadDeadline(time.Unix(1, 0)); err != nil || slowest == body {
			return ErrBusy
		}
	}

	body.memory += more.memory
	r.count(body.key, more)

	return nil
}

// crowded tells whether something fits. If not, it returns the key that has to give something back.
func (r *Room) crowded(key int64, more use) (int64, bool) {
	own := r.taken[key]
	if own.places+more.places > r.limits.Each || own.memory+more.memory > r.limits.EachMemory {
		return key, false
	}

	places := r.all.places+more.places > r.limits.Places
	if !places && r.all.memory+more.memory <= r.limits.Memory {
		return key, true
	}

	for other, one := range r.taken {
		if places && one.places > r.taken[key].places || !places && one.memory > r.taken[key].memory {
			key = other
		}
	}

	return key, false
}

// slowest finds who has to go. Of two that sent as little, it is the one that has been on its way for longer.
func (r *Room) slowest(key int64) *Body {
	var slowest *Body

	now := time.Now()

	for body := range r.bodies {
		if body.key != key || body.whole || now.Sub(body.started) <= r.limits.Grace {
			continue
		}

		if slowest == nil || body.slower(slowest, now) {
			slowest = body
		}
	}

	return slowest
}

func (b *Body) slower(other *Body, now time.Time) bool {
	own, others := b.speed(now), other.speed(now)

	return own < others || own == others && b.started.Before(other.started)
}

// speed is for a body that has been on its way for some time.
func (b *Body) speed(now time.Time) float64 {
	return float64(b.arrived) / now.Sub(b.started).Seconds()
}

func (r *Room) remove(body *Body) {
	if body.gone {
		return
	}

	body.gone = true

	delete(r.bodies, body)
	r.count(body.key, use{places: -1, memory: -body.memory})
}

func (r *Room) count(key int64, more use) {
	r.all.places += more.places
	r.all.memory += more.memory

	own := r.taken[key]
	own.places += more.places
	own.memory += more.memory

	if own == (use{}) {
		delete(r.taken, key)

		return
	}

	r.taken[key] = own
}
