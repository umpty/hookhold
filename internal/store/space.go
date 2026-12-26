package store

import (
	"context"
	"time"
)

const spaceInterval = time.Second

type space struct {
	measured time.Duration
	known    bool
	// left is how many bytes still fit.
	left int64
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

// takeRoom makes sure that so many bytes fit before they are written. It measures once a second and counts in between.
// Only the goroutine that stores arrivals calls it.
func (s *Store) takeRoom(ctx context.Context, size int64) error {
	now := s.options.Passed()
	if !s.space.known || now-s.space.measured >= spaceInterval {
		usage, err := s.Usage(ctx)
		if err != nil {
			return err
		}

		left := usage.Free - s.options.MinFree
		if s.options.MaxStorage > 0 {
			left = min(left, s.options.MaxStorage-usage.Used)
		}

		s.space = space{measured: now, known: true, left: left}
	}

	if size > s.space.left {
		return ErrFull
	}

	s.space.left -= size

	return nil
}
