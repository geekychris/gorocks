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
	return s.dbManager.Put(databaseName, key, value)
}

// ApplyDelete implements cluster.Store.
func (s *RaftStore) ApplyDelete(databaseName, key string) error {
	return s.dbManager.Delete(databaseName, key)
}

// Snapshot implements cluster.Store by writing a consistent checkpoint of
// every currently open database into dir, one subdirectory per database
// name, reusing RocksDB's own Checkpoint mechanism. It holds dbManager's
// restore lock as a reader for its full duration, so it can never run
// concurrently with this node's own Restore closing the very handles it is
// checkpointing.
func (s *RaftStore) Snapshot(dir string) error {
	unlock := s.dbManager.LockForSnapshot()
	defer unlock()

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
// It holds dbManager's restore lock as the sole writer for the entire
// Close-through-reopen sequence, so no concurrent Get/Put/Delete/
// GetByPrefix/GetMultiple call (nor another Snapshot) can observe a closed
// handle or a half-rewritten database directory.
func (s *RaftStore) Restore(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("raft store: failed to read snapshot dir %s: %w", dir, err)
	}

	unlock := s.dbManager.LockForRestore()
	defer unlock()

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

	// Reopen every restored database before returning, rather than leaving
	// dbManager empty for the next lazy GetDB call to race against (which
	// would otherwise pay the reopen cost outside of this lock, right as
	// other operations resume).
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := s.dbManager.GetDB(entry.Name()); err != nil {
			return fmt.Errorf("raft store: failed to reopen database %q after restore: %w", entry.Name(), err)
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
