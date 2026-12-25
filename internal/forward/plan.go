package forward

import (
	"net/http"
	"strconv"
	"time"

	"github.com/umpty/hookhold/internal/store"
)

const (
	longestWait = 12 * time.Hour
	spread      = 5
)

// waits lists the time after each attempt that failed. One more attempt follows the last of them.
func waits() []time.Duration {
	return []time.Duration{
		5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour,
		4 * time.Hour, 8 * time.Hour, longestWait, longestWait, longestWait,
	}
}

// Attempts is how often a webhook is tried before it counts as failed.
func Attempts() int { return len(waits()) + 1 }

// Plan decides what follows from an attempt. The chance is a number from 0 to 1 and spreads what failed together.
// After is what the target asked for.
func Plan(now time.Time, tries int, attempt *store.Attempt, after time.Duration, chance float64) store.Outcome {
	if attempt.Error == "" {
		return store.Outcome{State: store.Delivered, NextAt: now}
	}

	if tries >= len(waits()) {
		return store.Outcome{State: store.Failed, NextAt: now}
	}

	wait := waits()[tries]
	wait += time.Duration(chance * float64(wait) / spread)

	return store.Outcome{State: store.Waiting, NextAt: now.Add(max(wait, min(after, longestWait)))}
}

// retryAfter reads how long the target wants to be left alone.
func retryAfter(header http.Header, now time.Time) time.Duration {
	text := header.Get("Retry-After")
	if seconds, err := strconv.ParseUint(text, 10, 31); err == nil {
		return time.Duration(seconds) * time.Second //nolint:gosec // 31 bits of seconds fit
	}

	at, err := http.ParseTime(text)
	if err != nil {
		return 0
	}

	return at.Sub(now)
}

// Judge returns the problem that a status stands for, or nothing when the target took the webhook.
func Judge(status int) string {
	switch {
	case status >= http.StatusOK && status < http.StatusMultipleChoices:
		return ""
	case status >= http.StatusMultipleChoices && status < http.StatusBadRequest:
		return "redirects are not followed"
	case http.StatusText(status) != "":
		return http.StatusText(status)
	default:
		return "not a success"
	}
}
