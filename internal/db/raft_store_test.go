package db

import (
	"path/filepath"
	"sync"
	"testing"
)

func TestRaftStoreApplyPutDelete(t *testing.T) {
	mgr := NewDBManager(t.TempDir())
	defer mgr.Close()

	store := NewRaftStore(mgr)

	if err := store.ApplyPut("db1", "k1", []byte("v1")); err != nil {
		t.Fatalf("ApplyPut: %v", err)
	}

	database, err := mgr.GetDB("db1")
	if err != nil {
		t.Fatalf("GetDB: %v", err)
	}

	got, exists, err := database.Get("k1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !exists || string(got) != "v1" {
		t.Fatalf("Get(k1) = %q, %v, want %q, true", got, exists, "v1")
	}

	if err := store.ApplyDelete("db1", "k1"); err != nil {
		t.Fatalf("ApplyDelete: %v", err)
	}

	if _, exists, err := database.Get("k1"); err != nil {
		t.Fatalf("Get after delete: %v", err)
	} else if exists {
		t.Fatalf("Get(k1) after ApplyDelete still exists")
	}
}

func TestRaftStoreSnapshotRestore(t *testing.T) {
	baseDir := t.TempDir()
	mgr := NewDBManager(baseDir)
	defer mgr.Close()

	store := NewRaftStore(mgr)

	want := map[string]map[string]string{
		"db1": {"a": "1", "b": "2"},
		"db2": {"a": "3"},
	}
	for dbName, kv := range want {
		for k, v := range kv {
			if err := store.ApplyPut(dbName, k, []byte(v)); err != nil {
				t.Fatalf("ApplyPut(%s, %s): %v", dbName, k, err)
			}
		}
	}

	snapshotDir := filepath.Join(t.TempDir(), "snapshot")
	if err := store.Snapshot(snapshotDir); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// A write after the snapshot must not appear in it.
	if err := store.ApplyPut("db1", "c", []byte("post-snapshot")); err != nil {
		t.Fatalf("ApplyPut after snapshot: %v", err)
	}

	restoredMgr := NewDBManager(t.TempDir())
	defer restoredMgr.Close()
	restoredStore := NewRaftStore(restoredMgr)

	if err := restoredStore.Restore(snapshotDir); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	for dbName, kv := range want {
		database, err := restoredMgr.GetDB(dbName)
		if err != nil {
			t.Fatalf("GetDB(%s) on restored manager: %v", dbName, err)
		}
		for k, v := range kv {
			got, exists, err := database.Get(k)
			if err != nil {
				t.Fatalf("Get(%s/%s) on restored manager: %v", dbName, k, err)
			}
			if !exists || string(got) != v {
				t.Fatalf("Get(%s/%s) on restored manager = %q, %v, want %q, true", dbName, k, got, exists, v)
			}
		}
	}

	restoredDB1, err := restoredMgr.GetDB("db1")
	if err != nil {
		t.Fatalf("GetDB(db1) on restored manager: %v", err)
	}
	if _, exists, err := restoredDB1.Get("c"); err != nil {
		t.Fatalf("Get(c) on restored manager: %v", err)
	} else if exists {
		t.Fatalf("restored manager has post-snapshot write %q; snapshot leaked a later write", "c")
	}
}

// TestRaftStoreRestoreConcurrentWithReads guards against the race a live
// Raft snapshot install can hit on a follower: Restore closes every open
// *RocksDB and rewrites its on-disk directory while a gRPC Get handler may
// be reading the very same database (Get is intentionally unsynchronized
// with Raft/leadership — it always reads whatever is locally open). Without
// DBManager's opMu serializing the two, this reliably crashes or is flagged
// by `go test -race` as operating on a handle Close() just destroyed.
func TestRaftStoreRestoreConcurrentWithReads(t *testing.T) {
	mgr := NewDBManager(t.TempDir())
	defer mgr.Close()
	store := NewRaftStore(mgr)

	if err := store.ApplyPut("db1", "k", []byte("v0")); err != nil {
		t.Fatalf("ApplyPut: %v", err)
	}

	snapshotDir := filepath.Join(t.TempDir(), "snapshot")
	if err := store.Snapshot(snapshotDir); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, _, err := mgr.Get("db1", "k"); err != nil {
					t.Errorf("concurrent Get during Restore: %v", err)
					return
				}
			}
		}()
	}

	for i := 0; i < 20; i++ {
		if err := store.Restore(snapshotDir); err != nil {
			t.Fatalf("Restore: %v", err)
		}
	}
	close(stop)
	wg.Wait()

	got, exists, err := mgr.Get("db1", "k")
	if err != nil {
		t.Fatalf("Get after concurrent restores: %v", err)
	}
	if !exists || string(got) != "v0" {
		t.Fatalf("Get(db1/k) after concurrent restores = %q, %v, want %q, true", got, exists, "v0")
	}
}
