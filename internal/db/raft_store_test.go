package db

import (
	"path/filepath"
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
