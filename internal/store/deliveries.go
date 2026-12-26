package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// State is how far a delivery is.
type State string

// The states of a delivery.
const (
	Waiting   State = "waiting"
	Delivered State = "delivered"
	Failed    State = "failed"
	Skipped   State = "skipped"
)

const replayBatch = 1000

// Delivery is a webhook on its way to one target.
type Delivery struct {
	Content

	ID         int64
	TargetID   int64
	UID        string
	Method     string
	Path       string
	ReceivedAt time.Time
	// Tries counts the attempts since the webhook came in or was replayed last.
	Tries int
	// Attempt numbers the attempts of this delivery from one.
	Attempt int
	// Replay is set when the owner sent it again.
	Replay bool
}

// Attempt is one call of a target.
type Attempt struct {
	StartedAt time.Time
	Duration  time.Duration
	// Status is the HTTP status, or zero when there was no answer.
	Status int
	Error  string
	// Answer is the start of the body that the target sent back.
	Answer []byte
}

// Outcome is what an attempt means for its delivery.
type Outcome struct {
	State  State
	NextAt time.Time
}

// DeliveryState is a delivery with its history, as a page shows it.
type DeliveryState struct {
	ID         int64
	Target     string
	TargetID   int64
	TargetGone bool
	Paused     bool
	Kind       Kind
	State      State
	Replay     bool
	NextAt     time.Time
	CreatedAt  time.Time
	Attempts   []Attempt
}

// Pending is a delivery that can start.
type Pending struct {
	ID int64
	// Size is the size of the body.
	Size int64
}

// Due returns deliveries of a target that can start now, and when the next one after them is due.
// With KeepOrder that is at most the first one that waits.
func (s *Store) Due(ctx context.Context, target *Target, limit int) (due []Pending, next time.Time, err error) {
	const query = `SELECT d.id, r.size, d.next_at FROM deliveries d JOIN requests r ON r.id = d.request_id
		WHERE d.target_id = ? AND d.state = 'waiting' ORDER BY `

	now := stamp(s.options.Now())
	order := "d.next_at, d.id LIMIT ?"

	if target.KeepOrder {
		order, limit = "d.id LIMIT ?", 1
	}

	rows, err := s.read.QueryContext(ctx, query+order, target.ID, limit)
	if err != nil {
		return nil, next, wrap("queue", err)
	}

	_, err = collectRows(rows, func(scan func(...any) error) (struct{}, error) {
		var (
			one Pending
			at  int64
		)

		failure := scan(&one.ID, &one.Size, &at)

		switch {
		case failure != nil:
		case at <= now:
			due = append(due, one)
		case next.IsZero():
			next = fromStamp(at)
		}

		return struct{}{}, wrap("queue", failure)
	})

	return due, next, err
}

// Delivery loads a delivery that still waits.
func (s *Store) Delivery(ctx context.Context, id int64) (Delivery, error) {
	var (
		delivery Delivery
		received int64
	)

	err := s.read.QueryRowContext(ctx, `SELECT d.id, d.target_id, r.uid, r.method, r.path, r.received_at, d.tries, d.replay, c.head, c.body,
		(SELECT count(*) + 1 FROM attempts WHERE delivery_id = d.id)
		FROM deliveries d JOIN requests r ON r.id = d.request_id JOIN contents c ON c.request_id = r.id
		WHERE d.id = ? AND d.state = 'waiting'`, id).Scan(&delivery.ID, &delivery.TargetID, &delivery.UID, &delivery.Method, &delivery.Path, &received,
		&delivery.Tries, &delivery.Replay, &delivery.Head, &delivery.Body, &delivery.Attempt)
	delivery.ReceivedAt = fromStamp(received)

	return delivery, wrap("delivery", err)
}

// Finish notes an attempt and what follows from it. A delivery that was ended meanwhile keeps its state,
// unless the attempt succeeded.
func (s *Store) Finish(ctx context.Context, id int64, attempt *Attempt, outcome Outcome) error {
	defer s.Changed.Raise()
	defer s.Queued.Raise()

	return s.transaction(ctx, func(transaction *sql.Tx) error {
		_, err := transaction.ExecContext(ctx, `INSERT INTO attempts (delivery_id, started_at, duration, status, error, answer)
			SELECT id, ?, ?, ?, ?, ? FROM deliveries WHERE id = ?`, stamp(attempt.StartedAt), attempt.Duration.Milliseconds(),
			attempt.Status, attempt.Error, notNil(attempt.Answer), id)
		if err != nil {
			return wrap("note attempt", err)
		}

		_, err = transaction.ExecContext(ctx, `UPDATE deliveries SET state = ?1, tries = tries + 1, next_at = ?2
			WHERE id = ?3 AND (state = 'waiting' OR ?1 = 'delivered')`, string(outcome.State), stamp(outcome.NextAt), id)
		if err != nil {
			return wrap("note outcome", err)
		}

		_, err = transaction.ExecContext(ctx, `UPDATE targets SET last_at = ?, last_error = ?
			WHERE id = (SELECT target_id FROM deliveries WHERE id = ?)`, stamp(attempt.StartedAt), attempt.Error, id)

		return wrap("note outcome", err)
	})
}

// RetryNow makes everything that waits for a target due.
func (s *Store) RetryNow(ctx context.Context, targetID int64) error {
	defer s.Changed.Raise()
	defer s.Queued.Raise()

	now := stamp(s.options.Now())
	_, err := s.write.ExecContext(ctx,
		"UPDATE deliveries SET next_at = ?1 WHERE target_id = ?2 AND state = 'waiting' AND next_at > ?1", now, targetID)

	return wrap("retry", err)
}

// SkipWaiting ends everything that waits for a target without sending it.
func (s *Store) SkipWaiting(ctx context.Context, targetID int64) error {
	defer s.Changed.Raise()

	_, err := s.write.ExecContext(ctx, "UPDATE deliveries SET state = 'skipped' WHERE target_id = ? AND state = 'waiting'", targetID)

	return wrap("skip", err)
}

// Replay sends requests to a target again, in the order in which they arrived, and tells how many.
// One that still waits for this target is made due instead of being sent twice.
func (s *Store) Replay(ctx context.Context, uids []string, targetID int64) (int, error) {
	ids := make([]int64, 0, len(uids))

	for _, uid := range uids {
		var id int64

		err := s.read.QueryRowContext(ctx, `SELECT r.id FROM requests r JOIN targets t ON t.inbox_id = r.inbox_id
			WHERE r.uid = ? AND t.id = ? AND t.deleted = 0`, uid, targetID).Scan(&id)
		if err != nil {
			return 0, wrap("replay", err)
		}

		ids = append(ids, id)
	}

	return s.requeue(ctx, ids, targetID)
}

// ReplayAll sends everything that the filter finds up to a number to a target again, and tells how many.
func (s *Store) ReplayAll(ctx context.Context, filter Filter, newest, targetID int64) (int, error) {
	target, err := s.Target(ctx, targetID)
	if err != nil {
		return 0, err
	}

	filter.InboxID = target.InboxID

	var total int

	for after := int64(0); ; {
		ids, err := s.matching(ctx, filter, after, newest, replayBatch)
		if err != nil {
			return total, err
		}

		count, err := s.requeue(ctx, ids, targetID)
		total += count

		if err != nil || len(ids) < replayBatch {
			return total, err
		}

		after = ids[len(ids)-1]
	}
}

// Count tells how many requests the filter finds up to a number.
func (s *Store) Count(ctx context.Context, filter Filter, newest int64) (int, error) {
	query, arguments := filter.query("SELECT count(*) FROM requests r JOIN inboxes i ON i.id = r.inbox_id AND i.deleted = 0", "r.id <= ?")

	var count int

	err := s.read.QueryRowContext(ctx, query, append(arguments, newest)...).Scan(&count)

	return count, wrap("count", err)
}

func (s *Store) matching(ctx context.Context, filter Filter, after, newest int64, limit int) ([]int64, error) {
	query, arguments := filter.query("SELECT r.id FROM requests r", "r.id > ?", "r.id <= ?")

	rows, err := s.read.QueryContext(ctx, query+" ORDER BY r.id LIMIT ?", append(arguments, after, newest, limit)...)
	if err != nil {
		return nil, wrap("replay", err)
	}

	return collectRows(rows, func(scan func(...any) error) (int64, error) {
		var id int64

		err := scan(&id)

		return id, wrap("replay", err)
	})
}

func (s *Store) requeue(ctx context.Context, ids []int64, targetID int64) (int, error) {
	defer s.Changed.Raise()
	defer s.Queued.Raise()

	now := stamp(s.options.Now())

	err := s.transaction(ctx, func(transaction *sql.Tx) error {
		for _, id := range ids {
			if err := requeueOne(ctx, transaction, id, targetID, now); err != nil {
				return wrap("replay", err)
			}
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	return len(ids), nil
}

func requeueOne(ctx context.Context, transaction *sql.Tx, id, targetID, now int64) error {
	result, err := transaction.ExecContext(ctx, `UPDATE deliveries SET tries = 0, next_at = min(next_at, ?)
		WHERE request_id = ? AND target_id = ? AND state = 'waiting'`, now, id, targetID)
	if err != nil {
		return wrap("waiting", err)
	}

	waiting, err := result.RowsAffected()
	if err != nil || waiting > 0 {
		return wrap("waiting", err)
	}

	_, err = transaction.ExecContext(ctx,
		"UPDATE deliveries SET current = 0 WHERE request_id = ? AND target_id = ? AND current = 1", id, targetID)
	if err != nil {
		return wrap("earlier", err)
	}

	_, err = transaction.ExecContext(ctx, `INSERT INTO deliveries (request_id, target_id, state, replay, next_at, created_at)
		VALUES (?1, ?2, 'waiting', 1, ?3, ?3)`, id, targetID, now)

	return wrap("queue", err)
}

// Deliveries lists the deliveries of a request with every attempt, the latest delivery first.
func (s *Store) Deliveries(ctx context.Context, requestID int64) (list []DeliveryState, err error) {
	// One transaction, so that a delivery and its attempts are from the same moment.
	snapshot, err := s.read.BeginTx(ctx, nil)
	if err != nil {
		return nil, wrap("deliveries", err)
	}

	defer func() { err = errors.Join(err, wrap("deliveries", snapshot.Commit())) }()

	list, err = deliveries(ctx, snapshot, requestID)

	for index := range list {
		if err == nil {
			list[index].Attempts, err = attempts(ctx, snapshot, list[index].ID)
		}
	}

	return list, err
}

func deliveries(ctx context.Context, snapshot *sql.Tx, requestID int64) ([]DeliveryState, error) {
	rows, err := snapshot.QueryContext(ctx, `SELECT d.id, t.name, t.id, t.deleted, t.paused, t.kind, d.state, d.replay, d.next_at, d.created_at
		FROM deliveries d JOIN targets t ON t.id = d.target_id WHERE d.request_id = ? ORDER BY d.id DESC`, requestID)
	if err != nil {
		return nil, wrap("deliveries", err)
	}

	return collectRows(rows, func(scan func(...any) error) (DeliveryState, error) {
		var (
			state         DeliveryState
			next, created int64
		)

		failure := scan(&state.ID, &state.Target, &state.TargetID, &state.TargetGone, &state.Paused, &state.Kind, &state.State,
			&state.Replay, &next, &created)
		state.NextAt, state.CreatedAt = fromStamp(next), fromStamp(created)

		return state, wrap("deliveries", failure)
	})
}

func attempts(ctx context.Context, snapshot *sql.Tx, deliveryID int64) ([]Attempt, error) {
	rows, err := snapshot.QueryContext(ctx,
		"SELECT started_at, duration, status, error, answer FROM attempts WHERE delivery_id = ? ORDER BY id DESC", deliveryID)
	if err != nil {
		return nil, wrap("attempts", err)
	}

	return collectRows(rows, func(scan func(...any) error) (Attempt, error) {
		var (
			attempt           Attempt
			started, duration int64
		)

		err := scan(&started, &duration, &attempt.Status, &attempt.Error, &attempt.Answer)
		attempt.StartedAt = fromStamp(started)
		attempt.Duration = time.Duration(duration) * time.Millisecond

		return attempt, wrap("attempts", err)
	})
}
