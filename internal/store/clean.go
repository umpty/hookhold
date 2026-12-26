package store

import (
	"context"
	"database/sql"
	"time"
)

const (
	cleanCount = 200
	cleanBytes = 64 << 20
	expired    = "expired"
)

// Cleaned is what one step of cleaning did.
type Cleaned struct {
	// Undelivered counts webhooks that were deleted while they still waited for a target.
	Undelivered int64
	// More is set when there is more to do.
	More bool
}

// Clean removes a part of what is older than a duration and of what belongs to deleted inboxes.
func (s *Store) Clean(ctx context.Context, keep time.Duration) (Cleaned, error) {
	ids, err := s.cleanable(ctx, s.tick()-keep)
	if err != nil {
		return Cleaned{}, err
	}

	if len(ids) == 0 {
		more, err := s.tidy(ctx)

		return Cleaned{More: more}, err
	}

	undelivered, err := s.remove(ctx, ids)
	if err != nil {
		return Cleaned{}, err
	}

	s.Changed.Raise()

	return Cleaned{Undelivered: undelivered, More: true}, nil
}

// Delete removes requests that the owner chose, and tells how many.
func (s *Store) Delete(ctx context.Context, uids []string) (int, error) {
	ids := make([]int64, 0, len(uids))

	for _, uid := range uids {
		request, err := s.Request(ctx, uid)
		if err != nil {
			return 0, err
		}

		ids = append(ids, request.ID)
	}

	defer s.Changed.Raise()

	return len(ids), s.transaction(ctx, func(transaction *sql.Tx) error { return deleteRequests(ctx, transaction, ids) })
}

// DeleteAll removes every request that the filter finds up to a number, and tells how many.
func (s *Store) DeleteAll(ctx context.Context, filter Filter, newest int64) (int, error) {
	defer s.Changed.Raise()

	for total := 0; ; {
		ids, err := s.matching(ctx, filter, 0, newest, cleanCount)
		if err != nil || len(ids) == 0 {
			return total, err
		}

		if err := s.transaction(ctx, func(transaction *sql.Tx) error { return deleteRequests(ctx, transaction, ids) }); err != nil {
			return total, err
		}

		total += len(ids)
	}
}

func (s *Store) cleanable(ctx context.Context, before time.Duration) ([]int64, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, size FROM (SELECT id, size FROM requests WHERE tick < ?1 LIMIT ?2)
		UNION SELECT id, size FROM (SELECT r.id, r.size FROM inboxes i JOIN requests r ON r.inbox_id = i.id WHERE i.deleted = 1 LIMIT ?2)`,
		before.Milliseconds(), cleanCount)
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

// remove deletes what is too old. What never arrived anywhere is counted, so that it does not vanish without a word.
func (s *Store) remove(ctx context.Context, ids []int64) (undelivered int64, err error) {
	now := stamp(s.options.Now())

	err = s.transaction(ctx, func(transaction *sql.Tx) error {
		for _, id := range ids {
			result, err := transaction.ExecContext(ctx, `INSERT INTO refusals (inbox_id, reason, count, last_at)
				SELECT r.inbox_id, ?1, 1, ?2 FROM requests r JOIN inboxes i ON i.id = r.inbox_id AND i.deleted = 0
				WHERE r.id = ?3 AND EXISTS (SELECT 1 FROM deliveries WHERE request_id = r.id AND state = 'waiting')
				ON CONFLICT DO UPDATE SET count = count + 1, last_at = excluded.last_at`, expired, now, id)
			if err != nil {
				return wrap("clean", err)
			}

			counted, err := result.RowsAffected()
			if err != nil {
				return wrap("clean", err)
			}

			undelivered += counted
		}

		return deleteRequests(ctx, transaction, ids)
	})

	return undelivered, err
}

func deleteRequests(ctx context.Context, transaction *sql.Tx, ids []int64) error {
	for _, id := range ids {
		if _, err := transaction.ExecContext(ctx, "DELETE FROM requests WHERE id = ?", id); err != nil {
			return wrap("delete", err)
		}
	}

	return nil
}

func (s *Store) tidy(ctx context.Context) (bool, error) {
	for _, query := range []string{
		"DELETE FROM targets WHERE inbox_id IN (SELECT id FROM inboxes WHERE deleted = 1)",
		"DELETE FROM inboxes WHERE deleted = 1",
	} {
		if _, err := s.write.ExecContext(ctx, query); err != nil {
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
