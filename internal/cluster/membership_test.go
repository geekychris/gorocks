package cluster

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

func (tc *testCluster) put(leader int, key string) error {
	return tc.nodes[leader].Apply(Command{Op: OpPut, DatabaseName: "db1", Key: key, Value: []byte(key)}, 2*time.Second)
}

func (tc *testCluster) mustPut(leader int, key string) {
	tc.t.Helper()
	if err := tc.put(leader, key); err != nil {
		tc.t.Fatalf("put %q via node %d failed: %v", key, leader, err)
	}
}

// awaitKeys waits until every node in idxs holds all keys.
func (tc *testCluster) awaitKeys(idxs []int, keys ...string) {
	tc.t.Helper()
	end := time.Now().Add(5 * time.Second)
	var last string
	for time.Now().Before(end) {
		last = ""
		for _, i := range idxs {
			for _, k := range keys {
				if _, ok := tc.stores[i].get("db1", k); !ok {
					last = fmt.Sprintf("node %d missing %q", i, k)
				}
			}
		}
		if last == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	tc.t.Fatalf("keys did not converge: %s", last)
}

// awaitPeers waits until every node in idxs reports exactly the member ids.
func (tc *testCluster) awaitPeers(idxs []int, ids ...string) {
	tc.t.Helper()
	want := append([]string(nil), ids...)
	sort.Strings(want)
	end := time.Now().Add(5 * time.Second)
	var got []string
	for time.Now().Before(end) {
		ok := true
		for _, i := range idxs {
			got = peerIDs(tc.nodes[i])
			if strings.Join(got, ",") != strings.Join(want, ",") {
				ok = false
				break
			}
		}
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	tc.t.Fatalf("peers did not converge to %v; last saw %v", want, got)
}

func peerIDs(n *Node) []string {
	var ids []string
	for _, p := range n.Status().Peers {
		ids = append(ids, strings.SplitN(p, "=", 2)[0])
	}
	sort.Strings(ids)
	return ids
}

func (tc *testCluster) follower(leader int) int {
	for i := range tc.nodes {
		if i != leader {
			return i
		}
	}
	return -1
}

func TestAddVoter_FourthNodeJoinsHealthyCluster(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)
	original := append([]*Node(nil), tc.nodes...)
	tc.mustPut(leader, "k1")

	d := tc.addNode()
	if got := tc.nodes[d].LeaderHint(); got != "" {
		t.Fatalf("joining node knows a leader %q before being added", got)
	}
	if got := peerIDs(tc.nodes[d]); len(got) != 0 {
		t.Fatalf("joining node has members %v before being added", got)
	}

	if err := tc.nodes[leader].AddVoter(nodeID(d), nodeID(d), 5*time.Second); err != nil {
		t.Fatalf("AddVoter failed: %v", err)
	}

	all := []int{0, 1, 2, d}
	tc.awaitPeers(all, "A", "B", "C", "D")
	tc.awaitKeys(all, "k1")
	tc.mustPut(leader, "k2")
	tc.awaitKeys(all, "k1", "k2")

	if got := tc.awaitLeader(5 * time.Second); got != leader {
		t.Fatalf("leadership moved from %d to %d during join", leader, got)
	}
	for i, n := range original {
		if tc.nodes[i] != n {
			t.Fatalf("node %d was replaced", i)
		}
	}
	if n := len(tc.leaderIndexes()); n != 1 {
		t.Fatalf("got %d leaders, want 1", n)
	}
}

func TestAddVoter_OnFollowerFails(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)
	f := tc.follower(leader)
	d := tc.addNode()

	err := tc.nodes[f].AddVoter(nodeID(d), nodeID(d), time.Second)
	if !errors.Is(err, raft.ErrNotLeader) {
		t.Fatalf("AddVoter on follower = %v, want ErrNotLeader", err)
	}
	err = tc.nodes[f].RemoveServer(nodeID(leader), time.Second)
	if !errors.Is(err, raft.ErrNotLeader) {
		t.Fatalf("RemoveServer on follower = %v, want ErrNotLeader", err)
	}
	tc.awaitPeers([]int{0, 1, 2}, "A", "B", "C")
}

func TestMembership_Validation(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)
	n := tc.nodes[leader]

	tests := []struct {
		name    string
		call    func() error
		wantErr string // substring; "" means success
	}{
		{"add empty id", func() error { return n.AddVoter("", "x", time.Second) }, "node id is required"},
		{"add empty address", func() error { return n.AddVoter("X", "", time.Second) }, "raft address is required"},
		{"remove empty id", func() error { return n.RemoveServer("", time.Second) }, "node id is required"},
		{"re-add existing member is idempotent", func() error { return n.AddVoter("B", "B", 2*time.Second) }, ""},
		{"remove unknown id is a no-op", func() error { return n.RemoveServer("nope", 2*time.Second) }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
	tc.awaitPeers([]int{0, 1, 2}, "A", "B", "C")
}

func TestRemoveServer_Follower(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)
	tc.mustPut(leader, "before")
	tc.awaitKeys([]int{0, 1, 2}, "before")

	removed := tc.follower(leader)
	if err := tc.nodes[leader].RemoveServer(nodeID(removed), 5*time.Second); err != nil {
		t.Fatalf("RemoveServer failed: %v", err)
	}
	remaining := otherThan(3, removed)
	var ids []string
	for _, i := range remaining {
		ids = append(ids, nodeID(i))
	}
	tc.awaitPeers(remaining, ids...)

	tc.mustPut(leader, "after")
	tc.awaitKeys(remaining, "after")
	if !tc.nodes[leader].IsLeader() {
		t.Fatalf("leader %d lost leadership", leader)
	}
	time.Sleep(500 * time.Millisecond)
	if _, ok := tc.stores[removed].get("db1", "after"); ok {
		t.Fatalf("removed node %d received a post-removal write", removed)
	}
}

func TestRemoveServer_Leader(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)
	tc.mustPut(leader, "before")

	if err := tc.nodes[leader].RemoveServer(nodeID(leader), 5*time.Second); err != nil {
		t.Fatalf("RemoveServer(self) failed: %v", err)
	}
	remaining := otherThan(3, leader)
	newLeader := tc.awaitNewLeaderAmong(10*time.Second, remaining)
	var ids []string
	for _, i := range remaining {
		ids = append(ids, nodeID(i))
	}
	tc.awaitPeers(remaining, ids...)
	tc.mustPut(newLeader, "after")
	tc.awaitKeys(remaining, "before", "after")
}

func TestReplacePermanentlyFailedNode(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)
	dead := tc.follower(leader)
	live := otherThan(3, dead)
	tc.mustPut(leader, "pre")
	tc.awaitKeys([]int{0, 1, 2}, "pre")

	if err := tc.nodes[dead].Shutdown(); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	tc.mustPut(leader, "during") // quorum of 2 still commits

	if err := tc.nodes[leader].RemoveServer(nodeID(dead), 5*time.Second); err != nil {
		t.Fatalf("RemoveServer(dead) failed: %v", err)
	}
	d := tc.addNode()
	if err := tc.nodes[leader].AddVoter(nodeID(d), nodeID(d), 5*time.Second); err != nil {
		t.Fatalf("AddVoter(replacement) failed: %v", err)
	}

	members := append(append([]int(nil), live...), d)
	var ids []string
	for _, i := range members {
		ids = append(ids, nodeID(i))
	}
	tc.awaitPeers(members, ids...)
	tc.awaitKeys(members, "pre", "during")

	// The replacement must be a real voter: lose another original member
	// and the remaining two (including the replacement) still have quorum.
	other := live[0]
	if other == leader {
		other = live[1]
	}
	tc.isolate(other)
	survivors := []int{leader, d}
	if live[0] != leader && live[0] != other {
		survivors = []int{live[0], d}
	}
	l := tc.awaitNewLeaderAmong(10*time.Second, survivors)
	tc.mustPut(l, "post")
	tc.awaitKeys(survivors, "post")
}

func TestMembershipChange_ConcurrentWrites(t *testing.T) {
	tc := newTestCluster(t, 3)
	leader := tc.awaitLeader(5 * time.Second)

	leaderNode := tc.nodes[leader] // tc.nodes grows in addNode; don't index it concurrently
	var (
		mu    sync.Mutex
		acked []string
		wg    sync.WaitGroup
	)
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			key := fmt.Sprintf("w%d", i)
			err := leaderNode.Apply(Command{Op: OpPut, DatabaseName: "db1", Key: key, Value: []byte(key)}, 2*time.Second)
			if err == nil {
				mu.Lock()
				acked = append(acked, key)
				mu.Unlock()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	time.Sleep(100 * time.Millisecond)
	d := tc.addNode()
	err := tc.nodes[leader].AddVoter(nodeID(d), nodeID(d), 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatalf("AddVoter during writes failed: %v", err)
	}

	mu.Lock()
	keys := append([]string(nil), acked...)
	mu.Unlock()
	if len(keys) == 0 {
		t.Fatal("no writes acknowledged")
	}
	tc.awaitKeys([]int{0, 1, 2, d}, keys...)
}
