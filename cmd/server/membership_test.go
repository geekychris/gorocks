package main

import (
	"context"
	"testing"

	pb "rocksdb-service/api/proto"
)

func TestServer_ClusterMembershipRPCs(t *testing.T) {
	ctx := context.Background()

	t.Run("clustering disabled", func(t *testing.T) {
		s := &server{}
		add, err := s.AddClusterMember(ctx, &pb.AddClusterMemberRequest{NodeId: "x", RaftAddress: "y"})
		if err != nil || add.Success || add.Error != "clustering is not enabled" {
			t.Fatalf("add = %+v, %v", add, err)
		}
		rm, err := s.RemoveClusterMember(ctx, &pb.RemoveClusterMemberRequest{NodeId: "x"})
		if err != nil || rm.Success || rm.Error != "clustering is not enabled" {
			t.Fatalf("remove = %+v, %v", rm, err)
		}
	})

	nodes := startCluster(t, 3, true)
	leader := waitForLeader(t, nodes)
	f := follower(nodes, leader)

	t.Run("follower returns not leader with hints", func(t *testing.T) {
		add, err := f.srv.AddClusterMember(ctx, &pb.AddClusterMemberRequest{NodeId: "node9", RaftAddress: "127.0.0.1:1"})
		if err != nil || add.Success || add.Error != notLeaderError {
			t.Fatalf("add = %+v, %v", add, err)
		}
		if add.LeaderHint != leader.raftAddr || add.LeaderGrpcAddress != leader.grpcAddr {
			t.Fatalf("hints = %q/%q, want %q/%q", add.LeaderHint, add.LeaderGrpcAddress, leader.raftAddr, leader.grpcAddr)
		}
		rm, err := f.srv.RemoveClusterMember(ctx, &pb.RemoveClusterMemberRequest{NodeId: leader.id})
		if err != nil || rm.Success || rm.Error != notLeaderError || rm.LeaderHint == "" {
			t.Fatalf("remove = %+v, %v", rm, err)
		}
	})

	t.Run("leader validates input", func(t *testing.T) {
		add, _ := leader.srv.AddClusterMember(ctx, &pb.AddClusterMemberRequest{NodeId: "", RaftAddress: "a"})
		if add.Success || add.Error == "" {
			t.Fatalf("add with empty id = %+v", add)
		}
		rm, _ := leader.srv.RemoveClusterMember(ctx, &pb.RemoveClusterMemberRequest{})
		if rm.Success || rm.Error == "" {
			t.Fatalf("remove with empty id = %+v", rm)
		}
	})

	t.Run("leader removes a follower", func(t *testing.T) {
		rm, err := leader.srv.RemoveClusterMember(ctx, &pb.RemoveClusterMemberRequest{NodeId: f.id})
		if err != nil || !rm.Success {
			t.Fatalf("remove = %+v, %v", rm, err)
		}
		if len(rm.Peers) != 2 {
			t.Fatalf("peers = %v, want 2 entries", rm.Peers)
		}
	})
}
