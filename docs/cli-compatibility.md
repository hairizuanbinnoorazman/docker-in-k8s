# Docker CLI compatibility follow-up

The [README matrix](../README.md#compatibility-matrix) is the current command
contract. This follow-up compares common single-container workflows with Docker
and records implementation priorities after the publishing work.

## Implemented in this follow-up

- Foreground `run` follows current Pod logs, including output from processes that
  finish before the controller observes Running. It emits process output instead
  of a logical container ID and returns the process exit code.
- Interactive `run -i`, `run -it`, and `attach` connect to the original process
  through `pods/attach`. TTY sessions support raw mode, resize and default
  Ctrl-P Ctrl-Q detachment. `attach --no-stdin` observes output without stdin.
- `exec` uses the same terminal raw mode and resize support and returns the remote
  process exit code instead of converting every failure to status 1.
- `wait CONTAINER [...]` resolves names and unambiguous ID prefixes, waits for
  completion or explicit stop, and prints recorded exit codes in argument order. A
  workload's nonzero exit code does not itself make the `wait` command fail.
- Stop records the main process exit status before releasing its Pod. Start can
  create a new execution after natural completion, and waiters distinguish old
  and new executions across restart using Pod UIDs and observed generations.
- API, publication, log-read, and missing-exit-status failures remain errors;
  missing exit codes are never reported as a successful process exit.

Docker reference behavior:
[run](https://docs.docker.com/reference/cli/docker/container/run/),
[wait](https://docs.docker.com/reference/cli/docker/container/wait/),
[attach](https://docs.docker.com/reference/cli/docker/container/attach/).

## Remaining differences and implementation order

| Priority | Gap | Required next work |
| --- | --- | --- |
| 1 | Interactive startup and OS signals | Attach starts after the main process starts, so early output can be missed. A startup/attachment handshake would be needed to remove this race. Generic OS signal proxying and custom detach keys remain unavailable. TTY Ctrl-C is handled by the remote terminal. |
| 2 | Termination history and recovery | Stop now retains observed exit status and wait binds to Pod execution identity. Only the latest termination is retained; more than one replacement between polls can make an old result unavailable. Node failure, missing kubelet status, or external finalizer removal can also prevent capture; these remain explicit errors. |
| 3 | Effective image configuration in inspect | Create and a documented inspect subset are available. Image entrypoint/CMD/environment defaults and resolved image digests are not fetched. Engine host paths, PID and Docker network identities have no equivalent in the supported architecture. |
| 4 | Remaining listing/logging differences | Quiet/filter/template/JSON/table listing, labels and timestamped log windows are implemented. Image ancestry and Engine network/size metadata, separate log channels, deleted-Pod log retention, and Docker partial-record grouping remain unsupported. See [listing and logs](ps-logs.md). |
| 5 | Remaining lifecycle controls | Finite stop/restart grace, stored stop defaults and guarded/forced removal are implemented. Kubernetes minimum grace prevents exact Docker zero-timeout signals. Restart policies and conservative missing-Pod recovery are implemented; see [restart policies](restart-policies.md). Infinite stop grace, arbitrary kill/signal controls and automatic removal remain unavailable. See [lifecycle controls](lifecycle-controls.md). |
| 6 | Resources and storage for `run` | Run/create `-v` reuses namespace PVCs or provisions missing claims as 1 GiB ReadWriteOnce, with explicit retention; see [volumes](volumes.md). Single-container resource flags remain unavailable. Host bind mounts remain outside the supported security model. |

Build and Compose have separate support matrices in the README and
[build checklist](build-compatibility-checklist.md). Docker's Engine API, local
image store, runtime socket, privileged workloads and host namespaces remain
outside the project contract. Service publication uses Kubernetes addresses;
localhost access uses an explicit long-running port-forward.

## Validation

`test/e2e/foreground.sh` compares actual Docker and dockube output and exit codes
for BusyBox processes exiting 0 and 7. It also checks detached ID-prefix wait,
multiple wait arguments, output arriving before process completion, and exec
status 23. The test uses the installed controller and requires a pre-provisioned
workload namespace. Its fixtures are removed on exit.

Validated on 2026-12-08 against the existing `dockube-ports` minikube profile
(Kubernetes v1.35.1, Docker driver) with `busybox:1.36`. `go test ./...`,
`go vet ./...`, `make build`, and the existing `test/e2e/lifecycle.sh` passed.
For interactive stdin EOF, the updated controller was compiled as a static Go
binary, packaged in a local scratch image, loaded into minikube, and verified by
Deployment rollout. No remote registry push or cloud deployment was performed.
Build E2E suites were not rerun for the lifecycle/streaming changes. Compose and
publishing suites were rerun for the later execution-retention follow-up.

The new `test/e2e/foreground.sh` passed on that profile, including identical
Docker/dockube output and status 0/7, detached wait status 13, ordered multi-wait
output, live log delivery before completion, and exec status 23. The first test
iteration exposed a test timing assumption: Pod logs can be available before the
controller records Running. The test now waits for that status before exec.


## Interactive behavior

```console
printf 'hello\n' | dockube --namespace dockube-workloads run -i busybox:1.36 cat
dockube --namespace dockube-workloads run -it --name shell busybox:1.36 sh
# Ctrl-P Ctrl-Q detaches; the process remains available.
dockube --namespace dockube-workloads attach shell
dockube --namespace dockube-workloads attach --no-stdin shell
```

Interactive foreground run and attach require `create` on `pods/attach` in
addition to the logical-object and Pod reads in the README's user RBAC table.
Exec uses `pods/exec`; attach does not require exec permission. The controller
needs no additional RBAC. Workload Pods continue to run without service-account
tokens, runtime sockets, host mounts or privilege escalation.

- `run -i` supports piped input. Non-TTY stdin uses Kubernetes `stdinOnce`, so
  EOF or disconnect permanently closes that execution's stdin. Restart creates
  a fresh execution with fresh stdin.
- `run -it` and TTY attach require a real local terminal when forwarding stdin.
  Invalid piped `run -it` input is rejected before creating a workload. Exec
  also rejects piped stdin with `-it`. `attach --no-stdin` works with redirected
  input, including for TTY workloads.
- TTY stdin stays open across detach and disconnect. Ctrl-P Ctrl-Q is consumed
  locally by run/attach and returns status 0 without stopping the process.
  Other control bytes are forwarded; Ctrl-C uses the remote terminal's normal
  signal handling. Custom detach keys and generic OS signal proxying are
  unsupported; their flags are rejected.
- Cancellation closes the connection and restores local terminal settings. It
  does not request a container stop. A non-TTY process can still terminate when
  its stdin closes. A remote process controls how it responds to TTY signals.
- TTY output is merged by the remote terminal; non-TTY attach keeps stdout and
  stderr separate. Non-interactive foreground run uses merged Pod logs so it
  can capture output from fast processes. `run -t` without `-i` also uses logs.
- Attach connects after the main process starts and does not replay earlier
  output. An interactive process that already terminated before observation
  falls back to logs. A process that exits during connection establishment can
  cause an attach error; inspect its logs and recorded status with `logs` and
  `wait`. Automatic reconnect could duplicate input and is not attempted.
- Normal run/attach completion returns the recorded process exit code. Removed
  Pods, lost connections and API failures are errors. Exit status after an
  explicit stop is retained when kubelet reports it; unavailable status is an
  error rather than a synthetic success.

The interactive follow-up also passed `python3 test/e2e/interactive.py` on the
same minikube profile. It compared piped `cat` input/output and EOF with Docker,
verified pre-creation rejection of piped `-it`, attached by ID prefix to a
detached process with separate stdout/stderr and exit code 9, and used actual
local PTYs to verify 24x80 → 40x100 resize, detach/reattach, restored terminal
settings, cancellation, TTY Ctrl-C and exec status 42, and attach status 17.
A temporary namespace Role allowed `get/list` on DockerContainers, `get` on Pods
and `create` on `pods/attach`: its service account could observe and complete
attach but received Forbidden for exec. Test credentials and RBAC were removed.


## Stop, start and execution identity

New managed Pods carry `dockube.io/execution-status`. On stop or a configuration
replacement, the controller requests normal Pod termination and retains the Pod
until it saves the main process termination status in the DockerContainer.
It then releases its Pod finalizer and completes deletion. Root status includes
`executionID` (the Pod UID), `observedGeneration`, and current `exitCode` when
known. A bounded `lastTermination` record keeps the execution ID, exit code,
reason and completion timestamp for the most recent terminated execution.
No process environment, log contents or credentials are stored in this record.

`wait` binds to an execution, consumes its matching retained result even if the
next Pod has already started, and rejects a stale root result after a new start
request. Foreground run and attach also wait for the execution to which their
streams were connected. Root exit fields are cleared for the new Pod. The
internal `spec.runRequest` token distinguishes explicit starts after natural
completion; starting a running container remains idempotent. The main process
can terminate before the Pod phase changes: logical phase and start decisions
therefore honor its termination state and recorded code. Concurrent start calls
preserve a request that the controller has not observed yet. Compose lifecycle
commands share this logic, and repeated Compose apply preserves the token.

A never-started process has no process exit code. If kubelet never reports a
termination, the controller releases only its own Pod finalizer 30 seconds after
the API deletion grace deadline (or immediately for an unscheduled Pod). It
retains `TerminationStatusUnavailable` and no invented exit code. Kubelet
`ContainerStatusUnknown` records are also treated as unknown, even when kubelet
supplies a synthetic code 137 with no actual process completion timestamp. The same
unknown-result rule applies to legacy Pods already deleted before capture.
The logical stopped resource remains available for inspection and restart.
An external finalizer can still hold deletion; dockube never removes another
controller's finalizer. Normal stop uses the configured finite grace (ten seconds by default), with
per-command overrides and runtime timing limits described in
[lifecycle controls](lifecycle-controls.md).

Kubernetes background behavior is described in the
[Pod termination lifecycle](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-termination).
These checks use a real node reporting terminal Pod status; a partitioned-node
scenario is covered by the bounded-cleanup unit test, not a live chaos test.

Upgrade the CRD and controller together before using the new CLI start/wait
behavior. The CRD adds the optional `spec.runRequest` field; existing objects
remain valid. A legacy Pod receives the retention finalizer before the
controller requests its deletion. `rm` deliberately discards history and releases only dockube's execution
finalizer. Plain rm now protects active/uncertain executions; `rm -f` explicitly
permits force removal.
During uninstall, remove managed workloads while the controller is still
running, then remove the controller and CRD. If the controller is unavailable,
restore it first so it can finish saving status and releasing finalizers.
Manually removing the finalizer gives up the exit-status retention guarantee.
Before downgrading to a controller that does not recognize the execution
finalizer, drain its managed workloads using the current controller. Older
controllers cannot release that finalizer.

The stop-retention follow-up passed `go test ./...`, `go vet ./...`, `make build`
and `python3 test/e2e/stop-wait.py` on `dockube-ports` (Kubernetes v1.35.1,
Docker driver) on 2026-12-08. Real Docker and dockube both reported exit 23 for
an installed TERM trap and exit 137 for a process ignoring TERM. Checks covered
wait before stop, wait after Pod deletion, a waiter spanning restart, a new
waiter remaining blocked for the new execution, stable logical identity and
changed Pod UID, start after natural exit 7, retained exit 7 after stop, and no
fabricated result for an image-pull failure that never started a process.

The image-pull check initially exposed kubelet's synthetic `ContainerStatusUnknown`
137 result. A separate completion/start assertion exposed the intermediate
state where the main process has exited but the Pod phase is still Running.
Both now have regression coverage and passed the complete live stop suite.

The existing lifecycle, foreground, interactive, Compose, ports and port-update
E2E suites passed during this follow-up. The final controller build (including
the main-process completion fix) passed the complete stop/wait suite and a
fresh Compose run covering repeated apply, config replacement, stop/start,
restart, DNS/config/secret/PVC checks, retained volumes and down cleanup.
Test workloads and PVCs were confirmed absent afterward. BuildKit and live
node-partition/forced-finalizer-removal tests were not run for this change.


## Create and inspect follow-up

`create` stores a distinct Created lifecycle state and starts no Pod or
publishing Service. `inspect` supplies JSON and Go templates over a documented
Docker-shaped subset with a versioned Dockube extension. See
[create and inspect](inspect.md) for flags, schema, state defaults, permissions
and differences from Docker. Shared run/create parsing now preserves image
ENTRYPOINT when COMMAND arguments replace image CMD; existing objects retain
their stored command mapping. The controller records main-process timestamps
rather than treating Pod scheduling as a process start.

The create/inspect follow-up passed Go tests/vet/build, the new Docker/minikube
create/inspect and image-entrypoint suite, and existing lifecycle, foreground,
interactive and stop/wait regressions on `dockube-ports`. The final CLI reran
create/inspect successfully after adding the immediate Created wait and bound
execution guard. Test workload resources were removed. The detailed schema and
validation scope are in [inspect.md](inspect.md).


## Listing and logs follow-up

`ps` now supports quiet output, supported filters, last/latest, templates, JSON,
tables and no-trunc command text. Run/create accepts validated labels with
reserved ownership fields protected. Logs support tail-all normalization,
nanosecond-padded timestamps, since/until time windows and explicit follow
cutoff. See [ps-logs.md](ps-logs.md) for grouping rules, time formats, runtime
limits and the measured idle-follow difference from the reference Docker build.
These are CLI changes and use the existing CRD/controller installation.

On 2026-12-09 (Asia/Singapore), Go tests/vet/build, `test/e2e/ps-logs.py`, and
existing lifecycle, foreground, interactive and create/inspect suites passed
on local minikube. New comparisons covered filter combinations, labels,
scriptable output, timestamp precision through the real log API, tail ordering,
active/idle until behavior, cancellation and large payloads. The reference
Docker idle-follow hang and different partial-record grouping are explicitly
documented, not claimed as exact parity.

## Lifecycle controls follow-up

Finite configured stop defaults, stop/restart timeout overrides (including
Compose), guarded plain removal and explicit forced removal are implemented.
Timeout writes use strict schema validation, controller deletion requests are
UID-bound, and normal rm additionally checks version/freshness and live Pod
state. Batch rm continues to later targets and reports partial failure.
See [lifecycle controls](lifecycle-controls.md) for flags, migration, controller
upgrade requirements, range/state rules and force-deletion semantics.

On 2026-12-09 (Asia/Singapore), Go checks/build, final lifecycle-controls E2E,
and existing lifecycle, foreground, interactive, stop/wait, create/inspect,
Compose and publishing regressions passed on local minikube. The tests also
recorded an unavoidable public-API timing difference: kubelet can preserve a
minimum graceful shutdown window for zero/one-second requests. Actual process
results were preserved, rather than inventing Docker-equivalent signal results.


## Restart policy follow-up

Run/create `--restart` and Compose service `restart` now support `no`,
`on-failure[:N]`, `always` and `unless-stopped`. Retry authorization, counts,
backoff and execution identity persist in status. Completed work with the default
`no` policy is no longer replayed when its Pod disappears. Conditional recovery
requires a known process exit; lost results are reported explicitly. See
[restart policies](restart-policies.md) for the supported fields, tests and
controller/daemon, writable-layer and log-history differences.

## Final minikube regression

On 2026-12-09 (Asia/Singapore), the final controller image
`dockube-controller:restart-policies-final` passed all eleven affected E2E suites
on the `dockube-ports` minikube profile (Docker driver, Kubernetes v1.35.1):

- `restart-policies.py`: Docker comparisons, bounded retries, manual start/stop,
  stable Service identity, external Pod deletion, controller rollout and Compose.
- `lifecycle.sh`, `foreground.sh`, `interactive.py`, `stop-wait.py`:
  lifecycle, process results, streams, terminal behavior and execution identity.
- `lifecycle-controls.py`, `create-inspect.py`, `ps-logs.py`: timeout/removal
  controls, image command semantics, inspection, listing and log windows.
- `ports.sh`, `port-updates.sh`, `compose.sh`: publication, allocation updates,
  project lifecycle, configuration, secrets, DNS and PVC behavior.

`go test ./...`, `go vet ./...`, both binary builds and `git diff --check` passed.
The final Deployment had one ready/available replica. After cleanup, the workload
namespace contained no DockerContainer objects, Pods, Services, PVCs, Secrets or
test RBAC; its root CA ConfigMap, default ServiceAccount and original controller
Role/RoleBinding remained. The minikube profile stayed running. No cloud or
remote registry deployment was performed. Build-specific E2E suites were not
rerun for this CLI/controller follow-up.
