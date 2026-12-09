package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestRestartDecision(t *testing.T) {
	for _, tc := range []struct {
		policy        string
		code          *int64
		count         int64
		pending, want bool
	}{
		{"no", ptr(7), 0, false, false}, {"always", ptr(0), 0, false, true}, {"unless-stopped", nil, 0, false, true},
		{"on-failure", nil, 0, false, false}, {"on-failure", ptr(0), 0, false, false}, {"on-failure", ptr(7), 100, false, true},
		{"on-failure:2", ptr(7), 1, false, true}, {"on-failure:2", ptr(7), 2, false, false}, {"on-failure:2", ptr(7), 2, true, true},
	} {
		p, _ := api.ParseRestartPolicy(tc.policy)
		status := map[string]any{"restartCount": tc.count}
		if tc.code != nil {
			status["exitCode"] = *tc.code
		}
		if got := restartAllowed(api.ContainerSpec{RestartPolicy: p}, status, tc.pending); got != tc.want {
			t.Errorf("%+v => %v", tc, got)
		}
	}
	if restartDelay(1) != 100*time.Millisecond || restartDelay(10) != 51200*time.Millisecond || restartDelay(11) != time.Minute || restartDelay(100) != time.Minute {
		t.Fatal("unbounded backoff")
	}
}
func ptr(n int64) *int64 { return &n }

func restartFixture(t *testing.T, policy string) (*Reconciler, *unstructured.Unstructured, *corev1.Pod) {
	t.Helper()
	p, _ := api.ParseRestartPolicy(policy)
	spec := api.ContainerSpec{Image: "busybox:1.36", DesiredState: "Running", RestartPolicy: p}
	obj := api.NewContainer("test", "ns", spec)
	obj.SetUID("logical")
	obj.SetGeneration(1)
	obj.SetFinalizers([]string{api.Finalizer})
	pod := api.PodFor(obj, spec)
	pod.UID = "execution-1"
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 7, StartedAt: metav1.NewTime(time.Unix(1, 0)), FinishedAt: metav1.NewTime(time.Unix(2, 0))}}}}
	obj.Object["status"] = api.StatusMap(obj, pod)
	r := New(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj), kubernetesfake.NewSimpleClientset(pod), "ns")
	r.now = func() time.Time { return time.Unix(100, 0) }
	return r, obj, pod
}
func latest(t *testing.T, r *Reconciler) *unstructured.Unstructured {
	t.Helper()
	o, e := r.dynamic.Resource(api.GVR).Namespace("ns").Get(context.Background(), "test", metav1.GetOptions{})
	if e != nil {
		t.Fatal(e)
	}
	return o
}
func step(t *testing.T, r *Reconciler) {
	t.Helper()
	if e := r.Reconcile(context.Background(), latest(t, r)); e != nil {
		t.Fatal(e)
	}
}

func TestRestartDurableBudgetAndManualStart(t *testing.T) {
	r, obj, pod := restartFixture(t, "on-failure:2")
	ctx := context.Background()
	if e := r.Reconcile(ctx, obj); e != nil {
		t.Fatal(e)
	}
	step(t, r) // same pending execution: no double authorization
	o := latest(t, r)
	count, _, _ := unstructured.NestedInt64(o.Object, "status", "restartCount")
	if count != 1 || api.Status(o).Phase != "Restarting" {
		t.Fatalf("status=%v", o.Object["status"])
	}
	// A fresh controller uses the same persisted deadline and retry budget.
	replacement := New(r.dynamic, r.core, "ns")
	replacement.now = func() time.Time { return time.Unix(101, 0) }
	r = replacement
	step(t, r)
	if _, err := r.core.CoreV1().Pods("ns").Get(ctx, pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("old pod survived: %v", err)
	}
	r.core.(*kubernetesfake.Clientset).PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		p := a.(ktesting.CreateAction).GetObject().(*corev1.Pod)
		p.UID = types.UID("execution-2")
		return false, nil, nil
	})
	step(t, r)
	o = latest(t, r)
	count, _, _ = unstructured.NestedInt64(o.Object, "status", "restartCount")
	if count != 1 || api.Status(o).ExecutionID != "execution-2" {
		t.Fatalf("new execution lost budget: %v", o.Object["status"])
	}
	current, _ := r.core.CoreV1().Pods("ns").Get(ctx, pod.Name, metav1.GetOptions{})
	current.Status = pod.Status
	r.core.CoreV1().Pods("ns").UpdateStatus(ctx, current, metav1.UpdateOptions{})
	step(t, r)
	r.now = func() time.Time { return time.Unix(102, 0) }
	step(t, r)
	step(t, r)
	current, _ = r.core.CoreV1().Pods("ns").Get(ctx, pod.Name, metav1.GetOptions{})
	current.UID = "execution-3"
	current.Status = pod.Status
	r.core.CoreV1().Pods("ns").Update(ctx, current, metav1.UpdateOptions{})
	step(t, r)
	o = latest(t, r)
	count, _, _ = unstructured.NestedInt64(o.Object, "status", "restartCount")
	if count != 2 || api.Status(o).Phase != "Failed" {
		t.Fatalf("retry budget exceeded: %v", o.Object["status"])
	}
	// Explicit start authorizes another epoch, with a fresh retry budget.
	api.RequestState(o, "Running")
	o.SetGeneration(2)
	r.dynamic.Resource(api.GVR).Namespace("ns").Update(ctx, o, metav1.UpdateOptions{})
	step(t, r)
	step(t, r)
	o = latest(t, r)
	count, _, _ = unstructured.NestedInt64(o.Object, "status", "restartCount")
	if count != 0 {
		t.Fatalf("start did not reset retry budget: %v", o.Object["status"])
	}
}
func TestRestartConflictPreservesPod(t *testing.T) {
	r, obj, pod := restartFixture(t, "always")
	r.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("update", "dockercontainers", func(a ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(api.GVR.GroupResource(), "test", fmt.Errorf("conflict"))
	})
	if err := r.Reconcile(context.Background(), obj); err == nil {
		t.Fatal("expected conflict")
	}
	p, err := r.core.CoreV1().Pods("ns").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil || len(p.Finalizers) == 0 {
		t.Fatal("released execution before saving retry decision")
	}
}
func TestMissingExecutionDoesNotReplayByDefault(t *testing.T) {
	for _, policy := range []string{"no", "on-failure:2", "always"} {
		t.Run(policy, func(t *testing.T) {
			r, obj, pod := restartFixture(t, policy)
			r.core.CoreV1().Pods("ns").Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
			if policy == "on-failure:2" {
				unstructured.SetNestedField(obj.Object, int64(0), "status", "exitCode")
				r.dynamic.Resource(api.GVR).Namespace("ns").Update(context.Background(), obj, metav1.UpdateOptions{})
			}
			step(t, r)
			r.now = func() time.Time { return time.Unix(101, 0) }
			step(t, r)
			_, err := r.core.CoreV1().Pods("ns").Get(context.Background(), pod.Name, metav1.GetOptions{})
			if policy == "always" && err != nil {
				t.Fatal(err)
			}
			if policy != "always" && !apierrors.IsNotFound(err) {
				t.Fatal("replayed completed work")
			}
		})
	}
}
func TestStopCancelsPendingRestart(t *testing.T) {
	r, _, pod := restartFixture(t, "always")
	step(t, r)
	o := latest(t, r)
	api.RequestState(o, "Stopped")
	o.SetGeneration(2)
	r.dynamic.Resource(api.GVR).Namespace("ns").Update(context.Background(), o, metav1.UpdateOptions{})
	step(t, r)
	step(t, r)
	r.now = func() time.Time { return time.Unix(1000, 0) }
	step(t, r)
	o = latest(t, r)
	if api.Status(o).Phase != "Stopped" {
		t.Fatal(o.Object["status"])
	}
	if _, ok, _ := unstructured.NestedString(o.Object, "status", "restartFor"); ok {
		t.Fatal("pending restart survived stop")
	}
	if _, err := r.core.CoreV1().Pods("ns").Get(context.Background(), pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("stop recreated pod")
	}
}

func TestLostUnknownExecutionPolicy(t *testing.T) {
	for _, policy := range []string{"no", "on-failure:2", "always"} {
		t.Run(policy, func(t *testing.T) {
			r, obj, pod := restartFixture(t, policy)
			delete(obj.Object["status"].(map[string]any), "exitCode")
			delete(obj.Object["status"].(map[string]any), "lastTermination")
			obj.Object["status"].(map[string]any)["phase"] = "Running"
			r.dynamic.Resource(api.GVR).Namespace("ns").Update(context.Background(), obj, metav1.UpdateOptions{})
			r.core.CoreV1().Pods("ns").Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
			step(t, r)
			r.now = func() time.Time { return time.Unix(101, 0) }
			step(t, r)
			o := latest(t, r)
			if api.Status(o).HasExitCode {
				t.Fatal("invented lost execution code")
			}
			_, err := r.core.CoreV1().Pods("ns").Get(context.Background(), pod.Name, metav1.GetOptions{})
			if policy == "always" && err != nil {
				t.Fatal(err)
			}
			if policy != "always" && (!apierrors.IsNotFound(err) || api.Status(o).Phase != "Failed") {
				t.Fatal("replayed unknown result under conditional policy")
			}
		})
	}
}
func TestHealthyExecutionResetsBackoff(t *testing.T) {
	r, obj, pod := restartFixture(t, "always")
	obj.Object["status"].(map[string]any)["restartBackoff"] = int64(10)
	pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(time.Unix(20, 0))
	r.core.CoreV1().Pods("ns").UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
	r.dynamic.Resource(api.GVR).Namespace("ns").Update(context.Background(), obj, metav1.UpdateOptions{})
	step(t, r)
	o := latest(t, r)
	streak, _, _ := unstructured.NestedInt64(o.Object, "status", "restartBackoff")
	if streak != 1 {
		t.Fatalf("backoff not reset: %v", o.Object["status"])
	}
}
func TestCreateFailureDoesNotConsumeAnotherRetry(t *testing.T) {
	r, _, _ := restartFixture(t, "on-failure:2")
	step(t, r)
	r.now = func() time.Time { return time.Unix(101, 0) }
	step(t, r)
	r.core.(*kubernetesfake.Clientset).PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("temporary admission failure")
	})
	for i := 0; i < 3; i++ {
		if err := r.Reconcile(context.Background(), latest(t, r)); err == nil {
			t.Fatal("expected creation failure")
		}
	}
	o := latest(t, r)
	count, _, _ := unstructured.NestedInt64(o.Object, "status", "restartCount")
	if count != 1 {
		t.Fatalf("infrastructure failure consumed process retry budget: %v", o.Object["status"])
	}
}

func TestRetainedExitSurvivesPublishingStatusProjection(t *testing.T) {
	r, obj, pod := restartFixture(t, "on-failure:2")
	delete(obj.Object["status"].(map[string]any), "exitCode")
	obj.Object["status"].(map[string]any)["phase"] = "PublishError"
	r.dynamic.Resource(api.GVR).Namespace("ns").Update(context.Background(), obj, metav1.UpdateOptions{})
	r.core.CoreV1().Pods("ns").Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
	step(t, r)
	if s := api.Status(latest(t, r)); s.Phase != "Restarting" || !s.HasExitCode || s.ExitCode != 7 {
		t.Fatalf("lost proven exit: %+v", s)
	}
}
func TestPolicyChangeCancelsPendingRetry(t *testing.T) {
	r, _, pod := restartFixture(t, "always")
	step(t, r)
	obj := latest(t, r)
	unstructured.RemoveNestedField(obj.Object, "spec", "restartPolicy")
	obj.SetGeneration(2)
	r.dynamic.Resource(api.GVR).Namespace("ns").Update(context.Background(), obj, metav1.UpdateOptions{})
	r.now = func() time.Time { return time.Unix(200, 0) }
	step(t, r)
	obj = latest(t, r)
	if api.Status(obj).Phase != "Failed" {
		t.Fatal(obj.Object["status"])
	}
	current, err := r.core.CoreV1().Pods("ns").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil || current.UID != pod.UID {
		t.Fatal("policy control change replaced old execution")
	}
}
