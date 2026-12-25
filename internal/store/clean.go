package store

import (
	"context"
	"database/sql"
	"time"
)

const (
	cleanCount = 200
	cleanBytes = 64 << 20
	// farAhead is longer than any planned wait. Something later than that was planned by a clock that was wrong.
	farAhead = 24 * time.Hour
	expired  = "expired"
)

// Clean removes a part of what came in before a time and of what belongs to deleted inboxes.
// It returns true when there is more to remove.
func (s *Store) Clean(ctx context.Context, before time.Time) (bool, error) {
	ids, err := s.cleanable(ctx, before)
	if err != nil {
		return false, err
	}

	if err := s.remove(ctx, ids); err != nil {
		return false, err
	}

	if len(ids) == 0 {
		return s.tidy(ctx)
	}

	s.Changed.Raise()

	return true, nil
}

func (s *Store) cleanable(ctx context.Context, before time.Time) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, size FROM (SELECT id, size FROM requests WHERE received_at < ?1 LIMIT ?2)
		UNION SELECT id, size FROM (SELECT r.id, r.size FROM inboxes i JOIN requests r ON r.inbox_id = i.id WHERE i.deleted = 1 LIMIT ?2)`,
		stamp(before), cleanCount)
	if err != nil {
		return nil, wrap("clean", err)
	}

	var (
		ids   []int64
		total int64
	)

	_, err = collectRows(rows, func(scan func(...any) error) (struct{}, error) {
		var id, size int64

		failure := scan(&id, &size)
		if total == 0 || total+size < cleanBytes {
			ids = append(ids, id)
		}

		total += size

		return struct{}{}, wrap("clean", failure)
	})

	return ids, err
}

func (s *Store) remove(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}

	now := stamp(s.options.Now())

	return s.transaction(ctx, func(transaction *sql.Tx) error {
		for _, id := range ids {
			// What never arrived anywhere is counted, so that it does not vanish without a word.
			_, err := transaction.ExecContext(ctx, `INSERT INTO refusals (inbox_id, reason, count, last_at)
				SELECT r.inbox_id, ?1, 1, ?2 FROM requests r JOIN inboxes i ON i.id = r.inbox_id AND i.deleted = 0
				WHERE r.id = ?3 AND EXISTS (SELECT 1 FROM deliveries WHERE request_id = r.id AND state = 'waiting')
				ON CONFLICT DO UPDATE SET count = count + 1, last_at = excluded.last_at`, expired, now, id)
			if err != nil {
				return wrap("clean", err)
			}

			if _, err := transaction.ExecContext(ctx, "DELETE FROM requests WHERE id = ?", id); err != nil {
				return wrap("clean", err)
			}
		}

		return nil
	})
}

func (s *Store) tidy(ctx context.Context) (bool, error) {
	now := s.options.Now()

	for _, step := range []struct {
		query     string
		arguments []any
	}{
		{"DELETE FROM targets WHERE inbox_id IN (SELECT id FROM inboxes WHERE deleted = 1)", nil},
		{"DELETE FROM inboxes WHERE deleted = 1", nil},
		{"UPDATE deliveries SET next_at = ? WHERE state = 'waiting' AND next_at > ?", []any{stamp(now), stamp(now.Add(farAhead))}},
	} {
		if _, err := s.write.ExecContext(ctx, step.query, step.arguments...); err != nil {
			return false, wrap("clean", err)
		}
	}

	return s.shrink(ctx)
}

// shrink gives a part of the free pages back to the disk and tells whether it is worth to go on.
func (s *Store) shrink(ctx context.Context) (bool, error) {
	before, err := s.freePages(ctx)
	if err != nil || before == 0 {
		return false, err
	}

	// The pragma only works while its rows are read.
	rows, err := s.write.QueryContext(ctx, "PRAGMA incremental_vacuum(4096)")
	if err != nil {
		return false, wrap("shrink", err)
	}

	if _, err = collectRows(rows, func(func(...any) error) (struct{}, error) { return struct{}{}, nil }); err != nil {
		return false, err
	}

	after, err := s.freePages(ctx)

	return after > 0 && after < before, err
}

func (s *Store) freePages(ctx context.Context) (int64, error) {
	var count int64

	err := s.write.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&count)

	return count, wrap("shrink", err)
}
