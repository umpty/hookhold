package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"strings"
	"time"
)

// Kind is the way a target gets its webhooks.
type Kind string

// The kinds of targets.
const (
	// Address is called by the server.
	Address Kind = "address"
	// Connection connects by itself.
	Connection Kind = "connection"
)

// Target is a program that gets the webhooks of an inbox.
type Target struct {
	ID      int64
	InboxID int64
	Name    string
	Kind    Kind
	URL     string
	// Internal allows addresses in private networks.
	Internal bool
	// PassPath adds the path below the address of the inbox to the URL.
	PassPath bool
	// KeepOrder sends one at a time and lets a failing one hold the others.
	KeepOrder bool
	// SkipRepeats leaves out what the provider sent again.
	SkipRepeats bool
	Paused      bool
	CreatedAt   time.Time
}

// TargetState is a target with the size of its queue.
type TargetState struct {
	Target

	Waiting int64
	Failed  int64
	// NextAt is when the next attempt is due.
	NextAt time.Time
	// LastAt and LastError describe the latest attempt. The error is empty when it succeeded.
	LastAt    time.Time
	LastError string
}

const targetColumns = "id, inbox_id, name, kind, url, internal, pass_path, keep_order, skip_repeats, paused, created_at"

func scanTarget(scan func(...any) error, more ...any) (Target, error) {
	var (
		target  Target
		created int64
	)

	err := scan(append([]any{
		&target.ID, &target.InboxID, &target.Name, &target.Kind, &target.URL, &target.Internal,
		&target.PassPath, &target.KeepOrder, &target.SkipRepeats, &target.Paused, &created,
	}, more...)...)
	target.CreatedAt = fromStamp(created)

	return target, wrap("target", err)
}

// CreateTarget adds a target and returns it with its number.
func (s *Store) CreateTarget(ctx context.Context, wanted *Target) (Target, error) {
	target := *wanted
	target.CreatedAt = s.options.Now().UTC().Truncate(time.Millisecond)

	err := s.write.QueryRowContext(ctx, `INSERT INTO targets
		(inbox_id, name, kind, url, internal, pass_path, keep_order, skip_repeats, paused, created_at)
		SELECT id, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM inboxes WHERE id = ? AND deleted = 0 RETURNING id`,
		target.Name, string(target.Kind), target.URL, target.Internal, target.PassPath, target.KeepOrder,
		target.SkipRepeats, target.Paused, stamp(target.CreatedAt), target.InboxID).Scan(&target.ID)
	if err != nil {
		return target, wrap("create target", err)
	}

	s.Changed.Raise()
	s.Queued.Raise()

	return target, nil
}

// UpdateTarget changes everything about a target but its kind and its inbox.
func (s *Store) UpdateTarget(ctx context.Context, target *Target) error {
	defer s.Changed.Raise()
	defer s.Queued.Raise()

	return s.change(ctx, "update target", `UPDATE targets SET name = ?, url = ?, internal = ?, pass_path = ?,
		keep_order = ?, skip_repeats = ?, paused = ? WHERE id = ? AND deleted = 0`,
		target.Name, target.URL, target.Internal, target.PassPath, target.KeepOrder, target.SkipRepeats, target.Paused, target.ID)
}

// DeleteTarget ends a target. Its history stays with the webhooks, what waited is skipped.
func (s *Store) DeleteTarget(ctx context.Context, id int64) error {
	defer s.Changed.Raise()
	defer s.Queued.Raise()

	return s.transaction(ctx, func(transaction *sql.Tx) error {
		_, err := transaction.ExecContext(ctx, "UPDATE deliveries SET state = 'skipped' WHERE target_id = ? AND state = 'waiting'", id)
		if err != nil {
			return wrap("delete target", err)
		}

		_, err = transaction.ExecContext(ctx, "UPDATE targets SET deleted = 1, url = '', token_hash = NULL WHERE id = ?", id)

		return wrap("delete target", err)
	})
}

// Target finds a target by its number.
func (s *Store) Target(ctx context.Context, id int64) (Target, error) {
	return scanTarget(s.read.QueryRowContext(ctx, "SELECT "+targetColumns+" FROM targets WHERE id = ? AND deleted = 0", id).Scan)
}

// TargetByToken finds the target that connects with a token.
func (s *Store) TargetByToken(ctx context.Context, token string) (Target, error) {
	hash := sha256.Sum256([]byte(token))

	return scanTarget(s.read.QueryRowContext(ctx,
		"SELECT "+targetColumns+" FROM targets WHERE token_hash = ? AND kind = 'connection' AND deleted = 0", hash[:]).Scan)
}

// NewToken gives a target a new token and returns it. Only its hash is kept, and the previous one stops working.
func (s *Store) NewToken(ctx context.Context, id int64) (string, error) {
	token := strings.ToLower(rand.Text() + rand.Text())
	hash := sha256.Sum256([]byte(token))

	// Whoever waits with the previous token has to notice.
	defer s.Queued.Raise()

	return token, s.change(ctx, "new token",
		"UPDATE targets SET token_hash = ? WHERE id = ? AND kind = 'connection' AND deleted = 0", hash[:], id)
}

// Targets lists the targets of an inbox by name, with their state.
func (s *Store) Targets(ctx context.Context, inboxID int64) ([]TargetState, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT "+targetColumns+`,
		(SELECT count(*) FROM deliveries WHERE target_id = t.id AND state = 'waiting'),
		(SELECT count(*) FROM deliveries WHERE target_id = t.id AND state = 'failed' AND current = 1),
		coalesce((SELECT min(next_at) FROM deliveries WHERE target_id = t.id AND state = 'waiting'), 0), last_at, last_error
		FROM targets t WHERE inbox_id = ? AND deleted = 0 ORDER BY name COLLATE NOCASE, id`, inboxID)
	if err != nil {
		return nil, wrap("targets", err)
	}

	return collectRows(rows, func(scan func(...any) error) (TargetState, error) {
		var (
			state      TargetState
			next, last int64
		)

		target, err := scanTarget(scan, &state.Waiting, &state.Failed, &next, &last, &state.LastError)
		state.Target = target

		if next > 0 {
			state.NextAt = fromStamp(next)
		}

		if last > 0 {
			state.LastAt = fromStamp(last)
		}

		return state, err
	})
}

// ActiveTargets lists the targets that the server has to call.
func (s *Store) ActiveTargets(ctx context.Context) ([]Target, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT "+targetColumns+
		" FROM targets WHERE kind = 'address' AND paused = 0 AND deleted = 0 ORDER BY id")
	if err != nil {
		return nil, wrap("targets", err)
	}

	return collectRows(rows, func(scan func(...any) error) (Target, error) { return scanTarget(scan) })
}
