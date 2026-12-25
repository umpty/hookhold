//go:build unix

package store

import "golang.org/x/sys/unix"

func free(directory string) (int64, error) {
	var status unix.Statfs_t
	if err := unix.Statfs(directory, &status); err != nil {
		return 0, err //nolint:wrapcheck // the caller says what it was for
	}

	return product(status.Bavail, status.Bsize), nil
}

// product hides that the types of these fields differ between systems.
func product[Blocks, Size int32 | int64 | uint32 | uint64](blocks Blocks, size Size) int64 {
	return int64(blocks) * int64(size)
}
