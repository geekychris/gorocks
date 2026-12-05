package db

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGetDBRefusesUnsafeNames(t *testing.T) {
	parent := t.TempDir()
	baseDir := filepath.Join(parent, "base")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewDBManager(baseDir)

	outside := t.TempDir()
	for _, name := range []string{"../x", "../escape", "/abs", filepath.Join(outside, "abs")} {
		db, err := m.GetDB(name)
		if err == nil {
			db.Close()
			t.Errorf("GetDB(%q) succeeded; want refusal", name)
		}
	}
	if _, err := os.Stat(filepath.Join(parent, "x")); err == nil {
		t.Errorf("database directory created outside baseDir")
	}
}

func TestGetDBAcceptsValidNames(t *testing.T) {
	m := NewDBManager(t.TempDir())
	defer m.Close()
	for _, name := range []string{"users", "my-db_1", "A9"} {
		if _, err := m.GetDB(name); err != nil {
			t.Errorf("GetDB(%q) = %v; want success", name, err)
		}
	}
}
