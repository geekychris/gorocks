<p align="center">
  <img src="assets/logo.png" alt="Gorocks logo" width="180">
</p>

# RocksDB gRPC Service

A gRPC service providing a robust interface to RocksDB, offering key-value storage operations with support for streaming queries.

## Features

- Basic operations:
  - Put: Store a key-value pair
  - Get: Retrieve a value by key
  - Delete: Remove a key-value pair
- Advanced operations:
  - StreamGet: Stream multiple key-value pairs using:
    - Prefix search (key*)
    - Multiple exact keys

## Prerequisites

- Go 1.24 or later
- RocksDB installed (via Homebrew on macOS)
- Protocol Buffers compiler

## Installation

### Install RocksDB (macOS)

```bash
brew install rocksdb
```

### Install Protocol Buffers compiler

```bash
brew install protobuf
```

### Install Go dependencies

```bash
go mod tidy
```

## Building

1. Generate Protocol Buffer code:
```bash
protoc --go_out=. --go_opt=paths=source_relative \
    --go-grpc_out=. --go-grpc_opt=paths=source_relative \
    api/proto/rocksdb.proto
```

2. Build the service:
```bash
CGO_CFLAGS="-I/opt/homebrew/Cellar/rocksdb/9.7.4/include" \
CGO_LDFLAGS="-L/opt/homebrew/lib -lrocksdb -lstdc++ -lm -lz -lbz2 -lsnappy -llz4 -lzstd" \
go build -o rocksdb-service ./cmd/server
```

Note: Adjust the RocksDB include path according to your installed version.

## Usage

Start the service:
```bash
./rocksdb-service [flags]
```

### Available Flags

- `--port`: The server port (default: 50051)
- `--db-path`: Path to RocksDB data directory (default: /data/rocksdb)
- `--db-names`: Comma-separated names of databases to open eagerly at startup and report health for (default: `default`)
- `--health-check-interval`: Interval at which configured databases are probed for health (default: 10s)
- `--raft-node-id`, `--raft-bind`, `--raft-data-dir`, `--raft-peers`, `--raft-bootstrap`: enable automated leader election and failover across a cluster of nodes — see [Clustering](#clustering--automated-leader-election) below. All are optional; omitting `--raft-peers` runs exactly as a single standalone node, as before.

## Clustering / automated leader election

By default gorocks runs as a single standalone node with no replication —
the behavior described above. Passing `--raft-peers` instead turns a set of
gorocks nodes into a single Raft-replicated cluster: every `Put`/`Delete` is
replicated via [hashicorp/raft](https://github.com/hashicorp/raft) to a
quorum before it is applied, and if the leader fails, the remaining nodes
automatically elect a new one — no operator-driven failover needed.

Key properties:

- **One leader for the whole node**, covering every database it hosts —
  not one leader per database. `Get`/`StreamGet` are unaffected and keep
  serving directly from local RocksDB on whichever node receives them
  (eventually consistent, exactly as in standalone mode).
- **Writes require the leader.** A `Put`/`Delete` sent to a non-leader node
  is rejected with `success=false`, `error="not leader"`, a `leader_hint`
  (the current leader's `--raft-bind` address) and, when the server was
  started with `--grpc-peers`, `leader_grpc_address` (the leader's gRPC
  address). The server does not forward the request; the client retries
  it against the leader — see [Following the leader on
  writes](#following-the-leader-on-writes).
- **Membership is set at bootstrap, and can change on a live cluster.**
  `--raft-peers` seeds the initial cluster; afterwards voters are added and
  removed with the `AddClusterMember` / `RemoveClusterMember` RPCs — see
  [Changing membership on a live cluster](#changing-membership-on-a-live-cluster).
- **No split-brain writes.** Raft's quorum requirement means a leader that
  is partitioned away from the majority cannot commit new writes — a stale
  former leader on the minority side of a partition rejects writes (either
  because it has already stepped down, or because the commit itself fails
  to reach a quorum) until the partition heals.

### Flags

- `--raft-node-id`: this node's unique, stable Raft server ID (required with `--raft-peers`)
- `--raft-bind`: `host:port` this node's Raft transport listens on — distinct from `--port`, which still serves gRPC (required with `--raft-peers`)
- `--raft-data-dir`: directory for Raft's log/stable-store/snapshot data (default `<db-path>/_raft`)
- `--raft-peers`: comma-separated `id=host:port` list of the *entire* static initial cluster membership, including this node itself, e.g. `node1=10.0.0.1:7000,node2=10.0.0.2:7000,node3=10.0.0.3:7000`. Omit to run without clustering, exactly as before.
- `--grpc-peers`: comma-separated `id=host:port` list of every node's **gRPC** address, keyed by the same IDs as `--raft-peers`, e.g. `node1=10.0.0.1:50051,node2=10.0.0.2:50051,node3=10.0.0.3:50051`. Optional; when set, a non-leader returns the leader's gRPC address in `leader_grpc_address` (and `ClusterStatus` reports it too), so clients can follow it without knowing the cluster's layout. Use addresses clients can reach.
- `--raft-bootstrap`: seed a brand-new cluster using `--raft-peers` as its initial configuration. Set this on **every** node the first time a cluster is formed (the Raft library's documented bootstrap pattern — each node bootstraps its own empty log with the identical configuration); never set it again afterward, and never set it when a node is rejoining a cluster that has already committed entries.

### One-time bootstrap procedure

1. Pick a stable node ID and Raft bind address for each node, and assemble
   the full `--raft-peers` list — identical on every node.
2. Start every node with the same `--raft-peers`, each with its own
   `--raft-node-id`/`--raft-bind`/`--db-path`, and `--raft-bootstrap=true`
   on all of them for this first startup only.
3. On every later restart of any of these nodes, drop `--raft-bootstrap`
   (or leave it `false`) — the cluster's membership and log already exist
   on disk under `--raft-data-dir`.

### Following the leader on writes

`leader_hint` is a Raft address (e.g. `10.0.0.2:7000`), which is not the
port gRPC listens on, so a client cannot dial it. Start every node with
the same `--grpc-peers` and the server also returns
`leader_grpc_address`, the leader's gRPC address.

The Go package `rocksdb-service/api/client` (used by `api/cmd/client`)
retries a `Put`/`Delete` rejected with `not leader` against that address:

```go
c := client.New("10.0.0.1:50051", client.Options{}) // any node
defer c.Close()
resp, err := c.Put(ctx, &pb.PutRequest{DatabaseName: "default", Key: "k", Value: v})
```

- A redirect to a node not yet tried in this call is sent at once; when
  there is no leader yet, or the hint points somewhere already tried
  (stale during an election), it backs off (100ms doubling to 1s).
- It stops after `MaxAttempts` requests (default 5) or `Timeout` (default
  10s, and the caller's context deadline), returning an error wrapping
  `client.ErrRetriesExhausted`, so a stale hint or a cluster with no
  leader never loops forever.
- If the hinted leader is unreachable it goes back to the node it was
  first given, which can report the new leader.
- A failed write that is not about leadership (a database error) is
  returned as is, not retried. Retrying `Put`/`Delete` is safe because
  both are idempotent.
- The client remembers the leader, so later writes go straight to it.
- For servers without `--grpc-peers`, `Options.ResolveLeader` (the CLI's
  `-leader-map raft=grpc,...`) maps the Raft hint to a gRPC address.

### Changing membership on a live cluster

Voting members are added and removed through two gRPC RPCs on
`rocksdb.RocksDBService`. Both must be sent to the **leader** (a non-leader
replies `success=false, error="not leader"` plus `leader_hint` /
`leader_grpc_address`, like `Put`/`Delete`; the server does not forward).
No existing node is restarted.

```bash
# add a voter (node4 must already be running, see below)
grpcurl -plaintext -proto api/proto/rocksdb.proto \
  -d '{"node_id":"node4","raft_address":"10.0.0.4:7000"}' \
  LEADER:50051 rocksdb.RocksDBService/AddClusterMember

# remove a member
grpcurl -plaintext -proto api/proto/rocksdb.proto \
  -d '{"node_id":"node3"}' LEADER:50051 rocksdb.RocksDBService/RemoveClusterMember
```

Both responses return the resulting `peers` (`id=raft-address`).
`ClusterStatus` shows the current membership on any node.

**Join (grow).** Start the new node *before* calling `AddClusterMember`,
with a **fresh, empty** `--raft-data-dir`, its own `--raft-node-id` /
`--raft-bind`, `--raft-peers` set to at least its own `id=addr`, and
**without** `--raft-bootstrap`. It idles as a follower with no election
until the leader adds it, then catches up by log replay or snapshot
install. Start it first: a down voter counts towards quorum (4 voters need
3 up).

**Leave (shrink / decommission).** Call `RemoveClusterMember` on the leader,
then stop the removed node (a removed node that keeps running stops
receiving heartbeats and may campaign). The leader may remove itself; it
commits the change, steps down, and the rest elect a new leader. Removing an
unknown id, or re-adding an existing member with the same id and address,
is a no-op that succeeds.

**Replace a permanently dead node.** With a 3-node cluster and one node
gone for good:

1. `RemoveClusterMember` for the dead node on the leader (the two
   survivors are still a quorum).
2. Start the replacement with a fresh `--raft-data-dir` (same or new
   `--raft-node-id`; reuse an old id only after it has been removed).
3. `AddClusterMember` for it on the leader; wait until `ClusterStatus`
   shows it as a follower and its `last_applied_index` has caught up.

Remove first, then add: adding first would raise quorum to 3 of 4 while the
dead node is still counted. Between steps 1 and 3 the cluster has two
voters and tolerates no further failure, so do it promptly.

Change one member at a time and wait for each RPC to return.

### Limitations

- Membership changes are voter-only: no non-voting members, demotion or
  leadership transfer, and no automatic dead-node detection or replacement.
- There is nothing to rebalance: every node holds a full replica, and
  there is no sharding. A joining node copies the whole dataset.
- The membership RPCs are unauthenticated like the rest of the gRPC API;
  restrict network access to the port.
- `--grpc-peers` and `--raft-peers` are read at startup only. A node added
  later has no `leader_grpc_address` until nodes are restarted with an
  updated `--grpc-peers`.
- Restarting a node does not re-apply `--raft-peers`; the committed Raft
  configuration wins.

- The Kubernetes entrypoint (`cmd/k8s-entrypoint`) does not set
  `--grpc-peers` yet, so pods return only the Raft `leader_hint`.
- No TLS on the Raft transport — it is plaintext TCP, matching this
  project's existing unauthenticated gRPC service.
- See [`deploy/k8s/README.md`](deploy/k8s/README.md) for running a cluster
  in Kubernetes: a `StatefulSet` with a headless `Service` gives each pod
  stable network identity, and each pod derives its own `--raft-peers` from
  that identity at startup, with no per-pod peer list maintained by hand.

## Multi-Database Support

The service supports multiple RocksDB databases. Each database is stored in a separate subdirectory under the main data directory.

### Database Names
- Each request must specify a database name
- Database names must be non-empty and should contain only valid filesystem characters
- Databases are created automatically on first use
- Each database is isolated from others and stored in its own directory

### Example Usage
When making requests to the service, include the database name in each request:

```proto
// Store data in "users" database
rpc Put {
    database_name: "users"
    key: "user:1"
    value: "..."
}

// Retrieve data from "products" database
rpc Get {
    database_name: "products"
    key: "product:1"
}
```

The databases will be created in subdirectories under the specified data directory:
```
/data/
    /users/
        [RocksDB files]
    /products/
        [RocksDB files]
```

## API

For detailed API documentation, refer to the protobuf definitions in `api/proto/rocksdb.proto`.

## Backup / restore

`cmd/backup` is a standalone CLI that takes a consistent RocksDB checkpoint and
uploads it to S3 (or any S3-compatible store), and can later rebuild a
database directory from a stored snapshot. Replication protects against node
loss but not against logical corruption or an operator error replicated to
every replica; offsite snapshots cover that gap.

Build it the same way as `cmd/server` (it needs the same RocksDB cgo
dependencies):

```bash
CGO_CFLAGS="-I/opt/homebrew/Cellar/rocksdb/9.7.4/include" \
CGO_LDFLAGS="-L/opt/homebrew/lib -lrocksdb -lstdc++ -lm -lz -lbz2 -lsnappy -llz4 -lzstd" \
go build -o backup ./cmd/backup
```

### Flags

- `-op`: `snapshot` or `restore` (required)
- `-db-path`: path to the RocksDB data directory to snapshot (snapshot only; default `/data/rocksdb`)
- `-db`: logical database name, used in the snapshot's S3 key (snapshot only, required)
- `-bucket`: S3 bucket to upload to / restore from (required)
- `-prefix`: S3 key prefix snapshots are stored under (default `snapshots`)
- `-region`: AWS region to sign requests for (default `us-east-1`)
- `-endpoint`: S3-compatible endpoint override, e.g. a local MinIO URL (default: real AWS S3)
- `-path-style`: use path-style S3 addressing (most S3-compatible stores require this)
- `-key`: snapshot S3 key to restore (restore only, required)
- `-out`: destination directory to rebuild the database into; must not already exist (restore only, required)

Credentials are resolved the normal AWS SDK way (environment variables,
shared config/credentials files, instance/task role, etc.) — there is no
credentials flag.

### Example: snapshot and restore against a local MinIO

Start MinIO and create a bucket, then take a snapshot:

```bash
./backup -op=snapshot \
  -db-path=/data/rocksdb/users \
  -db=users \
  -bucket=gorocks-snapshots \
  -endpoint=http://localhost:9000 \
  -path-style
# prints the snapshot's key, e.g.: snapshots/users/20261126T120000Z.tar.gz
```

Restore it into a fresh directory:

```bash
./backup -op=restore \
  -key=snapshots/users/20261126T120000Z.tar.gz \
  -out=/data/restore/users \
  -bucket=gorocks-snapshots \
  -endpoint=http://localhost:9000 \
  -path-style
```

`restore` refuses to run if `-out` already exists, so it never clobbers a
directory a running server has open — stop the server, or restore to a fresh
path, before pointing it at the restored data.

## License

This project is licensed under the MIT License - see the LICENSE file for details.
