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
