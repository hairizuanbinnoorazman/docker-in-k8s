# GKE and AWS EKS deployment code

The cloud overlays are implemented and locally rendered. They have **not** been
deployed or traffic-tested on GKE/EKS as part of this change. Existing historical
GKE reports cover earlier code, not these publishing backends.

## Shared deployment

Use an existing cluster and a registry accessible to its nodes. These overlays
deploy the CRD, namespaces, controller, and namespace-scoped controller RBAC;
they do not provision cloud clusters, registries, IAM, subnet tags, or firewalls.
The bundled development registry is excluded. Use an external registry for builds.

```bash
export CONTROLLER_IMAGE=REGISTRY/REPOSITORY/dockube-controller:IMMUTABLE_TAG
docker build -f Dockerfile.controller -t "$CONTROLLER_IMAGE" .
docker push "$CONTROLLER_IMAGE"
# Render a concrete, reviewable manifest. This command does not deploy:
deploy/render-cloud.sh gke > /tmp/dockube-cloud.yaml
# Or: deploy/render-cloud.sh eks / eks-standard
# Select the intended cloud kubectl context before applying:
kubectl --context YOUR_CLOUD_CONTEXT apply -f /tmp/dockube-cloud.yaml
kubectl --context YOUR_CLOUD_CONTEXT -n dockube-system \
  rollout status deployment/dockube-controller --timeout=180s
```

Digest references also work in `CONTROLLER_IMAGE`. Direct `kubectl kustomize deploy/gke`, `deploy/eks`, and `deploy/eks-standard` rendering is available;
replace their placeholder image values before deployment. `deploy/base` holds
the shared resources. Existing `deploy/crd.yaml` and `deploy/install.yaml` paths
remain available through symlinks for the existing Minikube commands.

The controller uses its Kubernetes ServiceAccount, with read/write access to
managed Pods and Services in `dockube-workloads`; it needs no cloud credentials.
Image pulling uses node identities or cluster-managed image pull credentials.
CLI users need CRUD on `dockercontainers`, read access to Pods and Services,
and the relevant log/exec/portforward subresource permissions. Existing Compose
and build operations need their additional existing permissions.

## GKE Standard

Use `deploy/gke`. The nodes must be able to pull the controller image from
Artifact Registry (or another registry). No LoadBalancer class is forced; GKE's
Service controller provisions its native L4 load balancer. The namespace retains
Pod Security `restricted`. This overlay targets Standard; Autopilot is unverified.

```bash
# Once the cloud manifest has been applied and the CLI targets this cluster:
dockube --namespace dockube-workloads run -d --name web \
  --publish-mode loadbalancer -p 8080:8080 busybox:1.36 httpd -f -p 8080
dockube --namespace dockube-workloads port web
```

Use a non-root-compatible app that listens on the target port. For an internal
LB, annotate the generated Service with
`networking.gke.io/load-balancer-type=Internal` before provider provisioning, or
configure the provider's supported migration process for an existing LB. Service
annotations are preserved by dockube reconciliation. Production network access
and IP reservation remain cluster/provider configuration.

GKE reference: [LoadBalancer Services](https://docs.cloud.google.com/kubernetes-engine/docs/concepts/service-load-balancer).

## EKS Auto Mode

Use `deploy/eks`. It configures the controller with
`--load-balancer-class=eks.amazonaws.com/nlb`. EKS Auto Mode must have load
balancing enabled, appropriately tagged subnets, and the required cluster IAM
permissions. Node identities must have registry/ECR pull access. The overlay
creates no AWS access-key Secret.

Use `--publish-mode loadbalancer` when running workloads. The generated Service
will carry the EKS Auto Mode class. `dockube port` handles both IP addresses and
AWS LB hostnames. LB scheme/target selection follows the provider's configuration.
For an internet-facing LB, set the generated Service annotation
`service.beta.kubernetes.io/aws-load-balancer-scheme=internet-facing` using the
provider's supported configuration flow. Choose public/private subnet tags to
match the intended scheme. Service annotations survive reconciliation.

AWS reference: [Auto Mode NLB configuration](https://docs.aws.amazon.com/eks/latest/userguide/auto-configure-nlb.html).

## EKS with AWS Load Balancer Controller

Use `deploy/eks-standard`. It sets
`--load-balancer-class=service.k8s.aws/nlb`; install the AWS Load Balancer
Controller and its IAM role/permissions first. Configure subnets and security
groups for the intended scheme. The AWS controller, rather than dockube, owns
AWS infrastructure provisioning. Do not switch load-balancer controllers/classes
on existing Services; recreate a workload's publishing Service according to the
provider's migration procedure.

Reference: [AWS Load Balancer Controller NLB](https://kubernetes-sigs.github.io/aws-load-balancer-controller/latest/guide/service/nlb/).

## Provider checks still required

Verify image pulls, controller RBAC/rollout, Service address assignment, target
health, TCP/UDP reachability, expected exposure scope, firewall/security-group
rules, and LB deletion. Use separate TCP/UDP workloads where a provider does not
support a mixed-protocol Service. NodePort publishing is also available, but
node reachability and firewall rules must be configured explicitly. Cloud LB
allocation/release is asynchronous and may incur provider charges while retained,
including while a logical workload is stopped.
