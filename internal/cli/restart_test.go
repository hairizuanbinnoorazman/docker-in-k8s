package cli

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestRestartCLIValidationAndInspection(t *testing.T) {
	for _, policy := range []string{"always", "on-failure:2", "always:2"} {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		var out bytes.Buffer
		cmd := newContainerCommand(&options{namespace: "ns", client: client, out: &out}, true)
		cmd.SetArgs([]string{"--name", "test", "--restart", policy, "busybox"})
		err := cmd.Execute()
		if policy == "always:2" {
			if err == nil || len(client.Actions()) != 0 {
				t.Fatal("invalid policy mutated cluster")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		obj, _ := client.Resource(api.GVR).Namespace("ns").Get(context.Background(), "test", metav1.GetOptions{})
		obj.Object["status"] = map[string]any{"phase": "Restarting", "restartCount": int64(2), "exitCode": int64(7)}
		view, err := inspectionFor(obj)
		if err != nil {
			t.Fatal(err)
		}
		if view.RestartCount != 2 || !view.State.Restarting || !view.State.Running || view.State.Status != "restarting" {
			t.Fatalf("view=%+v", view)
		}
		want, _ := api.ParseRestartPolicy(policy)
		if view.HostConfig.RestartPolicy.Name != want.Name {
			t.Fatal("policy omitted")
		}
	}
}
func TestPSIncludesRestartingByDefault(t *testing.T) {
	obj := psFixture("test", "Restarting", "uid", time.Now(), nil, ptrCode(7))
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.GVR: api.Kind + "List"}, obj)
	var out bytes.Buffer
	cmd := newPSCommand(&options{namespace: "workloads", client: client, out: &out})
	cmd.SetArgs([]string{"--filter", "status=restarting", "--format", "{{.Names}}"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "test\n" {
		t.Fatalf("out=%q", out.String())
	}
}
