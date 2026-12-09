#!/usr/bin/env bash
# Requires a running controller, reachable Minikube node IP, Docker, curl, Python 3.
set -euo pipefail
namespace="${DOCKUBE_NAMESPACE:-dockube-workloads}"
binary="${DOCKUBE_BINARY:-./bin/dockube}"
prefix="ports-$$"
forward_pid=""
run() { "$binary" --namespace "$namespace" "$@"; }
cleanup() {
  if [[ -n "$forward_pid" ]]; then kill "$forward_pid" 2>/dev/null || true; wait "$forward_pid" 2>/dev/null || true; fi
  for suffix in tcp udp auto range conflict cluster flags compose-web; do run rm -f "$prefix-$suffix" >/dev/null 2>&1 || true; done
  docker rm -f "$prefix-docker-tcp" "$prefix-docker-udp" "$prefix-docker-flags" "$prefix-docker-conflict" >/dev/null 2>&1 || true
}
trap cleanup EXIT
wait_running() {
  local name="$1"
  for _ in $(seq 1 90); do
    phase="$(kubectl get dockercontainer "$name" -n "$namespace" -o jsonpath='{.status.phase}')"
    if [[ "$phase" == Running ]]; then return; fi
    if [[ "$phase" == PublishError ]]; then echo "publishing failed for $name; inspect controller logs" >&2; return 1; fi
    sleep 1
  done
  echo "timed out waiting for $name" >&2; return 1
}
http_check() { curl --noproxy '*' --fail --silent --retry 20 --retry-all-errors --retry-delay 1 --max-time 2 "http://$1/"; }
server='mkdir -p /tmp/www; echo port-parity >/tmp/www/index.html; exec httpd -f -p 8080 -h /tmp/www'

# Fixed mapping: same HTTP payload, different host address.
docker run -d --name "$prefix-docker-tcp" -p 32180:8080 busybox:1.36 sh -c "$server" >/dev/null
run run -d --name "$prefix-tcp" -p 32180:8080 busybox:1.36 sh -c "$server" >/dev/null
wait_running "$prefix-tcp"
endpoint="$(run port "$prefix-tcp" 8080)"
test "$(http_check 127.0.0.1:32180)" = port-parity
test "$(http_check "$endpoint")" = port-parity
run port "$prefix-tcp" | grep -q '8080/tcp -> '
echo 'PASS fixed TCP mapping and Docker payload parity'

# Real UDP datagrams, compared with Docker. udpsvd executes cat for each peer.
docker run -d --name "$prefix-docker-udp" -p 32181:9090/udp busybox:1.36 udpsvd 0.0.0.0 9090 cat >/dev/null
run run -d --name "$prefix-udp" -p 32181:9090/udp busybox:1.36 udpsvd 0.0.0.0 9090 cat >/dev/null
wait_running "$prefix-udp"
udp_endpoint="$(run port "$prefix-udp" 9090/udp)"
python3 - "$udp_endpoint" <<'PY'
import socket, sys, time
for endpoint in ['127.0.0.1:32181', sys.argv[1]]:
    host, port = endpoint.rsplit(':', 1)
    for attempt in range(20):
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
            sock.settimeout(1)
            sock.sendto(b'udp-parity', (host, int(port)))
            try:
                assert sock.recv(1024) == b'udp-parity'
                break
            except TimeoutError:
                if attempt == 19: raise
                time.sleep(.2)
PY
echo 'PASS UDP datagrams and Docker payload parity'

run run -d --name "$prefix-auto" -p 8080 busybox:1.36 sh -c "$server" >/dev/null
wait_running "$prefix-auto"
auto_endpoint="$(run port "$prefix-auto" 8080)"
test "$(http_check "$auto_endpoint")" = port-parity
run stop "$prefix-auto" >/dev/null
if curl --noproxy '*' --fail --silent --max-time 2 "http://$auto_endpoint/" >/dev/null; then echo 'stopped port still serves traffic' >&2; exit 1; fi
run start "$prefix-auto" >/dev/null
wait_running "$prefix-auto"
test "$(run port "$prefix-auto" 8080)" = "$auto_endpoint"
test "$(http_check "$auto_endpoint")" = port-parity
run restart "$prefix-auto" >/dev/null
test "$(run port "$prefix-auto" 8080)" = "$auto_endpoint"
test "$(http_check "$auto_endpoint")" = port-parity
echo 'PASS automatic allocation, stop/start/restart, stable port'

run run -d --name "$prefix-range" -p 32183-32184:8080-8081 busybox:1.36 sleep 300 >/dev/null
wait_running "$prefix-range"
test "$(run port "$prefix-range" | wc -l)" -eq 2
run run -d --name "$prefix-conflict" -p 32180:8080 busybox:1.36 sleep 300 >/dev/null
for _ in $(seq 1 30); do
  [[ "$(kubectl get dockercontainer "$prefix-conflict" -n "$namespace" -o jsonpath='{.status.phase}')" == PublishError ]] && break
  sleep 1
done
test "$(kubectl get dockercontainer "$prefix-conflict" -n "$namespace" -o jsonpath='{.status.phase}')" = PublishError
# Docker rejects the same collision synchronously.
if docker run --rm --name "$prefix-docker-conflict" -p 32180:8080 busybox:1.36 true >/dev/null 2>&1; then echo 'Docker collision unexpectedly succeeded' >&2; exit 1; fi
if error="$(run port "$prefix-conflict" 8080 2>&1)"; then echo 'conflicted port lookup unexpectedly succeeded' >&2; exit 1; fi
[[ "$error" == *'already allocated'* ]]
# An invalid publishing configuration must not prevent stopping a workload.
run stop "$prefix-conflict" >/dev/null
echo 'PASS ranges, conflict diagnostics, and stop after publishing failure'

run run -d --name "$prefix-cluster" --publish-mode clusterip -p 8080:8080 busybox:1.36 sh -c "$server" >/dev/null
wait_running "$prefix-cluster"
# Local TCP forwarding stays alive only while this command runs.
run port-forward "$prefix-cluster" :8080 >"/tmp/$prefix-forward.log" 2>&1 &
forward_pid=$!
for _ in $(seq 1 40); do
  grep -q 'Forwarding from 127.0.0.1:' "/tmp/$prefix-forward.log" && break
  kill -0 "$forward_pid"
  sleep .25
done
local_endpoint="$(sed -n 's/Forwarding from \(127.0.0.1:[0-9]*\) ->.*/\1/p' "/tmp/$prefix-forward.log" | head -1)"
test -n "$local_endpoint"
test "$(http_check "$local_endpoint")" = port-parity
kill "$forward_pid"; wait "$forward_pid" || true; forward_pid=""
rm -f "/tmp/$prefix-forward.log"
echo 'PASS ClusterIP publication and ephemeral localhost TCP forwarding'

# Compose publication is explicit so existing internal-only projects stay internal.
compose_file="/tmp/$prefix-compose.yaml"
cat > "$compose_file" <<'YAML'
services:
  web:
    image: busybox:1.36
    command: [sh, -c, 'mkdir -p /tmp/www; echo port-parity >/tmp/www/index.html; exec httpd -f -p 8080 -h /tmp/www']
    ports: ['32185:8080']
YAML
run compose -p "$prefix-compose" -f "$compose_file" --publish-mode nodeport up -d >/dev/null
wait_running "$prefix-compose-web"
test "$(http_check "$(run port "$prefix-compose-web" 8080)")" = port-parity
run compose -p "$prefix-compose" -f "$compose_file" down >/dev/null
rm -f "$compose_file"
echo 'PASS Compose external publication and down'

# Environment/cwd/entrypoint flags produce the same output as Docker.
export DOCKUBE_PARITY_INHERITED=inherited
expected="$(docker run --rm --name "$prefix-docker-flags" -e MESSAGE=hello -e DOCKUBE_PARITY_INHERITED -w /tmp --entrypoint sh busybox:1.36 -c 'printf "%s|%s|%s" "$MESSAGE" "$DOCKUBE_PARITY_INHERITED" "$PWD"')"
run run -d --name "$prefix-flags" -e MESSAGE=hello -e DOCKUBE_PARITY_INHERITED -w /tmp --entrypoint sh busybox:1.36 -c 'printf "%s|%s|%s" "$MESSAGE" "$DOCKUBE_PARITY_INHERITED" "$PWD"' >/dev/null
for _ in $(seq 1 60); do
  [[ "$(kubectl get dockercontainer "$prefix-flags" -n "$namespace" -o jsonpath='{.status.phase}')" == Succeeded ]] && break
  sleep 1
done
test "$(run logs "$prefix-flags")" = "$expected"
echo 'PASS environment, cwd, and entrypoint Docker parity'

# Explicit finalizer cleanup, rather than relying on eventual garbage collection.
run rm -f "$prefix-tcp" >/dev/null
if kubectl get service -n "$namespace" -l "dockube.io/container-name=$prefix-tcp" -o name | grep -q .; then echo 'publishing Service leaked after rm' >&2; exit 1; fi
echo 'PASS publishing Service cleanup'
