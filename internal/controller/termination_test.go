package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func stoppedFixture() (*unstructured.Unstructured, *corev1.Pod) {
	spec := api.ContainerSpec{Image: "busybox", DesiredState: "Stopped"}
	obj := api.NewContainer("test", "workloads", spec)
	obj.SetUID(types.UID("logical"))
	obj.SetGeneration(2)
	obj.SetFinalizers([]string{api.Finalizer})
	pod := api.PodFor(obj, spec)
	pod.UID = types.UID("execution-1")
	pod.Spec.NodeName = "node"
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 23, Reason: "Error", FinishedAt: metav1.Now()}}}}
	return obj, pod
}

func TestStopPersistsCodeBeforeDeletingPod(t *testing.T) {
	obj, pod := stoppedFixture()
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	core := kubernetesfake.NewSimpleClientset(pod)
	reconciler := New(dynamic, core, "workloads")
	core.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		saved, err := dynamic.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
		if err != nil {
			return true, nil, err
		}
		if api.Status(saved).ExitCode != 23 {
			t.Fatal("Pod deleted before status was durable")
		}
		return false, nil, nil
	})
	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	current, _ := dynamic.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
	if err := reconciler.Reconcile(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	current, _ = dynamic.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
	status := api.Status(current)
	if status.Phase != "Stopped" || !status.HasExitCode || status.ExitCode != 23 || status.ExecutionID != "execution-1" || status.ObservedGeneration != 2 {
		t.Fatalf("status=%+v", status)
	}
}

func TestStatusWriteFailureDoesNotReleaseExecution(t *testing.T) {
	obj, pod := stoppedFixture()
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	dynamic.PrependReactor("update", "dockercontainers", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "status" {
			return true, nil, fmt.Errorf("status unavailable")
		}
		return false, nil, nil
	})
	core := kubernetesfake.NewSimpleClientset(pod)
	reconciler := New(dynamic, core, "workloads")
	if err := reconciler.Reconcile(context.Background(), obj); err == nil {
		t.Fatal("expected status write failure")
	}
	retained, err := core.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil || !containsString(retained.Finalizers, api.ExecutionFinalizer) {
		t.Fatalf("execution not retained: %v %v", retained, err)
	}
}

func TestUnreportedExitReleasesOnlyOwnedFinalizerAfterDeadline(t *testing.T) {
	obj, pod := stoppedFixture()
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
	deadline := metav1.NewTime(time.Now().Add(-time.Minute))
	pod.DeletionTimestamp = &deadline
	pod.Finalizers = append(pod.Finalizers, "example.test/keep")
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	core := kubernetesfake.NewSimpleClientset(pod)
	reconciler := New(dynamic, core, "workloads")
	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	retained, err := core.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if containsString(retained.Finalizers, api.ExecutionFinalizer) || !containsString(retained.Finalizers, "example.test/keep") {
		t.Fatalf("finalizers=%v", retained.Finalizers)
	}
	saved, _ := dynamic.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
	status := api.Status(saved)
	if status.HasExitCode || status.Reason != "TerminationStatusUnavailable" {
		t.Fatalf("status=%+v", status)
	}
}

func TestStopRejectsForeignPod(t *testing.T) {
	obj, pod := stoppedFixture()
	pod.OwnerReferences[0].UID = types.UID("foreign")
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	core := kubernetesfake.NewSimpleClientset(pod)
	if err := New(dynamic, core, "workloads").Reconcile(context.Background(), obj); err == nil {
		t.Fatal("foreign Pod accepted")
	}
	if _, err := core.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{}); err != nil {
		t.Fatal("foreign Pod was deleted")
	}
}

func TestStopSendsExplicitGraceAndExecutionUID(t *testing.T) {
	obj, pod := stoppedFixture()
	grace := int64(0)
	if err := unstructured.SetNestedField(obj.Object, grace, "spec", "stopGracePeriodSeconds"); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	core := kubernetesfake.NewSimpleClientset(pod)
	seen := false
	core.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		seen = true
		opts := action.(ktesting.DeleteAction).GetDeleteOptions()
		if opts.GracePeriodSeconds == nil || *opts.GracePeriodSeconds != 0 || opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != pod.UID {
			t.Fatalf("options=%+v", opts)
		}
		return false, nil, nil
	})
	if err := New(dynamic, core, "workloads").Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Fatal("stop did not request Pod termination")
	}
}
