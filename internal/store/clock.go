package store

import (
	"context"
	"sync"
	"time"
)

const (
	// longestBreak is how much of the time between two runs counts for the age of a webhook. The clock of the machine
	// may have been wrong before or after, and then a webhook would be deleted that is minutes old.
	longestBreak = 24 * time.Hour
	// jump is a difference between two clocks that no correction in small steps explains.
	jump = time.Minute
	// longestWait is more than any plan for the next attempt. Later ones come from a clock that was wrong.
	longestWait = 24 * time.Hour
)

// ticker measures the age of webhooks by the time that passes, and not by the clock on the wall, which can be set.
type ticker struct {
	mutex sync.Mutex
	// base is the age of the data when it was opened, and wall the time on the wall at the latest look.
	base time.Duration
	wall time.Time
	seen time.Duration
}

// tick returns how long the data is in use.
func (s *Store) tick() time.Duration {
	s.ticker.mutex.Lock()
	defer s.ticker.mutex.Unlock()

	return s.ticker.base + s.options.Passed()
}

// startClock goes on where the previous run stopped.
func (s *Store) startClock(ctx context.Context) error {
	var base, wall int64

	if err := s.write.QueryRowContext(ctx, "SELECT tick, wall FROM clock").Scan(&base, &wall); err != nil {
		return wrap("clock", err)
	}

	now := s.options.Now()
	s.ticker.base = time.Duration(base) * time.Millisecond
	s.ticker.wall = now

	var since time.Duration

	// The first run ended before it noted the time.
	if wall != 0 {
		since = now.Sub(fromStamp(wall))
	}

	s.ticker.base += min(max(since, 0), longestBreak)

	return s.planAgain(ctx, min(since, 0))
}

// KeepTime writes down how much time passed and notices when the clock on the wall was set.
// It returns by how much.
func (s *Store) KeepTime(ctx context.Context) (time.Duration, error) {
	s.ticker.mutex.Lock()

	now, passed := s.options.Now(), s.options.Passed()
	drift := now.Round(0).Sub(s.ticker.wall.Round(0)) - (passed - s.ticker.seen)
	s.ticker.wall, s.ticker.seen = now, passed
	tick := s.ticker.base + passed

	s.ticker.mutex.Unlock()

	if drift.Abs() < jump {
		drift = 0
	}

	if err := s.planAgain(ctx, min(drift, 0)); err != nil {
		return drift, err
	}

	_, err := s.write.ExecContext(ctx, "UPDATE clock SET tick = ?, wall = ?", tick.Milliseconds(), stamp(now))

	return drift, wrap("clock", err)
}

// planAgain moves the next attempts back together with a clock that was set back. They would be late by as much.
// The jump is not known when the server stopped before it noted the wrong time, so what is too far away becomes due.
func (s *Store) planAgain(ctx context.Context, back time.Duration) error {
	if back > -jump {
		back = 0
	}

	now := stamp(s.options.Now())

	result, err := s.write.ExecContext(ctx, `UPDATE deliveries SET next_at = CASE WHEN next_at + ?1 > ?2 THEN ?3 ELSE max(next_at + ?1, 0) END
		WHERE state = 'waiting' AND target_id IN (SELECT id FROM targets) AND next_at > ?4`,
		back.Milliseconds(), now+longestWait.Milliseconds(), now, plannedAfter(back, now))
	if err != nil {
		return wrap("plan again", err)
	}

	count, err := result.RowsAffected()
	if count > 0 {
		s.Queued.Raise()
	}

	return wrap("plan again", err)
}

// plannedAfter limits the search to what has to change.
func plannedAfter(back time.Duration, now int64) int64 {
	if back < 0 {
		return -1
	}

	return now + longestWait.Milliseconds()
}
