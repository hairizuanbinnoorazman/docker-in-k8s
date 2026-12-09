package cli

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Volume sources are namespace-local PVCs, never client or node paths.
func parseVolumeFlags(values []string) ([]api.Mount, error) {
	var mounts []api.Mount
	targets := map[string]bool{}
	for _, value := range values {
		parts := strings.Split(value, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return nil, fmt.Errorf("invalid volume %q: expected CLAIM:/absolute/path[:ro|rw]; anonymous volumes and host bind mounts are unsupported", value)
		}
		if errors := validation.IsDNS1123Subdomain(parts[0]); len(errors) != 0 {
			return nil, fmt.Errorf("invalid volume source %q: use a valid PVC name; host bind mounts are unsupported", parts[0])
		}
		if !path.IsAbs(parts[1]) || strings.ContainsAny(parts[1], "\x00\\") {
			return nil, fmt.Errorf("invalid volume target %q: expected an absolute Linux container path", parts[1])
		}
		target := path.Clean(parts[1])
		if targets[target] {
			return nil, fmt.Errorf("duplicate volume target %q", target)
		}
		readOnly := false
		if len(parts) == 3 {
			switch parts[2] {
			case "ro":
				readOnly = true
			case "rw":
			default:
				return nil, fmt.Errorf("unsupported volume mode %q: only ro and rw are supported", parts[2])
			}
		}
		targets[target] = true
		mounts = append(mounts, api.Mount{Name: fmt.Sprintf("volume-%d", len(mounts)), Type: "pvc", Source: parts[0], Target: target, ReadOnly: readOnly})
	}
	return mounts, nil
}

func ensureVolumeClaims(ctx context.Context, opts *options, mounts []api.Mount) error {
	seen := map[string]bool{}
	var missing []string
	claims := opts.core
	// Check every reference before provisioning so a failed read cannot leave
	// new claims behind. Pending claims are valid with delayed binding.
	for _, mount := range mounts {
		if seen[mount.Source] {
			continue
		}
		claim, err := claims.CoreV1().PersistentVolumeClaims(opts.namespace).Get(ctx, mount.Source, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, mount.Source)
			seen[mount.Source] = true
			continue
		}
		if err != nil {
			return fmt.Errorf("read volume PVC %s in namespace %s: %w", mount.Source, opts.namespace, err)
		}
		if claim.DeletionTimestamp != nil {
			return fmt.Errorf("volume PVC %s is being deleted", mount.Source)
		}
		seen[mount.Source] = true
	}
	for _, name := range missing {
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: opts.namespace, Labels: map[string]string{api.ManagedByLabel: api.ManagedByValue}},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		_, err := claims.CoreV1().PersistentVolumeClaims(opts.namespace).Create(ctx, claim, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			// Another caller may have created this shared named volume after our
			// read. Reuse it without changing its configuration or ownership.
			claim, err = claims.CoreV1().PersistentVolumeClaims(opts.namespace).Get(ctx, name, metav1.GetOptions{})
			if err == nil && claim.DeletionTimestamp != nil {
				return fmt.Errorf("volume PVC %s is being deleted", name)
			}
		}
		if err != nil {
			return fmt.Errorf("provision volume PVC %s in namespace %s: %w", name, opts.namespace, err)
		}
	}
	return nil
}
