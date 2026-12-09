# Volumes for run and create

`dockube run` and `dockube create` accept repeatable `-v` / `--volume`:

```console
dockube --namespace dockube-workloads run -d --name writer \
  -v app-data:/data busybox:1.36 sh -c 'echo hello > /data/message; sleep 300'
dockube --namespace dockube-workloads create --name reader \
  --volume app-data:/data:ro busybox:1.36 cat /data/message
dockube --namespace dockube-workloads start reader
dockube --namespace dockube-workloads logs reader
```

The syntax is `CLAIM:/absolute/container/path[:ro|rw]`. The source is a
PersistentVolumeClaim in the workload namespace, with its exact Kubernetes name.
Missing claims are created automatically with a 1 GiB storage request,
`ReadWriteOnce` access mode, and the cluster's default StorageClass. Existing
claims are reused without changing size, access mode, StorageClass or ownership.
Omitted mode means read-write. Mount targets are normalized;
duplicate targets are rejected. A claim can be mounted at multiple targets.
Mounts are visible through `inspect --format '{{json .Dockube.Mounts}}' NAME`.

No separate setup is needed when the cluster has a working default StorageClass.
To choose a different size, access mode or StorageClass, provision the claim
before using either command, for example:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: app-data
  namespace: dockube-workloads
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 1Gi
```

Apply with `kubectl apply -f pvc.yaml`. This example uses the cluster's default
StorageClass; choose an explicit `storageClassName` when required by the cluster.
The CLI identity needs `get` on `persistentvolumeclaims` in that namespace and
`create` when a claim is missing, in addition to normal lifecycle permissions.
The controller needs no additional RBAC, and no CRD or controller upgrade is
required for this flag.

Both commands check all claim references, reject deleting claims, and provision
missing claims before creating the logical container. Concurrent creation of
the same name reuses the winning claim. Pending claims are accepted to support
delayed binding; storage provisioning, capacity, access modes and scheduling can still prevent
the Pod from starting. A claim can also disappear after validation.
`create` provisions missing PVCs but starts no Pod; actual storage allocation
may wait until `start` when the StorageClass uses delayed binding. `start`
uses the saved mounts; the claim must still exist when the Pod is scheduled.

Stop/start and restart use the same claims. `rm` and `rm -f` remove the logical
container without deleting its PVCs. Delete a claim explicitly through Kubernetes
when its data is no longer needed. Storage sharing follows the claim's access
mode: `ReadWriteOnce` typically allows Pods on one node; it does not guarantee
multi-node sharing. The workload remains non-root (UID/FSGroup 65532), so the
storage driver and existing file permissions must permit access.

Provisioning is not transactional: if a later claim or container creation fails,
claims already created are retained for retry or explicit cleanup. Claims have
no container owner reference and are never automatically deleted by these
commands. Without a default StorageClass, a new claim can remain Pending until
matching storage is supplied; pre-create a claim with an explicit StorageClass
when automatic provisioning is unavailable.

Image-directory contents are not copied into a new volume. Client and node
bind mounts (`/host:/data`, `./local:/data`), anonymous volumes (`/data`),
SELinux/propagation options, subpaths, and `--mount` are unsupported. A read-only
mount restricts that mount; another writer can still change the same claim.

## Validation

On December 9, 2026, `go test ./...`, `go vet ./...`, both binary builds,
and `git diff --check` passed. Unit tests exercise run/create flag parsing,
spec serialization, Pod and inspect mapping, repeated claim references, and
rejection of invalid syntax, duplicate targets and forbidden/deleting claims
before container creation. Provisioning tests cover run/create defaults,
repeated names, concurrent creation, failed provisioning, and preflight reads.

`test/e2e/volumes.sh` passed on the existing `dockube-ports` Minikube profile
using the existing `dockube-controller:restart-policies-final` controller.
It verified automatic provisioning by both run and create, existing-claim reuse,
a real PVC write, data persistence after stop/start and restart,
retention after forced removal, create without a Pod, read-only mount enforcement
after start, and retention after normal removal. Test containers and the test
PVCs were cleaned up. This suite is included in `make test-e2e`; it requires a
default StorageClass and PVC create/get/delete permissions for test setup.
Cloud storage drivers were not validated for this change.
