# Restart policies and execution recovery

`run` and `create` accept `--restart=no|on-failure[:N]|always|unless-stopped`.
Compose accepts the same values in the service's `restart:` field. The default
is `no`. Apply the updated CRD before using the updated CLI/controller; strict
API writes reject an older schema rather than silently dropping the policy.

```console
dockube run -d --name worker --restart on-failure:2 busybox:1.36 sh -c 'sleep 2; exit 7'
dockube inspect -f '{{.RestartCount}} {{.State.Status}} {{.State.ExitCode}}' worker
dockube stop worker
dockube start worker
```

| Policy | Automatic retry |
| --- | --- |
| `no` | None, including after a completed Pod is deleted. |
| `on-failure` | Retry known nonzero process exits without a count limit. |
| `on-failure:N` | At most N automatic retries after the initial execution; 0 means unlimited. |
| `always`, `unless-stopped` | Retry after successful or failed exits, and recover executions whose exit status was lost. Explicit logical stop suppresses retries. |

Retry counts from 0 through 2147483647 are accepted. Retry suffixes are valid
only for `on-failure`. The controller persists each retry authorization and its
deadline before removing the old Pod. Reconciliation, failed Pod creation and
controller replacement do not count the same retry twice. Infrastructure errors
retry on the controller's normal reconciliation loop, without consuming another
process retry. Image-pull/configuration failures that have not terminated a
process remain Kubernetes Pending/waiting failures rather than process retries.

The delay starts at 100 ms, doubles after short executions and caps at 60 seconds.
An execution lasting at least ten seconds resets the delay. The controller's
normal two-second loop and Kubernetes scheduling add latency, so these are
minimum delays, not precise Docker timings. Retry count resets on explicit start
after stop/completion or a workload configuration replacement. `start` during an
already pending retry is idempotent. A stop cancels pending retries; start resumes
with a fresh budget. Changing only the policy does not replace a running Pod.

`inspect` includes `.RestartCount`, `.HostConfig.RestartPolicy.Name`,
`.HostConfig.RestartPolicy.MaximumRetryCount`, and `.State.Restarting`.
`ps` includes restarting workloads by default and accepts `--filter status=restarting`.
The custom resource status also records `restartFor`, `nextRestartAt`,
`restartEpoch`, `restartBackoff`, and the actual execution's `launchHash` for
recovery. These fields describe controller state, not Docker Engine internals.

## Docker and Kubernetes differences

[Docker's policy documentation](https://docs.docker.com/engine/containers/start-containers-automatically/)
describes daemon lifecycle behavior and foreground attachment. Dockube has no
Docker daemon epoch: both `always` and `unless-stopped` preserve an explicit stop
across controller replacement. A controller restart never revives deliberately
stopped work. Compose `deploy.restart_policy` (delay, window, conditions and
attempt semantics) remains rejected; it is not an alias for service `restart`.

Every retry creates a new Pod execution with the same logical container ID and
Service. Pod UID, IP, node and writable image layer can change. Use named PVCs for
state that must survive a retry. Old Pod logs disappear when that Pod is removed;
log history and combined output across automatic retries are unavailable.
Foreground run and attachment end with their attached execution, even when the
policy schedules another execution. Wait binds to one execution; only the latest
termination record is retained, so multiple replacements between observations
can make its result unavailable rather than returning a fabricated exit code.

When an execution disappears without a recorded exit, `no` and `on-failure`
report `ExecutionLostWithoutExitCode` and require an explicit start. Conditional
policies cannot infer a failure code from missing kubelet data. Unconditional
policies recover, but still do not invent an exit code. External Pod deletion
is an execution failure; use `dockube stop` to request a durable logical stop.

Status writes use resource-version conflict protection and Pod removal uses UID
preconditions. Kubernetes provides no transaction spanning CR status and Pod
creation: abrupt failure between a first Pod creation and its first recorded
status can leave uncertain execution history. This is not an exactly-once job
execution guarantee. External removal of finalizers can also lose exit status.

## Validation

`test/e2e/restart-policies.py` compares Docker and minikube retry limits,
nonzero/success results, explicit starts, foreground exit and manual stop. It
also exercises completed Pod deletion without replay, stable Service identity,
external running Pod deletion, controller rollout while stopped, and Compose
policy execution. It requires the installed controller and workload namespace in
the current context, a host Docker CLI, workload Pod deletion permissions, and
permission to restart the `dockube-system` controller Deployment. Normal policy
use needs no additional CLI or controller RBAC. Unit tests cover persisted scheduling across controller
replacement, conflicting status writes, conditional unknown exits, backoff reset,
manual stop cancellation and repeated Pod creation failures without budget loss.

Validated on 2026-12-09 (Asia/Singapore) on the `dockube-ports` minikube profile,
Docker driver, Kubernetes v1.35.1, against the host Docker CLI with
`busybox:1.36`. The final local controller image was
`dockube-controller:restart-policies-final`; the CRD and Deployment were updated
and rollout verified. All six restart-suite groups passed, including controller
replacement, actual external Pod deletion, stable Service UID and final exit
codes. `go test ./...`, `go vet ./...`, CLI/controller builds and the legacy hash
regression passed. The suite removed its workload and Docker fixtures on exit.
