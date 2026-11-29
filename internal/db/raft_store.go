package db

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// RaftStore adapts a *DBManager to the cluster.Store interface used by the
// Raft-replicated state machine (internal/cluster.FSM). It is the only
// production implementation of that interface; internal/cluster itself has
// no dependency on RocksDB/cgo, so it is implemented here to avoid
// introducing one.
type RaftStore struct {
	dbManager *DBManager
}

// NewRaftStore returns a RaftStore that applies committed Raft commands to
// dbManager.
func NewRaftStore(dbManager *DBManager) *RaftStore {
	return &RaftStore{dbManager: dbManager}
}

// ApplyPut implements cluster.Store.
func (s *RaftStore) ApplyPut(databaseName, key string, value []byte) error {
	database, err := s.dbManager.GetDB(databaseName)
	if err != nil {
		return fmt.Errorf("raft store: failed to get database %q: %w", databaseName, err)
	}
	return database.Put(key, value)
}

// ApplyDelete implements cluster.Store.
func (s *RaftStore) ApplyDelete(databaseName, key string) error {
	database, err := s.dbManager.GetDB(databaseName)
	if err != nil {
		return fmt.Errorf("raft store: failed to get database %q: %w", databaseName, err)
	}
	return database.Delete(key)
}

// Snapshot implements cluster.Store by writing a consistent checkpoint of
// every currently open database into dir, one subdirectory per database
// name, reusing RocksDB's own Checkpoint mechanism.
func (s *RaftStore) Snapshot(dir string) error {
	// RocksDB's checkpoint creates only the last path element, so the
	// snapshot directory itself must exist first.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("raft store: failed to create snapshot directory %s: %w", dir, err)
	}
	for _, name := range s.dbManager.Names() {
		database, err := s.dbManager.GetDB(name)
		if err != nil {
			return fmt.Errorf("raft store: failed to get database %q for snapshot: %w", name, err)
		}
		if err := database.Checkpoint(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("raft store: failed to checkpoint database %q: %w", name, err)
		}
	}
	return nil
}

// Restore implements cluster.Store by replacing every database managed by
// dbManager with the checkpoint data found under dir (as written by
// Snapshot), closing and reopening the manager's databases in the process.
func (s *RaftStore) Restore(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("raft store: failed to read snapshot dir %s: %w", dir, err)
	}

	s.dbManager.Close()

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		target := filepath.Join(s.dbManager.baseDir, name)

		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("raft store: failed to clear %s before restore: %w", target, err)
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("raft store: failed to recreate %s before restore: %w", target, err)
		}
		// A plain copy (rather than os.Rename) because dir may be on a
		// different filesystem than baseDir (e.g. a temp staging directory
		// unpacked from a Raft snapshot received over the network).
		if err := copyDir(filepath.Join(dir, name), target); err != nil {
			return fmt.Errorf("raft store: failed to install snapshot for database %q: %w", name, err)
		}
	}

	return nil
}

// copyDir recursively copies the contents of src into dst, which must
// already exist.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)

		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()

		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		defer out.Close()

		_, err = io.Copy(out, in)
		return err
	})
}
