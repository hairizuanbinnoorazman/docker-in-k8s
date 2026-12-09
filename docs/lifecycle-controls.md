# Stop timeouts and removal

Set `DOCKUBE_NAMESPACE=dockube-workloads` or pass `--namespace` in these examples.

```console
dockube run -d --name worker --stop-timeout=15 busybox:1.36 sleep 300
dockube stop --timeout=5 worker
dockube start worker
dockube restart -t 3 worker
dockube rm -f worker
```

The reference commands are Docker
[stop](https://docs.docker.com/reference/cli/docker/container/stop/),
[restart](https://docs.docker.com/reference/cli/docker/container/restart/), and
[rm](https://docs.docker.com/reference/cli/docker/container/rm/).

## Grace configuration

`run` and `create` accept `--stop-timeout SECONDS`. The stored default is ten
seconds when absent. Stop and restart accept `-t/--timeout SECONDS` or the
`--time` alias as a per-command override. Specifying both long names is an
error. Start accepts neither timeout flag because it does not stop a process.
Compose stop and restart accept the same timeout options for their services.

The override does not change the stored default and is cleared before start.
A later stop without a flag uses the container default again. Timeout controls
are excluded from the launch hash: changing them does not itself replace a
running Pod. New Pods receive the stored default as their termination grace;
the controller sends an explicit deletion grace for each stop, including when
an override is longer than that Pod's original default.

Values must be nonnegative integer seconds. Docker's infinite `-1` grace is
rejected because Kubernetes deletion requires a finite value. The technical
maximum is 9,223,285,636 seconds, reserving one day of duration headroom for
CLI/controller waits and runtime request overhead. This is a representation bound, not
an administrator-defined resource policy. Existing namespace quotas and
admission policies continue to apply.

The API stores the default in `spec.stopTimeoutSeconds` and a transient override
in `spec.stopGracePeriodSeconds`. Server schema and controller validation reject
negative/out-of-range values and overrides outside the Stopped desired state.
The CLI uses strict field validation for lifecycle writes so an older CRD
cannot silently discard a new timeout field. Upgrade the CRD and controller
before using the new CLI; a new CRD with an old controller is not a supported
mixed-version configuration.

Inspection exposes explicitly configured defaults as `Config.StopTimeout`, the
effective stored default as `Dockube.StopTimeoutSeconds`, and the pending
per-command override as `Dockube.StopGracePeriodSeconds` (null when absent).
A Created container remains Created when stopped; no Pod or override is needed.
Its stored default still applies when first started.

### Kubernetes timing limits

**These values request Kubernetes deletion grace; they are not exact Docker
signal deadlines.** The CLI uses the Kubernetes API exclusively and does not
send signals through a runtime socket or require a shell/kill binary in an
arbitrary workload image.

The tested kubelet applies a minimum runtime shutdown window even when API
grace is zero. Its [v1.35.1 termination implementation](https://github.com/kubernetes/kubernetes/blob/v1.35.1/pkg/kubelet/kuberuntime/kuberuntime_container.go#L817)
raises grace to that minimum before calling the runtime. A one-second request
can therefore let a handler run longer than one second. A zero request may
still deliver a graceful stop instead of immediately killing a delayed handler.
In the live zero-grace comparison, Docker reported 137 while minikube let the
handler finish with 23. Dockube records that actual result; it never substitutes
137 to make the comparison appear equivalent. Runtime-specific signal handling
and API/controller scheduling also affect observed elapsed time.

Positive grace above the runtime minimum was verified using a five-second TERM
handler: an eight-second override permitted exit 23 despite a stored default
of three seconds. After start cleared the override, the three-second default
again forced exit 137. Generic `--signal`/`--stop-signal` flags remain unsupported.
Exact zero/infinite Docker timing and arbitrary signal delivery cannot be
provided by this Pod-deletion path.

Once a Pod is already deleting, a second stop cannot extend its existing API
deletion deadline. The controller saves the observed process result before
releasing its retention finalizer. Missing node/runtime status remains an
explicit unknown result, with bounded finalizer cleanup as described in the
[execution lifecycle notes](cli-compatibility.md#stop-start-and-execution-identity).
The CLI stop wait budget now covers requested grace plus controller/status
retention overhead; it no longer always times out after a fixed minute for a
longer grace. Cancelling the CLI does not roll back a durable stop request.

## Removal

Plain `rm` now refuses a running, pending, stopping, stale or uncertain execution.
It permits Created containers, stopped resources with no active Pod, and known
terminated executions. The CLI checks controller freshness and the current
owned Pod before a conditional delete. An observed terminal result alone is not
accepted if a replacement Pod is running.

`rm -f` / `rm --force` explicitly permits removing an active or uncertain
execution. This replaces dockube's previous behavior where plain rm always
forced deletion. Existing automation that intentionally removes active workloads
must add `-f`; repository fixture cleanup has been updated accordingly. Volume
and link flags remain unsupported; rm does not delete retained Compose PVCs.

Normal deletion uses logical UID and resource-version preconditions and retries
conflicts after rechecking activity. Force deletion still pins the logical UID
so name reuse during retries cannot redirect it to a new container. Completion
waits track that UID rather than waiting on an unrelated object reusing the
name. Controller Pod deletion also has execution UID preconditions and refuses
objects owned by another resource. These are conditional API operations, not
an atomic transaction across a custom resource, Pod and external actors.

Multiple rm arguments are attempted independently. Successful names are printed
to stdout; failures produce a nonzero command result after later targets have
also been attempted. Already completed removals are not rolled back. User
cancellation stops the remaining batch. An explicit API delete through another
client remains governed by Kubernetes RBAC; this CLI check is not a server-side
security boundary.

### Force deletion is asynchronous

Force removal sends zero Pod API grace and discards the logical history. It
cannot guarantee Docker's immediate SIGKILL behavior: the kubelet minimum and
runtime behavior above still apply. Successful API removal does not prove an
unreachable node has already stopped its process. Unrelated controllers'
finalizers are never stripped. Normal rm's checks use observable Kubernetes
state and cannot independently prove runtime death on a disconnected node.

No new controller RBAC verbs, runtime privileges or service-account tokens on
workload Pods are required. Existing namespace-scoped read/update/delete
permissions apply; non-forced rm also needs Pod get access for its safety check.

## Validation

On 2026-12-09 (Asia/Singapore), `go test ./...`, `go vet ./...`, `make build`,
all E2E shell syntax checks, and `python3 test/e2e/lifecycle-controls.py` passed
on the local `dockube-ports` profile (Kubernetes v1.35.1, Docker driver).
The CRD and controller were updated locally using a static binary in a scratch
image; no cloud deployment or registry push was performed.

The final lifecycle suite covered configured defaults, longer per-command
overrides, reset on start, restart identity and aliases, active rm refusal,
non-forced terminal/Created removal, forced active removal, batch partial
success, Compose stop/restart overrides, inspect configuration, and API rejection
of invalid ranges and override state. Unit tests additionally covered stale Pod
status, a concurrent start after validation, logical UID reuse, UID-aware
removal waits, execution UID deletion preconditions and overflow-safe waits.

The zero-grace result difference was explicitly measured and retained as a
limitation: Docker 137 versus minikube 23 for a delayed TERM handler. It was not
counted as exact signal parity. One-second grace likewise differed when a
two-second handler was allowed to finish by the node. Longer positive grace
and default-reset comparisons passed against Docker.

Existing lifecycle, foreground, interactive, stop/wait, create/inspect, Compose,
ports and port-update suites passed with explicit forced fixture cleanup.
A final namespace inspection confirmed fixture removal. BuildKit and managed
cloud-provider suites were not rerun; the BuildKit fixture cleanup command was
updated to use explicit `rm -f` without changing build behavior.
