package cluster

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/raft"
)

// FSM adapts a Store to raft.FSM. Every committed log entry — on the leader
// and on every follower alike — is decoded into a Command and applied to
// the same Store methods, so there is no leader-writes/follower-replays
// divergence risk.
type FSM struct {
	store Store
}

// NewFSM returns an FSM that applies committed commands to store.
func NewFSM(store Store) *FSM {
	return &FSM{store: store}
}

// Apply implements raft.FSM. It is called once per committed log entry,
// in log order, on every node in the cluster.
func (f *FSM) Apply(log *raft.Log) interface{} {
	var cmd Command
	if err := json.Unmarshal(log.Data, &cmd); err != nil {
		return fmt.Errorf("fsm: failed to decode command: %w", err)
	}

	switch cmd.Op {
	case OpPut:
		return f.store.ApplyPut(cmd.DatabaseName, cmd.Key, cmd.Value)
	case OpDelete:
		return f.store.ApplyDelete(cmd.DatabaseName, cmd.Key)
	default:
		return fmt.Errorf("fsm: unknown command op %q", cmd.Op)
	}
}

// Snapshot implements raft.FSM by asking the Store to write its state to a
// temporary directory, then capturing that directory so Persist can stream
// it out as a single tar.gz archive.
func (f *FSM) Snapshot() (raft.FSMSnapshot, error) {
	dir, err := os.MkdirTemp("", "gorocks-raft-snapshot-")
	if err != nil {
		return nil, fmt.Errorf("fsm: failed to create snapshot staging dir: %w", err)
	}

	if err := f.store.Snapshot(dir); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("fsm: store snapshot failed: %w", err)
	}

	return &fsmSnapshot{dir: dir}, nil
}

// Restore implements raft.FSM. It is called with the full contents of a
// snapshot previously produced by Persist, either during normal operation
// (installing a snapshot from the leader) or at startup (restoring the most
// recent local snapshot from disk).
func (f *FSM) Restore(rc io.ReadCloser) error {
	defer rc.Close()

	dir, err := os.MkdirTemp("", "gorocks-raft-restore-")
	if err != nil {
		return fmt.Errorf("fsm: failed to create restore staging dir: %w", err)
	}
	defer os.RemoveAll(dir)

	if err := untar(rc, dir); err != nil {
		return fmt.Errorf("fsm: failed to unpack snapshot: %w", err)
	}

	if err := f.store.Restore(dir); err != nil {
		return fmt.Errorf("fsm: store restore failed: %w", err)
	}
	return nil
}

type fsmSnapshot struct {
	dir string
}

// Persist implements raft.FSMSnapshot by tar.gz-ing the staged directory
// into sink.
func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	if err := tarDir(s.dir, sink); err != nil {
		sink.Cancel()
		return fmt.Errorf("fsmSnapshot: persist failed: %w", err)
	}
	return sink.Close()
}

// Release implements raft.FSMSnapshot by removing the staging directory
// created in FSM.Snapshot.
func (s *fsmSnapshot) Release() {
	os.RemoveAll(s.dir)
}

// tarDir writes every regular file under dir into w as a gzip-compressed
// tar archive, using paths relative to dir.
func tarDir(dir string, w io.Writer) error {
	gw := gzip.NewWriter(w)
	tw := tar.NewWriter(gw)

	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = rel

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}

		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()

		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}

	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

// untar extracts a gzip-compressed tar archive read from r into dir, which
// must already exist. Entries whose name would escape dir (an absolute
// path, or one containing a ".." segment, as a malicious or corrupted
// snapshot from a peer might send) are rejected rather than extracted.
func untar(r io.Reader, dir string) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		target := filepath.Join(dir, hdr.Name)
		if target != dir && !strings.HasPrefix(target, dir+string(filepath.Separator)) {
			return fmt.Errorf("untar: entry %q escapes target directory", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}

		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode))
		if err != nil {
			return err
		}

		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		f.Close()
	}
}
