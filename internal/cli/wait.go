package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// processExit preserves the workload status without adding diagnostics to its output.
type processExit int

func (e processExit) Error() string   { return fmt.Sprintf("container exited with code %d", e) }
func (e processExit) ExitStatus() int { return int(e) }

func newWaitCommand(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "wait CONTAINER [CONTAINER...]",
		Short: "Wait for containers to exit and print their exit codes",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, value := range args {
				name, err := resolveName(cmd.Context(), opts, value)
				if err != nil {
					return err
				}
				code, err := waitForExit(cmd.Context(), opts, name)
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintln(opts.out, code); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func waitForExit(ctx context.Context, opts *options, name string) (int64, error) {
	return waitForExecution(ctx, opts, name, "")
}

func waitForExecution(ctx context.Context, opts *options, name, executionID string) (int64, error) {
	var logicalUID string
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return 0, err
		}
		if logicalUID == "" {
			logicalUID = string(obj.GetUID())
		} else if logicalUID != string(obj.GetUID()) {
			return 0, fmt.Errorf("container %s was replaced", name)
		}
		desired, _, _ := unstructured.NestedString(obj.Object, "spec", "desiredState")
		if desired == "Created" && executionID == "" {
			return 0, nil
		}
		status := api.Status(obj)
		fresh := status.ObservedGeneration >= obj.GetGeneration()
		if executionID == "" && fresh && status.Phase != "Updating" {
			executionID = status.ExecutionID
		}
		if executionID != "" {
			previous, _, _ := unstructured.NestedString(obj.Object, "status", "lastTermination", "executionID")
			code, found, _ := unstructured.NestedInt64(obj.Object, "status", "lastTermination", "exitCode")
			if previous == executionID && found {
				return code, nil
			}
			if status.ExecutionID != "" && status.ExecutionID != executionID {
				return 0, fmt.Errorf("container %s execution was replaced without a retained exit code", name)
			}
		}
		if fresh && status.Phase != "Updating" {
			switch status.Phase {
			case "Created":
				if executionID != "" {
					return 0, fmt.Errorf("container %s execution was replaced by a never-started container", name)
				}
				return 0, nil
			case "Succeeded", "Failed", "Stopped":
				if status.HasExitCode {
					return status.ExitCode, nil
				}
				return 0, fmt.Errorf("container %s terminated without a recorded exit code (not retained): %s", name, status.Reason)
			case "PublishError":
				return 0, fmt.Errorf("port publishing failed: %s", status.Reason)
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Kubernetes logs merge stdout and stderr. Following them catches output even
// from a process that finishes before the controller observes Running.
func runForeground(ctx context.Context, opts *options, name string) error {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		status := api.Status(obj)
		if status.Phase == "PublishError" {
			return fmt.Errorf("port publishing failed: %s", status.Reason)
		}
		if status.Phase == "Stopped" {
			return fmt.Errorf("container %s stopped before logs could be read", name)
		}
		podName := api.PodName(name, string(obj.GetUID()))
		pod, err := opts.core.CoreV1().Pods(opts.namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil && (pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded) && !podHasStarted(pod) {
			return fmt.Errorf("container %s terminated before starting: %s", name, pod.Status.Reason)
		}
		if err == nil && podHasStarted(pod) {
			stream, err := opts.core.CoreV1().Pods(opts.namespace).GetLogs(podName, &corev1.PodLogOptions{Container: "main", Follow: true}).Stream(ctx)
			if err != nil {
				return fmt.Errorf("read container output: %w", err)
			}
			_, copyErr := io.Copy(opts.out, stream)
			stream.Close()
			if copyErr != nil {
				return fmt.Errorf("stream container output: %w", copyErr)
			}
			return workloadExit(ctx, opts, name, string(pod.UID))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func podHasStarted(pod *corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "main" {
			return status.State.Running != nil || status.State.Terminated != nil
		}
	}
	return false
}
