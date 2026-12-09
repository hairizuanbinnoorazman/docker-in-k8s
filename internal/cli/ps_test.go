package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func psFixture(name, phase, uid string, created time.Time, labels map[string]string, code *int64) *unstructured.Unstructured {
	obj := api.NewContainer(name, "workloads", api.ContainerSpec{Image: "busybox:1.36", DesiredState: "Running", Args: []string{"sh", "-c", "echo something long enough to truncate"}, Labels: labels})
	obj.SetUID(types.UID(uid))
	obj.SetCreationTimestamp(metav1.NewTime(created))
	status := map[string]any{"phase": phase}
	if code != nil {
		status["exitCode"] = *code
	}
	obj.Object["status"] = status
	return obj
}

func TestPSFilterAndFormatBehavior(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	created := psFixture("alpha", "Created", "alpha", now.Add(-3*time.Second), map[string]string{"group": "a", "shared": "yes"}, nil)
	running := psFixture("beta", "Running", "beta", now.Add(-2*time.Second), map[string]string{"group": "b", "shared": "yes"}, nil)
	exited := psFixture("gamma", "Failed", "gamma", now.Add(-time.Second), map[string]string{"group": "a"}, ptrCode(7))
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.GVR: api.Kind + "List"}, created, running, exited)
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--format", "{{.Names}}"}, "beta\n"},
		{[]string{"-a", "--format", "{{.Names}}"}, "gamma\nbeta\nalpha\n"},
		{[]string{"-f", "status=created", "--format", "{{.Names}}"}, "alpha\n"},
		{[]string{"-f", "exited=7", "--format", "{{.Names}}"}, ""},
		{[]string{"-a", "-f", "exited=7", "--format", "{{.Names}}"}, "gamma\n"},
		{[]string{"-a", "-f", "name=^alpha$", "--format", "{{.Names}}"}, "alpha\n"},
		{[]string{"-a", "-f", "name=^/alpha$", "--format", "{{.Names}}"}, "alpha\n"},
		{[]string{"-a", "-f", "name=alpha", "-f", "name=beta", "--format", "{{.Names}}"}, "beta\nalpha\n"},
		{[]string{"-a", "-f", "label=group=a", "-f", "label=shared", "--format", "{{.Names}}"}, "alpha\n"},
		{[]string{"-a", "-f", "label=group=a", "-f", "label=group=b", "--format", "{{.Names}}"}, ""},
		{[]string{"-a", "-f", "before=beta", "--format", "{{.Names}}"}, "alpha\n"},
		{[]string{"-a", "-f", "since=alpha", "--format", "{{.Names}}"}, "gamma\nbeta\n"},
		{[]string{"-l", "--format", "{{.Names}}"}, "gamma\n"},
		{[]string{"-n", "0", "--format", "{{.Names}}"}, "beta\n"},
		{[]string{"-a", "-n", "2", "--format", "{{.Names}}"}, "gamma\nbeta\n"},
		{[]string{"-f", "status=running", "--format", `{{.Label "group"}}`}, "b\n"},
	}
	for _, test := range tests {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			var out bytes.Buffer
			cmd := newPSCommand(&options{namespace: "workloads", client: client, out: &out})
			cmd.SetArgs(test.args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if out.String() != test.want {
				t.Fatalf("out=%q want=%q", out.String(), test.want)
			}
		})
	}
	var out bytes.Buffer
	cmd := newPSCommand(&options{namespace: "workloads", client: client, out: &out})
	cmd.SetArgs([]string{"-a", "-q"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if out.String() != api.Status(exited).ID+"\n"+api.Status(running).ID+"\n"+api.Status(created).ID+"\n" {
		t.Fatalf("quiet=%q", out.String())
	}
	out.Reset()
	cmd = newPSCommand(&options{namespace: "workloads", client: client, out: &out})
	cmd.SetArgs([]string{"--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var row psRow
	if err := json.Unmarshal(out.Bytes(), &row); err != nil {
		t.Fatal(err)
	}
	if row.State != "running" || row.Names != "beta" {
		t.Fatalf("row=%+v", row)
	}
	out.Reset()
	cmd = newPSCommand(&options{namespace: "workloads", client: client, out: &out})
	cmd.SetArgs([]string{"--format", `table {{.Names}}\t{{.State}}`})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), `\t`) || !strings.HasPrefix(out.String(), "NAMES") || !strings.Contains(out.String(), "beta") {
		t.Fatalf("table=%q", out.String())
	}
}

func TestPSRejectsInvalidInputWithoutClusterCalls(t *testing.T) {
	for _, args := range [][]string{{"extra"}, {"-f", "before=a", "-f", "before=b"}, {"-f", "since=a", "-f", "since=b"}, {"-f", "unknown=x"}, {"-f", "name=["}, {"-q", "--format", "json"}, {"-l", "-n", "2"}, {"--format", "{{"}} {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		cmd := newPSCommand(&options{client: client, out: &bytes.Buffer{}})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Fatal("invalid input accepted")
		}
		if len(client.Actions()) != 0 {
			t.Fatal("invalid input contacted cluster")
		}
	}
}

func TestRunLabelsCannotOverrideOwnership(t *testing.T) {
	for _, value := range []string{api.ManagedByLabel + "=other", "dockube.io/compose-project=hijack", "bad key=value", "key=bad value"} {
		if _, err := parseContainerLabels([]string{value}); err == nil {
			t.Fatalf("invalid label accepted: %s", value)
		}
	}
	labels, err := parseContainerLabels([]string{"team=first", "team=last", "empty"})
	if err != nil || labels["team"] != "last" || labels["empty"] != "" {
		t.Fatalf("labels=%v err=%v", labels, err)
	}
}
