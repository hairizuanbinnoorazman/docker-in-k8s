package cli

import (
	"context"
	"fmt"

	"io"
	"os"
	"strings"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/kube"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

type options struct {
	namespace string
	in        io.Reader
	out       io.Writer
	errOut    io.Writer
	client    dynamic.Interface
	core      kubernetes.Interface
	config    *rest.Config
}

func NewRootCommand() *cobra.Command {
	opts := &options{in: os.Stdin, out: os.Stdout, errOut: os.Stderr}
	cmd := &cobra.Command{
		Use:           "dockube",
		Short:         "Run Docker-like workloads on Kubernetes",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Annotations["dockube.local"] == "true" {
				return nil
			}
			if opts.namespace == "" {
				return fmt.Errorf("namespace is required; set --namespace or DOCKUBE_NAMESPACE")
			}
			config, err := kube.Config()
			if err != nil {
				return err
			}
			clients, err := kube.NewClients(config)
			if err != nil {
				return err
			}
			opts.client = clients.Dynamic
			opts.core = clients.Core
			opts.config = config
			return nil
		},
	}
	cmd.SetOut(opts.out)
	cmd.SetErr(opts.errOut)
	cmd.PersistentFlags().StringVar(&opts.namespace, "namespace", os.Getenv("DOCKUBE_NAMESPACE"), "Kubernetes workload namespace")
	cmd.AddCommand(
		newBuildCommand(opts),
		newRunCommand(opts),
		newContainerCommand(opts, true),
		newInspectCommand(opts),
		newWaitCommand(opts),
		newPSCommand(opts),
		newPortCommand(opts),
		newPortForwardCommand(opts),
		newRMCommand(opts),
		newLogsCommand(opts),
		newStateCommand(opts, "stop", "Stopped"),
		newStateCommand(opts, "start", "Running"),
		newRestartCommand(opts),
		newExecCommand(opts),
		newAttachCommand(opts),
		newComposeCommand(opts),
	)
	return cmd
}

func newExecCommand(opts *options) *cobra.Command {
	var interactive bool
	var tty bool
	cmd := &cobra.Command{
		Use:   "exec [flags] CONTAINER COMMAND [ARG...]",
		Short: "Run a command in a running container",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateTerminalInput(opts, interactive, tty); err != nil {
				return err
			}
			name, err := resolveName(cmd.Context(), opts, args[0])
			if err != nil {
				return err
			}
			obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(cmd.Context(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			podName, err := runningPodName(obj)
			if err != nil {
				return err
			}
			request := opts.core.CoreV1().RESTClient().Post().
				Resource("pods").
				Name(podName).
				Namespace(opts.namespace).
				SubResource("exec").
				VersionedParams(&corev1.PodExecOptions{
					Container: "main",
					Command:   args[1:],
					Stdin:     interactive,
					Stdout:    true,
					Stderr:    !tty,
					TTY:       tty,
				}, clientscheme.ParameterCodec)
			_, err = streamRemote(cmd.Context(), opts, request.URL(), interactive, tty, false)
			return err
		},
	}
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "keep stdin open")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a TTY")
	cmd.Flags().SetInterspersed(false)
	return cmd
}

func runningPodName(obj *unstructured.Unstructured) (string, error) {
	status := api.Status(obj)
	if status.Phase != "Running" {
		return "", fmt.Errorf("container %s is not running", obj.GetName())
	}
	if status.PodName == "" {
		return "", fmt.Errorf("container %s has no active Pod", obj.GetName())
	}
	return status.PodName, nil
}

func waitForPhase(ctx context.Context, opts *options, name, phase string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		status := api.Status(obj)
		fresh := status.ObservedGeneration >= obj.GetGeneration()
		if fresh && status.Phase == "PublishError" && phase == "Running" {
			return fmt.Errorf("port publishing failed: %s", status.Reason)
		}
		if fresh && (status.Phase == phase || (phase == "Stopped" && status.Phase == "Created") || (phase == "Running" && (status.Phase == "Succeeded" || status.Phase == "Failed" || status.Phase == "Restarting") && status.HasExitCode)) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s to become %s: %w", name, phase, ctx.Err())
		case <-ticker.C:
		}
	}
}

func newRunCommand(opts *options) *cobra.Command { return newContainerCommand(opts, false) }

func newContainerCommand(opts *options, createOnly bool) *cobra.Command {
	var name string
	var publish []string
	var volumes []string
	var publishMode string
	var env []string
	var labels []string
	var workdir string
	var entrypoint string
	var detach bool
	var stdin bool
	var tty bool
	var stopTimeout int64
	var restart string
	cmd := &cobra.Command{
		Use:   "run [flags] IMAGE [COMMAND] [ARG...]",
		Short: "Create and run a logical container",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !detach && !createOnly {
				if err := validateTerminalInput(opts, stdin, tty); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("entrypoint") && entrypoint == "" {
				return fmt.Errorf("empty --entrypoint is unsupported: resetting an image entrypoint requires image metadata")
			}
			if cmd.Flags().Changed("stop-timeout") {
				if err := api.ValidateStopTimeout(stopTimeout); err != nil {
					return err
				}
			}
			policy, err := api.ParseRestartPolicy(restart)
			if err != nil {
				return err
			}
			ports, err := api.ParsePublishedPorts(publish, publishMode)
			if err != nil {
				return err
			}
			mounts, err := parseVolumeFlags(volumes)
			if err != nil {
				return err
			}
			if name == "" {
				name = generatedName(args[0])
			}
			spec := api.ContainerSpec{
				RestartPolicy: policy, Image: args[0], DesiredState: "Running", Stdin: stdin, TTY: tty, PublishedPorts: ports, PublishMode: publishMode, WorkingDir: workdir, Mounts: mounts,
			}
			if cmd.Flags().Changed("stop-timeout") {
				spec.StopTimeoutSeconds = &stopTimeout
			}
			if len(args) > 1 {
				spec.Args = args[1:]
			}
			if createOnly {
				spec.DesiredState = "Created"
			}
			if entrypoint != "" {
				spec.Command = []string{entrypoint}
				spec.Args = args[1:]
			}
			for _, value := range env {
				key, val, found := strings.Cut(value, "=")
				if key == "" {
					return fmt.Errorf("environment variable name cannot be empty")
				}
				if !found {
					var ok bool
					val, ok = os.LookupEnv(key)
					if !ok {
						continue
					}
				}
				spec.Env = append(spec.Env, corev1.EnvVar{Name: key, Value: val})
			}
			spec.Labels, err = parseContainerLabels(labels)
			if err != nil {
				return err
			}
			if err := ensureVolumeClaims(cmd.Context(), opts, mounts); err != nil {
				return err
			}
			obj := api.NewContainer(name, opts.namespace, spec)
			created, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Create(cmd.Context(), obj, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
			if err != nil {
				return err
			}
			id := api.ContainerID(string(created.GetUID()))
			if detach || createOnly {
				fmt.Fprintln(opts.out, id)
				return nil
			}
			if stdin {
				return runInteractive(cmd.Context(), opts, created.GetName(), tty)
			}
			return runForeground(cmd.Context(), opts, created.GetName())
		},
	}
	cmd.Flags().StringVar(&restart, "restart", "no", "restart policy: no, on-failure[:N], always, unless-stopped")
	cmd.Flags().Int64Var(&stopTimeout, "stop-timeout", 10, "default Kubernetes stop grace in seconds")
	cmd.Flags().StringVar(&name, "name", "", "assign a name")
	cmd.Flags().StringArrayVarP(&publish, "publish", "p", nil, "publish [PORT:]CONTAINER_PORT[/tcp|udp] through a Service")
	cmd.Flags().StringArrayVarP(&volumes, "volume", "v", nil, "mount a namespace PVC: CLAIM:/absolute/path[:ro|rw] (create missing claims as 1Gi ReadWriteOnce; retain on rm)")
	cmd.Flags().StringVar(&publishMode, "publish-mode", "nodeport", "Service publishing: nodeport, loadbalancer, clusterip")
	cmd.Flags().StringArrayVarP(&labels, "label", "l", nil, "set a Kubernetes-compatible label KEY[=VALUE]")
	cmd.Flags().StringArrayVarP(&env, "env", "e", nil, "set NAME=value or inherit NAME from the local environment")
	cmd.Flags().StringVarP(&workdir, "workdir", "w", "", "working directory inside the container")
	cmd.Flags().StringVar(&entrypoint, "entrypoint", "", "override image entrypoint")
	if createOnly {
		cmd.Use = "create [flags] IMAGE [COMMAND] [ARG...]"
		cmd.Short = "Create a logical container without starting it"
	} else {
		cmd.Flags().BoolVarP(&detach, "detach", "d", false, "run in background")
	}
	cmd.Flags().BoolVarP(&stdin, "interactive", "i", false, "keep stdin open")
	cmd.Flags().BoolVarP(&tty, "tty", "t", false, "allocate a TTY")
	cmd.Flags().SetInterspersed(false)
	return cmd
}

func waitForDeletion(ctx context.Context, opts *options, name string, timeout time.Duration) error {
	return waitForDeletionOf(ctx, opts, name, "", timeout)
}

func waitForDeletionOf(ctx context.Context, opts *options, name string, uid types.UID, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if uid != "" && obj.GetUID() != uid {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out removing container %s: %w", name, ctx.Err())
		case <-ticker.C:
		}
	}
}

func resolveName(ctx context.Context, opts *options, value string) (string, error) {
	_, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, value, metav1.GetOptions{})
	if err == nil {
		return value, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	list, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: api.ManagedByLabel + "=" + api.ManagedByValue,
	})
	if err != nil {
		return "", err
	}
	var match string
	for i := range list.Items {
		status := api.Status(&list.Items[i])
		if len(value) <= len(status.ID) && status.ID[:len(value)] == value {
			if match != "" {
				return "", fmt.Errorf("container ID prefix %q is ambiguous", value)
			}
			match = list.Items[i].GetName()
		}
	}
	if match == "" {
		return "", fmt.Errorf("no such container: %s", value)
	}
	return match, nil
}

func generatedName(image string) string {
	return fmt.Sprintf("dockube-%d", time.Now().UnixNano())
}

func humanDuration(duration time.Duration) string {
	if duration < time.Minute {
		return fmt.Sprintf("%d seconds ago", max(0, int(duration.Seconds())))
	}
	if duration < time.Hour {
		return fmt.Sprintf("%d minutes ago", int(duration.Minutes()))
	}
	return fmt.Sprintf("%d hours ago", int(duration.Hours()))
}

func displayStatus(status api.ContainerStatus) string {
	switch status.Phase {
	case "", "Created":
		return "Created"
	case "Running":
		return "Up"
	case "Succeeded":
		return "Exited (0)"
	case "Failed":
		if status.HasExitCode {
			return fmt.Sprintf("Exited (%d)", status.ExitCode)
		}
		return "Failed"
	default:
		return status.Phase
	}
}
