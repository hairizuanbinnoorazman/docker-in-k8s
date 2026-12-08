# Docker publishing compatibility validation — 2026-12-08

## Environment

- Linux amd64; Go `1.26.1`.
- Host Docker Engine `29.10.1`; Minikube `1.38.1`, Docker driver.
- Isolated profile `dockube-ports`, Kubernetes `v1.35.1`, node runtime Docker `29.2.1`.
- Restricted workload namespace, standard namespace-scoped controller RBAC.
- Controller built from the current source as a static Go binary, packaged in a
  local scratch image, loaded into Minikube and verified by Deployment rollout.
  Cloud image registry pushes were not performed.
- Test image `busybox:1.36`, shared between Docker and Minikube.

The existing `minikube` profile failed startup because kubelet could not load its
bootstrap credentials. Its data was retained; a fresh isolated profile was used
for these checks. No GKE/EKS cluster was accessed for this change.

## Executed checks

| Check | Result and scope |
| --- | --- |
| `go test ./...` | Pass; API serialization/parsing, Service generation/ownership, reconciliation, allocation retention, backend transitions, CLI flags/output, Compose translation, and existing tests |
| `go vet ./...` | Pass |
| `make build` | Pass; CLI and controller binaries |
| `bash test/e2e/ports.sh` | Pass; real TCP/UDP Docker comparisons plus publishing lifecycle, conflicts, forwarding, Compose and cleanup |
| `bash test/e2e/port-updates.sh` | Pass; repeated automatic mappings, stable ports after reordering, unchanged Pod UID, pending LB diagnostics, and LoadBalancer → ClusterIP transition through the real Kubernetes API |
| `bash test/e2e/lifecycle.sh` | Pass; existing run/list/logs/exec/stop/start/restart/remove regression suite |
| `bash test/e2e/compose.sh` | Pass; existing DNS/config/secret/PVC/resource/healthcheck/update/lifecycle/cleanup regression suite |
| Cloud manifest rendering | Pass for GKE, EKS Auto Mode, and EKS with AWS Load Balancer Controller; concrete image references and provider class flags inspected |
| Cloud manifest schema dry-run | Pass against local Minikube; this is not GKE/EKS runtime validation |
| Shell syntax and `git diff --check` | Pass |

## Docker comparison evidence

The publishing integration script ran actual `docker run -p` commands alongside
`dockube run -p`. Fixed TCP frontends returned the same `port-parity` HTTP body.
UDP frontends echoed identical `udp-parity` datagrams. Docker and dockube produced
the same environment/cwd/entrypoint output: `hello|inherited|/tmp`.

Additional checks proved:

- An automatically allocated NodePort served traffic, became unavailable while
  stopped, and retained its endpoint across start/restart.
- Matching port ranges produced the requested individual mappings.
- A duplicate port was rejected synchronously by Docker and asynchronously by
  dockube with `PublishError`; `port` surfaced the API error. Stopping a failed
  publication still succeeded.
- TCP forwarding allocated an ephemeral localhost listener and returned the same
  HTTP body through the Kubernetes API.
- Compose opt-in NodePort publishing served traffic and `down` removed it.
- `rm` removed the owned publishing Service.
- Two automatic frontends could target the same container port and both served
  traffic. Adding a mapping before them retained both allocated ports and did
  not replace the Pod.
- A local LoadBalancer Service reported its pending address, then changed to
  ClusterIP without retaining forbidden LB fields or NodePorts.

## Limits

The default NodePort frontend uses Kubernetes node addresses and the cluster's
allowed port range, unlike Docker's host interface and port range. Low frontend
ports require an explicit LoadBalancer or ClusterIP backend. Localhost access is
an explicit long-running TCP `port-forward` command; host IP publish bindings,
UDP forwarding, `-P`, and image `EXPOSE` discovery remain unsupported.

Cloud LB provisioning, public/private network configuration, external LB traffic,
cloud deletion, IPv6-only networking, and multi-node behavior were not tested.
GKE/EKS overlays are prepared deployment code with documented prerequisites;
local rendering/schema checks do not establish provider compatibility. Existing
build E2E suites were not rerun because the BuildKit implementation is unchanged.
