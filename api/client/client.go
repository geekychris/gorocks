// Package client is a small gorocks client that follows Raft leader
// redirects on writes.
//
// A clustered gorocks server rejects Put/Delete on a non-leader node with
// success=false, error "not leader", leader_hint (the leader's Raft
// --raft-bind address) and, when the server was started with --grpc-peers,
// leader_grpc_address (the leader's gRPC address). Client.Put and
// Client.Delete retry such a write against the hinted leader, with bounded
// attempts, backoff and an overall time budget, so a caller can send writes
// to any node of the cluster.
//
// Put and Delete are idempotent, so retrying one whose earlier attempt may
// in fact have committed (for example an apply that timed out on a leader
// that then stepped down) is safe.
package client

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	pb "rocksdb-service/api/proto"
)

// NotLeaderError is the Error text a clustered server returns for a write
// sent to a node that is not the leader.
const NotLeaderError = "not leader"

// ErrRetriesExhausted is returned (wrapped) when a write could not reach the
// leader within Options.MaxAttempts or Options.Timeout — for example because
// the hint kept pointing at a node that is no longer leader, or the cluster
// has no leader.
var ErrRetriesExhausted = errors.New("gorocks client: no leader accepted the write")

// Options bound and configure leader-following retries. Zero values select
// the defaults noted on each field.
type Options struct {
	// MaxAttempts is the total number of requests one Put/Delete may send,
	// including the first. Default 5.
	MaxAttempts int

	// Timeout is the overall time budget for one Put/Delete, across all
	// attempts and backoff. The caller's context deadline applies too, if
	// sooner. Default 10s.
	Timeout time.Duration

	// InitialBackoff is the wait before retrying when there is no new
	// leader to try (no hint yet, or the hint was already tried). It
	// doubles on each such retry, up to MaxBackoff. A redirect to a node
	// not yet tried in this call is sent immediately. Default 100ms.
	InitialBackoff time.Duration

	// MaxBackoff caps the backoff. Default 1s.
	MaxBackoff time.Duration

	// ResolveLeader maps a leader_hint (Raft address) to a gRPC address. It
	// is consulted only when a response carries no leader_grpc_address
	// (servers started without --grpc-peers, or older servers). Returning
	// "" means unknown. Nil means such hints cannot be followed.
	ResolveLeader func(raftAddr string) string

	// DialOptions are passed to grpc.NewClient for every address. Default
	// is plaintext (insecure) credentials, matching the server.
	DialOptions []grpc.DialOption
}

func (o Options) withDefaults() Options {
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 5
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.InitialBackoff <= 0 {
		o.InitialBackoff = 100 * time.Millisecond
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = time.Second
	}
	if o.MaxBackoff < o.InitialBackoff {
		o.MaxBackoff = o.InitialBackoff
	}
	if len(o.DialOptions) == 0 {
		o.DialOptions = []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	}
	return o
}

// Client sends requests to a gorocks server, following leader redirects on
// writes. It is safe for concurrent use.
type Client struct {
	seed string
	opts Options

	mu     sync.Mutex
	conns  map[string]*grpc.ClientConn
	leader string // last address that accepted a write; "" = use seed
}

// New returns a Client whose requests go to addr (any node of the cluster,
// or a standalone server) until a write is redirected to the leader.
// Connections are created lazily.
func New(addr string, opts Options) *Client {
	return &Client{seed: addr, opts: opts.withDefaults(), conns: map[string]*grpc.ClientConn{}}
}

// Close closes every connection the Client opened.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for addr, conn := range c.conns {
		errs = append(errs, conn.Close())
		delete(c.conns, addr)
	}
	return errors.Join(errs...)
}

// RPC returns a raw service client for addr ("" = the seed address), for
// reads and other calls that need no leader handling.
func (c *Client) RPC(addr string) (pb.RocksDBServiceClient, error) {
	if addr == "" {
		addr = c.seed
	}
	conn, err := c.conn(addr)
	if err != nil {
		return nil, err
	}
	return pb.NewRocksDBServiceClient(conn), nil
}

// Leader returns the address that last accepted a write, or the seed
// address if none has yet.
func (c *Client) Leader() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leader != "" {
		return c.leader
	}
	return c.seed
}

func (c *Client) conn(addr string) (*grpc.ClientConn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.conns[addr]; ok {
		return conn, nil
	}
	conn, err := grpc.NewClient(addr, c.opts.DialOptions...)
	if err != nil {
		return nil, fmt.Errorf("gorocks client: dial %s: %w", addr, err)
	}
	c.conns[addr] = conn
	return conn, nil
}

func (c *Client) setLeader(addr string) {
	c.mu.Lock()
	c.leader = addr
	c.mu.Unlock()
}

// Put stores a key-value pair, retrying against the leader if the node it
// reaches is not the leader. A response with Success=false that is not a
// leadership rejection (a database error) is returned as is, with a nil
// error. When retries run out, the last response (if any) is returned with
// an error wrapping ErrRetriesExhausted.
func (c *Client) Put(ctx context.Context, req *pb.PutRequest) (*pb.PutResponse, error) {
	return do(ctx, c, func(ctx context.Context, rpc pb.RocksDBServiceClient) (*pb.PutResponse, writeResult, error) {
		resp, err := rpc.Put(ctx, req)
		if err != nil {
			return nil, writeResult{}, err
		}
		return resp, writeResult{resp.Success, resp.Error, resp.LeaderHint, resp.LeaderGrpcAddress}, nil
	})
}

// Delete removes a key, with the same leader-following behaviour as Put.
func (c *Client) Delete(ctx context.Context, req *pb.DeleteRequest) (*pb.DeleteResponse, error) {
	return do(ctx, c, func(ctx context.Context, rpc pb.RocksDBServiceClient) (*pb.DeleteResponse, writeResult, error) {
		resp, err := rpc.Delete(ctx, req)
		if err != nil {
			return nil, writeResult{}, err
		}
		return resp, writeResult{resp.Success, resp.Error, resp.LeaderHint, resp.LeaderGrpcAddress}, nil
	})
}

// writeResult is the part of a Put/Delete response the retry loop reads.
type writeResult struct {
	success    bool
	errText    string
	leaderHint string
	leaderGRPC string
}

// leadershipRejection reports whether a failed write was refused because of
// leadership (not leader, or lost leadership while committing) rather than
// a database error. Servers set leader hints only in the former case.
func (r writeResult) leadershipRejection() bool {
	return !r.success && (r.errText == NotLeaderError || r.leaderHint != "" || r.leaderGRPC != "")
}

func do[R any](ctx context.Context, c *Client, call func(context.Context, pb.RocksDBServiceClient) (R, writeResult, error)) (R, error) {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()

	var (
		last    R
		lastErr error
		target  = c.Leader()
		tried   = map[string]bool{}
		backoff = c.opts.InitialBackoff
	)

	for attempt := 1; ; attempt++ {
		tried[target] = true

		next, resp, res, err := sendOnce(ctx, c, target, call)
		switch {
		case err == nil && !res.leadershipRejection():
			if res.success {
				c.setLeader(target)
			}
			return resp, nil
		case err == nil:
			last, lastErr = resp, fmt.Errorf("%s at %s (leader_hint=%q, leader_grpc_address=%q)", res.errText, target, res.leaderHint, res.leaderGRPC)
		case retryableRPCError(err):
			lastErr = err
			// The node we tried may be a former leader that is down; go
			// back to the seed, which can tell us who leads now.
			next = c.seed
		case ctx.Err() != nil:
			return last, fmt.Errorf("%w after %d attempts (%v): %v", ErrRetriesExhausted, attempt, ctx.Err(), err)
		default:
			return last, err
		}

		if attempt >= c.opts.MaxAttempts {
			return last, fmt.Errorf("%w after %d attempts: %v", ErrRetriesExhausted, attempt, lastErr)
		}

		// Follow a hint to a node not yet tried right away; otherwise
		// (no hint, or a stale one we already followed) wait first.
		if next == "" || tried[next] {
			if err := sleep(ctx, backoff); err != nil {
				return last, fmt.Errorf("%w after %d attempts (%v): %v", ErrRetriesExhausted, attempt, err, lastErr)
			}
			backoff = min(2*backoff, c.opts.MaxBackoff)
			if next == "" {
				next = target
			}
		}
		target = next
	}
}

// sendOnce sends one write to target and returns where to try next: the
// leader's gRPC address from the response, or ResolveLeader's mapping of
// its Raft hint, or "" if unknown.
func sendOnce[R any](ctx context.Context, c *Client, target string, call func(context.Context, pb.RocksDBServiceClient) (R, writeResult, error)) (string, R, writeResult, error) {
	var zero R
	rpc, err := c.RPC(target)
	if err != nil {
		return "", zero, writeResult{}, err
	}
	resp, res, err := call(ctx, rpc)
	if err != nil {
		return "", zero, writeResult{}, err
	}
	next := res.leaderGRPC
	if next == "" && res.leaderHint != "" && c.opts.ResolveLeader != nil {
		next = c.opts.ResolveLeader(res.leaderHint)
	}
	return next, resp, res, nil
}

func retryableRPCError(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable:
		return true
	default:
		return false
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
