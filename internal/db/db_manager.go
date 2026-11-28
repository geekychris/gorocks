package db

import (
	"fmt"
	"path/filepath"
	"sync"
)

// DBManager manages multiple RocksDB instances
type DBManager struct {
	baseDir  string
	dbs      map[string]*RocksDB
	openErrs map[string]error
	mu       sync.RWMutex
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
