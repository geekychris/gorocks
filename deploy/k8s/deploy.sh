#!/usr/bin/env bash
# Builds the gorocks image, imports it into microk8s, and applies the
# gorocks-demo StatefulSet manifest with a chosen replica count.
#
# This is the one documented command GOROCKS-7 requires: from a clean
# state, `./deploy.sh [--replicas N]` builds the image on spark, imports
# it into microk8s, and applies deploy/k8s/statefulset.yaml into the
# gorocks-demo namespace. See README.md for the one-time cluster bootstrap
# procedure that must be run once, separately, after this script completes.
set -euo pipefail

REPLICAS=3

usage() {
  echo "Usage: $0 [--replicas N]" >&2
  echo "  --replicas N  Number of Raft cluster members to bootstrap (default: 3)." >&2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --replicas)
      REPLICAS="${2:-}"
      shift 2
      ;;
    --replicas=*)
      REPLICAS="${1#*=}"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown argument: $1" >&2
      usage
      exit 1
      ;;
  esac
done

if ! [[ "$REPLICAS" =~ ^[0-9]+$ ]] || [[ "$REPLICAS" -lt 1 ]]; then
  echo "Error: --replicas must be a positive integer, got '$REPLICAS'" >&2
  exit 1
fi

for cmd in docker kubectl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "Error: '$cmd' is required on PATH but was not found." >&2
    exit 1
  fi
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
MANIFEST="$SCRIPT_DIR/statefulset.yaml"
# Import straight into microk8s' containerd through its socket (group microk8s can
# write it), not `microk8s ctr`, which needs sudo, nor `microk8s images import`,
# which pushes to every cluster node and fails when one is unreachable.
CTR="${CTR:-ctr -a /var/snap/microk8s/common/run/containerd.sock}"

echo "==> Building gorocks:latest from $REPO_ROOT/Dockerfile"
docker build -t gorocks:latest "$REPO_ROOT"

echo "==> Importing gorocks:latest into microk8s"
docker save gorocks:latest | $CTR -n k8s.io images import -

echo "==> Applying statefulset.yaml into gorocks-demo (replicas=$REPLICAS)"
sed "s/__RAFT_REPLICAS__/$REPLICAS/g" "$MANIFEST" | kubectl apply -f -

echo "==> Waiting for the StatefulSet rollout"
kubectl -n gorocks-demo rollout status statefulset/gorocks

cat <<EOF

==> Rollout complete ($REPLICAS replicas).

If this is a brand-new cluster (a freshly-created gorocks-demo namespace
with no prior Raft log), you must still run the one-time bootstrap
procedure documented in README.md before the cluster is usable -- it is a
separate manual step, not performed by this script.
EOF
