#!/usr/bin/env bash
set -euo pipefail
binary="${DOCKUBE_BINARY:-./bin/dockube}"
namespace="${DOCKUBE_NAMESPACE:-dockube-workloads}"
name="port-update-$$"
run() { "$binary" --namespace "$namespace" "$@"; }
cleanup() { run rm -f "$name" >/dev/null 2>&1 || true; run rm -f "$name-lb" >/dev/null 2>&1 || true; }
trap cleanup EXIT
run run -d --name "$name" -p 8080 -p 8080 busybox:1.36 sh -c 'mkdir -p /tmp/www; echo port-updates >/tmp/www/index.html; exec httpd -f -p 8080 -h /tmp/www' >/dev/null
for _ in $(seq 1 60); do
  [[ "$(kubectl get dockercontainer "$name" -n "$namespace" -o jsonpath='{.status.phase}')" == Running ]] && break
  sleep 1
done
endpoints="$(run port "$name" 8080)"
test "$(printf '%s\n' "$endpoints" | sort -u | wc -l)" -eq 2
while read -r endpoint; do test "$(curl --noproxy '*' --fail --silent --retry 10 --retry-all-errors --retry-delay 1 "http://$endpoint/")" = port-updates; done <<< "$endpoints"
pod_uid="$(kubectl get pods -n "$namespace" -l "dockube.io/container-name=$name" -o jsonpath='{.items[0].metadata.uid}')"
kubectl patch dockercontainer "$name" -n "$namespace" --type=json -p '[{"op":"add","path":"/spec/publishedPorts/0","value":{"target":8081,"published":32186,"protocol":"TCP"}}]' >/dev/null
for _ in $(seq 1 30); do
  if run port "$name" 8081 >/dev/null 2>&1; then break; fi
  sleep 1
done
test "$(run port "$name" 8080 | sort)" = "$(printf '%s\n' "$endpoints" | sort)"
test "$(kubectl get pods -n "$namespace" -l "dockube.io/container-name=$name" -o jsonpath='{.items[0].metadata.uid}')" = "$pod_uid"
echo 'PASS repeated automatic publications, reordered allocations, no Pod replacement'

# Validate LoadBalancer Service creation locally, then an API-valid backend switch.
# No cloud LB is provisioned by this test.
run run -d --name "$name-lb" --publish-mode loadbalancer -p 8080:8080 busybox:1.36 sleep 300 >/dev/null
service=""
for _ in $(seq 1 60); do
 service="$(kubectl get services -n "$namespace" -l "dockube.io/container-name=$name-lb" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
 [[ -n "$service" ]] && break
 sleep 1
done
test -n "$service"
test "$(kubectl get service "$service" -n "$namespace" -o jsonpath='{.spec.type}')" = LoadBalancer
if error="$(run port "$name-lb" 8080 2>&1)"; then echo 'Minikube LB unexpectedly has an address without tunnel' >&2; exit 1; fi
[[ "$error" == *pending* ]]
kubectl patch dockercontainer "$name-lb" -n "$namespace" --type=merge -p '{"spec":{"publishMode":"clusterip"}}' >/dev/null
for _ in $(seq 1 30); do
 [[ "$(kubectl get service "$service" -n "$namespace" -o jsonpath='{.spec.type}')" == ClusterIP ]] && break
 sleep 1
done
test "$(kubectl get service "$service" -n "$namespace" -o jsonpath='{.spec.type}')" = ClusterIP
test -z "$(kubectl get service "$service" -n "$namespace" -o jsonpath='{.spec.allocateLoadBalancerNodePorts}{.spec.ports[0].nodePort}')"
run port "$name-lb" 8080 >/dev/null
echo 'PASS LoadBalancer pending diagnostics and ClusterIP backend transition'
