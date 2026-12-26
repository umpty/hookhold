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
	// rowBytes is what a webhook takes in the file besides its head and body, with its rows in all indexes.
	rowBytes = 4 << 10

	// What was not accepted may take only a small part of the storage, so that a stranger cannot fill it.
	unsignedCount = 1000
	unsignedBytes = 64 << 20
	unsignedShare = 20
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

	var size int64
	for _, one := range batch {
		size += int64(len(one.Head)) + int64(len(one.Body)) + rowBytes
	}

	results := make([]error, len(batch))

	err := s.takeRoom(ctx, size)
	if err == nil {
		err = s.insert(ctx, batch, results)
	}

	if err != nil && len(batch) > 1 {
		for _, one := range batch {
			s.storeBatch([]arrival{one})
		}

		return
	}

	for index, one := range batch {
		one.done <- errors.Join(err, results[index])
	}

	if err == nil {
		s.Queued.Raise()
		s.Changed.Raise()
	}
}

// insert stores a batch in one transaction. What is refused by itself does not hold up the others.
func (s *Store) insert(ctx context.Context, batch []arrival, results []error) error {
	return s.transaction(ctx, func(transaction *sql.Tx) error {
		for index, one := range batch {
			err := s.insertOne(ctx, transaction, one)

			switch {
			case errors.Is(err, ErrUnsigned), errors.Is(err, ErrNotFound):
				results[index] = err
			case err != nil:
				return err
			}
		}

		return nil
	})
}

func (s *Store) insertOne(ctx context.Context, transaction *sql.Tx, one arrival) error {
	at := stamp(one.ReceivedAt)
	signed := one.Signature == signature.Valid || one.Signature == signature.Unchecked

	if !signed {
		if err := s.mayKeepUnsigned(ctx, transaction, one); err != nil {
			return err
		}
	}

	var (
		id      int64
		repeats sql.NullInt64
	)

	row := transaction.QueryRowContext(ctx, `INSERT INTO requests
		(uid, inbox_id, received_at, sender, method, path, size, signature, event, repeats, tick)
		SELECT ?1, id, ?3, ?4, ?5, ?6, ?7, ?8, ?9, (SELECT min(id) FROM requests
			WHERE inbox_id = ?2 AND event = ?9 AND event <> '' AND signature = 'valid' AND ?8 = 'valid'), ?10
		FROM inboxes WHERE id = ?2 AND deleted = 0
		RETURNING id, repeats`,
		one.uid, one.InboxID, at, one.Sender, one.Method, one.Path, len(one.Body), string(one.Signature), one.Event,
		s.tick().Milliseconds())
	if err := row.Scan(&id, &repeats); err != nil {
		return wrap("store request", err)
	}

	_, err := transaction.ExecContext(ctx, `INSERT INTO contents (request_id, head, body) VALUES (?, ?, ?)`,
		id, notNil(one.Head), notNil(one.Body))
	if err != nil {
		return wrap("store content", err)
	}

	if !signed {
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

// mayKeepUnsigned limits what an inbox holds with a bad signature.
func (s *Store) mayKeepUnsigned(ctx context.Context, transaction *sql.Tx, one arrival) error {
	var count, size int64

	row := transaction.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size), 0) FROM requests
		WHERE inbox_id = ? AND signature NOT IN ('valid', 'unchecked')`, one.InboxID)
	if err := row.Scan(&count, &size); err != nil {
		return wrap("count bad signatures", err)
	}

	limit := int64(unsignedBytes)
	if s.options.MaxStorage > 0 {
		limit = min(limit, s.options.MaxStorage/unsignedShare)
	}

	if count >= unsignedCount || size+int64(len(one.Body)) > limit {
		return ErrUnsigned
	}

	return nil
}

func notNil(data []byte) []byte {
	if data == nil {
		return []byte{}
	}

	return data
}
