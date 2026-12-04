package cluster

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
)

// PeerConfig identifies one member of the initial cluster membership,
// including the local node itself. Membership can change later via
// Node.AddVoter / Node.RemoveServer.
type PeerConfig struct {
	ID      string
	Address string // host:port that the Raft transport binds/dials
}

// Config configures a single cluster Node.
type Config struct {
	// NodeID is this node's unique, stable Raft server ID.
	NodeID string

	// BindAddr is the host:port this node's Raft transport listens on. It
	// must match this node's Address in Peers.
	BindAddr string

	// DataDir is where Raft's log, stable store, and snapshots are
	// persisted. If empty, all three use in-memory implementations instead
	// of touching disk — intended for tests, never for production.
	DataDir string

	// Peers is the initial cluster membership, including this node. Only
	// used when Bootstrap is true; a node joining a live cluster leaves
	// Bootstrap false and is added by the leader via AddVoter.
	Peers []PeerConfig

	// Bootstrap, when true, seeds a brand new cluster with Peers as its
	// initial configuration. Every node of a fresh cluster should set this
	// to true on first startup, all with the identical Peers list (raft's
	// BootstrapCluster is a no-op, reported as raft.ErrCantBootstrap and
	// swallowed here, on any node that finds an existing log); nodes started
	// afterwards, or restarted after the cluster has formed, should leave it
	// false.
	Bootstrap bool

	// Transport, if set, is used instead of constructing a TCP transport
	// from BindAddr. Tests use this to wire nodes together with
	// raft.NewInmemTransport so partitions can be simulated deterministically.
	Transport raft.Transport

	// The following override raft.DefaultConfig's timeouts. Zero means use
	// the Raft library's default for that field.
	HeartbeatTimeout   time.Duration
	ElectionTimeout    time.Duration
	LeaderLeaseTimeout time.Duration
	CommitTimeout      time.Duration

	// Logger silences Raft's own logging when nil (via io.Discard); set to
	// os.Stderr for production.
	LogOutput io.Writer
}

// Node wraps a single raft.Raft instance together with its FSM/Store, and
// exposes only what the server needs: leader status, applying writes, and
// status reporting for the ClusterStatus RPC.
type Node struct {
	id    string
	raft  *raft.Raft
	store Store
	fsm   *FSM

	transportCloser io.Closer
}

// New constructs and starts a Node. If cfg.Bootstrap is true, it seeds the
// cluster with cfg.Peers as the initial configuration; callers joining an
// existing cluster should set Bootstrap to false.
func New(cfg Config, store Store) (*Node, error) {
	if cfg.NodeID == "" {
		return nil, fmt.Errorf("cluster: NodeID is required")
	}

	raftConfig := raft.DefaultConfig()
	raftConfig.LocalID = raft.ServerID(cfg.NodeID)
	if cfg.HeartbeatTimeout > 0 {
		raftConfig.HeartbeatTimeout = cfg.HeartbeatTimeout
	}
	if cfg.ElectionTimeout > 0 {
		raftConfig.ElectionTimeout = cfg.ElectionTimeout
	}
	if cfg.LeaderLeaseTimeout > 0 {
		raftConfig.LeaderLeaseTimeout = cfg.LeaderLeaseTimeout
	}
	if cfg.CommitTimeout > 0 {
		raftConfig.CommitTimeout = cfg.CommitTimeout
	}
	logOutput := cfg.LogOutput
	if logOutput == nil {
		logOutput = io.Discard
	}
	raftConfig.LogOutput = logOutput

	fsm := NewFSM(store)

	logStore, stableStore, snapshotStore, err := buildStores(cfg.DataDir, logOutput)
	if err != nil {
		return nil, fmt.Errorf("cluster: failed to build raft stores: %w", err)
	}

	transport := cfg.Transport
	var transportCloser io.Closer
	if transport == nil {
		tcpTransport, err := raft.NewTCPTransport(cfg.BindAddr, nil, 3, 10*time.Second, logOutput)
		if err != nil {
			return nil, fmt.Errorf("cluster: failed to create transport on %s: %w", cfg.BindAddr, err)
		}
		transport = tcpTransport
		transportCloser = tcpTransport
	}

	r, err := raft.NewRaft(raftConfig, fsm, logStore, stableStore, snapshotStore, transport)
	if err != nil {
		return nil, fmt.Errorf("cluster: failed to start raft: %w", err)
	}

	if cfg.Bootstrap {
		servers := make([]raft.Server, 0, len(cfg.Peers))
		for _, p := range cfg.Peers {
			servers = append(servers, raft.Server{
				ID:      raft.ServerID(p.ID),
				Address: raft.ServerAddress(p.Address),
			})
		}
		future := r.BootstrapCluster(raft.Configuration{Servers: servers})
		if err := future.Error(); err != nil && err != raft.ErrCantBootstrap {
			return nil, fmt.Errorf("cluster: failed to bootstrap: %w", err)
		}
	}

	return &Node{
		id:              cfg.NodeID,
		raft:            r,
		store:           store,
		fsm:             fsm,
		transportCloser: transportCloser,
	}, nil
}

// buildStores returns the log store, stable store, and snapshot store for
// dataDir. An empty dataDir selects in-memory implementations (tests only);
// a non-empty one selects BoltDB-backed log/stable stores and a file-backed
// snapshot store rooted at dataDir.
func buildStores(dataDir string, logOutput io.Writer) (raft.LogStore, raft.StableStore, raft.SnapshotStore, error) {
	if dataDir == "" {
		store := raft.NewInmemStore()
		return store, store, raft.NewInmemSnapshotStore(), nil
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create raft data dir %s: %w", dataDir, err)
	}

	boltStore, err := raftboltdb.NewBoltStore(filepath.Join(dataDir, "raft.db"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create bolt store: %w", err)
	}

	snapshotStore, err := raft.NewFileSnapshotStore(dataDir, 2, logOutput)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create snapshot store: %w", err)
	}

	return boltStore, boltStore, snapshotStore, nil
}

// IsLeader reports whether this node currently believes itself to be the
// Raft leader. This is a fast, local, advisory check: a partitioned former
// leader may not yet know it has lost leadership. The authoritative check
// is always the outcome of Apply, which only succeeds if Raft actually
// commits the entry via quorum.
func (n *Node) IsLeader() bool {
	return n.raft.State() == raft.Leader
}

// LeaderHint returns the address of the node's last known Raft leader, or
// "" if unknown. It is advisory, intended for a client to retry against,
// and may be stale or empty during an election.
func (n *Node) LeaderHint() string {
	addr, _ := n.raft.LeaderWithID()
	return string(addr)
}

// Leader returns the Raft address and server ID of the node's last known
// leader, both "" if unknown. Like LeaderHint it is advisory and may be
// stale during an election.
func (n *Node) Leader() (address, id string) {
	addr, leaderID := n.raft.LeaderWithID()
	return string(addr), string(leaderID)
}

// Apply proposes cmd as a new Raft log entry and blocks until it is either
// committed and applied to the Store, or timeout elapses, or it fails (for
// example because this node is not the leader, or it loses leadership
// before the entry commits). A non-nil error means the write did not take
// effect.
func (n *Node) Apply(cmd Command, timeout time.Duration) error {
	data, err := json.Marshal(cmd)
	if err != nil {
		return fmt.Errorf("cluster: failed to encode command: %w", err)
	}

	future := n.raft.Apply(data, timeout)
	if err := future.Error(); err != nil {
		return fmt.Errorf("cluster: apply failed: %w", err)
	}

	if applyErr, ok := future.Response().(error); ok && applyErr != nil {
		return fmt.Errorf("cluster: command rejected by state machine: %w", applyErr)
	}
	return nil
}

func validateMember(id, address string, needAddress bool) error {
	if id == "" {
		return fmt.Errorf("cluster: node id is required")
	}
	if needAddress && address == "" {
		return fmt.Errorf("cluster: raft address is required")
	}
	return nil
}

// AddVoter adds (or re-adds, idempotently) a voting member to the live
// cluster. It must be called on the leader; on any other node the returned
// error wraps raft.ErrNotLeader. It blocks until the configuration change
// is committed or timeout elapses (0 means no timeout). The new node must
// already be running (Bootstrap=false) so it can receive replication.
func (n *Node) AddVoter(id, address string, timeout time.Duration) error {
	if err := validateMember(id, address, true); err != nil {
		return err
	}
	if err := n.raft.AddVoter(raft.ServerID(id), raft.ServerAddress(address), 0, timeout).Error(); err != nil {
		return fmt.Errorf("cluster: add voter %s: %w", id, err)
	}
	return nil
}

// RemoveServer removes a member from the live cluster configuration. It
// must be called on the leader (the leader may remove itself, in which case
// it steps down after committing). Removing an unknown id is a no-op.
func (n *Node) RemoveServer(id string, timeout time.Duration) error {
	if err := validateMember(id, "", false); err != nil {
		return err
	}
	if err := n.raft.RemoveServer(raft.ServerID(id), 0, timeout).Error(); err != nil {
		return fmt.Errorf("cluster: remove server %s: %w", id, err)
	}
	return nil
}

// Status summarizes this node's current Raft role and membership, for the
// ClusterStatus RPC.
type Status struct {
	NodeID           string
	State            string
	LeaderID         string
	LeaderAddress    string
	Peers            []string
	Term             uint64
	LastAppliedIndex uint64
}

// Status returns a snapshot of this node's current Raft role and membership.
func (n *Node) Status() Status {
	leaderAddr, leaderID := n.raft.LeaderWithID()

	var peers []string
	if future := n.raft.GetConfiguration(); future.Error() == nil {
		for _, s := range future.Configuration().Servers {
			peers = append(peers, fmt.Sprintf("%s=%s", s.ID, s.Address))
		}
	}

	return Status{
		NodeID:           n.id,
		State:            n.raft.State().String(),
		LeaderID:         string(leaderID),
		LeaderAddress:    string(leaderAddr),
		Peers:            peers,
		Term:             n.raft.CurrentTerm(),
		LastAppliedIndex: n.raft.AppliedIndex(),
	}
}

// Shutdown stops this node's Raft participation and releases its transport.
// It should be called before the underlying Store is closed.
func (n *Node) Shutdown() error {
	if err := n.raft.Shutdown().Error(); err != nil {
		return fmt.Errorf("cluster: shutdown failed: %w", err)
	}
	if n.transportCloser != nil {
		return n.transportCloser.Close()
	}
	return nil
}

// Raft exposes the underlying *raft.Raft instance for tests that need to
// drive partition simulation via the transport, or wait on LeaderCh.
func (n *Node) Raft() *raft.Raft {
	return n.raft
}
