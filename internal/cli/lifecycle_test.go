package cli

import (
	"context"
	"fmt"
	"strings"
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

func removalFixture(phase string) (*unstructured.Unstructured, *corev1.Pod) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Running"})
	obj.SetUID(types.UID("logical"))
	obj.SetResourceVersion("initial")
	obj.SetGeneration(1)
	obj.Object["status"] = map[string]any{"phase": phase, "executionID": "execution", "observedGeneration": int64(1)}
	if phase == "Succeeded" {
		obj.Object["status"].(map[string]any)["exitCode"] = int64(0)
	}
	pod := api.PodFor(obj, api.ContainerSpec{Image: "busybox"})
	pod.UID = types.UID("execution")
	pod.Status.Phase = corev1.PodPhase(phase)
	return obj, pod
}

func TestRMRefusesActiveAndStaleExecutions(t *testing.T) {
	for _, phase := range []string{"Running", "Pending", "Stopping", "Failed", ""} {
		obj, pod := removalFixture(phase)
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
		_, err := removeContainer(context.Background(), &options{namespace: "workloads", client: client, core: kubernetesfake.NewSimpleClientset(pod)}, "test", false)
		if err == nil || !strings.Contains(err.Error(), "rm -f") {
			t.Fatalf("%s err=%v", phase, err)
		}
		for _, action := range client.Actions() {
			if action.GetVerb() == "delete" {
				t.Fatal("active container was deleted")
			}
		}
	}
	obj, pod := removalFixture("Succeeded")
	pod.Status.Phase = corev1.PodRunning // Controller status is stale even within the same API generation.
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	if _, err := removeContainer(context.Background(), &options{namespace: "workloads", client: client, core: kubernetesfake.NewSimpleClientset(pod)}, "test", false); err == nil {
		t.Fatal("live Pod was ignored")
	}
}

func TestRMRechecksAfterConcurrentStart(t *testing.T) {
	obj, _ := removalFixture("Succeeded")
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	deletes := 0
	client.PrependReactor("delete", "dockercontainers", func(action ktesting.Action) (bool, runtime.Object, error) {
		deletes++
		opts := action.(ktesting.DeleteAction).GetDeleteOptions()
		if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "logical" || opts.Preconditions.ResourceVersion == nil || *opts.Preconditions.ResourceVersion != "initial" {
			t.Fatalf("unguarded delete: %+v", opts)
		}
		changed := obj.DeepCopy()
		changed.SetResourceVersion("started")
		changed.SetGeneration(2)
		changed.Object["status"] = map[string]any{"phase": "Running", "observedGeneration": int64(2)}
		if err := client.Tracker().Update(api.GVR, changed, "workloads"); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewConflict(api.GVR.GroupResource(), "test", fmt.Errorf("concurrent start"))
	})
	_, err := removeContainer(context.Background(), &options{namespace: "workloads", client: client, core: kubernetesfake.NewSimpleClientset()}, "test", false)
	if err == nil || deletes != 1 {
		t.Fatalf("err=%v deletes=%d", err, deletes)
	}
	if _, err := client.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{}); err != nil {
		t.Fatal("started resource was deleted")
	}
}

func TestForceRemovalPinsLogicalUID(t *testing.T) {
	obj, _ := removalFixture("Running")
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	deletes := 0
	client.PrependReactor("delete", "dockercontainers", func(action ktesting.Action) (bool, runtime.Object, error) {
		deletes++
		options := action.(ktesting.DeleteAction).GetDeleteOptions()
		if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != "logical" {
			t.Fatal("force delete lacks UID precondition")
		}
		changed := obj.DeepCopy()
		changed.SetUID(types.UID("replacement"))
		if err := client.Tracker().Update(api.GVR, changed, "workloads"); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewConflict(api.GVR.GroupResource(), "test", fmt.Errorf("name reused"))
	})
	_, err := removeContainer(context.Background(), &options{namespace: "workloads", client: client}, "test", true)
	if err == nil || !strings.Contains(err.Error(), "replaced") || deletes != 1 {
		t.Fatalf("err=%v deletes=%d", err, deletes)
	}
}

func TestRemovalWaitDoesNotWaitForReusedName(t *testing.T) {
	obj, _ := removalFixture("Running")
	obj.SetUID(types.UID("replacement"))
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	if err := waitForDeletionOf(context.Background(), &options{namespace: "workloads", client: client}, "test", types.UID("removed"), time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestStopWaitBudgetCanExceedOneMinuteWithoutOverflow(t *testing.T) {
	if stopWaitTimeout(120) <= 2*time.Minute || stopWaitTimeout(api.MaxStopTimeoutSeconds) <= 0 {
		t.Fatal("invalid stop wait budget")
	}
}
