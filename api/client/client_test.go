package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	pb "rocksdb-service/api/proto"
)

// reply is what a fake node answers to its n-th (1-based) write.
type reply func(n int) (success bool, errText, raftHint, grpcHint string)

// fakeNode is a RocksDBService that answers Put/Delete from a script and
// counts the writes it receives.
type fakeNode struct {
	pb.UnimplementedRocksDBServiceServer
	addr string

	mu     sync.Mutex
	writes int
	keys   []string
	script reply
}

func (f *fakeNode) next(key string) (bool, string, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	f.keys = append(f.keys, key)
	return f.script(f.writes)
}

func (f *fakeNode) Put(_ context.Context, req *pb.PutRequest) (*pb.PutResponse, error) {
	ok, e, h, g := f.next(req.Key)
	return &pb.PutResponse{Success: ok, Error: e, LeaderHint: h, LeaderGrpcAddress: g}, nil
}

func (f *fakeNode) Delete(_ context.Context, req *pb.DeleteRequest) (*pb.DeleteResponse, error) {
	ok, e, h, g := f.next(req.Key)
	return &pb.DeleteResponse{Success: ok, Error: e, LeaderHint: h, LeaderGrpcAddress: g}, nil
}

func (f *fakeNode) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *fakeNode) setScript(r reply) {
	f.mu.Lock()
	f.script = r
	f.mu.Unlock()
}

// startFake starts a fake node on a random localhost port; its script is
// set by the caller (setScript) before use.
func startFake(t *testing.T) *fakeNode {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeNode{addr: lis.Addr().String()}
	s := grpc.NewServer()
	pb.RegisterRocksDBServiceServer(s, f)
	go s.Serve(lis)
	t.Cleanup(s.Stop)
	return f
}

func leaderOK(int) (bool, string, string, string) { return true, "", "", "" }

func notLeader(raftHint, grpcHint string) reply {
	return func(int) (bool, string, string, string) { return false, NotLeaderError, raftHint, grpcHint }
}

func fastOpts() Options {
	return Options{MaxAttempts: 5, Timeout: 5 * time.Second, InitialBackoff: 5 * time.Millisecond, MaxBackoff: 20 * time.Millisecond}
}

func TestPutFollowsLeaderGRPCAddress(t *testing.T) {
	leader, follower := startFake(t), startFake(t)
	leader.setScript(leaderOK)
	follower.setScript(notLeader("10.0.0.9:7000", leader.addr))

	c := New(follower.addr, fastOpts())
	defer c.Close()

	resp, err := c.Put(context.Background(), &pb.PutRequest{DatabaseName: "db", Key: "k", Value: []byte("v")})
	if err != nil || !resp.Success {
		t.Fatalf("Put = %+v, %v; want success", resp, err)
	}
	if follower.count() != 1 || leader.count() != 1 {
		t.Fatalf("writes follower=%d leader=%d; want 1 each", follower.count(), leader.count())
	}
	if c.Leader() != leader.addr {
		t.Fatalf("Leader() = %q, want %q", c.Leader(), leader.addr)
	}

	// The next write goes straight to the remembered leader.
	if _, err := c.Put(context.Background(), &pb.PutRequest{Key: "k2"}); err != nil {
		t.Fatal(err)
	}
	if follower.count() != 1 || leader.count() != 2 {
		t.Fatalf("second write: follower=%d leader=%d; want 1 and 2", follower.count(), leader.count())
	}
}

func TestDeleteFollowsRaftHintViaResolveLeader(t *testing.T) {
	leader, follower := startFake(t), startFake(t)
	leader.setScript(leaderOK)
	// An older server: only the Raft address, no leader_grpc_address.
	follower.setScript(notLeader("10.0.0.2:7000", ""))

	opts := fastOpts()
	opts.ResolveLeader = func(raft string) string {
		if raft == "10.0.0.2:7000" {
			return leader.addr
		}
		return ""
	}
	c := New(follower.addr, opts)
	defer c.Close()

	resp, err := c.Delete(context.Background(), &pb.DeleteRequest{Key: "k"})
	if err != nil || !resp.Success {
		t.Fatalf("Delete = %+v, %v; want success", resp, err)
	}
	if leader.count() != 1 {
		t.Fatalf("leader writes = %d, want 1", leader.count())
	}
}

func TestElectionInProgressThenLeaderKnown(t *testing.T) {
	leader, follower := startFake(t), startFake(t)
	leader.setScript(leaderOK)
	// No leader for the first two attempts, then the hint appears.
	follower.setScript(func(n int) (bool, string, string, string) {
		if n <= 2 {
			return false, NotLeaderError, "", ""
		}
		return false, NotLeaderError, "x:7000", leader.addr
	})

	c := New(follower.addr, fastOpts())
	defer c.Close()
	if _, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if follower.count() != 3 || leader.count() != 1 {
		t.Fatalf("writes follower=%d leader=%d; want 3 and 1", follower.count(), leader.count())
	}
}

func TestStaleHintsAreBounded(t *testing.T) {
	a, b := startFake(t), startFake(t)
	// Each node claims the other is leader, forever.
	a.setScript(notLeader("b:7000", b.addr))
	b.setScript(notLeader("a:7000", a.addr))

	opts := fastOpts()
	opts.MaxAttempts = 4
	c := New(a.addr, opts)
	defer c.Close()

	resp, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"})
	if !errors.Is(err, ErrRetriesExhausted) {
		t.Fatalf("err = %v, want ErrRetriesExhausted", err)
	}
	if resp == nil || resp.Success || resp.Error != NotLeaderError {
		t.Fatalf("resp = %+v, want the last not-leader response", resp)
	}
	if got := a.count() + b.count(); got != 4 {
		t.Fatalf("total writes = %d, want MaxAttempts=4", got)
	}
}

func TestNoLeaderIsBoundedWithBackoff(t *testing.T) {
	n := startFake(t)
	n.setScript(notLeader("", ""))

	opts := Options{MaxAttempts: 3, Timeout: 5 * time.Second, InitialBackoff: 20 * time.Millisecond, MaxBackoff: time.Second}
	c := New(n.addr, opts)
	defer c.Close()

	start := time.Now()
	_, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrRetriesExhausted) {
		t.Fatalf("err = %v, want ErrRetriesExhausted", err)
	}
	if n.count() != 3 {
		t.Fatalf("writes = %d, want 3", n.count())
	}
	// Two backoffs between three attempts: 20ms + 40ms.
	if elapsed < 60*time.Millisecond {
		t.Fatalf("elapsed %v, want >= 60ms of backoff", elapsed)
	}
}

func TestTimeBudgetStopsRetries(t *testing.T) {
	n := startFake(t)
	n.setScript(notLeader("", ""))

	opts := Options{MaxAttempts: 1000, Timeout: 200 * time.Millisecond, InitialBackoff: 50 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}
	c := New(n.addr, opts)
	defer c.Close()

	start := time.Now()
	_, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrRetriesExhausted) {
		t.Fatalf("err = %v, want ErrRetriesExhausted", err)
	}
	if elapsed > time.Second {
		t.Fatalf("took %v, want about the 200ms budget", elapsed)
	}
	if got := n.count(); got < 2 || got > 6 {
		t.Fatalf("writes = %d, want a handful within 200ms at 50ms backoff", got)
	}
}

func TestCallerContextBoundsRetries(t *testing.T) {
	n := startFake(t)
	n.setScript(notLeader("", ""))

	c := New(n.addr, Options{MaxAttempts: 1000, Timeout: time.Minute, InitialBackoff: 20 * time.Millisecond})
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Delete(ctx, &pb.DeleteRequest{Key: "k"})
	if !errors.Is(err, ErrRetriesExhausted) {
		t.Fatalf("err = %v, want ErrRetriesExhausted", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("caller deadline not respected: %v", time.Since(start))
	}
}

func TestDatabaseErrorIsNotRetried(t *testing.T) {
	n := startFake(t)
	n.setScript(func(int) (bool, string, string, string) { return false, "disk full", "", "" })

	c := New(n.addr, fastOpts())
	defer c.Close()

	resp, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"})
	if err != nil {
		t.Fatalf("err = %v, want nil (failure reported in the response)", err)
	}
	if resp.Success || resp.Error != "disk full" || n.count() != 1 {
		t.Fatalf("resp = %+v after %d writes; want one unretried failure", resp, n.count())
	}
}

func TestUnreachableHintFallsBackToSeed(t *testing.T) {
	leader, follower := startFake(t), startFake(t)
	leader.setScript(leaderOK)

	// An address nothing listens on: a former leader that has gone away.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := lis.Addr().String()
	lis.Close()

	follower.setScript(func(n int) (bool, string, string, string) {
		if n == 1 {
			return false, NotLeaderError, "old:7000", dead
		}
		return false, NotLeaderError, "new:7000", leader.addr
	})

	c := New(follower.addr, fastOpts())
	defer c.Close()
	resp, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"})
	if err != nil || !resp.Success {
		t.Fatalf("Put = %+v, %v; want success via seed then new leader", resp, err)
	}
	if follower.count() != 2 || leader.count() != 1 {
		t.Fatalf("writes follower=%d leader=%d; want 2 and 1", follower.count(), leader.count())
	}
}

func TestStandaloneServerSuccess(t *testing.T) {
	n := startFake(t)
	n.setScript(leaderOK)
	c := New(n.addr, Options{})
	defer c.Close()
	if resp, err := c.Put(context.Background(), &pb.PutRequest{Key: "k"}); err != nil || !resp.Success {
		t.Fatalf("Put = %+v, %v", resp, err)
	}
	if n.count() != 1 {
		t.Fatalf("writes = %d, want 1", n.count())
	}
}
