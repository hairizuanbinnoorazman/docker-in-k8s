package cli

import (
	"bytes"
	"context"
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

func TestRunDockerFlags(t *testing.T) {
	t.Setenv("INHERIT_ME", "inherited")
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	opts := &options{namespace: "test", client: dc, out: &bytes.Buffer{}}
	cmd := newRunCommand(opts)
	cmd.SetArgs([]string{"-d", "--name", "web", "-p", "32080:80", "-e", "A=b=c", "-e", "INHERIT_ME", "-w", "/tmp", "--entrypoint", "sh", "busybox", "-c", "echo hello"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	obj, err := dc.Resource(api.GVR).Namespace("test").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := api.Spec(obj)
	if err != nil {
		t.Fatal(err)
	}
	if spec.WorkingDir != "/tmp" || spec.Command[0] != "sh" || spec.Args[0] != "-c" || len(spec.Env) != 2 || spec.Env[0].Value != "b=c" || spec.Env[1].Value != "inherited" || spec.PublishedPorts[0].Published != 32080 {
		t.Fatalf("bad spec: %+v", spec)
	}
}

func TestPortOutput(t *testing.T) {
	ports, _ := api.ParsePublishedPorts([]string{"32080:80/tcp", "32080:80/udp"}, "nodeport")
	spec := api.ContainerSpec{Image: "busybox", PublishedPorts: ports, PublishMode: "nodeport"}
	obj := api.NewContainer("web", "test", spec)
	obj.SetUID(types.UID("uid"))
	svc := api.PublishingService(obj, spec)
	pod := api.PodFor(obj, spec)
	pod.Status.HostIP = "192.0.2.10"
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	kc := kubernetesfake.NewSimpleClientset(svc, pod)
	for _, test := range []struct{ filter, want string }{
		{"", "80/tcp -> 192.0.2.10:32080\n80/udp -> 192.0.2.10:32080\n"},
		{"80", "192.0.2.10:32080\n"}, {"80/udp", "192.0.2.10:32080\n"},
	} {
		out := &bytes.Buffer{}
		cmd := newPortCommand(&options{namespace: "test", client: dc, core: kc, out: out})
		args := []string{"web"}
		if test.filter != "" {
			args = append(args, test.filter)
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if out.String() != test.want {
			t.Fatalf("output=%q want=%q", out.String(), test.want)
		}
	}
	// Pending LoadBalancer reports an actionable error, not an invented endpoint.
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer
	if _, err := kc.CoreV1().Services("test").Update(context.Background(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cmd := newPortCommand(&options{namespace: "test", client: dc, core: kc, out: &bytes.Buffer{}})
	cmd.SetArgs([]string{"web"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("error=%v", err)
	}
}
