package share_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/share"
)

const patience = time.Minute

var errReset = errors.New("reset")

// line is a connection. Its reads wait for what a test sends, and end with an error when their time is over.
type line struct {
	http.ResponseWriter

	mutex sync.Mutex
	until time.Time
	fail  error

	sent chan string
	cut  chan struct{}
	once sync.Once
}

func newLine() *line { return &line{sent: make(chan string, 100), cut: make(chan struct{})} }

func (l *line) SetReadDeadline(until time.Time) error {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	l.until = until

	if !until.IsZero() && until.Before(time.Now()) {
		l.once.Do(func() { close(l.cut) })
	}

	return l.fail
}

func (l *line) deadline() time.Time {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	return l.until
}

func (l *line) Read(into []byte) (int, error) {
	select {
	case text, open := <-l.sent:
		if !open {
			return 0, io.EOF
		}

		return copy(into, text), nil
	case <-l.cut:
		return 0, errReset
	}
}

func limits() *share.Limits {
	return &share.Limits{
		Small: 10, Least: 20, Memory: 400, Each: 300, Visitor: 200, Time: patience, Wait: patience, Start: patience, Speed: 1000, Pause: patience,
	}
}

// sender is a body on its way with what became of it.
type sender struct {
	*line

	held chan struct{}
	done chan error
	size int
}

// send starts a body that announces a length and sends just more than what is free for everybody.
func send(t *testing.T, room *share.Room, key int64, visitor string, length int64) *sender {
	t.Helper()

	one := &sender{line: newLine(), held: make(chan struct{}, 2), done: make(chan error, 1)}
	one.sent <- "0123456789+"

	go func() {
		body := room.Body(one.line, share.Owner{Key: key, Visitor: visitor})
		defer body.Leave()

		content, err := body.Read(one.line, length, 1000, func() { one.held <- struct{}{} })
		one.size = len(content)
		one.done <- err
	}()

	time.Sleep(20 * time.Millisecond)

	return one
}

func (s *sender) holds(t *testing.T) {
	t.Helper()

	select {
	case <-s.held:
	case err := <-s.done:
		t.Fatalf("it ended: %v", err)
	case <-time.After(patience):
		t.Fatal("it got no memory")
	}
}

func (s *sender) waits(t *testing.T) {
	t.Helper()

	select {
	case <-s.held:
		t.Error("it got memory")
	case err := <-s.done:
		t.Errorf("it ended: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func (s *sender) ends(t *testing.T, want error) {
	t.Helper()

	select {
	case err := <-s.done:
		assert.Is(t, "end", err, want)
	case <-time.After(patience):
		t.Fatal("it did not end")
	}
}

func TestSmallBodiesTakeNothing(t *testing.T) {
	t.Parallel()

	none := limits()
	none.Memory = 0

	for text, expected := range map[string]int64{"": 0, "0123456789": 10, "012": -1} {
		line := newLine()
		body := share.New(none).Body(line, share.Owner{})
		held := 0

		content, err := body.Read(strings.NewReader(text), expected, 1000, func() { held++ })
		assert.OK(t, err)
		assert.Equal(t, "content", string(content), text)
		assert.Equal(t, "held once it was there", held, 1)
		assert.True(t, "the time has no limit any more", line.deadline().IsZero())
		body.Leave()
	}
}

func TestReadsLargeBodies(t *testing.T) {
	t.Parallel()

	for _, expected := range []int64{150, -1} {
		large := limits()
		large.Memory, large.Each, large.Visitor = 2000, 2000, 2000

		text := strings.Repeat("0123456789abcde", 10)
		body := share.New(large).Body(newLine(), share.Owner{})

		content, err := body.Read(strings.NewReader(text), expected, 1000, func() {})
		assert.OK(t, err)
		assert.Equal(t, "content", string(content), text)
		body.Leave()

		_, err = share.New(large).Body(newLine(), share.Owner{}).Read(strings.NewReader(strings.Repeat("x", 1100)), expected, 1000, func() {})
		assert.True(t, "more than was announced", err != nil)
	}
}

func TestEverybodyHasAPart(t *testing.T) {
	t.Parallel()

	room := share.New(limits())
	send(t, room, 1, "a", 150).holds(t)

	second := send(t, room, 1, "a", 100)
	second.waits(t)

	send(t, room, 1, "b", 90).holds(t)

	third := send(t, room, 1, "c", 90)
	third.waits(t)

	send(t, room, 2, "a", 90).holds(t)

	last := send(t, room, 3, "a", 90)
	last.waits(t)
}

func TestTheOneWithTheLeastComesFirst(t *testing.T) {
	t.Parallel()

	room := share.New(limits())
	first := send(t, room, 1, "a", 150)
	first.holds(t)

	other := send(t, room, 1, "b", 100)
	other.holds(t)

	large, small := send(t, room, 1, "a", 100), send(t, room, 1, "a", 60)
	large.waits(t)
	small.waits(t)

	fresh := send(t, room, 1, "c", 150)
	fresh.waits(t)

	// Whoever holds nothing comes before those who do, and the smaller one before the larger one.
	close(first.sent)
	first.ends(t, nil)
	fresh.holds(t)
	large.waits(t)
	small.waits(t)

	close(other.sent)
	other.ends(t, nil)
	small.holds(t)
	large.waits(t)

	close(fresh.sent)
	fresh.ends(t, nil)
	large.holds(t)
}

func TestWhoStandsStillGoes(t *testing.T) {
	t.Parallel()

	impatient := limits()
	impatient.Pause = 150 * time.Millisecond

	room := share.New(impatient)
	still := send(t, room, 1, "a", 150)
	still.holds(t)

	moving := send(t, room, 1, "b", 140)
	moving.holds(t)

	elsewhere := send(t, room, 2, "a", 90)
	elsewhere.holds(t)

	stop := make(chan struct{})

	var work sync.WaitGroup

	work.Go(func() {
		for {
			select {
			case <-stop:
				close(moving.sent)

				return
			case <-time.After(20 * time.Millisecond):
				moving.sent <- "."
			}
		}
	})

	time.Sleep(300 * time.Millisecond)
	assert.True(t, "nobody goes while nobody waits", still.deadline().After(time.Now()))

	next := send(t, room, 1, "a", 150)
	next.holds(t)
	still.ends(t, share.ErrBusy)

	// It stands still too, but nobody would get anything if it went.
	elsewhere.waits(t)
	close(stop)
	work.Wait()
	moving.ends(t, nil)
	assert.True(t, "it has all that was sent", moving.size > 20)
}

// A large body has to keep up a speed that gets it here in time. Small bytes now and then are not enough.
func TestWhoIsTooSlowForItsSizeGoes(t *testing.T) {
	t.Parallel()

	quick := limits()
	quick.Pause, quick.Speed, quick.Time = 200*time.Millisecond, 1, time.Second

	room := share.New(quick)
	large := send(t, room, 1, "a", 190)
	large.holds(t)

	go func() {
		for range 20 {
			time.Sleep(50 * time.Millisecond)

			large.sent <- "."
		}
	}()

	time.Sleep(100 * time.Millisecond)
	send(t, room, 1, "a", 180).holds(t)
	large.ends(t, share.ErrBusy)
}

func TestEveryLargeBodyCounts(t *testing.T) {
	t.Parallel()

	room := share.New(limits())
	for range 10 {
		send(t, room, 1, "a", 12).holds(t)
	}

	last := send(t, room, 1, "a", 12)
	last.waits(t)
}

func TestWaitingIsNotHeldAgainstTheSender(t *testing.T) {
	t.Parallel()

	short := limits()
	short.Start = 10 * time.Second

	room := share.New(short)
	first := send(t, room, 1, "a", 190)
	first.holds(t)

	second := send(t, room, 1, "a", 190)

	time.Sleep(time.Second)

	released := time.Now()

	close(first.sent)
	second.holds(t)
	second.sent <- "."

	time.Sleep(20 * time.Millisecond)
	assert.True(t, "it has all of its time", second.deadline().Sub(released) > 9500*time.Millisecond)
}

func TestWaitsNotForEver(t *testing.T) {
	t.Parallel()

	short := limits()
	short.Wait = 100 * time.Millisecond

	room := share.New(short)
	first := send(t, room, 1, "a", 190)
	first.holds(t)
	send(t, room, 1, "a", 100).ends(t, share.ErrBusy)

	// What was announced and did not come is given back.
	close(first.sent)
	first.ends(t, nil)

	second := send(t, room, 1, "a", 190)
	second.holds(t)
	close(second.cut)
	second.ends(t, errReset)
	send(t, room, 1, "a", 190).holds(t)
}

func TestEverybodyGetsTimeForWhatHeSends(t *testing.T) {
	t.Parallel()

	slow := limits()
	slow.Small, slow.Start, slow.Time = 9000, time.Second, 3*time.Second

	for _, test := range []struct {
		sent int
		want time.Duration
	}{{0, time.Second}, {1000, 2 * time.Second}, {2500, 3 * time.Second}} {
		started := time.Now()
		line := newLine()
		body := share.New(slow).Body(line, share.Owner{})

		_, err := body.Read(io.MultiReader(strings.NewReader(strings.Repeat("x", test.sent)), blocked{}), 2900, 2900, func() {})
		assert.Is(t, "broken", err, errReset)

		got := line.deadline().Sub(started)
		assert.True(t, got.String(), got >= test.want && got < test.want+500*time.Millisecond)
	}
}

type blocked struct{}

func (blocked) Read([]byte) (int, error) { return 0, errReset }

func TestSaysWhenTimeCannotBeLimited(t *testing.T) {
	t.Parallel()

	line := newLine()
	line.fail = errReset

	_, err := share.New(limits()).Body(line, share.Owner{}).Read(strings.NewReader("x"), 1, 10, func() {})
	assert.Is(t, "error", err, errReset)
}

func TestTellsVisitorsApart(t *testing.T) {
	t.Parallel()

	for _, test := range []struct{ peer, header, want string }{
		{"192.0.2.1:5", "", "192.0.2.1"},
		{"192.0.2.1:5", "198.51.100.1", "192.0.2.1"},
		{"127.0.0.1:5", "198.51.100.1, 198.51.100.2", "198.51.100.2"},
		{"10.0.0.1:5", "2001:db8:0:1::5", "2001:db8:0:1::/64"},
		{"[2001:db8:0:1::6]:5", "", "2001:db8:0:1::/64"},
		{"[::1]:5", "::ffff:192.0.2.9", "::ffff:192.0.2.9"},
		{"127.0.0.1:5", "x", "x"},
		{"x", "", "x"},
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		request.RemoteAddr = test.peer

		if test.header != "" {
			request.Header.Set("X-Forwarded-For", test.header)
		}

		assert.Equal(t, test.peer+" "+test.header, share.Visitor(request), test.want)
	}
}
