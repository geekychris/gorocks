package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"rocksdb-service/api/client"
	pb "rocksdb-service/api/proto"
	"rocksdb-service/internal/cluster"
	"rocksdb-service/internal/db"
)

// testNode is one in-process gorocks server: real RocksDB, real Raft TCP
// transport and a real gRPC listener, the same pieces main wires together.
type testNode struct {
	id       string
	raftAddr string
	grpcAddr string
	node     *cluster.Node
	srv      *server
}

// freeAddr returns a localhost address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// startCluster starts an n-node cluster, every node started with the same
// --raft-peers/--grpc-peers and --raft-bootstrap, as the README describes.
func startCluster(t *testing.T, n int, withGRPCPeers bool) []*testNode {
	t.Helper()

	nodes := make([]*testNode, n)
	var peers []cluster.PeerConfig
	grpcPeers := map[string]string{}
	listeners := make([]net.Listener, n)
	for i := range nodes {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[i] = lis
		nodes[i] = &testNode{id: fmt.Sprintf("node%d", i+1), raftAddr: freeAddr(t), grpcAddr: lis.Addr().String()}
		peers = append(peers, cluster.PeerConfig{ID: nodes[i].id, Address: nodes[i].raftAddr})
		grpcPeers[nodes[i].id] = nodes[i].grpcAddr
	}
	if !withGRPCPeers {
		grpcPeers = nil
	}

	for i, tn := range nodes {
		dir := t.TempDir()
		dbm := db.NewDBManager(dir)
		node, err := cluster.New(cluster.Config{
			NodeID:             tn.id,
			BindAddr:           tn.raftAddr,
			DataDir:            dir + "/_raft",
			Peers:              peers,
			Bootstrap:          true,
			HeartbeatTimeout:   200 * time.Millisecond,
			ElectionTimeout:    300 * time.Millisecond,
			LeaderLeaseTimeout: 150 * time.Millisecond,
		}, db.NewRaftStore(dbm))
		if err != nil {
			t.Fatalf("start %s: %v", tn.id, err)
		}
		tn.node = node
		tn.srv = &server{dbManager: dbm, node: node, grpcPeers: grpcPeers}

		gs := grpc.NewServer()
		pb.RegisterRocksDBServiceServer(gs, tn.srv)
		go gs.Serve(listeners[i])

		t.Cleanup(func() {
			gs.Stop()
			node.Shutdown()
			dbm.Close()
		})
	}
	return nodes
}

// waitForLeader waits until every node agrees on one leader and returns it.
func waitForLeader(t *testing.T, nodes []*testNode) *testNode {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var leader *testNode
		agreed := true
		for _, tn := range nodes {
			if tn.node.IsLeader() {
				leader = tn
			}
		}
		if leader != nil {
			for _, tn := range nodes {
				if addr, _ := tn.node.Leader(); addr != leader.raftAddr {
					agreed = false
				}
			}
			if agreed {
				return leader
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no leader elected within 10s")
	return nil
}

func follower(nodes []*testNode, leader *testNode) *testNode {
	for _, tn := range nodes {
		if tn != leader {
			return tn
		}
	}
	return nil
}

// waitForValue polls a node's local Get until key has want (or, with want
// nil, is absent).
func waitForValue(t *testing.T, tn *testNode, key string, want []byte) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := tn.srv.Get(context.Background(), &pb.GetRequest{DatabaseName: "default", Key: key})
		if err != nil {
			t.Fatal(err)
		}
		if (want == nil && !resp.Found) || (want != nil && resp.Found && string(resp.Value) == string(want)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: key %q = (%q, found=%v), want %q", tn.id, key, resp.Value, resp.Found, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNonLeaderReportsLeaderGRPCAddress(t *testing.T) {
	nodes := startCluster(t, 3, true)
	leader := waitForLeader(t, nodes)
	f := follower(nodes, leader)

	resp, err := f.srv.Put(context.Background(), &pb.PutRequest{DatabaseName: "default", Key: "k", Value: []byte("v")})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Success || resp.Error != notLeaderError {
		t.Fatalf("Put on follower = %+v, want not leader", resp)
	}
	if resp.LeaderHint != leader.raftAddr || resp.LeaderGrpcAddress != leader.grpcAddr {
		t.Fatalf("hints = (%q, %q), want (%q, %q)", resp.LeaderHint, resp.LeaderGrpcAddress, leader.raftAddr, leader.grpcAddr)
	}

	st, err := f.srv.ClusterStatus(context.Background(), &pb.ClusterStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if st.LeaderGrpcAddress != leader.grpcAddr {
		t.Fatalf("ClusterStatus.LeaderGrpcAddress = %q, want %q", st.LeaderGrpcAddress, leader.grpcAddr)
	}
}

func TestClientWriteToFollowerIsRedirectedToLeader(t *testing.T) {
	nodes := startCluster(t, 3, true)
	leader := waitForLeader(t, nodes)
	f := follower(nodes, leader)

	c := client.New(f.grpcAddr, client.Options{})
	defer c.Close()
	ctx := context.Background()

	put, err := c.Put(ctx, &pb.PutRequest{DatabaseName: "default", Key: "greeting", Value: []byte("hello")})
	if err != nil || !put.Success {
		t.Fatalf("Put via follower = %+v, %v; want success", put, err)
	}
	if c.Leader() != leader.grpcAddr {
		t.Fatalf("client leader = %q, want %q", c.Leader(), leader.grpcAddr)
	}
	// Replicated: readable from every node, including the follower we hit.
	for _, tn := range nodes {
		waitForValue(t, tn, "greeting", []byte("hello"))
	}

	// A fresh client, pointed at the follower again, deletes the key.
	c2 := client.New(f.grpcAddr, client.Options{})
	defer c2.Close()
	del, err := c2.Delete(ctx, &pb.DeleteRequest{DatabaseName: "default", Key: "greeting"})
	if err != nil || !del.Success {
		t.Fatalf("Delete via follower = %+v, %v; want success", del, err)
	}
	for _, tn := range nodes {
		waitForValue(t, tn, "greeting", nil)
	}
}

// Servers started without --grpc-peers only send the Raft hint; a client
// given a raft->grpc mapping can still follow it.
func TestClientFollowsRaftHintWithResolver(t *testing.T) {
	nodes := startCluster(t, 3, false)
	leader := waitForLeader(t, nodes)
	f := follower(nodes, leader)

	byRaft := map[string]string{}
	for _, tn := range nodes {
		byRaft[tn.raftAddr] = tn.grpcAddr
	}
	c := client.New(f.grpcAddr, client.Options{ResolveLeader: func(r string) string { return byRaft[r] }})
	defer c.Close()

	put, err := c.Put(context.Background(), &pb.PutRequest{DatabaseName: "default", Key: "k", Value: []byte("v")})
	if err != nil || !put.Success {
		t.Fatalf("Put = %+v, %v; want success", put, err)
	}
	waitForValue(t, f, "k", []byte("v"))

	// Without a resolver, the bare Raft hint cannot be followed: the client
	// gives up after its bounded attempts instead of looping.
	c2 := client.New(f.grpcAddr, client.Options{MaxAttempts: 3, InitialBackoff: time.Millisecond})
	defer c2.Close()
	_, err = c2.Put(context.Background(), &pb.PutRequest{DatabaseName: "default", Key: "k", Value: []byte("v")})
	if !errors.Is(err, client.ErrRetriesExhausted) {
		t.Fatalf("err = %v, want ErrRetriesExhausted", err)
	}
}

// With a majority of the cluster down there is no leader; a write through
// the client fails within its budget rather than retrying forever.
func TestClientGivesUpWhenClusterHasNoLeader(t *testing.T) {
	nodes := startCluster(t, 3, true)
	leader := waitForLeader(t, nodes)
	f := follower(nodes, leader)
	for _, tn := range nodes {
		if tn != f {
			tn.node.Shutdown()
		}
	}

	c := client.New(f.grpcAddr, client.Options{MaxAttempts: 100, Timeout: 2 * time.Second, InitialBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond})
	defer c.Close()
	start := time.Now()
	_, err := c.Put(context.Background(), &pb.PutRequest{DatabaseName: "default", Key: "k", Value: []byte("v")})
	if !errors.Is(err, client.ErrRetriesExhausted) {
		t.Fatalf("err = %v, want ErrRetriesExhausted", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("gave up after %v, want about the 2s budget", d)
	}
}

func TestParseGRPCPeers(t *testing.T) {
	m, err := parseGRPCPeers(" n1=10.0.0.1:50051, n2=10.0.0.2:50051 ,")
	if err != nil || len(m) != 2 || m["n1"] != "10.0.0.1:50051" || m["n2"] != "10.0.0.2:50051" {
		t.Fatalf("parseGRPCPeers = %v, %v", m, err)
	}
	for _, bad := range []string{"", "n1", "n1=", "n1=a:1,n1=b:2"} {
		if _, err := parseGRPCPeers(bad); err == nil {
			t.Errorf("parseGRPCPeers(%q) succeeded, want error", bad)
		}
	}
}
