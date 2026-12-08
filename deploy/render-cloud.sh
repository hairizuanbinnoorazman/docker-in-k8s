#!/usr/bin/env bash
# Render only: pipe to kubectl apply when ready to deploy to the selected context.
set -euo pipefail
provider="${1:?usage: CONTROLLER_IMAGE=registry/image:tag deploy/render-cloud.sh gke|eks|eks-standard}"
case "$provider" in gke|eks|eks-standard) ;; *) echo 'provider must be gke, eks, or eks-standard' >&2; exit 1;; esac
image="${CONTROLLER_IMAGE:?set CONTROLLER_IMAGE to an immutable pushed image reference}"
# Constrain this value before putting it into YAML.
if [[ ! "$image" =~ ^[a-zA-Z0-9][a-zA-Z0-9._:/@-]+$ ]]; then echo 'invalid controller image reference' >&2; exit 1; fi
root="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
render_dir="$(mktemp -d)"
trap 'rm -rf "$render_dir"' EXIT
cp -R "$root/base" "$root/$provider" "$render_dir/"
mkdir "$render_dir/render"
cat > "$render_dir/render/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../$provider
patches:
  - target:
      kind: Deployment
      name: dockube-controller
    patch: |-
      - op: replace
        path: /spec/template/spec/containers/0/image
        value: $image
YAML
kubectl kustomize "$render_dir/render"
