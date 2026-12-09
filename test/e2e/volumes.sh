#!/usr/bin/env bash
set -euo pipefail

namespace="${DOCKUBE_NAMESPACE:-dockube-workloads}"
binary="${DOCKUBE_BINARY:-./bin/dockube}"
name="e2e-volumes-$$"
claim="$name-data"
reader="$name-reader"
scratch="$name-scratch"

dc() { "$binary" --namespace "$namespace" "$@"; }
cleanup() {
  dc rm -f "$name" "$reader" >/dev/null 2>&1 || true
  kubectl wait --for=delete pod -n "$namespace" \
    -l "dockube.io/container-name=$name" --timeout=90s >/dev/null 2>&1 || true
  kubectl wait --for=delete pod -n "$namespace" \
    -l "dockube.io/container-name=$reader" --timeout=90s >/dev/null 2>&1 || true
  kubectl delete pvc "$claim" -n "$namespace" --wait=false >/dev/null 2>&1 || true
  kubectl delete pvc "$scratch" -n "$namespace" --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT

dc run -d --name "$name" -v "$claim:/data" busybox:1.36 sleep 300
test "$(kubectl get pvc "$claim" -n "$namespace" -o jsonpath='{.spec.resources.requests.storage}')" = 1Gi
test "$(kubectl get pvc "$claim" -n "$namespace" -o jsonpath='{.spec.accessModes[0]}')" = ReadWriteOnce
for _ in $(seq 1 60); do
  if test -n "$(kubectl get pod -n "$namespace" -l "dockube.io/container-name=$name" -o name)"; then
    break
  fi
  sleep 1
done
kubectl wait --for=condition=Ready pod -n "$namespace" \
  -l "dockube.io/container-name=$name" --timeout=120s
# Exec requires the controller to have observed Running, not just Pod readiness.
dc start "$name" >/dev/null
dc exec "$name" sh -c 'echo persisted > /data/message'
test "$(dc exec "$name" cat /data/message)" = persisted

dc stop "$name"
dc start "$name"
test "$(dc exec "$name" cat /data/message)" = persisted
dc restart "$name"
test "$(dc exec "$name" cat /data/message)" = persisted
dc rm -f "$name"
kubectl wait --for=delete pod -n "$namespace" \
  -l "dockube.io/container-name=$name" --timeout=90s
kubectl get pvc "$claim" -n "$namespace" >/dev/null

dc create --name "$reader" --volume "$claim:/data:ro" -v "$scratch:/scratch:ro" busybox:1.36 \
  sh -c 'cat /data/message; if echo forbidden > /data/message; then exit 1; fi; test "$(cat /data/message)" = persisted'
test -z "$(kubectl get pod -n "$namespace" -l "dockube.io/container-name=$reader" -o name)"
kubectl get pvc "$scratch" -n "$namespace" >/dev/null
test "$(dc inspect -f '{{(index .Dockube.Mounts 0).ReadOnly}}' "$reader")" = true
dc start "$reader"
test "$(dc wait "$reader")" = 0
dc logs "$reader" | grep -q '^persisted$'
dc rm "$reader"
kubectl get pvc "$claim" -n "$namespace" >/dev/null
kubectl get pvc "$scratch" -n "$namespace" >/dev/null

echo 'PASS: run/create automatic PVC provisioning, reuse, persistence, read-only mounts, and retention after rm'
