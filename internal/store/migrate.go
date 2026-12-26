package store

import (
	"context"
	"database/sql"
	_ "embed" // the migrations
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"

	"modernc.org/sqlite"
	codes "modernc.org/sqlite/lib"
)

const (
	applicationID = 0x686f6f6b
	primaryCode   = 0xff
)

var (
	//go:embed migrations/1.sql
	first string
	//go:embed migrations/2.sql
	second string
)

// migrations lists every step in order. The number of steps is the version of the format.
func migrations() []string {
	return []string{first, second}
}

func (s *Store) version(ctx context.Context) (int, error) {
	var version, application, tables int

	row := s.write.QueryRowContext(ctx, `SELECT user_version, application_id, (SELECT count(*) FROM sqlite_schema)
		FROM pragma_user_version, pragma_application_id`)
	if err := row.Scan(&version, &application, &tables); err != nil {
		if code(err) == codes.SQLITE_NOTADB {
			return 0, ErrForeign
		}

		return 0, wrap("version", err)
	}

	if application != applicationID && (tables > 0 || version > 0) {
		return 0, ErrForeign
	}

	return version, nil
}

func (s *Store) migrate(ctx context.Context, version int, steps []string) error {
	copied := ""

	if version > 0 {
		copied = s.path("hookhold-format-" + strconv.Itoa(version) + ".db")
		if err := os.Remove(copied); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("copy before the migration: %w", err)
		}

		if err := s.copyTo(ctx, copied); err != nil {
			return fmt.Errorf("nothing was changed, the copy before the migration failed: %w", err)
		}
	}

	err := s.transaction(ctx, func(transaction *sql.Tx) error {
		for _, step := range steps[version:] {
			if _, err := transaction.ExecContext(ctx, step); err != nil {
				return wrap("migrate", err)
			}
		}

		_, err := transaction.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d; PRAGMA application_id = %d", len(steps), applicationID))

		return wrap("migrate", err)
	})
	if err != nil && copied != "" {
		return fmt.Errorf("the data is unchanged, a copy is in %s: %w", copied, err)
	}

	return err
}

func code(err error) int {
	if failure, ok := errors.AsType[*sqlite.Error](err); ok {
		return failure.Code() & primaryCode
	}

	return codes.SQLITE_OK
}

func isBusy(err error) bool {
	return code(err) == codes.SQLITE_BUSY || code(err) == codes.SQLITE_LOCKED
}
