package store

import "context"

// OpenWith opens a database whose format has these further steps.
func OpenWith(ctx context.Context, options Options, steps ...string) (*Store, error) {
	store, err := Open(ctx, options)
	if err != nil {
		return nil, err
	}

	err = store.migrate(ctx, len(migrations()), append(migrations(), steps...))

	return store, err
}

// Exec changes the database in a way that the program never does.
func (s *Store) Exec(ctx context.Context, query string) error {
	_, err := s.write.ExecContext(ctx, query)

	return err //nolint:wrapcheck // only for tests
}

// Pragma returns a setting of the connection that writes.
func (s *Store) Pragma(ctx context.Context, name string) (string, error) {
	var value string

	err := s.write.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value)

	return value, err //nolint:wrapcheck // only for tests
}

// Held returns what the inboxes are said to hold, and what they really hold.
func (s *Store) Held(ctx context.Context) (noted, found string, err error) {
	err = s.read.QueryRowContext(ctx, `SELECT
		(SELECT group_concat(inbox_id || signature || count || ' ' || size) FROM (SELECT * FROM holdings WHERE count > 0 ORDER BY 1, 2)),
		(SELECT group_concat(inbox_id || signature || count || ' ' || size) FROM (SELECT r.inbox_id, r.signature, count(*) AS count,
			sum(4096 + octet_length(method) + octet_length(path) + octet_length(event) + octet_length(head) + octet_length(body)) AS size
			FROM requests r JOIN contents c ON c.request_id = r.id GROUP BY 1, 2 ORDER BY 1, 2))`).Scan(&noted, &found)

	return noted, found, err //nolint:wrapcheck // only for tests
}
