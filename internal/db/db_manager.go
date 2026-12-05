package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sync"
)

// ErrInvalidDBName is returned for database names that are not made solely of
// letters, digits, '_' and '-' (e.g. names containing path separators or "..").
var ErrInvalidDBName = errors.New("invalid database name")

var dbNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateDBName reports whether name is a safe database name.
func ValidateDBName(name string) error {
	if !dbNamePattern.MatchString(name) {
		return fmt.Errorf("%w: %q must match %s", ErrInvalidDBName, name, dbNamePattern)
	}
	return nil
}

// DBManager manages multiple RocksDB instances
type DBManager struct {
	baseDir  string
	dbs      map[string]*RocksDB
	openErrs map[string]error
	mu       sync.RWMutex

	// opMu excludes every data operation (Get/Put/Delete/GetByPrefix/
	// GetMultiple) from running concurrently with Restore. Restore closes
	// every open *RocksDB and rewrites its on-disk directory in place, which
	// is unsafe to interleave with a handler that is mid-call on one of
	// those same handles; opMu is a separate lock from mu (which only
	// protects the dbs map itself for the brief instant GetDB mutates it) so
	// that Restore can hold it for the full duration of a Close+copy+reopen
	// without that duration being limited to a single map access.
	opMu sync.RWMutex
}

// NewDBManager creates a new database manager
func NewDBManager(baseDir string) *DBManager {
	return &DBManager{
		baseDir:  baseDir,
		dbs:      make(map[string]*RocksDB),
		openErrs: make(map[string]error),
	}
}

// GetDB returns an existing database or creates a new one
func (m *DBManager) GetDB(name string) (*RocksDB, error) {
	if name == "" {
		return nil, fmt.Errorf("database name cannot be empty")
	}
	if err := ValidateDBName(name); err != nil {
		return nil, err
	}

	m.mu.RLock()
	if db, exists := m.dbs[name]; exists {
		m.mu.RUnlock()
		return db, nil
	}
	m.mu.RUnlock()

	// If we get here, we need to create a new database
	m.mu.Lock()
	defer m.mu.Unlock()

	// Double-check if another goroutine created the database
	if db, exists := m.dbs[name]; exists {
		return db, nil
	}

	// Create new database directory
	dbPath := filepath.Join(m.baseDir, name)
	db, err := NewRocksDB(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create database %s: %w", name, err)
	}

	m.dbs[name] = db
	return db, nil
}

// OpenAll eagerly opens every database in names, recording (but not
// returning as a fatal error) any failure to open. The returned map
// contains an entry for each name that failed to open.
func (m *DBManager) OpenAll(names []string) map[string]error {
	failures := make(map[string]error)

	for _, name := range names {
		_, err := m.GetDB(name)

		m.mu.Lock()
		if err != nil {
			m.openErrs[name] = err
			failures[name] = err
		} else {
			delete(m.openErrs, name)
		}
		m.mu.Unlock()
	}

	return failures
}

// Status reports whether the named database is open and writable. It
// returns the recorded open error for a configured database that failed to
// open, an error if the name is neither open nor a known open failure, or
// the result of probing the live database otherwise.
func (m *DBManager) Status(name string) error {
	m.mu.RLock()
	db, open := m.dbs[name]
	openErr, recorded := m.openErrs[name]
	m.mu.RUnlock()

	if open {
		return db.Probe()
	}
	if recorded {
		return openErr
	}
	return fmt.Errorf("database %q is not configured or not open", name)
}

// Names returns the names of all currently open databases, in no
// particular order.
func (m *DBManager) Names() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.dbs))
	for name := range m.dbs {
		names = append(names, name)
	}
	return names
}

// Close closes all database instances
func (m *DBManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, db := range m.dbs {
		db.Close()
	}
	m.dbs = make(map[string]*RocksDB)
}

// DBOpenError wraps a GetDB failure encountered by Get, Put, Delete,
// GetByPrefix or GetMultiple. Callers use errors.As to distinguish "the
// named database doesn't exist / failed to open" from an error raised by
// the operation itself, without making a second, opMu-unprotected call to
// GetDB of their own — such a call could race with a concurrent Restore
// closing and rewriting the very directory GetDB would try to open.
type DBOpenError struct {
	Name string
	Err  error
}

func (e *DBOpenError) Error() string {
	return fmt.Sprintf("failed to get database %s: %v", e.Name, e.Err)
}

func (e *DBOpenError) Unwrap() error { return e.Err }

// Get, Put, Delete, GetByPrefix and GetMultiple are the only sanctioned way
// to perform a data operation against a named database: each resolves the
// database via GetDB and then operates on it while holding opMu for
// reading, so none of them can observe a *RocksDB mid-way through being
// closed and replaced by a concurrent Restore.

func (m *DBManager) Get(name, key string) ([]byte, bool, error) {
	m.opMu.RLock()
	defer m.opMu.RUnlock()

	database, err := m.GetDB(name)
	if err != nil {
		return nil, false, &DBOpenError{Name: name, Err: err}
	}
	return database.Get(key)
}

func (m *DBManager) Put(name, key string, value []byte) error {
	m.opMu.RLock()
	defer m.opMu.RUnlock()

	database, err := m.GetDB(name)
	if err != nil {
		return &DBOpenError{Name: name, Err: err}
	}
	return database.Put(key, value)
}

func (m *DBManager) Delete(name, key string) error {
	m.opMu.RLock()
	defer m.opMu.RUnlock()

	database, err := m.GetDB(name)
	if err != nil {
		return &DBOpenError{Name: name, Err: err}
	}
	return database.Delete(key)
}

// GetByPrefix and GetMultiple stream results on a channel fed by a
// background goroutine rather than returning synchronously, so they cannot
// simply defer the RUnlock before returning like Get/Put/Delete do: the
// opMu.RLock they acquire is held by that goroutine for as long as it takes
// to drain the underlying channel. ctx bounds that hold: if the caller
// (e.g. a streaming RPC whose client disconnected) cancels ctx before the
// underlying iteration finishes, the goroutine stops forwarding and
// releases the lock immediately rather than waiting on a consumer that
// will never read again — otherwise an abandoned stream would pin opMu
// forever and permanently block every future Restore.

func (m *DBManager) GetByPrefix(ctx context.Context, name, prefix string) (chan KeyValuePair, error) {
	m.opMu.RLock()
	database, err := m.GetDB(name)
	if err != nil {
		m.opMu.RUnlock()
		return nil, &DBOpenError{Name: name, Err: err}
	}
	return m.relayLocked(ctx, database.GetByPrefix(prefix)), nil
}

func (m *DBManager) GetMultiple(ctx context.Context, name string, keys []string) (chan KeyValuePair, error) {
	m.opMu.RLock()
	database, err := m.GetDB(name)
	if err != nil {
		m.opMu.RUnlock()
		return nil, &DBOpenError{Name: name, Err: err}
	}
	return m.relayLocked(ctx, database.GetMultiple(keys)), nil
}

// relayLocked forwards every item from in to the returned channel, closing
// it and releasing an opMu.RLock already held by the caller once in is
// drained or ctx is canceled, whichever happens first. If ctx is canceled
// while in's producer goroutine is still blocked sending (because nobody
// is draining in itself anymore), that producer goroutine leaks exactly as
// it would have without this wrapping — relayLocked only guarantees the
// restore lock itself is never held past ctx's cancellation.
func (m *DBManager) relayLocked(ctx context.Context, in chan KeyValuePair) chan KeyValuePair {
	out := make(chan KeyValuePair)
	go func() {
		defer m.opMu.RUnlock()
		defer close(out)
		for {
			select {
			case pair, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- pair:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// LockForRestore acquires opMu for writing, excluding every concurrent
// Get/Put/Delete/GetByPrefix/GetMultiple call, and returns a function that
// releases it. RaftStore.Restore holds this for its entire
// Close-then-rewrite-directories-then-reopen sequence so that no caller can
// ever observe a closed handle or a half-rewritten database directory.
// Callers must invoke the returned function exactly once.
func (m *DBManager) LockForRestore() func() {
	m.opMu.Lock()
	return m.opMu.Unlock
}

// LockForSnapshot acquires opMu for reading and returns a function that
// releases it. RaftStore.Snapshot holds this for the duration of
// checkpointing every open database so a concurrent Restore cannot close
// the handles Snapshot is reading out from under it; it does not exclude
// other concurrent Get/Put/Delete/GetByPrefix/GetMultiple calls, which is
// fine since RocksDB checkpoints are designed to be taken against a live,
// actively-written database. Callers must invoke the returned function
// exactly once.
func (m *DBManager) LockForSnapshot() func() {
	m.opMu.RLock()
	return m.opMu.RUnlock
}
