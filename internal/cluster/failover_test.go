package cluster

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

// TestCleanFailover covers acceptance criterion 1: on primary failure
// (simulated here by Shutdown(), the in-process equivalent of killing the
// leader's process), a replica is automatically promoted to leader within a
// bounded time window, and remains fully writable afterward.
func TestCleanFailover(t *testing.T) {
	tc := newTestCluster(t, 3)

	leader := tc.awaitLeader(5 * time.Second)

	if err := tc.nodes[leader].Apply(Command{Op: OpPut, DatabaseName: "db1", Key: "before", Value: []byte("1")}, time.Second); err != nil {
		t.Fatalf("Apply() before failover failed: %v", err)
	}

	if err := tc.nodes[leader].Shutdown(); err != nil {
		t.Fatalf("Shutdown() on leader failed: %v", err)
	}

	newLeader := tc.awaitNewLeader(5*time.Second, leader)
	if newLeader == leader {
		t.Fatalf("awaitNewLeader returned the shut-down node %d", leader)
	}

	if err := tc.nodes[newLeader].Apply(Command{Op: OpPut, DatabaseName: "db1", Key: "after", Value: []byte("2")}, time.Second); err != nil {
		t.Fatalf("Apply() through new leader %d failed: %v", newLeader, err)
	}

	if v, ok := tc.stores[newLeader].get("db1", "after"); !ok || string(v) != "2" {
		t.Fatalf("new leader's store missing post-failover write: got %q, %v", v, ok)
	}
}

// TestPartitionThenHeal covers acceptance criterion 2: writes to a stale
// former-leader after a network partition are rejected (no split-brain
// writes accepted on two nodes simultaneously), and once the partition
// heals every node converges to the same state.
func TestPartitionThenHeal(t *testing.T) {
	tc := newTestCluster(t, 3)

	leader := tc.awaitLeader(5 * time.Second)

	if err := tc.nodes[leader].Apply(Command{Op: OpPut, DatabaseName: "db1", Key: "before", Value: []byte("1")}, time.Second); err != nil {
		t.Fatalf("Apply() before partition failed: %v", err)
	}

	tc.isolate(leader)

	newLeader := tc.awaitNewLeaderAmong(5*time.Second, otherThan(len(tc.nodes), leader))
	if newLeader == leader {
		t.Fatalf("awaitNewLeaderAmong returned the isolated node %d", leader)
	}

	// The isolated former leader must reject writes: it may still believe
	// itself to be leader for up to its lease timeout, but Apply must not
	// actually commit since it cannot reach a quorum.
	isolatedWriteErr := tc.nodes[leader].Apply(
		Command{Op: OpPut, DatabaseName: "db1", Key: "split-brain", Value: []byte("isolated")},
		500*time.Millisecond,
	)
	if isolatedWriteErr == nil {
		t.Fatalf("Apply() on isolated former leader %d succeeded; split-brain write was accepted", leader)
	}

	// The majority side must still be writable.
	if err := tc.nodes[newLeader].Apply(Command{Op: OpPut, DatabaseName: "db1", Key: "during-partition", Value: []byte("majority")}, time.Second); err != nil {
		t.Fatalf("Apply() on majority leader %d during partition failed: %v", newLeader, err)
	}

	tc.heal(leader)

	// After healing, the formerly isolated node must rejoin as a follower
	// and every node's store must converge — no node may retain the
	// rejected split-brain write.
	deadline := time.Now().Add(5 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		last = tc.assertConverged([]string{"before", "during-partition"}, []string{"split-brain"})
		if last == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if last != nil {
		t.Fatalf("stores did not converge after healing partition: %v", last)
	}

	if tc.nodes[leader].Raft().State() == raft.Leader {
		t.Fatalf("formerly isolated node %d is still leader after healing; expected it to step down", leader)
	}
}

// TestConcurrentWritesDuringElection covers acceptance criterion 3:
// concurrent write attempts fired against all nodes immediately after the
// leader is killed each either fail with a not-leader/unavailable error
// (while no leader is established yet) or succeed through whichever node
// becomes the new leader — and once things settle, every node converges on
// a single value for the contested key, never a split result where two
// nodes disagree about what was committed.
//
// Real clients don't know in advance which node is the leader, so each
// simulated client retries against a fixed node with a short per-attempt
// timeout until it succeeds or the test's overall budget runs out — it does
// not block on a single infinite Apply call, since Apply only waits for its
// own node's local commit attempt, not for a future election outcome.
func TestConcurrentWritesDuringElection(t *testing.T) {
	tc := newTestCluster(t, 3)

	leader := tc.awaitLeader(5 * time.Second)
	if err := tc.nodes[leader].Shutdown(); err != nil {
		t.Fatalf("Shutdown() on leader failed: %v", err)
	}

	const clients = 6
	type result struct {
		idx       int
		value     string
		attempts  int
		lastErr   error
		succeeded bool
	}
	results := make([]result, clients)

	overallDeadline := time.Now().Add(5 * time.Second)

	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Each client sticks to one node, exactly like a client that has
			// cached a stale leader address and keeps retrying it.
			target := tc.nodes[i%len(tc.nodes)]
			value := fmt.Sprintf("v%d", i)

			var r result
			r.idx, r.value = i, value
			for time.Now().Before(overallDeadline) {
				r.attempts++
				err := target.Apply(Command{Op: OpPut, DatabaseName: "db1", Key: "contested", Value: []byte(value)}, 300*time.Millisecond)
				if err == nil {
					r.succeeded = true
					break
				}
				r.lastErr = err
				time.Sleep(20 * time.Millisecond)
			}
			results[i] = r
		}(i)
	}
	wg.Wait()

	var successes []result
	for _, r := range results {
		if r.succeeded {
			successes = append(successes, r)
		}
	}
	if len(successes) == 0 {
		t.Fatalf("no concurrent client succeeded against the new leader within the budget: %+v", results)
	}

	liveNodes := otherThan(len(tc.nodes), leader)
	newLeader := tc.awaitNewLeaderAmong(5*time.Second, liveNodes)

	deadline := time.Now().Add(5 * time.Second)
	var final map[int][]byte
	var convergeErr error
	for time.Now().Before(deadline) {
		final, convergeErr = tc.allAgreeOn("db1", "contested", newLeader, liveNodes)
		if convergeErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if convergeErr != nil {
		t.Fatalf("nodes did not converge on a single value for the contested key: %v", convergeErr)
	}

	seen := map[string]struct{}{}
	for _, v := range final {
		seen[string(v)] = struct{}{}
	}
	if len(seen) != 1 {
		t.Fatalf("nodes hold divergent committed values for the same key (split-brain): %v", final)
	}
}

// isolate disconnects node i from every other node in both directions,
// simulating a network partition without stopping its process.
func (tc *testCluster) isolate(i int) {
	tc.trans[i].DisconnectAll()
	for j := range tc.trans {
		if j == i {
			continue
		}
		tc.trans[j].Disconnect(raft.ServerAddress(tc.nodes[i].id))
	}
}

// heal reconnects node i to every other node in both directions.
func (tc *testCluster) heal(i int) {
	for j := range tc.trans {
		if j == i {
			continue
		}
		tc.trans[i].Connect(raft.ServerAddress(tc.nodes[j].id), tc.trans[j])
		tc.trans[j].Connect(raft.ServerAddress(tc.nodes[i].id), tc.trans[i])
	}
}

func otherThan(n, excluded int) []int {
	var out []int
	for i := 0; i < n; i++ {
		if i != excluded {
			out = append(out, i)
		}
	}
	return out
}

// awaitNewLeader polls until exactly one node among all nodes other than
// excluded reports itself as leader.
func (tc *testCluster) awaitNewLeader(deadline time.Duration, excluded int) int {
	return tc.awaitNewLeaderAmong(deadline, otherThan(len(tc.nodes), excluded))
}

// awaitNewLeaderAmong polls until exactly one node whose index is in
// candidates reports itself as leader.
func (tc *testCluster) awaitNewLeaderAmong(deadline time.Duration, candidates []int) int {
	tc.t.Helper()

	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		var leaders []int
		for _, i := range candidates {
			if tc.nodes[i].IsLeader() {
				leaders = append(leaders, i)
			}
		}
		if len(leaders) == 1 {
			return leaders[0]
		}
		time.Sleep(10 * time.Millisecond)
	}

	tc.t.Fatalf("no single leader emerged among %v within %s", candidates, deadline)
	return -1
}

// assertConverged checks that every node's store contains exactly
// wantPresent (and none of wantAbsent) for database "db1". It returns a
// descriptive error rather than failing the test directly so callers can
// retry it in a poll loop.
func (tc *testCluster) assertConverged(wantPresent, wantAbsent []string) error {
	var reference map[string][]byte
	for i, store := range tc.stores {
		state := store.snapshotState()["db1"]
		for _, key := range wantPresent {
			if _, ok := state[key]; !ok {
				return fmt.Errorf("node %d missing expected key %q", i, key)
			}
		}
		for _, key := range wantAbsent {
			if _, ok := state[key]; ok {
				return fmt.Errorf("node %d has rejected key %q (split-brain)", i, key)
			}
		}
		if reference == nil {
			reference = state
			continue
		}
		if !reflect.DeepEqual(reference, state) {
			return fmt.Errorf("node %d state %v diverges from reference %v", i, state, reference)
		}
	}
	return nil
}

// allAgreeOn returns the value for (dbName, key) on every node in liveNodes
// (nodes that have not been permanently shut down — a shut-down node's
// store is frozen and will never catch up), requiring that the leader
// actually has it set; it returns an error if any live node disagrees with
// the leader's value.
func (tc *testCluster) allAgreeOn(dbName, key string, leader int, liveNodes []int) (map[int][]byte, error) {
	leaderValue, ok := tc.stores[leader].get(dbName, key)
	if !ok {
		return nil, fmt.Errorf("leader %d has no value for %s/%s yet", leader, dbName, key)
	}

	out := make(map[int][]byte, len(liveNodes))
	for _, i := range liveNodes {
		store := tc.stores[i]
		v, ok := store.get(dbName, key)
		if !ok {
			return nil, fmt.Errorf("node %d has no value for %s/%s yet", i, dbName, key)
		}
		if string(v) != string(leaderValue) {
			out[i] = v
			return out, fmt.Errorf("node %d value %q diverges from leader value %q", i, v, leaderValue)
		}
		out[i] = v
	}
	return out, nil
}
