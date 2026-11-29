# Deploying gorocks as a Raft cluster on Kubernetes

`statefulset.yaml` runs gorocks as a `StatefulSet` (3 replicas by default,
5 also supported) fronted by a headless `Service`, forming a single
Raft-replicated cluster in the `gorocks-demo` namespace using the
clustering support described in the top-level [README.md](../../README.md#clustering--automated-leader-election).

## Prerequisites

On the host that will build and deploy (e.g. spark):

- `docker`, `microk8s`, and `kubectl` on `PATH`, with `kubectl` pointed at
  the microk8s cluster (`microk8s kubectl` works too; swap it in if you
  don't have a separate `kubectl` configured).
- Network egress during `docker build` to pull the `golang:1.26-bookworm`
  / `debian:bookworm-slim` base images and `go mod download`/
  `protoc-gen-go@latest` inside the build, same as any other build of this
  repo's `Dockerfile`. Both base image tags are published on Docker Hub
  (verified via the Hub API as of 2026-11-29); if a future retag ever
  removes one, pin to the last known-good digest rather than floating on
  the tag.
- [`grpcurl`](https://github.com/fullstorydev/grpcurl) for the verification
  steps below (or write a small Go client against `api/proto/rocksdb.proto`
  using `api/cmd/client` as a starting point).

## Quick start

From a clean state, one command builds the image, imports it into
microk8s, and applies the manifests into `gorocks-demo`:

```sh
./deploy.sh --replicas 3   # or --replicas 5; defaults to 3
```

This does **not** perform the one-time cluster bootstrap below -- that
remains a separate, deliberate manual step the first time a cluster is
created against an empty namespace (see below). `--replicas` only takes
effect at that fresh-bootstrap time: it is not a live rescaling knob for an
already-running cluster (see [Rollout and scaling](#rollout-and-scaling)).

Do not hand-edit `statefulset.yaml`'s `replicas`/`RAFT_REPLICAS` and run a
raw `kubectl apply -f statefulset.yaml` -- the manifest now contains an
unsubstituted `__RAFT_REPLICAS__` placeholder that only `deploy.sh`
resolves; applying it directly fails fast with a YAML type error instead
of silently deploying a broken cluster.

## How it works

- The headless Service (`clusterIP: None`) gives each pod a stable DNS name:
  `gorocks-0.gorocks`, `gorocks-1.gorocks`, `gorocks-2.gorocks`.
- Each pod's container `command` is overridden to `/app/k8s-entrypoint`
  (`cmd/k8s-entrypoint`) instead of the server binary directly. On startup it
  reads its own pod name from `$POD_NAME` (set via `fieldRef: metadata.name`)
  and the shared `RAFT_REPLICAS`/`RAFT_SERVICE_NAME`/`RAFT_PORT` values from
  the `gorocks-raft-config` ConfigMap, derives this pod's
  `--raft-node-id`/`--raft-bind`/`--raft-peers`, and `exec`s the real server
  binary (`$RAFT_SERVER_BIN`) with those flags appended ahead of whatever
  flags are already in the pod spec's `args`.
- Because every pod computes the same `--raft-peers` value from the same
  `RAFT_REPLICAS` count, there is no per-pod peer list to hand-maintain in
  the manifest — only the single shared ConfigMap.
- RocksDB/Raft data is on a `volumeClaimTemplate` (not `emptyDir`), so a
  pod's log and data survive a restart or reschedule onto a different node.
  This matters: `internal/cluster` and the top-level README's bootstrap
  procedure both assume a node's on-disk Raft state persists across restarts
  so it is never re-bootstrapped by mistake.

See `internal/cluster/` for the Raft implementation itself and the
top-level README's [Clustering](../../README.md#clustering--automated-leader-election)
section for the flags, guarantees, and limitations this manifest relies on —
in particular, membership is **static**: it is fixed at bootstrap time via
`--raft-peers` and cannot be changed on a live cluster.

## One-time bootstrap of a fresh cluster

Bootstrapping is a manual, one-time step, not something the manifest does
automatically — matching the static-bootstrap model `internal/cluster`
implements, where `--raft-bootstrap=true` must be set on every node the
*first* time a cluster is formed, and never again afterward (see the
top-level README's [bootstrap procedure](../../README.md#one-time-bootstrap-procedure)).
A Kubernetes `Job` does not fit this: the flag is not "run a task once
against the cluster," it is "every node bootstraps its own empty log with an
identical peer configuration on its first boot."

1. Apply the manifest against a clean namespace, then flip bootstrap on:

   ```sh
   ./deploy.sh --replicas 3   # builds, imports, and applies into gorocks-demo
   kubectl -n gorocks-demo patch configmap gorocks-raft-config --type merge \
     -p '{"data":{"RAFT_BOOTSTRAP":"true"}}'
   kubectl -n gorocks-demo rollout restart statefulset/gorocks
   ```

2. Wait for all pods to become ready:

   ```sh
   kubectl -n gorocks-demo rollout status statefulset/gorocks
   ```

3. **Immediately flip `RAFT_BOOTSTRAP` back to `"false"` and roll the
   StatefulSet again:**

   ```sh
   kubectl -n gorocks-demo patch configmap gorocks-raft-config --type merge \
     -p '{"data":{"RAFT_BOOTSTRAP":"false"}}'
   kubectl -n gorocks-demo rollout restart statefulset/gorocks
   ```

   This step is **not optional** and is **not automated**. Raft's bootstrap
   call is a no-op once a node's log already has committed entries, but
   leaving `RAFT_BOOTSTRAP=true` is still unsafe: it means any future pod
   that loses its persistent volume (or any new pod added by a replica-count
   change, which is itself unsupported — see below) would re-bootstrap a
   fresh, divergent single-node "cluster" instead of joining the existing
   one. Always run a cluster with `RAFT_BOOTSTRAP=false` except for the
   few minutes of step 1–2 above.

### Verifying the cluster formed

The server does not register gRPC reflection, so every `grpcurl` call must
point at the proto directly with `-proto`/`-import-path` (run from the repo
root). Each pod is reached from outside the cluster network via
`kubectl port-forward`, run once per pod in the background:

```sh
kubectl -n gorocks-demo port-forward pod/gorocks-0 50051:50051 &
kubectl -n gorocks-demo port-forward pod/gorocks-1 50061:50051 &
kubectl -n gorocks-demo port-forward pod/gorocks-2 50071:50051 &

grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
  localhost:50051 rocksdb.RocksDBService/ClusterStatus
grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
  localhost:50061 rocksdb.RocksDBService/ClusterStatus
grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
  localhost:50071 rocksdb.RocksDBService/ClusterStatus
```

(From inside the cluster network -- e.g. a debug pod in `gorocks-demo` --
you can instead call `gorocks-0.gorocks:50051`, `gorocks-1.gorocks:50051`,
etc. directly, skipping `port-forward`.)

A healthy freshly-bootstrapped cluster shows, on all three pods:
`cluster_enabled: true`, the same three-member `peers` list, and exactly one
pod reporting `state: Leader` with the rest reporting `state: Follower`.

## Failover

Delete the pod currently reporting `state: Leader`:

```sh
kubectl -n gorocks-demo delete pod gorocks-<N>
```

Within the Raft election timeout, exactly one of the two surviving pods
reports `state: Leader` via `ClusterStatus`, with no manual intervention.
The StatefulSet recreates the deleted pod with the same name, stable DNS,
and persistent volume; it rejoins as a follower using its existing on-disk
Raft log (never re-bootstrapping, since `RAFT_BOOTSTRAP=false`).

## End-to-end verification transcript

The full set of checks GOROCKS-7 requires, in order, using the
`port-forward` setup from [Verifying the cluster formed](#verifying-the-cluster-formed)
(`localhost:50051`/`50061`/`50071` forwarding to `gorocks-0`/`gorocks-1`/
`gorocks-2`). Identify the leader's forwarded port from the `ClusterStatus`
calls above and substitute it for `<leader-port>` below.

1. **Same leader and term on every pod:**

   ```sh
   for p in 50051 50061 50071; do
     grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
       localhost:$p rocksdb.RocksDBService/ClusterStatus
   done
   ```

   Expect identical `leader_id` and `term` on all three, and exactly one
   `state: Leader`.

2. **Write through the leader, read from every node:**

   ```sh
   grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
     -d '{"database_name":"default","key":"demo-key","value":"ZGVtby12YWx1ZQ=="}' \
     localhost:<leader-port> rocksdb.RocksDBService/Put

   for p in 50051 50061 50071; do
     grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
       -d '{"database_name":"default","key":"demo-key"}' \
       localhost:$p rocksdb.RocksDBService/Get
   done
   ```

   Expect `success: true` from `Put`, and `found: true` with the same
   base64 `value` from every `Get`. (`value` is `bytes`, so `grpcurl` takes
   and returns it base64-encoded; `ZGVtby12YWx1ZQ==` decodes to
   `demo-value`.)

3. **Delete the leader, confirm a new leader within seconds:**

   ```sh
   kubectl -n gorocks-demo delete pod gorocks-<leader-ordinal>

   # poll the two survivors
   grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
     localhost:<a-surviving-port> rocksdb.RocksDBService/ClusterStatus
   ```

   Expect a new `state: Leader` among the survivors within the Raft
   election timeout, with `term` greater than the term recorded in step 1.

4. **Wait for the deleted pod to rejoin, confirm it catches up:**

   ```sh
   kubectl -n gorocks-demo rollout status statefulset/gorocks

   grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
     localhost:<rejoined-port> rocksdb.RocksDBService/ClusterStatus
   grpcurl -plaintext -proto api/proto/rocksdb.proto -import-path api/proto \
     -d '{"database_name":"default","key":"demo-key"}' \
     localhost:<rejoined-port> rocksdb.RocksDBService/Get
   ```

   Expect `state: Follower` agreeing with the survivors' `leader_id`/
   `term`, and `found: true` with the same value from step 2 -- proof it
   rejoined from its persisted Raft log on its `volumeClaimTemplate`
   volume rather than re-bootstrapping empty.

Paste the actual command output for all four steps into the PR description
as the required transcript.

**Status as of this PR:** this transcript has not yet been captured. The
SDLC sandbox that produced this change has no native RocksDB/cgo toolchain
(CS-94) and cannot run `deploy.sh` itself, but it *can* reach `spark` over
the network -- `spark:22` (ssh) and `spark:16443` (the microk8s API server)
both accept TCP connections, and the API responds `401 Unauthorized` rather
than timing out, confirming the control plane is live. What's missing is
credentials: no SSH private key authorized on `spark` and no kubeconfig for
its microk8s cluster are provisioned in the sandbox. Whoever has either of
those can run `./deploy.sh --replicas 3`, do the one-time bootstrap above,
run the four checks, and paste the output here -- no further code changes
should be needed first.

This has now been independently re-checked across three implementation
passes (most recently re-verified: `spark:16443` still returns
`401 Unauthorized` with no anonymous access on any endpoint including
`/version`; no SSH key, kubeconfig, or token exists anywhere in this
sandbox or with any peer agent in the run; an `input-required` message
asking the operator for either credential is open and unanswered in this
run's a2a outbox). The conclusion is unchanged: this is a credentials gap,
not something another implementation pass can resolve by writing more
code.

## Troubleshooting

- **`ImagePullBackOff` / `ErrImageNeverPull`:** the pod's `image: gorocks:latest`
  is only ever imported locally into microk8s' containerd via `deploy.sh`
  (`docker save | microk8s ctr image import -`) and is never pushed to a
  registry. If you see this, either `deploy.sh` wasn't run on the same
  host/microk8s instance the pods are scheduled to, or the import step
  failed silently -- re-run `deploy.sh` and check its output, and confirm
  `microk8s ctr images ls | grep gorocks` shows the image.

## Rollout and scaling

- **Restarts are safe** (rolling or full) once the cluster has been
  bootstrapped and `RAFT_BOOTSTRAP` has been flipped back to `"false"`: a
  restarted pod keeps its name, DNS, and persistent volume, so it rejoins
  the existing Raft log rather than forming a new cluster.
- **Changing `spec.replicas` is unsafe and unsupported.** Membership is
  static and fixed at bootstrap time (see [Limitations](../../README.md#limitations)
  in the top-level README) — `internal/cluster` has no live
  join/leave API. Scaling the StatefulSet up or down only changes how many
  pods exist; it does not add or remove Raft voters, and a new pod's
  `RAFT_REPLICAS`-derived `--raft-peers` would disagree with the already-
  committed configuration on the existing nodes. Growing or shrinking this
  cluster requires a full re-bootstrap: deprovision the StatefulSet's
  PersistentVolumeClaims, run `./deploy.sh --replicas N` with the new count
  (which keeps `spec.replicas` and `RAFT_REPLICAS` in lockstep for you),
  and repeat the one-time bootstrap procedure above against an empty
  cluster. `--replicas` is only ever consumed at that fresh-bootstrap
  moment -- it is not a way to rescale a cluster that is already running.
  There is no online/dynamic-membership path today.
