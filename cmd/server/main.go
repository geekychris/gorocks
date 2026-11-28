package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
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
	"rocksdb-service/internal/db"
	"rocksdb-service/internal/health"
)

type server struct {
	pb.UnimplementedRocksDBServiceServer
	dbManager *db.DBManager
}

func (s *server) Put(ctx context.Context, req *pb.PutRequest) (*pb.PutResponse, error) {
	database, err := s.dbManager.GetDB(req.DatabaseName)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
	}

	err = database.Put(req.Key, req.Value)
	if err != nil {
		return &pb.PutResponse{Success: false, Error: err.Error()}, nil
	}
	return &pb.PutResponse{Success: true}, nil
}

func (s *server) Get(ctx context.Context, req *pb.GetRequest) (*pb.GetResponse, error) {
	database, err := s.dbManager.GetDB(req.DatabaseName)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
	}

	value, exists, err := database.Get(req.Key)
	if err != nil {
		return &pb.GetResponse{Found: false, Error: err.Error()}, nil
	}
	return &pb.GetResponse{Value: value, Found: exists}, nil
}

func (s *server) Delete(ctx context.Context, req *pb.DeleteRequest) (*pb.DeleteResponse, error) {
	database, err := s.dbManager.GetDB(req.DatabaseName)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
	}

	err = database.Delete(req.Key)
	if err != nil {
		return &pb.DeleteResponse{Success: false, Error: err.Error()}, nil
	}
	return &pb.DeleteResponse{Success: true}, nil
}

func (s *server) StreamGet(req *pb.StreamGetRequest, stream pb.RocksDBService_StreamGetServer) error {
	database, err := s.dbManager.GetDB(req.DatabaseName)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "failed to get database: %v", err)
	}

	var ch chan db.KeyValuePair

	switch query := req.Query.(type) {
	case *pb.StreamGetRequest_Prefix:
		ch = database.GetByPrefix(query.Prefix)
	case *pb.StreamGetRequest_Keys:
		ch = database.GetMultiple(query.Keys.Keys)
	default:
		return fmt.Errorf("invalid query type")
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
	)
	flag.Parse()

	names := splitNames(*dbNames)

	// Initialize DBManager
	dbManager := db.NewDBManager(*dbPath)
	defer dbManager.Close()

	for name, err := range dbManager.OpenAll(names) {
		log.Printf("Failed to open database %q: %v", name, err)
	}

	// Initialize gRPC server
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	s := grpc.NewServer()
	pb.RegisterRocksDBServiceServer(s, &server{dbManager: dbManager})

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
