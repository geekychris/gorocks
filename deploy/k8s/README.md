# Deploying gorocks as a Raft cluster on Kubernetes

`statefulset.yaml` runs gorocks as a 3-replica `StatefulSet` fronted by a
headless `Service`, forming a single Raft-replicated cluster using the
clustering support described in the top-level [README.md](../../README.md#clustering--automated-leader-election).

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

1. Apply the manifest with bootstrap enabled. Either edit the ConfigMap in
   `statefulset.yaml` before applying, or patch it afterward:

   ```sh
   kubectl apply -f statefulset.yaml
   kubectl patch configmap gorocks-raft-config --type merge \
     -p '{"data":{"RAFT_BOOTSTRAP":"true"}}'
   kubectl rollout restart statefulset/gorocks
   ```

2. Wait for all three pods to become ready:

   ```sh
   kubectl rollout status statefulset/gorocks
   ```

3. **Immediately flip `RAFT_BOOTSTRAP` back to `"false"` and roll the
   StatefulSet again:**

   ```sh
   kubectl patch configmap gorocks-raft-config --type merge \
     -p '{"data":{"RAFT_BOOTSTRAP":"false"}}'
   kubectl rollout restart statefulset/gorocks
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

Using [grpcurl](https://github.com/fullstorydev/grpcurl) against each pod
(e.g. via `kubectl port-forward` or from inside the cluster):

```sh
grpcurl -plaintext gorocks-0.gorocks:50051 rocksdb.RocksDBService/ClusterStatus
grpcurl -plaintext gorocks-1.gorocks:50051 rocksdb.RocksDBService/ClusterStatus
grpcurl -plaintext gorocks-2.gorocks:50051 rocksdb.RocksDBService/ClusterStatus
```

A healthy freshly-bootstrapped cluster shows, on all three pods:
`cluster_enabled: true`, the same three-member `peers` list, and exactly one
pod reporting `state: Leader` with the rest reporting `state: Follower`.

## Failover

Delete the pod currently reporting `state: Leader`:

```sh
kubectl delete pod gorocks-<N>
```

Within the Raft election timeout, exactly one of the two surviving pods
reports `state: Leader` via `ClusterStatus`, with no manual intervention.
The StatefulSet recreates the deleted pod with the same name, stable DNS,
and persistent volume; it rejoins as a follower using its existing on-disk
Raft log (never re-bootstrapping, since `RAFT_BOOTSTRAP=false`).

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
  PersistentVolumeClaims, update `replicas` and the `RAFT_REPLICAS` ConfigMap
  value together, and repeat the one-time bootstrap procedure above against
  an empty cluster. There is no online/dynamic-membership path today.
