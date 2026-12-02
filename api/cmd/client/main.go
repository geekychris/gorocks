package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"strings"
	"time"

	"rocksdb-service/api/client"
	pb "rocksdb-service/api/proto"
)

func main() {
	var (
		serverAddr = flag.String("server", "localhost:50051", "The server address in the format of host:port")
		dbName     = flag.String("db", "default", "Database name to use")
		operation  = flag.String("op", "", "Operation to perform: put, get, delete, or prefix")
		key        = flag.String("key", "", "Key to operate on")
		value      = flag.String("value", "", "Value to put (only used with put operation)")
		prefix     = flag.String("prefix", "", "Key prefix to search for (only used with prefix operation)")

		maxAttempts  = flag.Int("max-attempts", 5, "Maximum requests per put/delete, following the leader's address when a non-leader node rejects the write")
		retryTimeout = flag.Duration("retry-timeout", 10*time.Second, "Overall time budget for a put/delete, including retries against the leader")
		leaderMap    = flag.String("leader-map", "", "Comma-separated raft=grpc address pairs (e.g. 10.0.0.2:7000=10.0.0.2:50051), used to follow a leader_hint when the server returns no leader_grpc_address (servers started without --grpc-peers)")
	)
	flag.Parse()

	if *operation == "" {
		log.Fatal("Operation is required")
	}

	if (*operation == "put" || *operation == "get" || *operation == "delete") && *key == "" {
		log.Fatal("Key is required for put, get, and delete operations")
	}

	if *operation == "prefix" && *prefix == "" {
		log.Fatal("Prefix is required for prefix operation")
	}

	if *operation == "put" && *value == "" {
		log.Fatal("Value is required for put operation")
	}

	resolve, err := parseLeaderMap(*leaderMap)
	if err != nil {
		log.Fatalf("Invalid -leader-map: %v", err)
	}

	c := client.New(*serverAddr, client.Options{
		MaxAttempts:   *maxAttempts,
		Timeout:       *retryTimeout,
		ResolveLeader: resolve,
	})
	defer c.Close()

	rpc, err := c.RPC("")
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *retryTimeout+time.Second)
	defer cancel()

	switch *operation {
	case "put":
		resp, err := c.Put(ctx, &pb.PutRequest{
			DatabaseName: *dbName,
			Key:          *key,
			Value:        []byte(*value),
		})
		if err != nil {
			log.Fatalf("Put failed: %v", err)
		}
		if !resp.Success {
			log.Fatalf("Put failed: %s", resp.Error)
		}
		fmt.Printf("Put successful (via %s)\n", c.Leader())

	case "get":
		resp, err := rpc.Get(ctx, &pb.GetRequest{
			DatabaseName: *dbName,
			Key:          *key,
		})
		if err != nil {
			log.Fatalf("Get failed: %v", err)
		}
		if !resp.Found {
			fmt.Println("Key not found")
			return
		}
		fmt.Printf("Value: %s\n", string(resp.Value))

	case "delete":
		resp, err := c.Delete(ctx, &pb.DeleteRequest{
			DatabaseName: *dbName,
			Key:          *key,
		})
		if err != nil {
			log.Fatalf("Delete failed: %v", err)
		}
		if !resp.Success {
			log.Fatalf("Delete failed: %s", resp.Error)
		}
		fmt.Printf("Delete successful (via %s)\n", c.Leader())

	case "prefix":
		stream, err := rpc.StreamGet(ctx, &pb.StreamGetRequest{
			DatabaseName: *dbName,
			Query: &pb.StreamGetRequest_Prefix{
				Prefix: *prefix,
			},
		})
		if err != nil {
			log.Fatalf("StreamGet failed: %v", err)
		}

		count := 0
		fmt.Println("Keys with prefix:", *prefix)
		for {
			resp, err := stream.Recv()
			if err != nil {
				// End of stream
				break
			}
			if resp.Error != "" {
				fmt.Printf("Error for key %s: %s\n", resp.Key, resp.Error)
				continue
			}
			fmt.Printf("Key: %s, Value: %s\n", resp.Key, string(resp.Value))
			count++
		}
		fmt.Printf("Found %d key-value pairs with prefix: %s\n", count, *prefix)

	default:
		log.Fatalf("Unknown operation: %s", *operation)
	}
}

// parseLeaderMap parses -leader-map's raft=grpc pairs into a
// client.Options.ResolveLeader function, or nil if s is empty.
func parseLeaderMap(s string) (func(string) string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	m := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		raftAddr, grpcAddr, ok := strings.Cut(part, "=")
		raftAddr, grpcAddr = strings.TrimSpace(raftAddr), strings.TrimSpace(grpcAddr)
		if !ok || raftAddr == "" || grpcAddr == "" {
			return nil, fmt.Errorf("invalid pair %q: want raft-host:port=grpc-host:port", part)
		}
		m[raftAddr] = grpcAddr
	}
	return func(raftAddr string) string { return m[raftAddr] }, nil
}
