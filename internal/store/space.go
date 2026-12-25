package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

const spaceInterval = time.Second

type space struct {
	checked time.Time
	full    bool
}

// Usage is how much room the data takes.
type Usage struct {
	Used int64
	Free int64
	Full bool
}

// Usage measures the data and the disk.
func (s *Store) Usage(ctx context.Context) (Usage, error) {
	var usage Usage

	row := s.read.QueryRowContext(ctx, `SELECT (page_count - freelist_count) * page_size
		FROM pragma_page_count, pragma_freelist_count, pragma_page_size`)
	if err := row.Scan(&usage.Used); err != nil {
		return usage, wrap("size", err)
	}

	journal, err := os.Stat(s.path(fileName + "-wal"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return usage, wrap("size", err)
	}

	if err == nil {
		usage.Used += journal.Size()
	}

	usage.Free, err = free(s.options.Directory)
	if err != nil {
		return usage, wrap("free space", err)
	}

	usage.Full = usage.Free < s.options.MinFree || s.options.MaxStorage > 0 && usage.Used >= s.options.MaxStorage

	return usage, nil
}

// hasRoom is only called by the goroutine that stores arrivals.
func (s *Store) hasRoom(ctx context.Context) error {
	now := s.options.Now()
	if elapsed := now.Sub(s.space.checked); elapsed < 0 || elapsed >= spaceInterval {
		usage, err := s.Usage(ctx)
		if err != nil {
			return err
		}

		s.space = space{checked: now, full: usage.Full}
	}

	if s.space.full {
		return ErrFull
	}

	return nil
}
