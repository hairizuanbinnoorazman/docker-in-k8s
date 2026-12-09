package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
)

func TestCreateUsesDockerCommandArguments(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	var out bytes.Buffer
	cmd := newContainerCommand(&options{namespace: "workloads", client: client, out: &out}, true)
	cmd.SetArgs([]string{"-it", "--name", "test", "busybox", "sh", "-c", "echo hello"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	obj, err := client.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := api.Spec(obj)
	if spec.DesiredState != "Created" || len(spec.Command) != 0 || len(spec.Args) != 3 || spec.Args[0] != "sh" || !spec.Stdin || !spec.TTY {
		t.Fatalf("spec=%+v", spec)
	}
}

func TestEmptyEntrypointAndCreateDetachRejectedBeforeMutation(t *testing.T) {
	for _, args := range [][]string{{"--entrypoint", "", "busybox"}, {"-d", "busybox"}} {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		cmd := newContainerCommand(&options{namespace: "workloads", client: client, out: &bytes.Buffer{}}, true)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Fatal("unsupported option accepted")
		}
		if len(client.Actions()) != 0 {
			t.Fatal("invalid command mutated cluster")
		}
	}
}

func TestInspectSchemaAndTemplates(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Created", Args: []string{"echo", "hello"}, Env: []corev1.EnvVar{
		{Name: "LITERAL", Value: "value"}, {Name: "REFERENCE", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "existing"}, Key: "key"}}},
	}})
	obj.SetUID(types.UID("logical"))
	obj.SetGeneration(1)
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	core := kubernetesfake.NewSimpleClientset()
	var out bytes.Buffer
	opts := &options{namespace: "workloads", client: client, core: core, out: &out}
	cmd := newInspectCommand(opts)
	cmd.SetArgs([]string{"test"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var records []containerInspection
	if err := json.Unmarshal(out.Bytes(), &records); err != nil {
		t.Fatal(err)
	}
	record := records[0]
	if record.Name != "/test" || record.State.Status != "created" || record.State.Running || record.State.ExitCode == nil || *record.State.ExitCode != 0 || record.Dockube.HasExitCode || record.Dockube.Pod != nil {
		t.Fatalf("record=%+v", record)
	}
	if len(record.Config.Env) != 1 || record.Config.Env[0] != "LITERAL=value" || len(record.Dockube.EnvReferences) != 1 {
		t.Fatalf("environment=%+v", record)
	}
	if len(core.Actions()) != 0 {
		t.Fatal("created inspection read Pod or Secret data")
	}
	out.Reset()
	cmd = newInspectCommand(opts)
	cmd.SetArgs([]string{"--format", `{{.State.Status}}|{{.Config.Image}}|{{json .Config.Cmd}}`, "test"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "created|busybox|[\"echo\",\"hello\"]\n" {
		t.Fatalf("out=%q", out.String())
	}
	out.Reset()
	cmd = newInspectCommand(opts)
	cmd.SetArgs([]string{"-f", "{{.State.Pid}}", "test"})
	if err := cmd.Execute(); err == nil || out.Len() != 0 {
		t.Fatalf("unsupported field returned fabricated data: %v %q", err, out.String())
	}
}

func TestInspectionDoesNotSubstituteReplacementPod(t *testing.T) {
	spec := api.ContainerSpec{Image: "busybox", DesiredState: "Running"}
	obj := api.NewContainer("test", "workloads", spec)
	obj.SetUID(types.UID("logical"))
	obj.Object["status"] = map[string]any{"phase": "Running", "executionID": "old", "currentPodName": "test-pod"}
	pod := api.PodFor(obj, spec)
	pod.Name = "test-pod"
	pod.UID = types.UID("replacement")
	core := kubernetesfake.NewSimpleClientset(pod)
	var out bytes.Buffer
	cmd := newInspectCommand(&options{namespace: "workloads", client: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj), core: core, out: &out})
	cmd.SetArgs([]string{"test"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var records []containerInspection
	if err := json.Unmarshal(out.Bytes(), &records); err != nil {
		t.Fatal(err)
	}
	if records[0].Dockube.Pod != nil || records[0].Dockube.StatusCurrent {
		t.Fatal("inspection attached unrelated execution data")
	}
}

func TestInspectionUnavailableExitIsNull(t *testing.T) {
	obj := api.NewContainer("test", "workloads", api.ContainerSpec{Image: "busybox", DesiredState: "Stopped"})
	obj.Object["status"] = map[string]any{"phase": "Stopped", "reason": "TerminationStatusUnavailable"}
	record, err := inspectionFor(obj)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(record)
	if !strings.Contains(string(data), `"ExitCode":null`) || record.State.Error != "TerminationStatusUnavailable" {
		t.Fatalf("record=%s", data)
	}
}
