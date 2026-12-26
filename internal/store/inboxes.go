package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/umpty/hookhold/internal/signature"
)

// Inbox is one address that catches webhooks.
type Inbox struct {
	ID        int64
	Key       string
	Name      string
	Scheme    signature.Scheme
	CreatedAt time.Time
}

// Refusal counts webhooks that were not stored.
type Refusal struct {
	Reason string
	Count  int64
	LastAt time.Time
}

// InboxState is an inbox with what an overview shows.
type InboxState struct {
	Inbox

	LastAt   time.Time
	Waiting  int64
	Failed   int64
	Unsigned int64
	Refused  []Refusal
}

const inboxColumns = "id, key, name, provider, secrets, endpoint, created_at"

func scanInbox(scan func(...any) error, more ...any) (Inbox, error) {
	var (
		inbox   Inbox
		secrets string
		created int64
	)

	err := scan(append([]any{
		&inbox.ID, &inbox.Key, &inbox.Name, &inbox.Scheme.Provider, &secrets, &inbox.Scheme.Endpoint, &created,
	}, more...)...)
	if err != nil {
		return inbox, wrap("inbox", err)
	}

	inbox.CreatedAt = fromStamp(created)
	err = json.Unmarshal([]byte(secrets), &inbox.Scheme.Secrets)

	return inbox, wrap("inbox", err)
}

// CreateInbox makes an inbox with a new address.
func (s *Store) CreateInbox(ctx context.Context, name string, scheme signature.Scheme) (Inbox, error) {
	inbox := Inbox{
		Key:       strings.ToLower(rand.Text()),
		Name:      name,
		Scheme:    scheme,
		CreatedAt: s.options.Now().UTC().Truncate(time.Millisecond),
	}

	secrets, err := json.Marshal(notEmpty(scheme.Secrets))
	if err != nil {
		return inbox, wrap("secrets", err)
	}

	err = s.write.QueryRowContext(ctx, `INSERT INTO inboxes (key, name, provider, secrets, endpoint, created_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
		inbox.Key, name, string(scheme.Provider), string(secrets), scheme.Endpoint, stamp(inbox.CreatedAt)).Scan(&inbox.ID)
	if err != nil {
		return inbox, wrap("create inbox", err)
	}

	s.Changed.Raise()

	return inbox, nil
}

// UpdateInbox changes the name and the signatures of an inbox. Its address stays.
func (s *Store) UpdateInbox(ctx context.Context, inbox *Inbox) error {
	secrets, err := json.Marshal(notEmpty(inbox.Scheme.Secrets))
	if err != nil {
		return wrap("secrets", err)
	}

	defer s.Changed.Raise()

	return s.change(ctx, "update inbox",
		"UPDATE inboxes SET name = ?, provider = ?, secrets = ?, endpoint = ? WHERE id = ? AND deleted = 0",
		inbox.Name, string(inbox.Scheme.Provider), string(secrets), inbox.Scheme.Endpoint, inbox.ID)
}

// DeleteInbox closes the address at once. Clean removes what it holds.
func (s *Store) DeleteInbox(ctx context.Context, id int64) error {
	defer s.Changed.Raise()
	defer s.Queued.Raise()

	return s.transaction(ctx, func(transaction *sql.Tx) error {
		_, err := transaction.ExecContext(ctx, "UPDATE targets SET deleted = 1, url = '', token_hash = NULL WHERE inbox_id = ?", id)
		if err != nil {
			return wrap("delete targets", err)
		}

		_, err = transaction.ExecContext(ctx, "UPDATE inboxes SET deleted = 1, secrets = '[]' WHERE id = ?", id)

		return wrap("delete inbox", err)
	})
}

// InboxByKey finds the inbox of an address.
func (s *Store) InboxByKey(ctx context.Context, key string) (Inbox, error) {
	return scanInbox(s.read.QueryRowContext(ctx, "SELECT "+inboxColumns+" FROM inboxes WHERE key = ? AND deleted = 0", key).Scan)
}

// Inbox finds an inbox by its number.
func (s *Store) Inbox(ctx context.Context, id int64) (Inbox, error) {
	return scanInbox(s.read.QueryRowContext(ctx, "SELECT "+inboxColumns+" FROM inboxes WHERE id = ? AND deleted = 0", id).Scan)
}

// Inboxes lists all inboxes by name, with their state.
func (s *Store) Inboxes(ctx context.Context) ([]InboxState, error) {
	refused, err := s.refusals(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := s.read.QueryContext(ctx, "SELECT "+inboxColumns+`,
		coalesce((SELECT received_at FROM requests WHERE inbox_id = i.id ORDER BY id DESC LIMIT 1), 0),
		(SELECT coalesce(sum((SELECT count(*) FROM deliveries WHERE target_id = t.id AND state = 'waiting')), 0)
			FROM targets t WHERE t.inbox_id = i.id),
		(SELECT coalesce(sum((SELECT count(*) FROM deliveries WHERE target_id = t.id AND state = 'failed' AND current = 1)), 0)
			FROM targets t WHERE t.inbox_id = i.id),
		(SELECT count(*) FROM requests r WHERE r.signature NOT IN ('valid', 'unchecked') AND r.inbox_id = i.id)
		FROM inboxes i WHERE deleted = 0 ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, wrap("inboxes", err)
	}

	return collectRows(rows, func(scan func(...any) error) (InboxState, error) {
		var (
			state InboxState
			last  int64
		)

		inbox, err := scanInbox(scan, &last, &state.Waiting, &state.Failed, &state.Unsigned)
		state.Inbox = inbox
		state.Refused = refused[inbox.ID]

		if last > 0 {
			state.LastAt = fromStamp(last)
		}

		return state, err
	})
}

// Refuse counts a webhook that was not stored.
func (s *Store) Refuse(ctx context.Context, inboxID int64, reason string, count int64) error {
	defer s.Changed.Raise()

	_, err := s.write.ExecContext(ctx, `INSERT INTO refusals (inbox_id, reason, count, last_at)
		SELECT id, ?2, ?3, ?4 FROM inboxes WHERE id = ?1
		ON CONFLICT DO UPDATE SET count = count + excluded.count, last_at = excluded.last_at`,
		inboxID, reason, count, stamp(s.options.Now()))

	return wrap("count refusal", err)
}

// ForgetRefusals sets the counts of an inbox back to nothing.
func (s *Store) ForgetRefusals(ctx context.Context, inboxID int64) error {
	defer s.Changed.Raise()

	_, err := s.write.ExecContext(ctx, "DELETE FROM refusals WHERE inbox_id = ?", inboxID)

	return wrap("forget refusals", err)
}

func (s *Store) refusals(ctx context.Context) (map[int64][]Refusal, error) {
	rows, err := s.read.QueryContext(ctx, "SELECT inbox_id, reason, count, last_at FROM refusals ORDER BY inbox_id, last_at DESC, reason")
	if err != nil {
		return nil, wrap("refusals", err)
	}

	refused := map[int64][]Refusal{}

	_, err = collectRows(rows, func(scan func(...any) error) (struct{}, error) {
		var (
			inbox, last int64
			refusal     Refusal
		)

		failure := scan(&inbox, &refusal.Reason, &refusal.Count, &last)
		refusal.LastAt = fromStamp(last)
		refused[inbox] = append(refused[inbox], refusal)

		return struct{}{}, wrap("refusals", failure)
	})

	return refused, err
}

func notEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}

	return list
}

func collectRows[T any](rows *sql.Rows, scan func(func(...any) error) (T, error)) (list []T, err error) {
	defer func() { err = errors.Join(err, wrap("read", rows.Close())) }()

	for rows.Next() {
		one, err := scan(rows.Scan)
		if err != nil {
			return nil, err
		}

		list = append(list, one)
	}

	return list, wrap("read", rows.Err())
}
