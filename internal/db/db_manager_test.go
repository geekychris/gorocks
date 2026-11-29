package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenAllAndStatus(t *testing.T) {
	tests := []struct {
		name           string
		names          []string
		occupyWithFile string // name of the configured db whose path is pre-occupied by a plain file
		wantFailures   []string
	}{
		{
			name:         "all names open successfully",
			names:        []string{"default", "secondary"},
			wantFailures: nil,
		},
		{
			name:           "one of several names fails to open",
			names:          []string{"default", "secondary", "broken"},
			occupyWithFile: "broken",
			wantFailures:   []string{"broken"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()

			if tt.occupyWithFile != "" {
				if err := os.WriteFile(filepath.Join(baseDir, tt.occupyWithFile), []byte("not a directory"), 0o644); err != nil {
					t.Fatalf("failed to pre-occupy path: %v", err)
				}
			}

			mgr := NewDBManager(baseDir)
			defer mgr.Close()

			failures := mgr.OpenAll(tt.names)

			if len(failures) != len(tt.wantFailures) {
				t.Fatalf("OpenAll() failures = %v, want names %v", failures, tt.wantFailures)
			}
			for _, name := range tt.wantFailures {
				if _, ok := failures[name]; !ok {
					t.Errorf("OpenAll() failures missing expected name %q, got %v", name, failures)
				}
			}

			wantFailing := make(map[string]bool)
			for _, name := range tt.wantFailures {
				wantFailing[name] = true
			}

			for _, name := range tt.names {
				err := mgr.Status(name)
				if wantFailing[name] {
					if err == nil {
						t.Errorf("Status(%q) = nil, want non-nil error", name)
					}
				} else {
					if err != nil {
						t.Errorf("Status(%q) = %v, want nil", name, err)
					}
				}
			}
		})
	}
}

func TestStatusUnconfiguredName(t *testing.T) {
	mgr := NewDBManager(t.TempDir())
	defer mgr.Close()

	if err := mgr.Status("never-opened"); err == nil {
		t.Errorf("Status() for an unconfigured, never-opened name = nil, want non-nil error")
	}
}

// TestDataOpsWrapGetDBFailureAsDBOpenError exercises the exact distinction
// cmd/server's handlers rely on: calling Get/Put/Delete/GetByPrefix/
// GetMultiple once is enough to tell "the database failed to open" (a
// *DBOpenError, which the handler maps to an InvalidArgument RPC error)
// apart from any other operation error (which the handler maps to a
// Success:false response). Handlers must not make a second, separate,
// opMu-unprotected GetDB call of their own to draw this distinction, since
// that call could race with a concurrent Restore.
func TestDataOpsWrapGetDBFailureAsDBOpenError(t *testing.T) {
	baseDir := t.TempDir()
	const broken = "broken"
	if err := os.WriteFile(filepath.Join(baseDir, broken), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("failed to pre-occupy path: %v", err)
	}

	mgr := NewDBManager(baseDir)
	defer mgr.Close()

	assertOpenError := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("got nil error, want a *DBOpenError")
		}
		var openErr *DBOpenError
		if !errors.As(err, &openErr) {
			t.Fatalf("errors.As(%v, *DBOpenError) = false, want true", err)
		}
		if openErr.Name != broken {
			t.Errorf("DBOpenError.Name = %q, want %q", openErr.Name, broken)
		}
	}

	t.Run("Get", func(t *testing.T) {
		_, _, err := mgr.Get(broken, "k")
		assertOpenError(t, err)
	})
	t.Run("Put", func(t *testing.T) {
		assertOpenError(t, mgr.Put(broken, "k", []byte("v")))
	})
	t.Run("Delete", func(t *testing.T) {
		assertOpenError(t, mgr.Delete(broken, "k"))
	})
	t.Run("GetByPrefix", func(t *testing.T) {
		_, err := mgr.GetByPrefix(context.Background(), broken, "p")
		assertOpenError(t, err)
	})
	t.Run("GetMultiple", func(t *testing.T) {
		_, err := mgr.GetMultiple(context.Background(), broken, []string{"k"})
		assertOpenError(t, err)
	})

	// A database that opens successfully must not report a DBOpenError for
	// an ordinary miss, since the handler maps that to Found:false rather
	// than an InvalidArgument RPC error.
	t.Run("successful open reports a plain miss, not a DBOpenError", func(t *testing.T) {
		_, exists, err := mgr.Get("default", "never-written")
		if err != nil {
			t.Fatalf("Get() on an openable database = %v, want nil error", err)
		}
		if exists {
			t.Fatalf("Get() on a never-written key = exists true, want false")
		}
	})
}
