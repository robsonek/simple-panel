// Package store keeps the state of the web process in SQLite: accounts,
// sessions, the desired state of the sites, the job queue and the audit log.
//
// It holds no policy and has no clock. Callers decide what is valid and pass
// the current time in; the database is what makes a step atomic.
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
	"syscall"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver
)

// ErrNotFound means that the requested row does not exist.
var ErrNotFound = errors.New("not found")

// maxConns bounds the connections, each of which has its own page cache.
const maxConns = 8

// Store is the panel database. It is safe for concurrent use, also by several
// processes.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens the database at path, and creates it if there is none. That of an earlier version, from 0.8.0 on,
// it brings to this one, see takeAlong. It refuses any other.
func Open(path string) (*Store, error) {
	s, err := open(path)
	if err = orFull(err, path); err != nil {
		if full, ok := errors.AsType[*FullError](err); ok && full.Freed {
			s, err = open(path)
			err = orFull(err, path)
		}
	}
	if errors.As(err, new(*FullError)) {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("the panel cannot use its database %s: %w. The sites go on without it. What to do now is in the documentation, on the page \"Server and updates\" under \"The database of the panel\"", path, err)
	}
	return s, nil
}

func open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	unlock, err := lockDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer unlock()

	// SQLite would create the file with the mode the umask allows. It gives its
	// -wal and -shm files the mode of the database.
	switch f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600); {
	case err == nil:
		f.Close()
	case !errors.Is(err, fs.ErrExist):
		return nil, err
	}

	if err := takeAlong(context.Background(), path); err != nil {
		return nil, err
	}
	db, err := connect(path, "foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	if err := makeSchema(context.Background(), db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db, path}, nil
}

// connect opens a database that is there.
func connect(path, foreignKeys string) (*sql.DB, error) {
	// The driver applies these to every connection it opens. Read-only
	// transactions stay deferred.
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{
		"_pragma": {"busy_timeout(5000)", foreignKeys, "journal_mode(WAL)"},
		"_txlock": {"immediate"},
	}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	return db, nil
}

// OtherVersionError means that the database is that of another version of the program.
type OtherVersionError struct{ Has, Knows int }

func (e *OtherVersionError) Error() string {
	return fmt.Sprintf("the database has version %d, and this program knows %d", e.Has, e.Knows)
}

// Look opens the database at path only to read it: it creates and changes nothing, and holds no lock that could keep the
// panel from starting or from storing something. So it refuses a database of another version, with an *OtherVersionError.
func Look(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	// Not "ro": the first one that opens the database after the panel has ended makes the files next to it anew.
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(5000)", "query_only(ON)"}}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	version, err := versionOf(ctx, db)
	if err == nil && version != schemaVersion() {
		err = &OtherVersionError{version, schemaVersion()}
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read database %s: %w", path, err)
	}
	return &Store{db, path}, nil
}

// lockDir waits until no one else, in this process or another, is opening a
// database in dir. While SQLite turns a new database to WAL mode, a second
// connection fails with SQLITE_BUSY no matter what busy_timeout says.
//
// The lock is on the directory itself, because a lock file left by root would
// keep the panel's user out. It goes away with the process that holds it.
func lockDir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return func() { f.Close() }, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// write runs f in a transaction that holds the write lock from its start, so
// what f reads cannot change before it writes.
func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	return orFull(inTx(ctx, s.db, nil, f), s.path)
}

// read runs f on one consistent snapshot.
func (s *Store) read(ctx context.Context, f func(*sql.Tx) error) error {
	return inTx(ctx, s.db, &sql.TxOptions{ReadOnly: true}, f)
}

// beginner is a *sql.DB or *sql.Conn.
type beginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

func inTx(ctx context.Context, db beginner, opts *sql.TxOptions, f func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after Commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// notFound translates the error of a query for a single row.
func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func millis(t time.Time) int64 { return t.UnixMilli() }

func fromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// nullID stores a zero ID as NULL.
func nullID(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: id != 0} }
