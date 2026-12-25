package store

import (
	"context"
	"time"
)

const spaceInterval = time.Second

type space struct {
	checked time.Time
	full    bool
}

// Usage is how much room the data takes. The journal comes on top, which has at most 64 MB when nothing is written.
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

	available, err := free(s.options.Directory)
	if err != nil {
		return usage, wrap("free space", err)
	}

	usage.Free = available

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
