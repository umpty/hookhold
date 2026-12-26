package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

const (
	backupLock   = "hookhold.backup"
	backupPrefix = "unfinished-"
	backupEnd    = ".db"
	nameLength   = 26
)

// Backup writes a complete copy to a new file, also while the server runs.
func (s *Store) Backup(ctx context.Context, path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backup: %w", err)
	}

	return s.copyTo(ctx, path)
}

// StreamBackup writes a complete copy to a writer. The copy is made next to the data first, because it has to be
// complete before it is of use, and it is gone at the end, whatever happens to the writer.
func (s *Store) StreamBackup(ctx context.Context, writer io.Writer) (err error) {
	if failure := s.removeLeftovers(ctx); failure != nil {
		return failure
	}

	// Several backups at once share this lock. It keeps others from taking the copy for one that was left behind.
	lock, err := lockFile(ctx, s.path(backupLock), "BEGIN", "SELECT count(*) FROM sqlite_schema")
	if err != nil {
		return err
	}

	if lock != nil {
		defer func() { err = errors.Join(err, wrap("lock", lock.Close())) }()
	}

	path := s.path(backupPrefix + strings.ToLower(rand.Text()) + backupEnd)

	defer func() { err = errors.Join(err, removeFile(path)) }()

	if failure := s.copyTo(ctx, path); failure != nil {
		return failure
	}

	return send(ctx, path, writer)
}

// send copies a file to a writer. A writer that blocks does not keep it from ending with the context.
func send(ctx context.Context, path string, writer io.Writer) error {
	file, err := os.Open(path) //nolint:gosec // the name was made here
	if err != nil {
		return fmt.Errorf("backup: %w", err)
	}

	sent := make(chan error, 1)

	go func() {
		_, failure := io.Copy(writer, file)
		sent <- failure
	}()

	select {
	case err = <-sent:
	case <-ctx.Done():
		err = ctx.Err()
	}

	return wrap("backup", errors.Join(err, file.Close()))
}

// removeLeftovers deletes copies of backups that were killed. They hold every secret.
func (s *Store) removeLeftovers(ctx context.Context) error {
	entries, err := os.ReadDir(s.options.Directory)
	if err != nil {
		return wrap("leftovers", err)
	}

	var left []string

	for _, entry := range entries {
		// Other files may be backups that the owner made.
		if name, found := strings.CutPrefix(entry.Name(), backupPrefix); found && len(name) > nameLength && strings.HasPrefix(name[nameLength:], backupEnd) {
			left = append(left, s.path(entry.Name()))
		}
	}

	if len(left) == 0 {
		return nil
	}

	lock, err := lockFile(ctx, s.path(backupLock), "BEGIN EXCLUSIVE")
	if err != nil || lock == nil {
		return err
	}

	for _, path := range left {
		err = errors.Join(err, removeFile(path))
	}

	return errors.Join(err, wrap("lock", lock.Close()))
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the copy of a backup is not removed: %w", err)
	}

	return nil
}

func (s *Store) copyTo(ctx context.Context, path string) error {
	part := path + ".part"
	if err := os.Remove(part); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("copy: %w", err)
	}

	if _, err := create(part); err != nil {
		return err
	}

	if _, err := s.write.ExecContext(ctx, "VACUUM INTO ?", part); err != nil {
		return errors.Join(fmt.Errorf("copy: %w", err), os.Remove(part))
	}

	if err := settle(part); err != nil {
		return err
	}

	return wrap("copy", os.Rename(part, path))
}

func settle(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // the path is an argument of the owner
	if err != nil {
		return fmt.Errorf("copy: %w", err)
	}

	return wrap("copy", errors.Join(file.Sync(), file.Close()))
}
