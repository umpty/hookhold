//go:build unix

package store

import "golang.org/x/sys/unix"

func free(directory string) (int64, error) {
	var status unix.Statfs_t
	if err := unix.Statfs(directory, &status); err != nil {
		return 0, err //nolint:wrapcheck // the caller says what it was for
	}

	return int64(status.Bavail) * int64(status.Bsize), nil //nolint:gosec,unconvert // the types differ between systems
}
