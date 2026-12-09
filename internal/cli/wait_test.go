package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

func TestWaitForExit(t *testing.T) {
	for _, tc := range []struct {
		phase   string
		code    *int64
		want    int64
		failure string
	}{
		{"Succeeded", ptrCode(0), 0, ""},
		{"Failed", ptrCode(7), 7, ""},
		{"Failed", nil, 0, "without a recorded exit code"},
		{"Stopped", nil, 0, "not retained"},
		{"PublishError", nil, 0, "port publishing failed"},
	} {
		t.Run(fmt.Sprintf("%s-%v", tc.phase, tc.code), func(t *testing.T) {
			obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox"})
			status := map[string]any{"phase": tc.phase}
			if tc.code != nil {
				status["exitCode"] = *tc.code
			}
			obj.Object["status"] = status
			opts := &options{namespace: "workloads", client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)}
			code, err := waitForExit(context.Background(), opts, "test")
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || code != tc.want {
				t.Fatalf("code=%d err=%v", code, err)
			}
		})
	}
}
func ptrCode(n int64) *int64 { return &n }

func TestWaitCancellation(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox"})
	opts := &options{namespace: "workloads", client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := waitForExit(ctx, opts, "test")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestForegroundCompletedBeforeObservation(t *testing.T) {
	for _, code := range []int{0, 7} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/log") {
					if r.URL.Query().Get("follow") != "true" {
						t.Error("logs must follow")
					}
					fmt.Fprint(w, "first\nlast\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"test-pod"},"status":{"phase":"Failed","containerStatuses":[{"name":"main","state":{"terminated":{"exitCode":%d}}}]}}`, code)
			}))
			defer server.Close()
			core, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox"})
			obj.SetUID(types.UID("uid"))
			obj.Object["status"] = map[string]any{"phase": "Failed", "exitCode": int64(code)}
			var out bytes.Buffer
			opts := &options{namespace: "workloads", out: &out, core: core, client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)}
			err = runForeground(context.Background(), opts, "test")
			if code == 0 && err != nil {
				t.Fatal(err)
			}
			if code != 0 {
				var exit interface{ ExitStatus() int }
				if !errors.As(err, &exit) || exit.ExitStatus() != code {
					t.Fatalf("err=%v", err)
				}
			}
			if out.String() != "first\nlast\n" {
				t.Fatalf("output=%q", out.String())
			}
		})
	}
}

func TestWaitAcrossExecutionReplacement(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox"})
	obj.SetUID(types.UID("logical"))
	obj.SetGeneration(3)
	obj.Object["status"] = map[string]any{"phase": "Running", "executionID": "new", "observedGeneration": int64(3), "lastTermination": map[string]any{"executionID": "old", "exitCode": int64(23)}}
	opts := &options{namespace: "workloads", client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)}
	code, err := waitForExecution(context.Background(), opts, "test", "old")
	if err != nil || code != 23 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	_, err = waitForExecution(context.Background(), opts, "test", "missing")
	if err == nil || !strings.Contains(err.Error(), "replaced without") {
		t.Fatalf("err=%v", err)
	}
}

func TestNewWaitDoesNotConsumePreviousExecution(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Running"})
	obj.SetUID(types.UID("logical"))
	obj.SetGeneration(3)
	// Start has changed spec, but the controller has not observed it yet.
	stale := obj.DeepCopy()
	stale.Object["status"] = map[string]any{"phase": "Stopped", "executionID": "old", "exitCode": int64(23), "observedGeneration": int64(2)}
	updating := obj.DeepCopy()
	updating.Object["status"] = map[string]any{"phase": "Updating", "executionID": "old", "exitCode": int64(23), "observedGeneration": int64(3), "lastTermination": map[string]any{"executionID": "old", "exitCode": int64(23)}}
	current := obj.DeepCopy()
	current.Object["status"] = map[string]any{"phase": "Failed", "executionID": "new", "exitCode": int64(7), "observedGeneration": int64(3), "lastTermination": map[string]any{"executionID": "new", "exitCode": int64(7)}}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	reads := 0
	client.PrependReactor("get", "dockercontainers", func(action ktesting.Action) (bool, runtime.Object, error) {
		defer func() { reads++ }()
		if reads == 0 {
			return true, stale.DeepCopy(), nil
		}
		if reads == 1 {
			return true, updating.DeepCopy(), nil
		}
		return true, current.DeepCopy(), nil
	})
	code, err := waitForExit(context.Background(), &options{namespace: "workloads", client: client}, "test")
	if err != nil || code != 7 || reads < 3 {
		t.Fatalf("code=%d err=%v reads=%d", code, err, reads)
	}
}

func TestWaitStoppedWithRetainedCode(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Stopped"})
	obj.Object["status"] = map[string]any{"phase": "Stopped", "executionID": "stopped", "exitCode": int64(23)}
	opts := &options{namespace: "workloads", client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)}
	code, err := waitForExit(context.Background(), opts, "test")
	if err != nil || code != 23 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestWaitCreatedDoesNotNeedControllerObservation(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Created"})
	obj.SetGeneration(1)
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	code, err := waitForExit(ctx, &options{namespace: "workloads", client: client}, "test")
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestBoundExecutionCannotConsumeCreatedDefault(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Created"})
	obj.Object["status"] = map[string]any{"phase": "Created"}
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	_, err := waitForExecution(context.Background(), &options{namespace: "workloads", client: client}, "test", "removed-execution")
	if err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("err=%v", err)
	}
}
