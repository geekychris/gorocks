package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpchealth "google.golang.org/grpc/health"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	pb "rocksdb-service/api/proto"
	"rocksdb-service/internal/cluster"
	"rocksdb-service/internal/db"
	"rocksdb-service/internal/health"
)

// applyTimeout bounds how long a Put/Delete waits for its Raft log entry to
// commit when clustering is enabled.
const applyTimeout = 5 * time.Second

type server struct {
	pb.UnimplementedRocksDBServiceServer
	dbManager *db.DBManager

	// node is nil unless the server was started with --raft-peers, in which
	// case Put/Delete require leadership and go through Raft instead of
	// calling dbManager directly.
	node *cluster.Node

	// grpcPeers maps each cluster node's Raft server ID to its gRPC
	// host:port, from --grpc-peers. It lets a non-leader tell a client
	// where to retry a write (leader_grpc_address), since leader_hint is
	// the leader's Raft address. Nil when --grpc-peers is not set.
	grpcPeers map[string]string
}

// leaderHints returns the current leader's Raft address and, when
// --grpc-peers names it, its gRPC address. Either may be "" (no known
// leader, or no gRPC address configured for it).
func (s *server) leaderHints() (raftAddr, grpcAddr string) {
	raftAddr, id := s.node.Leader()
	if id != "" {
		grpcAddr = s.grpcPeers[id]
	}
	return raftAddr, grpcAddr
}

// notLeaderError is the Error text of a Put/Delete rejected because this
// node is not the cluster leader. Clients match on it to retry elsewhere.
const notLeaderError = "not leader"

func (s *server) Put(ctx context.Context, req *pb.PutRequest) (*pb.PutResponse, error) {
	if s.node == nil {
		if err := s.dbManager.Put(req.DatabaseName, req.Key, req.Value); err != nil {
			var openErr *db.DBOpenError
			if errors.As(err, &openErr) {
				return nil, status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
			}
			return &pb.PutResponse{Success: false, Error: err.Error()}, nil
		}
		return &pb.PutResponse{Success: true}, nil
	}

	if !s.node.IsLeader() {
		hint, grpcAddr := s.leaderHints()
		return &pb.PutResponse{Success: false, Error: notLeaderError, LeaderHint: hint, LeaderGrpcAddress: grpcAddr}, nil
	}

	cmd := cluster.Command{Op: cluster.OpPut, DatabaseName: req.DatabaseName, Key: req.Key, Value: req.Value}
	if err := s.node.Apply(cmd, applyTimeout); err != nil {
		hint, grpcAddr := s.leaderHints()
		return &pb.PutResponse{Success: false, Error: err.Error(), LeaderHint: hint, LeaderGrpcAddress: grpcAddr}, nil
	}
	return &pb.PutResponse{Success: true}, nil
}

func (s *server) Get(ctx context.Context, req *pb.GetRequest) (*pb.GetResponse, error) {
	value, exists, err := s.dbManager.Get(req.DatabaseName, req.Key)
	if err != nil {
		var openErr *db.DBOpenError
		if errors.As(err, &openErr) {
			return nil, status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
		}
		return &pb.GetResponse{Found: false, Error: err.Error()}, nil
	}
	return &pb.GetResponse{Value: value, Found: exists}, nil
}

func (s *server) Delete(ctx context.Context, req *pb.DeleteRequest) (*pb.DeleteResponse, error) {
	if s.node == nil {
		if err := s.dbManager.Delete(req.DatabaseName, req.Key); err != nil {
			var openErr *db.DBOpenError
			if errors.As(err, &openErr) {
				return nil, status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
			}
			return &pb.DeleteResponse{Success: false, Error: err.Error()}, nil
		}
		return &pb.DeleteResponse{Success: true}, nil
	}

	if !s.node.IsLeader() {
		hint, grpcAddr := s.leaderHints()
		return &pb.DeleteResponse{Success: false, Error: notLeaderError, LeaderHint: hint, LeaderGrpcAddress: grpcAddr}, nil
	}

	cmd := cluster.Command{Op: cluster.OpDelete, DatabaseName: req.DatabaseName, Key: req.Key}
	if err := s.node.Apply(cmd, applyTimeout); err != nil {
		hint, grpcAddr := s.leaderHints()
		return &pb.DeleteResponse{Success: false, Error: err.Error(), LeaderHint: hint, LeaderGrpcAddress: grpcAddr}, nil
	}
	return &pb.DeleteResponse{Success: true}, nil
}

// ClusterStatus reports this node's Raft cluster role and membership. A
// server started without --raft-peers reports ClusterEnabled=false and
// leaves every other field zero-valued.
func (s *server) ClusterStatus(ctx context.Context, req *pb.ClusterStatusRequest) (*pb.ClusterStatusResponse, error) {
	if s.node == nil {
		return &pb.ClusterStatusResponse{ClusterEnabled: false}, nil
	}

	st := s.node.Status()
	return &pb.ClusterStatusResponse{
		ClusterEnabled:    true,
		NodeId:            st.NodeID,
		State:             st.State,
		LeaderId:          st.LeaderID,
		LeaderAddress:     st.LeaderAddress,
		Peers:             st.Peers,
		Term:              st.Term,
		LastAppliedIndex:  st.LastAppliedIndex,
		LeaderGrpcAddress: s.grpcPeers[st.LeaderID],
	}, nil
}

// membershipTimeout bounds how long an AddClusterMember/RemoveClusterMember
// waits for the Raft configuration change to commit.
const membershipTimeout = 10 * time.Second

// membershipResult fills the fields shared by the Add/Remove responses.
// err is the outcome of the node call (nil on success); non-leaders and
// failures carry leader hints so callers can retry against the leader.
func (s *server) membershipResult(err error) (success bool, errMsg, hint, grpcAddr string, peers []string) {
	if err != nil {
		hint, grpcAddr = s.leaderHints()
		return false, err.Error(), hint, grpcAddr, nil
	}
	return true, "", "", "", s.node.Status().Peers
}

// membershipPrecheck returns a non-empty error message if the request
// cannot be handled by this node (clustering off, or not the leader).
func (s *server) membershipPrecheck() (errMsg, hint, grpcAddr string) {
	if s.node == nil {
		return "clustering is not enabled", "", ""
	}
	if !s.node.IsLeader() {
		hint, grpcAddr = s.leaderHints()
		return notLeaderError, hint, grpcAddr
	}
	return "", "", ""
}

// AddClusterMember adds a voting member to the live cluster. Like Put and
// Delete it must be sent to the leader; failures are reported in the
// response, not as gRPC errors.
func (s *server) AddClusterMember(ctx context.Context, req *pb.AddClusterMemberRequest) (*pb.AddClusterMemberResponse, error) {
	if msg, hint, grpcAddr := s.membershipPrecheck(); msg != "" {
		return &pb.AddClusterMemberResponse{Error: msg, LeaderHint: hint, LeaderGrpcAddress: grpcAddr}, nil
	}
	if req.NodeId == "" || req.RaftAddress == "" {
		return &pb.AddClusterMemberResponse{Error: "node_id and raft_address are required"}, nil
	}
	ok, msg, hint, grpcAddr, peers := s.membershipResult(s.node.AddVoter(req.NodeId, req.RaftAddress, membershipTimeout))
	return &pb.AddClusterMemberResponse{Success: ok, Error: msg, LeaderHint: hint, LeaderGrpcAddress: grpcAddr, Peers: peers}, nil
}

// RemoveClusterMember removes a member from the live cluster. Must be sent
// to the leader.
func (s *server) RemoveClusterMember(ctx context.Context, req *pb.RemoveClusterMemberRequest) (*pb.RemoveClusterMemberResponse, error) {
	if msg, hint, grpcAddr := s.membershipPrecheck(); msg != "" {
		return &pb.RemoveClusterMemberResponse{Error: msg, LeaderHint: hint, LeaderGrpcAddress: grpcAddr}, nil
	}
	if req.NodeId == "" {
		return &pb.RemoveClusterMemberResponse{Error: "node_id is required"}, nil
	}
	ok, msg, hint, grpcAddr, peers := s.membershipResult(s.node.RemoveServer(req.NodeId, membershipTimeout))
	return &pb.RemoveClusterMemberResponse{Success: ok, Error: msg, LeaderHint: hint, LeaderGrpcAddress: grpcAddr, Peers: peers}, nil
}

func (s *server) StreamGet(req *pb.StreamGetRequest, stream pb.RocksDBService_StreamGetServer) error {
	var ch chan db.KeyValuePair
	var err error

	switch query := req.Query.(type) {
	case *pb.StreamGetRequest_Prefix:
		ch, err = s.dbManager.GetByPrefix(stream.Context(), req.DatabaseName, query.Prefix)
	case *pb.StreamGetRequest_Keys:
		ch, err = s.dbManager.GetMultiple(stream.Context(), req.DatabaseName, query.Keys.Keys)
	default:
		return fmt.Errorf("invalid query type")
	}
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
	}

	for pair := range ch {
		if pair.Err != nil {
			return status.Errorf(codes.Internal, "stream error: %v", pair.Err)
		}

		err := stream.Send(&pb.StreamGetResponse{
			Key:   pair.Key,
			Value: pair.Value,
		})
		if err != nil {
			return status.Errorf(codes.Internal, "failed to send response: %v", err)
		}
	}

	return nil
}

func main() {
	var (
		port                = flag.Int("port", 50051, "The server port")
		dbPath              = flag.String("db-path", "/data/rocksdb", "Path to RocksDB data directory")
		dbNames             = flag.String("db-names", "default", "Comma-separated names of databases to open eagerly at startup and report health for")
		healthCheckInterval = flag.Duration("health-check-interval", 10*time.Second, "Interval at which configured databases are probed for health")
		raftNodeID          = flag.String("raft-node-id", "", "This node's unique Raft server ID. Required when --raft-peers is set")
		raftBind            = flag.String("raft-bind", "", "host:port this node's Raft transport listens on. Required when --raft-peers is set")
		raftDataDir         = flag.String("raft-data-dir", "", "Directory for Raft log/snapshot data. Defaults to <db-path>/_raft")
		raftPeers           = flag.String("raft-peers", "", "Comma-separated id=host:port list of the static initial cluster membership, including this node. Omit to run without clustering/leader election, exactly as before")
		raftBootstrap       = flag.Bool("raft-bootstrap", false, "Bootstrap a brand new cluster with --raft-peers as its initial configuration. Set on exactly one node per fresh cluster")
		grpcPeers           = flag.String("grpc-peers", "", "Comma-separated id=host:port list of every cluster node's gRPC address, keyed by --raft-node-id. Lets a non-leader return the leader's gRPC address (leader_grpc_address) so clients can retry writes there")
	)
	flag.Parse()

	names := splitNames(*dbNames)

	// Initialize DBManager
	dbManager := db.NewDBManager(*dbPath)
	defer dbManager.Close()

	for name, err := range dbManager.OpenAll(names) {
		log.Printf("Failed to open database %q: %v", name, err)
	}

	var node *cluster.Node
	var grpcPeerMap map[string]string
	if *raftPeers != "" {
		peers, err := parseRaftPeers(*raftPeers)
		if err != nil {
			log.Fatalf("Invalid --raft-peers: %v", err)
		}
		if *raftNodeID == "" {
			log.Fatalf("--raft-node-id is required when --raft-peers is set")
		}
		if *raftBind == "" {
			log.Fatalf("--raft-bind is required when --raft-peers is set")
		}

		if *grpcPeers != "" {
			grpcPeerMap, err = parseGRPCPeers(*grpcPeers)
			if err != nil {
				log.Fatalf("Invalid --grpc-peers: %v", err)
			}
			for _, p := range peers {
				if _, ok := grpcPeerMap[p.ID]; !ok {
					log.Printf("Warning: --grpc-peers has no entry for raft peer %q; clients cannot be redirected to it", p.ID)
				}
			}
		}

		dataDir := *raftDataDir
		if dataDir == "" {
			dataDir = filepath.Join(*dbPath, "_raft")
		}

		node, err = cluster.New(cluster.Config{
			NodeID:    *raftNodeID,
			BindAddr:  *raftBind,
			DataDir:   dataDir,
			Peers:     peers,
			Bootstrap: *raftBootstrap,
			LogOutput: os.Stderr,
		}, db.NewRaftStore(dbManager))
		if err != nil {
			log.Fatalf("Failed to start raft node: %v", err)
		}
		// Shut down the raft node (deferred last, so it runs first) before
		// dbManager.Close() tears down the RocksDB handles its FSM writes to.
		defer func() {
			if err := node.Shutdown(); err != nil {
				log.Printf("Error shutting down raft node: %v", err)
			}
		}()
	}

	// Initialize gRPC server
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	s := grpc.NewServer()
	pb.RegisterRocksDBServiceServer(s, &server{dbManager: dbManager, node: node, grpcPeers: grpcPeerMap})

	healthServer := grpchealth.NewServer()
	healthgrpc.RegisterHealthServer(s, healthServer)
	checker := health.NewChecker(dbManager, names, healthServer)
	checker.CheckOnce()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var checkerWG sync.WaitGroup
	checkerWG.Add(1)
	go func() {
		defer checkerWG.Done()
		checker.Run(ctx, *healthCheckInterval)
	}()

	// Handle graceful shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("Server listening at %v", lis.Addr())
		if err := s.Serve(lis); err != nil {
			log.Fatalf("Failed to serve: %v", err)
		}
	}()

	<-stop
	log.Println("Shutting down server...")
	cancel()
	// Wait for the health checker to finish any in-flight probe before
	// GracefulStop/dbManager.Close() tear down the RocksDB handles it reads.
	checkerWG.Wait()
	s.GracefulStop()
}

// parseRaftPeers parses a comma-separated id=host:port list of the static
// initial cluster membership, as passed via --raft-peers.
func parseRaftPeers(s string) ([]cluster.PeerConfig, error) {
	var peers []cluster.PeerConfig
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		id, addr, ok := strings.Cut(part, "=")
		id, addr = strings.TrimSpace(id), strings.TrimSpace(addr)
		if !ok || id == "" || addr == "" {
			return nil, fmt.Errorf("invalid peer %q: want id=host:port", part)
		}

		peers = append(peers, cluster.PeerConfig{ID: id, Address: addr})
	}

	if len(peers) == 0 {
		return nil, fmt.Errorf("no peers specified")
	}
	return peers, nil
}

// parseGRPCPeers parses --grpc-peers, a comma-separated id=host:port list
// of each cluster node's gRPC address, into a map keyed by node ID.
func parseGRPCPeers(s string) (map[string]string, error) {
	peers, err := parseRaftPeers(s)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(peers))
	for _, p := range peers {
		if _, dup := m[p.ID]; dup {
			return nil, fmt.Errorf("duplicate peer id %q", p.ID)
		}
		m[p.ID] = p.Address
	}
	return m, nil
}

// splitNames parses a comma-separated list of database names, trimming
// whitespace and dropping empty entries.
func splitNames(s string) []string {
	var names []string
	for _, part := range strings.Split(s, ",") {
		if name := strings.TrimSpace(part); name != "" {
			names = append(names, name)
		}
	}
	return names
}
