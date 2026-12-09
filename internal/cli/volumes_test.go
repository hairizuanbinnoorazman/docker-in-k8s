package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestVolumeFlagsMapToPodAndInspection(t *testing.T) {
	for _, createOnly := range []bool{false, true} {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		core := kubernetesfake.NewSimpleClientset(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "workloads"}})
		cmd := newContainerCommand(&options{namespace: "workloads", client: client, core: core, out: &bytes.Buffer{}}, createOnly)
		args := []string{"--name", "test", "-v", "data:/data:rw", "--volume", "data:/backup/:ro", "busybox", "sleep", "300"}
		if !createOnly {
			args = append([]string{"-d"}, args...)
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		obj, err := client.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		spec, err := api.Spec(obj)
		if err != nil {
			t.Fatal(err)
		}
		pod := api.PodFor(obj, spec)
		if len(pod.Spec.Volumes) != 2 || len(pod.Spec.Containers[0].VolumeMounts) != 2 {
			t.Fatalf("mounts lost in spec round-trip: %+v", spec.Mounts)
		}
		for i, target := range []string{"/data", "/backup"} {
			volume := pod.Spec.Volumes[i]
			mount := pod.Spec.Containers[0].VolumeMounts[i]
			if volume.PersistentVolumeClaim.ClaimName != "data" || volume.PersistentVolumeClaim.ReadOnly != (i == 1) || mount.ReadOnly != (i == 1) || mount.MountPath != target || mount.Name != volume.Name {
				t.Fatalf("incorrect mapping: volume=%+v mount=%+v", volume, mount)
			}
		}
		record, err := inspectionFor(obj)
		if err != nil || len(record.Dockube.Mounts) != 2 {
			t.Fatalf("inspection mounts=%+v error=%v", record.Dockube.Mounts, err)
		}
		if len(core.Actions()) != 1 || core.Actions()[0].GetVerb() != "get" {
			t.Fatalf("expected one claim read, no storage mutation: %+v", core.Actions())
		}
	}
}

func TestInvalidVolumesRejectedBeforeClusterAccess(t *testing.T) {
	for _, values := range [][]string{
		{"/data"}, {"/host:/data"}, {"./host:/data"}, {"../host:/data"}, {":/data"},
		{"UPPER:/data"}, {"data:relative"}, {"data:"}, {"data:/data:z"},
		{"data:/data:"}, {"data:/data:ro,nocopy"}, {"data:/data:ro:extra"},
		{"data:/data\x00"}, {"data:/data", "other:/data/"}, {"data:/a/../data", "other:/data"},
	} {
		t.Run(strings.Join(values, ","), func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			core := kubernetesfake.NewSimpleClientset()
			cmd := newContainerCommand(&options{namespace: "workloads", client: client, core: core, out: &bytes.Buffer{}}, true)
			var args []string
			for _, value := range values {
				args = append(args, "-v", value)
			}
			cmd.SetArgs(append(args, "busybox"))
			if err := cmd.Execute(); err == nil {
				t.Fatal("invalid volume accepted")
			}
			if len(client.Actions()) != 0 || len(core.Actions()) != 0 {
				t.Fatal("invalid volume accessed cluster")
			}
		})
	}
}

func TestUnavailableVolumeDoesNotCreateContainer(t *testing.T) {
	for _, scenario := range []string{"create-forbidden", "forbidden", "deleting"} {
		t.Run(scenario, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			core := kubernetesfake.NewSimpleClientset()
			if scenario == "deleting" {
				now := metav1.Now()
				core = kubernetesfake.NewSimpleClientset(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "workloads", DeletionTimestamp: &now}})
			}
			if scenario == "forbidden" {
				core.PrependReactor("get", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "data", nil)
				})
			}
			if scenario == "create-forbidden" {
				core.PrependReactor("create", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "data", nil)
				})
			}
			cmd := newContainerCommand(&options{namespace: "workloads", client: client, core: core, out: &bytes.Buffer{}}, true)
			cmd.SetArgs([]string{"-v", "data:/data", "busybox"})
			if err := cmd.Execute(); err == nil {
				t.Fatal("unavailable claim accepted")
			}
			if len(client.Actions()) != 0 {
				t.Fatal("container created despite unavailable claim")
			}
		})
	}
}

func TestMissingVolumeProvisionedByRunAndCreate(t *testing.T) {
	for _, createOnly := range []bool{false, true} {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		core := kubernetesfake.NewSimpleClientset()
		cmd := newContainerCommand(&options{namespace: "workloads", client: client, core: core, out: &bytes.Buffer{}}, createOnly)
		args := []string{"--name", "test", "-v", "data:/data", "-v", "data:/backup:ro", "busybox"}
		if !createOnly {
			args = append([]string{"-d"}, args...)
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if len(core.Actions()) != 2 || core.Actions()[1].GetVerb() != "create" {
			t.Fatalf("expected one read and one create for repeated volume: %+v", core.Actions())
		}
		claim, err := core.CoreV1().PersistentVolumeClaims("workloads").Get(context.Background(), "data", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		size := claim.Spec.Resources.Requests[corev1.ResourceStorage]
		if size.String() != "1Gi" || len(claim.Spec.AccessModes) != 1 || claim.Spec.AccessModes[0] != corev1.ReadWriteOnce || claim.Spec.StorageClassName != nil || len(claim.OwnerReferences) != 0 || claim.Labels[api.ManagedByLabel] != api.ManagedByValue {
			t.Fatalf("incorrect retained claim defaults: %+v", claim)
		}
		obj, err := client.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		spec, _ := api.Spec(obj)
		if createOnly && spec.DesiredState != "Created" {
			t.Fatal("create unexpectedly starts workload")
		}
	}
}

func TestVolumeProvisionRaceReusesExistingClaim(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		core := kubernetesfake.NewSimpleClientset()
		core.PrependReactor("create", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "workloads"}}
			if deleting {
				now := metav1.Now()
				claim.DeletionTimestamp = &now
			}
			if err := core.Tracker().Add(claim); err != nil {
				t.Fatal(err)
			}
			return true, nil, apierrors.NewAlreadyExists(corev1.Resource("persistentvolumeclaims"), "data")
		})
		err := ensureVolumeClaims(context.Background(), &options{namespace: "workloads", core: core}, []api.Mount{{Source: "data"}})
		if (err != nil) != deleting {
			t.Fatalf("deleting=%v, error=%v", deleting, err)
		}
		for _, action := range core.Actions() {
			if action.GetVerb() == "update" || action.GetVerb() == "delete" || action.GetVerb() == "patch" {
				t.Fatalf("existing claim mutated: %+v", action)
			}
		}
	}
}

func TestVolumePreflightReadsAllClaimsBeforeProvisioning(t *testing.T) {
	core := kubernetesfake.NewSimpleClientset()
	core.PrependReactor("get", "persistentvolumeclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == "denied" {
			return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "denied", nil)
		}
		return false, nil, nil
	})
	err := ensureVolumeClaims(context.Background(), &options{namespace: "workloads", core: core}, []api.Mount{{Source: "missing"}, {Source: "denied"}})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected forbidden error: %v", err)
	}
	for _, action := range core.Actions() {
		if action.GetVerb() != "get" {
			t.Fatalf("claim provisioned before preflight completed: %+v", action)
		}
	}
}
