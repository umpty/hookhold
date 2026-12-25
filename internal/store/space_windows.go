//go:build windows

package store

import "golang.org/x/sys/windows"

func free(directory string) (int64, error) {
	name, err := windows.UTF16PtrFromString(directory)
	if err != nil {
		return 0, err //nolint:wrapcheck // the caller says what it was for
	}

	var available uint64
	if err := windows.GetDiskFreeSpaceEx(name, &available, nil, nil); err != nil {
		return 0, err //nolint:wrapcheck // the caller says what it was for
	}

	return int64(available), nil //nolint:gosec // no disk is that large
}
