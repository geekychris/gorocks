package cluster

import (
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

// testTimeouts are aggressive relative to raft.DefaultConfig so multi-node
// tests converge quickly without flaking under CI scheduling jitter. They
// mirror the production defaults the plan calls for.
func testTimeouts() (heartbeat, election, lease time.Duration) {
	return 200 * time.Millisecond, 300 * time.Millisecond, 150 * time.Millisecond
}

// testCluster is a set of in-process Nodes wired together with
// raft.NewInmemTransport, which supports Connect/Disconnect so tests can
// simulate network partitions deterministically, without any disk or
// real network I/O.
type testCluster struct {
	t      *testing.T
	nodes  []*Node
	stores []*fakeStore
	trans  []*raft.InmemTransport
}

// newTestCluster builds and bootstraps an n-node cluster, all nodes started
// with an identical static configuration per hashicorp/raft's documented
// bootstrap pattern (BootstrapCluster called on every node with the same
// server list).
func newTestCluster(t *testing.T, n int) *testCluster {
	t.Helper()

	heartbeat, election, lease := testTimeouts()

	peers := make([]PeerConfig, n)
	transports := make([]*raft.InmemTransport, n)
	for i := 0; i < n; i++ {
		id := nodeID(i)
		addr, trans := raft.NewInmemTransport(raft.ServerAddress(id))
		peers[i] = PeerConfig{ID: id, Address: string(addr)}
		transports[i] = trans
	}

	// Fully connect every pair so RPCs can flow in both directions.
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if i == j {
				continue
			}
			transports[i].Connect(raft.ServerAddress(peers[j].Address), transports[j])
		}
	}

	tc := &testCluster{t: t, trans: transports}
	for i := 0; i < n; i++ {
		store := newFakeStore()
		node, err := New(Config{
			NodeID:             peers[i].ID,
			Peers:              peers,
			Bootstrap:          true,
			Transport:          transports[i],
			HeartbeatTimeout:   heartbeat,
			ElectionTimeout:    election,
			LeaderLeaseTimeout: lease,
		}, store)
		if err != nil {
			t.Fatalf("New() for node %d failed: %v", i, err)
		}
		tc.nodes = append(tc.nodes, node)
		tc.stores = append(tc.stores, store)
	}

	t.Cleanup(func() {
		for _, node := range tc.nodes {
			node.Shutdown()
		}
	})

	return tc
}

func nodeID(i int) string {
	return string(rune('A' + i))
}

// awaitLeader polls until exactly one node reports itself as leader, or
// deadline elapses, and returns that node's index. It fails the test if no
// single leader emerges in time.
func (tc *testCluster) awaitLeader(deadline time.Duration) int {
	tc.t.Helper()

	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		leaders := tc.leaderIndexes()
		if len(leaders) == 1 {
			return leaders[0]
		}
		time.Sleep(10 * time.Millisecond)
	}

	tc.t.Fatalf("no single leader emerged within %s: leaders=%v", deadline, tc.leaderIndexes())
	return -1
}

func (tc *testCluster) leaderIndexes() []int {
	var leaders []int
	for i, node := range tc.nodes {
		if node.IsLeader() {
			leaders = append(leaders, i)
		}
	}
	return leaders
}

func TestBootstrapSingleNode(t *testing.T) {
	tc := newTestCluster(t, 1)

	leader := tc.awaitLeader(5 * time.Second)

	if err := tc.nodes[leader].Apply(Command{Op: OpPut, DatabaseName: "db1", Key: "k", Value: []byte("v")}, time.Second); err != nil {
		t.Fatalf("Apply() on single-node leader failed: %v", err)
	}

	if v, ok := tc.stores[leader].get("db1", "k"); !ok || string(v) != "v" {
		t.Fatalf("store.get(db1, k) = %q, %v, want %q, true", v, ok, "v")
	}
}

func TestThreeNodeCluster_ElectsOneLeader(t *testing.T) {
	tc := newTestCluster(t, 3)

	leader := tc.awaitLeader(5 * time.Second)

	var followers int
	for i, node := range tc.nodes {
		if i == leader {
			continue
		}
		if node.Raft().State() == raft.Follower {
			followers++
		}
	}

	if followers != 2 {
		t.Fatalf("got %d followers alongside 1 leader, want 2 (states: %v)", followers, statesOf(tc.nodes))
	}
}

func statesOf(nodes []*Node) []raft.RaftState {
	states := make([]raft.RaftState, len(nodes))
	for i, n := range nodes {
		states[i] = n.Raft().State()
	}
	return states
}

// addNode starts one more node that is not part of any configuration
// (Bootstrap=false, no Peers, empty store), connects its transport to every
// existing node in both directions, and returns its index. The leader must
// still AddVoter it before it takes part in the cluster.
func (tc *testCluster) addNode() int {
	tc.t.Helper()

	heartbeat, election, lease := testTimeouts()

	idx := len(tc.nodes)
	id := nodeID(idx)
	addr, trans := raft.NewInmemTransport(raft.ServerAddress(id))
	for j, other := range tc.trans {
		trans.Connect(raft.ServerAddress(nodeID(j)), other)
		other.Connect(addr, trans)
	}

	store := newFakeStore()
	node, err := New(Config{
		NodeID:             id,
		Bootstrap:          false,
		Transport:          trans,
		HeartbeatTimeout:   heartbeat,
		ElectionTimeout:    election,
		LeaderLeaseTimeout: lease,
	}, store)
	if err != nil {
		tc.t.Fatalf("New() for joining node %d failed: %v", idx, err)
	}
	tc.nodes = append(tc.nodes, node)
	tc.stores = append(tc.stores, store)
	tc.trans = append(tc.trans, trans)
	return idx
}
