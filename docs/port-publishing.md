# Port publishing and Docker compatibility

`dockube run -p` publishes through a Kubernetes Service. It does not open a
listener on the machine running the CLI. Workload Pods keep their restricted
security context; publishing requires neither host networking nor host ports.

## Run and discover endpoints

```bash
export DOCKUBE_NAMESPACE=dockube-workloads
# Fixed node port; the default mode is nodeport.
dockube run -d --name web -p 32080:8080 busybox:1.36 \
  sh -c 'mkdir -p /tmp/www; echo hello >/tmp/www/index.html; httpd -f -p 8080 -h /tmp/www'
dockube port web
dockube port web 8080/tcp
# On Linux with a reachable Minikube node IP:
curl "http://$(dockube port web 8080)/"

# Automatic allocation from the cluster's NodePort range:
dockube run -d --name auto -p 8080 busybox:1.36 sleep 300
# Multiple flags, equal-length ranges, TCP and UDP are supported:
dockube run -d --name ports -p 32081:8081/tcp -p 32082:8082/udp \
  -p 32083-32084:8083-8084 busybox:1.36 sleep 300

# Conventional low/external port numbers use a LoadBalancer IP or DNS name:
dockube run -d --name public --publish-mode loadbalancer -p 8080:8080 \
  busybox:1.36 httpd -f -p 8080
# Cloud provisioning is asynchronous; port reports pending until an address exists.
dockube port public
# Minikube LoadBalancer addresses require a separate `minikube tunnel` process.

# For localhost TCP access, keep this command running in a separate terminal:
dockube port-forward web 8080:8080
curl http://127.0.0.1:8080/
# Let the OS choose a free local port (printed on startup):
dockube port-forward web :8080
```

`port-forward` works with any running managed container, including one created
without `-p`. It forwards TCP through the Kubernetes API, defaults to localhost,
and supports `--address`. It ends when interrupted or the Pod connection ends;
restart it after Pod replacement. It requires `create` on `pods/portforward`.
It is independent of the published Service and does not provide UDP forwarding.

## Comparison with Docker

| Operation | Docker | dockube |
| --- | --- | --- |
| `run -p 32080:8080` | Maps a Docker host port | Maps a node port on the Kubernetes nodes; `port` reports the active Pod's node IP |
| `run -p 8080:80` | Maps host port 8080 | Use `--publish-mode loadbalancer` for port 8080 on the LB address, or `clusterip` for internal-only access; default NodePort rejects ports outside the cluster's configured range (usually 30000–32767) |
| `run -p 8080` or `-p :8080` | Allocates a host port | Allocates a cluster-wide NodePort; resolve it with `port` |
| Repeated `-p`, matching ranges, `/tcp`, `/udp` | Supported | Supported; provider restrictions can limit mixed-protocol LoadBalancers |
| `-p 127.0.0.1:8080:80` / IPv6 host bindings | Binds a host interface | Rejected explicitly; use `port-forward --address` for local TCP access |
| Port collision | `run` fails synchronously | Controller reports `PublishError` and its API error in `.status.reason`; `port` and foreground `run` surface it. Detached `run` returns before reconciliation |
| `stop` / `start` / `restart` | Retains mapping configuration | Retains the Service and allocated NodePort; no backend while stopped, brief interruption during replacement |
| `rm` | Removes mapping | Deletes the owned publishing Service and Pod; provider finalizers may take longer to release a cloud LB |
| `ps` | Shows host mappings | Shows requested mappings and `auto`; `port` resolves actual allocated endpoints |
| `-P` / image `EXPOSE` discovery | Publishes image-exposed ports | Unsupported; specify `-p` explicitly |
| `run -e NAME=value`, `-e NAME`, `-w DIR`, `--entrypoint PROGRAM` | Sets environment, cwd, entrypoint | Supported; environment inheritance reads the CLI process's environment |

No Docker daemon/socket is introduced. Foreground `run` still waits for exit
without attaching output, and workloads still run as UID 65532. Images must
support that UID. Docker networking, bind mounts, and other unsupported flags
retain their existing limitations.

Services reserve their NodePorts cluster-wide. A published port can be reachable
on additional nodes/interfaces, subject to kube-proxy, routes, and firewalls.
`port` reports an address, not a reachability guarantee. Docker-driver Minikube
node addresses may not be directly reachable on macOS/Windows; use the explicit
TCP forwarding command there. `clusterip` endpoints are reachable inside the
cluster/network only. Source IP preservation, IPv6-only clusters, multi-node
routing, and cloud LoadBalancer traffic have not been validated by this change.

## Compose

Existing Compose projects retain their internal-only DNS Services. Opt into a
publishing backend when applying a project:

```bash
dockube compose -f compose.yaml --publish-mode nodeport up -d
# For cloud mappings such as 8080:80:
dockube compose -f compose.yaml --publish-mode loadbalancer up -d
dockube port PROJECT-SERVICE
```

Only Compose `ports` are published; `expose` remains internal. Supply the same
mode on subsequent `up` calls; omitting it removes the extra publishing Service.
The original DNS Service remains separate. Compose host IP bindings and SCTP
remain unsupported. Each workload gets one publishing Service, so different
cloud workloads can each publish the same frontend port on separate LB addresses.

## Verification

Run `go test ./...`, `go vet ./...`, `make build`, then
`bash test/e2e/ports.sh` against an installed Minikube controller. The integration
script requires Docker, Python 3, curl, a reachable node IP, and unused test
ports 32180–32186; it removes its own resources. It compares real TCP response
payloads and UDP echo datagrams against the Docker command, and checks allocated
ports, lifecycle stability, ranges, conflicts, forwarding, Compose, and cleanup.
`bash test/e2e/port-updates.sh` additionally verifies repeated automatic
publications and stable allocations when mappings are reordered, without
replacing the Pod. See [the validation record](port-validation-2026-12-08.md) for executed results.

References: [Docker publishing](https://docs.docker.com/engine/network/port-publishing/),
[Kubernetes Services](https://kubernetes.io/docs/concepts/services-networking/service/).
