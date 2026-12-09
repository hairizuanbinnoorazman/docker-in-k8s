# Create and inspect

```console
dockube --namespace dockube-workloads create --name task -e MESSAGE=hello busybox:1.36 sh -c 'echo "$MESSAGE"'
dockube --namespace dockube-workloads inspect task
dockube --namespace dockube-workloads inspect -f '{{.State.Status}} {{.Config.Image}}' task
dockube --namespace dockube-workloads start task
dockube --namespace dockube-workloads wait task
```

`create` accepts the supported `run` configuration flags: name, environment,
working directory, program entrypoint override, stdin/TTY, and publishing.
It returns the stable logical container ID. It creates only a DockerContainer;
there is no Pod, Service allocation, image pull or image existence check until
start. Kubernetes name and admission constraints still apply. `-d` is a run
flag and is rejected by create. `create -it` can be called without a local TTY
because it does not attach a session.

A Created container appears in `ps -a` but not `ps`. As with Docker, `stop`
leaves it Created, `wait` returns the initial value 0, and `logs` (including
follow) returns no output before first start. This initial zero does not mean
that a process has executed. `start` or `restart` begins the first execution
without changing the logical ID. The API rejects transitions from an existing
Running/Stopped resource back to Created. Remove it and create a new object if
a new identity is needed.

## Inspection contract

`inspect CONTAINER [...]` accepts names or unambiguous logical ID prefixes and
returns a JSON array in argument order. `--type=container` is accepted; other
object types and engine-specific flags such as `--size` are rejected. All
objects and templates are resolved before emitting output, so a lookup or
format error does not leave a partially rendered JSON document.

This is a documented Docker-shaped subset with Kubernetes extensions. It is
not a Docker Engine inspect response. `Dockube.SchemaVersion` is
`dockube.inspect/v1alpha1`; consumers should ignore additional fields and treat
incompatible changes to this alpha schema as possible.

| Field | Meaning |
| --- | --- |
| `Id` | Stable 12-character logical ID, retained across replacement Pods. |
| `Name` | Logical name prefixed with `/`, as in Docker inspection. |
| `Created` | Kubernetes resource creation timestamp. |
| `State.Status` | `created`, `running`, or `exited` for normal lifecycle states. Kubernetes transitions can also report `pending`, `stopping`, `updating`, or `publisherror`. |
| `State.Running` | Whether the last observed logical phase is Running. Check `Dockube.StatusCurrent` when status freshness matters. |
| `State.ExitCode` | Recorded main process result, zero before an exit (including Created/Running), or `null` when a terminated execution's result is unavailable. |
| `State.Error` | Failure reason when there is no known process exit code. A normal nonzero process result is reported through ExitCode. |
| `State.StartedAt`, `State.FinishedAt` | Observed main process timestamps; `0001-01-01T00:00:00Z` when absent. Scheduling a Pod does not itself count as starting its main process. |
| `Config.Image` | Requested image reference, not a resolved digest. |
| `Config.Entrypoint`, `Config.Cmd` | Explicit command/argument overrides stored in the workload. Image entrypoint/CMD defaults are not fetched or expanded. |
| `Config.Env` | Requested literal `NAME=value` entries. Image-defined environment defaults are not expanded. |
| `Config.StopTimeout` | Explicitly configured default stop timeout, omitted when unset. The effective default and transient override are `Dockube.StopTimeoutSeconds` and `Dockube.StopGracePeriodSeconds`. See [lifecycle controls](lifecycle-controls.md). |
| `Config.WorkingDir`, `Config.OpenStdin`, `Config.Tty`, `Config.Labels` | Requested working directory, stdin/TTY settings and resource labels. |
| `Dockube.Namespace`, `Dockube.Phase`, `Dockube.DesiredState` | Kubernetes namespace, observed logical phase, and desired lifecycle state. |
| `Dockube.Generation`, `Dockube.ObservedGeneration`, `Dockube.StatusCurrent` | API generation, last controller observation, and whether it is current. A missing/mismatched current Pod also sets StatusCurrent false. |
| `Dockube.ExecutionID` | Current or most recent Pod UID, distinct from the stable logical ID. |
| `Dockube.HasExitCode` | Whether State.ExitCode comes from a recorded process result rather than an initial default. |
| `Dockube.Pod` | Current Pod name, UID, phase, Pod IP and node name, or `null` when absent. A Pod from another execution is never substituted. |
| `Dockube.PublishedPorts`, `Dockube.PublishMode` | Requested Service mappings/backend. Use `port` to resolve allocated endpoints. |
| `Dockube.Mounts` | Requested PVC/ConfigMap/Secret mount references and targets, without reading mounted contents. |
| `Dockube.EnvReferences` | Non-literal environment references such as SecretKeyRef, without reading referenced values. |

Fields such as host PID, host filesystem paths, Engine image IDs, container
size, and Docker network identities are omitted because dockube cannot provide
their Docker meaning. In particular, Pod addresses and Service endpoints are
not inserted into Docker `NetworkSettings` or host-port structures. Unknown
fields in a format template fail rather than returning invented host data.
Explicit literal environment values remain visible, as in Docker inspect;
referenced Kubernetes Secrets are never dereferenced by this command.

Inspection requires get/list access to DockerContainers and get access to the
current Pod. A created or stopped container with no current Pod needs no Pod
lookup. Read-only inspection never creates, patches or deletes resources.

## Formats

`-f/--format` renders one Go template per container, with a newline after each
result. Built-in template operations and the `json`, `join`, `lower`, and
`upper` helpers are available. Map lookups normally fail for missing keys;
Go's explicit `index` function retains its standard missing-key behavior.
`--format=json` emits one compact JSON object per line instead of an array.

```console
dockube inspect -f '{{.Id}} {{.Name}} {{.State.Status}}' task
dockube inspect -f '{{json .Config.Cmd}}' task
dockube inspect --format=json task another-task
```

## Image entrypoint behavior

For newly created `run`/`create` resources, arguments after IMAGE replace the
image CMD while preserving its ENTRYPOINT. `--entrypoint PROGRAM` explicitly
overrides the image entrypoint. Empty `--entrypoint ''` is rejected: Kubernetes
cannot express resetting an unknown image entrypoint through an empty command.
Existing resources retain their previously stored command/argument mapping;
they are not silently rewritten on controller upgrade. Inspection reflects that
stored mapping, and does not infer the original flags or image defaults.


## Validation

On 2026-12-08, `go test ./...`, `go vet ./...`, `make build`, and
`python3 test/e2e/create-inspect.py` passed using the local `dockube-ports`
minikube profile (Kubernetes v1.35.1, Docker driver). The updated CRD and
controller were deployed locally; a prebuilt BusyBox-based image fixture was
loaded into the node to compare actual Docker and dockube ENTRYPOINT/CMD
behavior. No cloud deployment or registry push was required.

The suite covered no workload allocation before start, Created state and
initial wait/log/stop behavior, name/ID lookup, stable identity through start,
live Pod UID metadata, state/config fields compared with Docker, templates and
JSON formats, multiple objects, rejection of unknown host fields, retained exit
codes, and server rejection of a transition back to Created. Entrypoint tests
covered image defaults, replacement CMD arguments, explicit entrypoint override
and entrypoint override without command arguments. Unit tests also verified
Secret references are not read and unrelated replacement Pod data is excluded.

The existing lifecycle, foreground, interactive and stop/wait E2E suites also
passed after the shared run parser changed. The final rebuilt CLI passed the
create/inspect suite again after the Created-wait guard was added. Namespace
checks confirmed removal of all test workloads, Services, PVCs, Secrets and
temporary RBAC; only the baseline namespace configuration remained. BuildKit
and cloud-provider suites were not rerun for this change.


Restart inspection also exposes `.RestartCount`, `.State.Restarting`, and
`.HostConfig.RestartPolicy.{Name,MaximumRetryCount}`. See
[restart policies](restart-policies.md) for reset, backoff and recovery semantics.
The HostConfig object contains only this supported policy subset.
