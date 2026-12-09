#!/usr/bin/env bash
set -euo pipefail
namespace="${DOCKUBE_NAMESPACE:-dockube-workloads}"
binary="${DOCKUBE_BINARY:-./bin/dockube}"
prefix="e2e-foreground-$$"
work="$(mktemp -d)"
cleanup() {
  if test -n "${live_pid:-}"; then
    kill "$live_pid" 2>/dev/null || true
    wait "$live_pid" 2>/dev/null || true
  fi
  for suffix in zero seven detached live; do
    "$binary" --namespace "$namespace" rm -f "$prefix-$suffix" >/dev/null 2>&1 || true
  done
  rm -rf "$work"
}
trap cleanup EXIT
for code in 0 7; do
  suffix=zero
  if test "$code" = 7; then suffix=seven; fi
  set +e
  docker run --rm busybox:1.36 sh -c "echo foreground-output; exit $code" >"$work/docker" 2>"$work/docker.err"
  docker_code=$?
  "$binary" --namespace "$namespace" run --name "$prefix-$suffix" busybox:1.36 sh -c "echo foreground-output; exit $code" >"$work/dockube" 2>"$work/dockube.err"
  dockube_code=$?
  set -e
  test "$docker_code" = "$code"
  test "$dockube_code" = "$docker_code"
  cmp "$work/docker" "$work/dockube"
  test ! -s "$work/dockube.err"
  test "$("$binary" --namespace "$namespace" wait "$prefix-$suffix")" = "$code"
done
id="$("$binary" --namespace "$namespace" run -d --name "$prefix-detached" busybox:1.36 sh -c 'sleep 2; exit 13')"
test "${#id}" = 12
test "$("$binary" --namespace "$namespace" wait "${id:0:6}")" = 13
test "$("$binary" --namespace "$namespace" wait "$prefix-zero" "$prefix-seven")" = $'0\n7'

"$binary" --namespace "$namespace" run --name "$prefix-live" busybox:1.36 sh -c 'echo streaming-now; sleep 30; echo streaming-end' >"$work/live" 2>"$work/live.err" &
live_pid=$!
for _ in $(seq 1 120); do
  if grep -q streaming-now "$work/live"; then break; fi
  sleep 1
done
grep -q streaming-now "$work/live"
kill -0 "$live_pid"
kubectl wait --for=jsonpath='{.status.phase}'=Running dockercontainer/"$prefix-live" -n "$namespace" --timeout=15s
set +e
"$binary" --namespace "$namespace" exec "$prefix-live" sh -c 'exit 23' >"$work/exec" 2>"$work/exec.err"
exec_code=$?
set -e
test "$exec_code" = 23
wait "$live_pid"
test "$(cat "$work/live")" = $'streaming-now\nstreaming-end'
test ! -s "$work/live.err"
printf 'foreground/run/wait/exec Docker parity checks passed\n'
