package share_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/share"
)

const patience = time.Minute

var errReset = errors.New("reset")

// line is a connection whose reads end with an error when its time is over.
type line struct {
	http.ResponseWriter

	mutex sync.Mutex
	until time.Time
	fail  error
}

func (l *line) SetReadDeadline(until time.Time) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	l.until = until

	return l.fail
}

func (l *line) deadline() time.Time {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	return l.until
}

func limits() share.Limits {
	return share.Limits{Places: 4, Each: 3, Memory: 4000, EachMemory: 3000, Time: patience, Start: patience, Speed: 1000}
}

func enter(t *testing.T, room *share.Room, key, memory int64) (*share.Body, *line) {
	t.Helper()

	line := &line{}
	body := assert.Must(room.Enter(line, key, memory))(t)

	time.Sleep(2 * time.Millisecond)

	return body, line
}

// ended tells whether a body was sent away for others.
func ended(line *line) bool { return line.deadline().Year() < 2000 }

func TestTheSlowestGoes(t *testing.T) {
	t.Parallel()

	room := share.New(limits())
	_, slowest := enter(t, room, 1, 900)
	fast, fastLine := enter(t, room, 1, 900)

	_, err := fast.Read(io.MultiReader(strings.NewReader("much"), blocked{}), 4, 10)
	assert.Is(t, "half a body", err, errReset)

	_, other := enter(t, room, 2, 1000)
	_, last := enter(t, room, 1, 900)
	assert.True(t, "nobody has to go yet", !ended(slowest) && !ended(fastLine) && !ended(other) && !ended(last))

	enter(t, room, 1, 10)
	assert.True(t, "the slowest went", ended(slowest) && !ended(fastLine) && !ended(other) && !ended(last))
}

type blocked struct{}

func (blocked) Read([]byte) (int, error) { return 0, errReset }

func TestWhoeverHoldsTheMostGivesSomethingBack(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct{ first, second, more int64 }{"places": {10, 10, 10}, "memory": {1500, 900, 500}} {
		room := share.New(limits())
		_, first := enter(t, room, 1, test.first)
		enter(t, room, 1, test.first)
		_, second := enter(t, room, 2, test.second)

		if name == "places" {
			enter(t, room, 1, test.first)
		}

		_, third := enter(t, room, 3, test.more)
		_, fourth := enter(t, room, 2, test.more)
		assert.True(t, name, ended(first) && !ended(second) && !ended(third) && !ended(fourth))
	}
}

func TestRefusesWhenNobodyCanGo(t *testing.T) {
	t.Parallel()

	young := limits()
	young.Grace = patience

	room := share.New(young)
	first, _ := enter(t, room, 1, 3000)

	_, err := room.Enter(&line{}, 1, 1)
	assert.Is(t, "memory of the same key", err, share.ErrBusy)

	enter(t, room, 2, 1000)

	_, err = room.Enter(&line{}, 2, 1)
	assert.Is(t, "memory of all", err, share.ErrBusy)

	first.Leave()
	first.Leave()
	enter(t, room, 1, 3000)
}

func TestWhatIsThereStays(t *testing.T) {
	t.Parallel()

	room := share.New(limits())
	whole, conn := enter(t, room, 1, 0)
	assert.Equal(t, "content", string(assert.Must(whole.Read(strings.NewReader("abc"), 3, 10))(t)), "abc")
	assert.True(t, "the time has no limit any more", conn.deadline().IsZero())

	_, err := room.Enter(&line{}, 1, 2999)
	assert.Is(t, "no room", err, share.ErrBusy)
}

func TestReadsNoMoreThanFits(t *testing.T) {
	t.Parallel()

	room := share.New(limits())
	body, _ := enter(t, room, 1, 0)

	_, err := body.Read(strings.NewReader(strings.Repeat("x", 5000)), -1, 5000)
	assert.Is(t, "too much", err, share.ErrBusy)

	_, err = body.Read(strings.NewReader("x"), 1, 10)
	assert.Is(t, "after it was sent away", err, share.ErrBusy)

	next, _ := enter(t, room, 1, 0)

	_, err = next.Read(blocked{}, 1, 10)
	assert.Is(t, "a connection that breaks", err, errReset)
}

func TestEverybodyGetsTimeForWhatHeSends(t *testing.T) {
	t.Parallel()

	slow := limits()
	slow.Start, slow.Time = time.Second, 3*time.Second

	room := share.New(slow)

	for _, test := range []struct {
		sent int
		want time.Duration
	}{{0, time.Second}, {1000, 2 * time.Second}, {2500, 3 * time.Second}} {
		started := time.Now()
		body, conn := enter(t, room, 1, 0)

		_, err := body.Read(io.MultiReader(strings.NewReader(strings.Repeat("x", test.sent)), blocked{}), 2900, 2900)
		assert.Is(t, "broken", err, errReset)

		got := conn.deadline().Sub(started)
		assert.True(t, got.String(), got >= test.want && got < test.want+500*time.Millisecond)
		body.Leave()
	}
}

func TestSaysWhenTimeCannotBeLimited(t *testing.T) {
	t.Parallel()

	room := share.New(limits())

	for range 5 {
		_, err := room.Enter(&line{fail: errReset}, 1, 1000)
		assert.Is(t, "error", err, errReset)
	}
}
