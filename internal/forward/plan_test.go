package forward_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/forward"
	"github.com/umpty/hookhold/internal/store"
)

func TestPlansThirteenAttemptsOverTwoDays(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now, latest := start, start
	attempt := &store.Attempt{Error: "no"}

	for tries := range forward.Attempts() - 1 {
		outcome := forward.Plan(now, tries, attempt, 0, 0)
		spread := forward.Plan(latest, tries, attempt, 0, 1)

		assert.Equal(t, "state", outcome.State, store.Waiting)
		assert.True(t, "every wait is as long as the one before or longer", outcome.NextAt.After(now))

		now, latest = outcome.NextAt, spread.NextAt
	}

	assert.Equal(t, "attempts", forward.Attempts(), 13)
	assert.Equal(t, "in all", now.Sub(start), 51*time.Hour+42*time.Minute+35*time.Second)
	assert.True(t, "the spread stays below a fifth", latest.Sub(start) <= now.Sub(start)*6/5)
	assert.Equal(t, "the last", forward.Plan(now, 12, attempt, 0, 0).State, store.Failed)
	assert.Equal(t, "a success", forward.Plan(now, 12, &store.Attempt{}, 0, 0).State, store.Delivered)
}

func TestWaitsAsLongAsTheTargetAsks(t *testing.T) {
	t.Parallel()

	var now time.Time

	attempt := &store.Attempt{Error: "no"}

	for _, test := range []struct{ after, want time.Duration }{
		{0, 5 * time.Second}, {-time.Hour, 5 * time.Second}, {time.Hour, time.Hour}, {1000 * time.Hour, 12 * time.Hour},
	} {
		assert.Equal(t, test.after.String(), forward.Plan(now, 0, attempt, test.after, 0).NextAt.Sub(now), test.want)
	}
}

func TestReadsRetryAfter(t *testing.T) {
	t.Parallel()

	fixture := start(t)
	app := newApp(t, func(writer http.ResponseWriter, _ *http.Request, body string) {
		writer.Header().Set("Retry-After", body)
		writer.WriteHeader(http.StatusServiceUnavailable)
	})
	fixture.target(t, app.URL)

	for text, want := range map[string]time.Duration{
		"3600": time.Hour, time.Now().UTC().Add(time.Hour).Format(http.TimeFormat): time.Hour, "-1": 0, "soon": 0, "99999999999999999999": 0,
	} {
		state := fixture.attempts(t, fixture.add(t, "", text), 1)
		waits := state.NextAt.Sub(state.Attempts[0].StartedAt)
		assert.True(t, text+" waits "+waits.String(), waits > want-5*time.Second && waits < want+30*time.Second)
	}
}

func TestOnlySuccessIsSuccess(t *testing.T) {
	t.Parallel()

	for status, good := range map[int]bool{200: true, 204: true, 299: true, 199: false, 300: false, 304: false, 400: false, 410: false, 500: false, 999: false} {
		assert.Equal(t, http.StatusText(status), forward.Judge(status) == "", good)
	}
}
