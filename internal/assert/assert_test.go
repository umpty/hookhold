package assert_test

import (
	"errors"
	"os"
	"testing"

	"github.com/umpty/hookhold/internal/assert"
)

var errAny = errors.New("any")

type recorder struct {
	testing.TB

	failures int
}

func (*recorder) Helper() {}

func (r *recorder) Errorf(string, ...any) { r.failures++ }

func (r *recorder) Fatal(...any) { r.failures++ }

type broken struct{ err error }

func (b broken) Close() error { return b.err }

func TestNoticesWhatIsWrong(t *testing.T) {
	t.Parallel()

	for name, check := range map[string]func(testing.TB){
		"OK":       func(tb testing.TB) { tb.Helper(); assert.OK(tb, errAny) },
		"Must":     func(tb testing.TB) { tb.Helper(); assert.Must(1, errAny)(tb) },
		"Equal":    func(tb testing.TB) { tb.Helper(); assert.Equal(tb, "", []int{1}, []int{2}) },
		"True":     func(tb testing.TB) { tb.Helper(); assert.True(tb, "", false) },
		"Is":       func(tb testing.TB) { tb.Helper(); assert.Is(tb, "", nil, errAny) },
		"Contains": func(tb testing.TB) { tb.Helper(); assert.Contains(tb, "a", "a", "b") },
		"Lacks":    func(tb testing.TB) { tb.Helper(); assert.Lacks(tb, "a", "a", "b") },
		"Close":    func(tb testing.TB) { tb.Helper(); assert.Close(tb, broken{errAny}) },
	} {
		recorder := &recorder{TB: t}
		check(recorder)

		if recorder.failures != 1 {
			t.Errorf("%s: %d failures, want 1", name, recorder.failures)
		}
	}
}

func TestLetsPassWhatIsRight(t *testing.T) {
	t.Parallel()

	assert.OK(t, nil)
	assert.Equal(t, "", assert.Must(1, nil)(t), 1)
	assert.True(t, "", true)
	assert.Is(t, "", errAny, errAny)
	assert.Contains(t, "ab", "a", "b")
	assert.Lacks(t, "ab", "c")
	assert.Close(t, broken{nil})
	assert.Close(t, broken{os.ErrClosed})
}
