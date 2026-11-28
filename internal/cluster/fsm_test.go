package cluster

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/hashicorp/raft"
)

// fakeSnapshotSink is a minimal in-memory raft.SnapshotSink used to drive
// FSM.Snapshot()/Persist() and FSM.Restore() in tests without a real Raft
// node or any on-disk snapshot store.
type fakeSnapshotSink struct {
	t   *testing.T
	buf bytes.Buffer
}

func newFakeSnapshotSink(t *testing.T) *fakeSnapshotSink {
	return &fakeSnapshotSink{t: t}
}

func (s *fakeSnapshotSink) Write(p []byte) (int, error) { return s.buf.Write(p) }
func (s *fakeSnapshotSink) ID() string                  { return "fake-snapshot" }
func (s *fakeSnapshotSink) Cancel() error               { return nil }
func (s *fakeSnapshotSink) Close() error                { return nil }

// reader returns an io.ReadCloser over everything written so far, suitable
// for passing to FSM.Restore.
func (s *fakeSnapshotSink) reader() io.ReadCloser {
	return io.NopCloser(bytes.NewReader(s.buf.Bytes()))
}

// fakeStore is an in-memory Store used to test the FSM without any
// dependency on RocksDB/cgo.
type fakeStore struct {
	mu   sync.Mutex
	data map[string]map[string][]byte // databaseName -> key -> value

	putCalls    []Command
	deleteCalls []Command
}

func newFakeStore() *fakeStore {
	return &fakeStore{data: make(map[string]map[string][]byte)}
}

func (s *fakeStore) ApplyPut(databaseName, key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data[databaseName] == nil {
		s.data[databaseName] = make(map[string][]byte)
	}
	s.data[databaseName][key] = value
	s.putCalls = append(s.putCalls, Command{Op: OpPut, DatabaseName: databaseName, Key: key, Value: value})
	return nil
}

func (s *fakeStore) ApplyDelete(databaseName, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data[databaseName], key)
	s.deleteCalls = append(s.deleteCalls, Command{Op: OpDelete, DatabaseName: databaseName, Key: key})
	return nil
}

func (s *fakeStore) Snapshot(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := json.Marshal(s.data)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "data.json"), b, 0o644)
}

func (s *fakeStore) Restore(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := os.ReadFile(filepath.Join(dir, "data.json"))
	if err != nil {
		return err
	}
	data := make(map[string]map[string][]byte)
	if err := json.Unmarshal(b, &data); err != nil {
		return err
	}
	s.data = data
	return nil
}

func (s *fakeStore) get(databaseName, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[databaseName][key]
	return v, ok
}

func (s *fakeStore) snapshotState() map[string]map[string][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string][]byte, len(s.data))
	for db, kv := range s.data {
		inner := make(map[string][]byte, len(kv))
		for k, v := range kv {
			inner[k] = append([]byte(nil), v...)
		}
		out[db] = inner
	}
	return out
}

func encodeCommand(t *testing.T, cmd Command) []byte {
	t.Helper()
	b, err := json.Marshal(cmd)
	if err != nil {
		t.Fatalf("failed to encode command: %v", err)
	}
	return b
}

func TestFSMApply(t *testing.T) {
	tests := []struct {
		name    string
		cmd     Command
		wantErr bool
	}{
		{
			name: "put",
			cmd:  Command{Op: OpPut, DatabaseName: "db1", Key: "k1", Value: []byte("v1")},
		},
		{
			name: "delete",
			cmd:  Command{Op: OpDelete, DatabaseName: "db1", Key: "k1"},
		},
		{
			name:    "unknown op",
			cmd:     Command{Op: "frobnicate", DatabaseName: "db1", Key: "k1"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			fsm := NewFSM(store)

			result := fsm.Apply(&raft.Log{Data: encodeCommand(t, tt.cmd)})
			err, _ := result.(error)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("Apply(%+v) = %v, want a non-nil error", tt.cmd, result)
				}
				if len(store.putCalls) != 0 || len(store.deleteCalls) != 0 {
					t.Fatalf("Apply(%+v) with unrecognized op mutated the store: puts=%v deletes=%v", tt.cmd, store.putCalls, store.deleteCalls)
				}
				return
			}

			if err != nil {
				t.Fatalf("Apply(%+v) returned unexpected error: %v", tt.cmd, err)
			}

			switch tt.cmd.Op {
			case OpPut:
				want := []Command{tt.cmd}
				if !reflect.DeepEqual(store.putCalls, want) {
					t.Fatalf("putCalls = %+v, want %+v", store.putCalls, want)
				}
				if len(store.deleteCalls) != 0 {
					t.Fatalf("deleteCalls = %+v, want none", store.deleteCalls)
				}
			case OpDelete:
				want := []Command{tt.cmd}
				if !reflect.DeepEqual(store.deleteCalls, want) {
					t.Fatalf("deleteCalls = %+v, want %+v", store.deleteCalls, want)
				}
				if len(store.putCalls) != 0 {
					t.Fatalf("putCalls = %+v, want none", store.putCalls)
				}
			}
		})
	}
}

func TestFSMSnapshotRestore(t *testing.T) {
	store := newFakeStore()
	fsm := NewFSM(store)

	cmds := []Command{
		{Op: OpPut, DatabaseName: "db1", Key: "a", Value: []byte("1")},
		{Op: OpPut, DatabaseName: "db1", Key: "b", Value: []byte("2")},
		{Op: OpPut, DatabaseName: "db2", Key: "a", Value: []byte("3")},
		{Op: OpDelete, DatabaseName: "db1", Key: "a"},
	}
	for _, cmd := range cmds {
		if err, _ := fsm.Apply(&raft.Log{Data: encodeCommand(t, cmd)}).(error); err != nil {
			t.Fatalf("Apply(%+v) failed: %v", cmd, err)
		}
	}

	wantState := store.snapshotState()

	snap, err := fsm.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() failed: %v", err)
	}

	sink := newFakeSnapshotSink(t)
	if err := snap.Persist(sink); err != nil {
		t.Fatalf("Persist() failed: %v", err)
	}
	snap.Release()

	restoredStore := newFakeStore()
	restoredFSM := NewFSM(restoredStore)
	if err := restoredFSM.Restore(sink.reader()); err != nil {
		t.Fatalf("Restore() failed: %v", err)
	}

	gotState := restoredStore.snapshotState()
	if !reflect.DeepEqual(gotState, wantState) {
		t.Fatalf("restored state = %+v, want %+v", gotState, wantState)
	}
}
