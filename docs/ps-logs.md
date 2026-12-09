# Scriptable listing and logs

Set `DOCKUBE_NAMESPACE=dockube-workloads` or pass `--namespace` in these examples.
All commands use Kubernetes APIs; there is no runtime socket or Engine image
store. Reference workflows are Docker's
[container listing](https://docs.docker.com/reference/cli/docker/container/ls/)
and [logs](https://docs.docker.com/reference/cli/docker/container/logs/) commands.

## Labels and listing

```console
dockube run -d --name worker --label team=example busybox:1.36 sleep 300
dockube ps -q --filter label=team=example
dockube ps -a --filter status=exited --filter exited=7
dockube ps --format 'table {{.Names}}\t{{.State}}\t{{.Image}}'
dockube ps -a --format=json
```

`run` and `create` accept repeatable `-l/--label KEY[=VALUE]`. Missing values
become empty strings; the last value for a repeated key wins. Keys and values
must meet Kubernetes label constraints. The `dockube.io/` prefix and
`app.kubernetes.io/managed-by` are reserved and cannot be supplied through these
flags. Labels cannot override controller ownership or Compose project identity.

`ps` supports `-a/--all`, `-q/--quiet`, `--format`, repeatable `-f/--filter`,
`-n/--last`, `-l/--latest`, and `--no-trunc`. There are no positional arguments.
Records are ordered by Kubernetes creation time, newest first, with name order
as the deterministic tie-breaker. API creation timestamps have second precision,
so ordering within one second can differ from Docker. `--last N` with N > 0 and
`--latest` include stopped records; `--last=0` and `--last=-1` mean unlimited and
retain the usual visibility rules. Explicit `--latest` plus `--last`, or quiet
plus format, are rejected rather than silently ignoring an option.

| Filter | Match |
| --- | --- |
| `id=PREFIX` | Logical ID prefix; multiple values are alternatives. |
| `name=PATTERN` | Go regular expression over the name, with or without its leading slash. Plain text matches a substring. Multiple patterns are alternatives. Invalid expressions are errors. |
| `status=VALUE` | `created`, `running`, `restarting`, `exited`, or `removing`; project transitions `pending`, `stopping`, `updating`, and `publisherror` are also accepted. Docker states `paused` and `dead` are valid filters but dockube does not currently generate them. Multiple statuses are alternatives. |
| `exited=CODE` | An observed process result on an exited/stopped resource. Unknown exit codes and initial Created zero defaults do not match. Multiple codes are alternatives. |
| `label=KEY` or `label=KEY=VALUE` | Existence or exact value. Every label clause must match, including repeated keys. |
| `before=CONTAINER` | Creation timestamp strictly before a named container or unambiguous ID prefix. |
| `since=CONTAINER` | Creation timestamp strictly after a named container or unambiguous ID prefix. |

Different filter keys are combined with AND. A status filter includes
non-running resources without requiring `-a`, matching the reference Docker
behavior. An exited-code filter alone does not change default running-only
visibility; use `-a` or a status filter with it.

Before/since anchors are resolved against all managed resources in the current
namespace before other filters are applied. Equal creation timestamps are
neither before nor after one another. Only one anchor per time-filter key is
accepted: reference Docker checks produced inconsistent selection with repeated
anchors, and dockube does not emulate that ambiguity. Unknown keys, including
`ancestor`, are rejected. Image ancestry, health filters, mount/exposed-image
metadata and Engine host-network filters require contracts not yet implemented.

### Output fields

Quiet output is one stable 12-character logical ID per line with no header.
`--no-trunc` preserves requested command text; it does not invent a 64-character
Engine ID. The default table now includes a COMMAND column. Image command
metadata is not fetched: no explicit command/args is shown as `<image default>`.
Requested command text is truncated at 20 characters unless no-trunc is selected.

Templates expose `.ID`, `.Names`, `.Image`, `.Command`, `.CreatedAt`,
`.RunningFor`, `.Status`, `.State`, `.Ports`, and `.Labels`, plus
`{{.Label "key"}}`. The `json`, `join`, `lower`, and `upper` helpers and ordinary
Go template operations are available. CreatedAt uses UTC; RunningFor is elapsed
time since logical resource creation. Status preserves dockube's human-readable
phase display, while State maps normal terminal/stopped phases to `exited`.
Ports describes requested Service mappings; use `port` for allocated endpoints.
Labels includes managed Kubernetes metadata as well as user labels.

`--format=json` emits one JSON object per line. A plain template emits one result
per row without a header; `table TEMPLATE` adds derived column headers and tab
alignment. Literal `\t`, `\n` and `\r` in template text are expanded; quoted
expressions such as printf retain normal Go template escaping. Unknown fields
are errors, and rendering completes before any output is written. Fields such
as Docker network names and container size are omitted rather than fabricated.

## Log selection

```console
dockube logs --tail=all worker
dockube logs -t --since=1h worker
dockube logs --since=2026-12-09T00:00:00.123456789Z --until=2026-12-09T01:00:00Z worker
dockube logs -f --tail=0 --until=-5s worker
```

`logs` supports `-f/--follow`, `-n/--tail`, `-t/--timestamps`, `--since`, and
`--until`. Following a Created container returns no output before its first
start. `--details` and other unlisted flags remain unsupported.

Tail defaults to all. As in Docker, negative or non-integer tail values are
normalized to all, including the explicit value `all`; zero requests no existing
lines. Tail is selected by Kubernetes before client time-window filtering. This
matches the tested Docker combination where tail 2 plus an earlier until bound
can return only one line, rather than the last two lines before that bound.

Time inputs accept RFC3339/RFC3339Nano (with Z or a numeric timezone offset),
local date/time at second or minute precision, a date, Unix seconds with up to
nine fractional digits, or Go durations. Zone-less dates use the CLI's local
timezone. Durations are measured backward from command invocation; negative
durations select a future time. Empty time values disable that bound. Numeric
`--since=0` starts at the Unix epoch. The exact value `--until=0` disables the
upper bound as a Docker special case; `--until=0.0` or an explicit epoch date is
an actual epoch bound and excludes modern logs.

Kubernetes sends since-time queries at second precision. Dockube additionally
filters the timestamped response on the client so a boundary one nanosecond
after a record excludes that record. Kubernetes has no until query field, so
until is applied on the client. Bounds are inclusive at the supplied timestamp.
Timestamp output is padded to nine fractional digits. Without `-t`, internal
timestamps used for filtering are stripped and message data is preserved.
Messages larger than the reader buffer are streamed in fragments without a
fixed Scanner token limit or whole-message buffering.

For follow with a future until bound, dockube closes its own connection at the
deadline, even if no new log line arrives. This is an intentional difference
from the reference Docker build observed in this validation, which kept an idle
follow stream open past that bound. Continuing-output follow/until was also
compared with Docker. User cancellation, transport failures, malformed timestamp
responses and output-write failures remain errors; a normal until deadline is
successful. No automatic reconnect is attempted after Pod replacement.

### Runtime differences

Kubernetes supplies a merged Pod log stream. It cannot reconstruct Docker's
separate stdout/stderr channels, logging-driver attributes, image configuration,
or logs from a Pod already deleted by stop/rm. Reads and follows target the
current execution. Time windows are based on the timestamps and record grouping
reported by the Kubernetes API, not host file timestamps or controller clocks.

Large/partial record grouping can differ: the tested Docker driver produced
nine timestamp prefixes for a 128 KiB line, while the Kubernetes API exposed
one reassembled record. Both preserved the complete message payload. Timestamp
count and window boundaries within runtime-split partial records therefore
cannot be claimed identical to Docker; the API does not expose the original
Docker logging-driver fragment metadata. No runtime socket is accessed to
recover it.

Listing and logging need the same namespace-scoped read permissions already
listed in the README. These additions require no new CRD fields, controller
RBAC or cluster feature gates.

## Validation

On 2026-12-09 (Asia/Singapore), `go test ./...`, `go vet ./...`, `make build`,
and `python3 test/e2e/ps-logs.py` passed against the existing `dockube-ports`
minikube profile (Kubernetes v1.35.1, Docker driver) and real host Docker.
Checks compared name/status/exit/label/time filters, combinations and ordering,
last/latest, quiet IDs, JSON/templates/tables, reserved-label rejection before
mutation, tail defaults/fallbacks, empty bounds, epoch sentinel handling,
inclusive timestamp windows, and a since bound one nanosecond after a record.
They also covered zero-padded timestamps, active-output until deadlines,
dockube's idle deadline, cancellation and complete 128 KiB payload preservation.

The reference idle Docker follow stream required bounded termination in the
comparison harness; this was recorded explicitly rather than counted as matching
behavior. Separate probes found varying Docker results for repeated before/since
anchors, so the CLI rejects those ambiguous combinations. Runtime partial-record
prefix counts were measured and documented above.

Existing lifecycle, foreground, interactive and create/inspect E2E regressions
also passed. No controller/CRD redeployment, new RBAC, registry push or cloud
access was needed for this step. BuildKit and cloud-provider suites were not
rerun. Validation fixtures are removed by the scripts on exit.
