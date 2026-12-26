// Package store keeps everything in one SQLite file: the webhooks, where they go and how that went.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // the driver
)

const (
	fileName      = "hookhold.db"
	lockName      = "hookhold.lock"
	readers       = 4
	directoryMode = 0o700
	fileMode      = 0o600
)

// The errors that callers tell apart.
var (
	ErrInUse    = errors.New("another hookhold is running on this directory")
	ErrNewer    = errors.New("the data was written by a newer version of hookhold")
	ErrOlder    = errors.New("the running hookhold has another version than this one")
	ErrForeign  = errors.New("the file is not a database of hookhold")
	ErrFull     = errors.New("the storage is full")
	ErrUnsigned = errors.New("the inbox holds enough with a bad signature")
	ErrClosed   = errors.New("the storage is closed")
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("the file exists already")
)

// Options tell where the data is and how much of the disk it may take.
type Options struct {
	Directory string
	// MaxStorage is the largest size of the data in bytes. Zero means no limit.
	MaxStorage int64
	// MinFree is how many bytes of the disk stay free.
	MinFree int64
	// Beside allows to work next to a running server.
	Beside bool
	// Now gives the time. The default is the clock of the machine.
	Now func() time.Time
	// Passed gives the time since the store was opened, which nobody can set. The default is measured by the machine.
	Passed func() time.Duration
}

// Store is an open database.
type Store struct {
	options Options
	write   *sql.DB
	read    *sql.DB
	lock    *sql.DB

	arrivals chan arrival
	stop     chan struct{}
	stopped  sync.WaitGroup
	once     sync.Once
	space    space
	ticker   ticker

	// Queued is raised when a delivery may have become due.
	Queued *Signal
	// Changed is raised when something that a page shows has changed.
	Changed *Signal
}

// Open opens the database, creates it when it is not there and brings it to the current format.
func Open(ctx context.Context, options Options) (*Store, error) {
	if options.Now == nil {
		options.Now = time.Now
	}

	if options.Passed == nil {
		started := time.Now()
		options.Passed = func() time.Duration { return time.Since(started) }
	}

	if err := os.MkdirAll(options.Directory, directoryMode); err != nil {
		return nil, fmt.Errorf("data directory: %w", err)
	}

	store := &Store{
		options:  options,
		arrivals: make(chan arrival),
		stop:     make(chan struct{}),
		Queued:   newSignal(),
		Changed:  newSignal(),
	}

	if err := store.open(ctx); err != nil {
		return nil, errors.Join(err, store.closeFiles())
	}

	if err := store.startClock(ctx); err != nil {
		return nil, errors.Join(err, store.closeFiles())
	}

	store.stopped.Go(store.writeArrivals)

	return store, nil
}

func (s *Store) open(ctx context.Context) error {
	alone, err := s.takeLock(ctx)
	if err != nil {
		return err
	}

	if !alone && !s.options.Beside {
		return ErrInUse
	}

	path := s.path(fileName)

	fresh, err := create(path)
	if err != nil {
		return err
	}

	settings := []string{"_txlock=immediate"}
	if fresh {
		// It only works before the first write, and on an older file it would write each time.
		settings = append(settings, "_pragma=auto_vacuum(INCREMENTAL)")
	}

	s.write, err = connect(path, 1, settings)
	if err != nil {
		return err
	}

	s.read, err = connect(path, readers, []string{"_pragma=query_only(1)"})

	return errors.Join(err, s.prepare(ctx, alone))
}

func (s *Store) prepare(ctx context.Context, alone bool) error {
	version, err := s.version(ctx)

	switch {
	case err != nil:
		return err
	case version == len(migrations()):
		return nil
	case version > len(migrations()):
		return fmt.Errorf("%w: its format is %d and this version reads up to %d", ErrNewer, version, len(migrations()))
	case !alone:
		return ErrOlder
	default:
		return s.migrate(ctx, version, migrations())
	}
}

// File returns the path of the database in a data directory.
func File(directory string) string { return filepath.Join(directory, fileName) }

func (s *Store) path(name string) string {
	return filepath.Join(s.options.Directory, name)
}

// create makes the file before SQLite does, which would let other users read it. It tells whether the file is empty.
func create(path string) (fresh bool, err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, fileMode) //nolint:gosec // the path is a setting of the owner
	if err != nil {
		return false, fmt.Errorf("database: %w", err)
	}

	info, err := file.Stat()
	if err = errors.Join(err, file.Close()); err != nil {
		return false, fmt.Errorf("database: %w", err)
	}

	return info.Size() == 0, nil
}

func connect(path string, connections int, settings []string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}

	slashed := filepath.ToSlash(absolute)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}

	settings = append(settings,
		"_pragma=busy_timeout(10000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(FULL)",
		"_pragma=journal_size_limit(67108864)",
		"_pragma=fullfsync(1)",
		"_pragma=checkpoint_fullfsync(1)",
		"_pragma=foreign_keys(1)",
		"_pragma=secure_delete(FAST)",
		"_pragma=trusted_schema(0)",
	)
	address := url.URL{Scheme: "file", Path: slashed, RawQuery: strings.Join(settings, "&")}

	db, err := sql.Open("sqlite", address.String())
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}

	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)

	return db, nil
}

// takeLock holds a transaction in a file of its own for as long as the program runs.
// SQLite brings locks that work on every system and end with the process.
func (s *Store) takeLock(ctx context.Context) (bool, error) {
	path := s.path(lockName)
	if _, err := create(path); err != nil {
		return false, err
	}

	lock, err := sql.Open("sqlite", path)
	if err != nil {
		return false, fmt.Errorf("lock: %w", err)
	}

	lock.SetMaxOpenConns(1)
	lock.SetConnMaxLifetime(0)

	if _, err := lock.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		closing := lock.Close()

		if isBusy(err) {
			return false, wrap("lock", closing)
		}

		return false, errors.Join(fmt.Errorf("lock: %w", err), closing)
	}

	s.lock = lock

	return true, nil
}

// Close waits for what is being written and closes the file.
func (s *Store) Close() error {
	s.once.Do(func() { close(s.stop) })
	s.stopped.Wait()

	return s.closeFiles()
}

func (s *Store) closeFiles() error {
	var problems []error

	for _, db := range []*sql.DB{s.read, s.write, s.lock} {
		if db != nil {
			problems = append(problems, wrap("close", db.Close()))
		}
	}

	return errors.Join(problems...)
}

// Ready tells whether the database answers.
func (s *Store) Ready(ctx context.Context) error {
	var one int

	return wrap("read", s.read.QueryRowContext(ctx, "SELECT id FROM (SELECT 1 AS id) LIMIT 1").Scan(&one))
}

// Backup writes a complete copy to a new file, also while the server runs.
func (s *Store) Backup(ctx context.Context, path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("backup: %w", err)
	}

	return s.copyTo(ctx, path)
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

func wrap(what string, err error) error {
	if err == nil {
		return nil
	}

	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}

	return fmt.Errorf("%s: %w", what, err)
}

func stamp(at time.Time) int64 { return at.UnixMilli() }

func fromStamp(at int64) time.Time { return time.UnixMilli(at).UTC() }

func (s *Store) change(ctx context.Context, what, query string, arguments ...any) error {
	result, err := s.write.ExecContext(ctx, query, arguments...)
	if err != nil {
		return wrap(what, err)
	}

	count, err := result.RowsAffected()
	if err != nil {
		return wrap(what, err)
	}

	if count == 0 {
		return ErrNotFound
	}

	return nil
}

func (s *Store) transaction(ctx context.Context, do func(*sql.Tx) error) error {
	transaction, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return wrap("begin", err)
	}

	if err := do(transaction); err != nil {
		if rollback := transaction.Rollback(); rollback != nil && !errors.Is(rollback, sql.ErrTxDone) {
			return errors.Join(err, wrap("roll back", rollback))
		}

		return err
	}

	return wrap("commit", transaction.Commit())
}
