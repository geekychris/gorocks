package db

import (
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
