package api

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"testing"
)

func TestStartRequestDistinguishesExecutions(t *testing.T) {
	obj := NewContainer("test", "workloads", ContainerSpec{Image: "busybox", DesiredState: "Running"})
	obj.Object["status"] = map[string]any{"phase": "Running"}
	before, _ := Spec(obj)
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	same, _ := Spec(obj)
	if same.RunRequest != "" || SpecHash(same) != SpecHash(before) {
		t.Fatal("running container was restarted")
	}
	obj.Object["status"] = map[string]any{"phase": "Succeeded", "exitCode": int64(0)}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	started, _ := Spec(obj)
	if started.RunRequest == "" || SpecHash(started) == SpecHash(before) {
		t.Fatal("completed container was not restarted")
	}
	if err := SetSpec(obj, started); err != nil {
		t.Fatal(err)
	}
	roundtrip, _ := Spec(obj)
	if roundtrip.RunRequest != started.RunRequest {
		t.Fatal("request lost during serialization")
	}
	if err := RequestState(obj, "Stopped"); err != nil {
		t.Fatal(err)
	}
	stopped, _ := Spec(obj)
	if stopped.RunRequest != started.RunRequest {
		t.Fatal("stop changed execution request")
	}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	restarted, _ := Spec(obj)
	if restarted.RunRequest == started.RunRequest {
		t.Fatal("restart reused request")
	}
}

func TestNewExecutionClearsCurrentCodeAndKeepsLastTermination(t *testing.T) {
	obj := NewContainer("test", "workloads", ContainerSpec{Image: "busybox"})
	pod := PodFor(obj, ContainerSpec{Image: "busybox"})
	pod.UID = types.UID("old")
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 7, FinishedAt: metav1.Now()}}}}
	obj.Object["status"] = StatusMap(obj, pod)
	pod.UID = types.UID("new")
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
	obj.Object["status"] = StatusMap(obj, pod)
	status := Status(obj)
	if status.HasExitCode || status.ExecutionID != "new" {
		t.Fatalf("status=%+v", status)
	}
	history := obj.Object["status"].(map[string]any)["lastTermination"].(map[string]any)
	if history["executionID"] != "old" || history["exitCode"] != int64(7) {
		t.Fatalf("history=%v", history)
	}
}

func TestUnknownRuntimeStatusIsNotAProcessExit(t *testing.T) {
	obj := NewContainer("test", "workloads", ContainerSpec{Image: "missing"})
	pod := PodFor(obj, ContainerSpec{Image: "missing"})
	pod.UID = types.UID("unknown")
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "ContainerStatusUnknown"}}}}
	obj.Object["status"] = StatusMap(obj, pod)
	if status := Status(obj); status.HasExitCode || status.Reason != "ContainerStatusUnknown" {
		t.Fatalf("status=%+v", status)
	}
	if _, found := obj.Object["status"].(map[string]any)["lastTermination"]; found {
		t.Fatal("synthetic exit recorded in history")
	}
}

func TestEmptyRunRequestPreservesLegacyPodHash(t *testing.T) {
	// Hash from the pre-runRequest spec encoding. Adding an optional request must
	// not replace an existing execution merely because the controller upgrades.
	if got := SpecHash(ContainerSpec{Image: "busybox", DesiredState: "Running"}); got != "20f9233be9111767" {
		t.Fatalf("legacy hash changed: %s", got)
	}
}

func TestConcurrentStartPreservesPendingRequest(t *testing.T) {
	obj := NewContainer("test", "workloads", ContainerSpec{Image: "busybox", DesiredState: "Running", RunRequest: "already-requested"})
	obj.SetGeneration(3)
	obj.Object["status"] = map[string]any{"phase": "Failed", "exitCode": int64(7), "observedGeneration": int64(2)}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	spec, _ := Spec(obj)
	if spec.RunRequest != "already-requested" {
		t.Fatal("concurrent start changed a pending execution request")
	}
}

func TestStartWhenMainExitedBeforePodPhaseChanges(t *testing.T) {
	obj := NewContainer("test", "workloads", ContainerSpec{Image: "busybox", DesiredState: "Running"})
	obj.Object["status"] = map[string]any{"phase": "Running", "exitCode": int64(7)}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	spec, _ := Spec(obj)
	if spec.RunRequest == "" {
		t.Fatal("terminated main process was treated as still running")
	}
	pod := PodFor(obj, spec)
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 7}}}}
	obj.Object["status"] = StatusMap(obj, pod)
	if Status(obj).Phase != "Failed" {
		t.Fatal("logical phase must follow main process termination")
	}
	pod.Status.ContainerStatuses[0].State.Terminated.ExitCode = 0
	obj.Object["status"] = StatusMap(obj, pod)
	if Status(obj).Phase != "Succeeded" {
		t.Fatal("logical phase must follow successful main process termination")
	}
}

func TestStopCreatedRetainsUnstartedState(t *testing.T) {
	obj := NewContainer("test", "workloads", ContainerSpec{Image: "busybox", DesiredState: "Created"})
	if err := RequestState(obj, "Stopped"); err != nil {
		t.Fatal(err)
	}
	spec, _ := Spec(obj)
	if spec.DesiredState != "Created" || spec.RunRequest != "" {
		t.Fatalf("spec=%+v", spec)
	}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	spec, _ = Spec(obj)
	if spec.DesiredState != "Running" || spec.RunRequest == "" {
		t.Fatalf("spec=%+v", spec)
	}
}

func TestStopTimeoutPolicyAndTransientOverride(t *testing.T) {
	stored, override := int64(7), int64(2)
	spec := ContainerSpec{Image: "busybox", DesiredState: "Running", StopTimeoutSeconds: &stored}
	obj := NewContainer("test", "workloads", spec)
	initialHash := SpecHash(spec)
	if err := RequestStateWithTimeout(obj, "Stopped", &override); err != nil {
		t.Fatal(err)
	}
	stopped, err := Spec(obj)
	if err != nil {
		t.Fatal(err)
	}
	if EffectiveStopTimeout(stopped) != 2 || DefaultStopTimeout(stopped) != 7 || SpecHash(stopped) != initialHash {
		t.Fatalf("policy=%+v", stopped)
	}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	started, err := Spec(obj)
	if err != nil {
		t.Fatal(err)
	}
	if started.StopGracePeriodSeconds != nil || DefaultStopTimeout(started) != 7 {
		t.Fatalf("override leaked: %+v", started)
	}
	if err := RequestState(obj, "Stopped"); err != nil {
		t.Fatal(err)
	}
	again, _ := Spec(obj)
	if EffectiveStopTimeout(again) != 7 {
		t.Fatal("per-command override changed stored default")
	}
	pod := PodFor(obj, spec)
	if *pod.Spec.TerminationGracePeriodSeconds != 7 {
		t.Fatal("Pod did not receive stored grace")
	}
	for _, value := range []int64{-1, MaxStopTimeoutSeconds + 1} {
		if err := ValidateStopTimeout(value); err == nil {
			t.Fatal("invalid timeout accepted")
		}
	}
}
