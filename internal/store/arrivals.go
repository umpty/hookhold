package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/umpty/hookhold/internal/signature"
)

const (
	batchCount = 256
	batchBytes = 32 << 20
)

// Arrival is a webhook that is about to be stored.
type Arrival struct {
	InboxID    int64
	ReceivedAt time.Time
	Sender     string
	Method     string
	// Path is the request target without the address of the inbox.
	Path      string
	Head      []byte
	Body      []byte
	Signature signature.Result
	// Event is the identifier that the provider gave to the event.
	Event string
}

type arrival struct {
	*Arrival

	uid  string
	done chan error
}

// Add stores a webhook together with its deliveries and returns its identifier.
// When it returns without an error, the webhook is on the disk.
func (s *Store) Add(what *Arrival) (string, error) {
	next := arrival{Arrival: what, uid: strings.ToLower(rand.Text()), done: make(chan error, 1)}

	select {
	case s.arrivals <- next:
		return next.uid, <-next.done
	case <-s.stop:
		return "", ErrClosed
	}
}

func (s *Store) writeArrivals() {
	for {
		select {
		case one := <-s.arrivals:
			s.storeBatch(s.collect(one))
		case <-s.stop:
			return
		}
	}
}

// collect takes everything that waits right now, so that one flush of the disk serves all of it.
func (s *Store) collect(one arrival) []arrival {
	batch := []arrival{one}
	size := len(one.Body)

	for len(batch) < batchCount && size < batchBytes {
		select {
		case one := <-s.arrivals:
			batch = append(batch, one)
			size += len(one.Body)
		default:
			return batch
		}
	}

	return batch
}

func (s *Store) storeBatch(batch []arrival) {
	ctx := context.Background()

	err := s.hasRoom(ctx)
	if err == nil {
		err = s.insert(ctx, batch)
	}

	if err != nil && len(batch) > 1 && !errors.Is(err, ErrFull) {
		for _, one := range batch {
			s.storeBatch([]arrival{one})
		}

		return
	}

	for _, one := range batch {
		one.done <- err
	}

	if err == nil {
		s.Queued.Raise()
		s.Changed.Raise()
	}
}

func (s *Store) insert(ctx context.Context, batch []arrival) error {
	return s.transaction(ctx, func(transaction *sql.Tx) error {
		for _, one := range batch {
			if err := insertOne(ctx, transaction, one); err != nil {
				return err
			}
		}

		return nil
	})
}

func insertOne(ctx context.Context, transaction *sql.Tx, one arrival) error {
	at := stamp(one.ReceivedAt)

	var (
		id      int64
		repeats sql.NullInt64
	)

	row := transaction.QueryRowContext(ctx, `INSERT INTO requests
		(uid, inbox_id, received_at, sender, method, path, size, signature, event, repeats)
		SELECT ?1, id, ?3, ?4, ?5, ?6, ?7, ?8, ?9, (SELECT min(id) FROM requests
			WHERE inbox_id = ?2 AND event = ?9 AND event <> '' AND signature = 'valid' AND ?8 = 'valid')
		FROM inboxes WHERE id = ?2 AND deleted = 0
		RETURNING id, repeats`,
		one.uid, one.InboxID, at, one.Sender, one.Method, one.Path, len(one.Body), string(one.Signature), one.Event)
	if err := row.Scan(&id, &repeats); err != nil {
		return wrap("store request", err)
	}

	_, err := transaction.ExecContext(ctx, `INSERT INTO contents (request_id, head, body) VALUES (?, ?, ?)`,
		id, notNil(one.Head), notNil(one.Body))
	if err != nil {
		return wrap("store content", err)
	}

	if one.Signature != signature.Valid && one.Signature != signature.Unchecked {
		return nil
	}

	// A repeat is only skipped where the first copy arrived or still will. A target that is new or gave up needs it.
	_, err = transaction.ExecContext(ctx, `INSERT INTO deliveries (request_id, target_id, state, next_at, created_at)
		SELECT ?1, id, CASE WHEN skip_repeats AND ?2 AND EXISTS (SELECT 1 FROM requests r JOIN deliveries d ON d.request_id = r.id
			WHERE r.inbox_id = ?4 AND r.event = ?5 AND r.event <> '' AND r.signature = 'valid' AND r.id <> ?1
			AND d.target_id = targets.id AND d.current = 1 AND d.state IN ('waiting', 'delivered')) THEN 'skipped' ELSE 'waiting' END, ?3, ?3
		FROM targets WHERE inbox_id = ?4 AND deleted = 0 ORDER BY id`, id, repeats.Valid, at, one.InboxID, one.Event)

	return wrap("queue", err)
}

func notNil(data []byte) []byte {
	if data == nil {
		return []byte{}
	}

	return data
}
