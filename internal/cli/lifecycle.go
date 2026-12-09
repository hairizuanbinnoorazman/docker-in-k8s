package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

func addStopTimeoutFlags(cmd *cobra.Command, value *int64) {
	cmd.Flags().Int64VarP(value, "timeout", "t", 0, "requested Kubernetes grace in seconds (default: container setting)")
	cmd.Flags().Int64Var(value, "time", 0, "alias for --timeout")
}
func stopTimeoutOverride(cmd *cobra.Command, value int64) (*int64, error) {
	timeout, alias := cmd.Flags().Changed("timeout"), cmd.Flags().Changed("time")
	if timeout && alias {
		return nil, fmt.Errorf("choose either --timeout or --time")
	}
	if !timeout && !alias {
		return nil, nil
	}
	if err := api.ValidateStopTimeout(value); err != nil {
		return nil, err
	}
	return &value, nil
}
func stopWaitTimeout(seconds int64) time.Duration {
	return max(time.Minute, time.Duration(seconds+45)*time.Second)
}

func newStateCommand(opts *options, commandName, desiredState string) *cobra.Command {
	var timeout int64
	cmd := &cobra.Command{Use: commandName + " CONTAINER [CONTAINER...]", Short: commandName + " logical containers", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var override *int64
		if desiredState == "Stopped" {
			var err error
			override, err = stopTimeoutOverride(cmd, timeout)
			if err != nil {
				return err
			}
		}
		for _, value := range args {
			name, err := resolveName(cmd.Context(), opts, value)
			if err != nil {
				return err
			}
			grace, err := setDesiredStateWithTimeout(cmd.Context(), opts.client, opts.namespace, name, desiredState, override)
			if err != nil {
				return err
			}
			wait := time.Minute
			if desiredState == "Stopped" {
				wait = stopWaitTimeout(grace)
			}
			if err := waitForPhase(cmd.Context(), opts, name, desiredState, wait); err != nil {
				return err
			}
			fmt.Fprintln(opts.out, name)
		}
		return nil
	}}
	if desiredState == "Stopped" {
		cmd.Long = "Stop logical containers through Kubernetes. Timeout requests deletion grace; the runtime may apply a minimum shutdown window even for zero. Exact Docker signal deadlines are not guaranteed."
		addStopTimeoutFlags(cmd, &timeout)
	}
	return cmd
}

func newRestartCommand(opts *options) *cobra.Command {
	var timeout int64
	cmd := &cobra.Command{Use: "restart CONTAINER [CONTAINER...]", Short: "Restart logical containers", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		override, err := stopTimeoutOverride(cmd, timeout)
		if err != nil {
			return err
		}
		for _, value := range args {
			name, err := resolveName(cmd.Context(), opts, value)
			if err != nil {
				return err
			}
			grace, err := setDesiredStateWithTimeout(cmd.Context(), opts.client, opts.namespace, name, "Stopped", override)
			if err != nil {
				return err
			}
			if err := waitForPhase(cmd.Context(), opts, name, "Stopped", stopWaitTimeout(grace)); err != nil {
				return err
			}
			if err := setDesiredState(cmd.Context(), opts.client, opts.namespace, name, "Running"); err != nil {
				return err
			}
			if err := waitForPhase(cmd.Context(), opts, name, "Running", time.Minute); err != nil {
				return err
			}
			fmt.Fprintln(opts.out, name)
		}
		return nil
	}}
	cmd.Long = "Stop and start a fresh execution. Timeout requests Kubernetes deletion grace; the runtime may apply a minimum shutdown window even for zero."
	addStopTimeoutFlags(cmd, &timeout)
	return cmd
}

func setDesiredState(ctx context.Context, client dynamic.Interface, namespace, name, state string) error {
	_, err := setDesiredStateWithTimeout(ctx, client, namespace, name, state, nil)
	return err
}
func setDesiredStateWithTimeout(ctx context.Context, client dynamic.Interface, namespace, name, state string, override *int64) (int64, error) {
	resource := client.Resource(api.GVR).Namespace(namespace)
	for attempt := 0; attempt < 5; attempt++ {
		obj, err := resource.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return 0, err
		}
		if err := api.RequestStateWithTimeout(obj, state, override); err != nil {
			return 0, err
		}
		spec, err := api.Spec(obj)
		if err != nil {
			return 0, err
		}
		if _, err := resource.Update(ctx, obj, metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict}); err == nil {
			return api.EffectiveStopTimeout(spec), nil
		} else if !apierrors.IsConflict(err) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("could not update %s after conflicts", name)
}

func newRMCommand(opts *options) *cobra.Command {
	var force bool
	cmd := &cobra.Command{Use: "rm [flags] CONTAINER [CONTAINER...]", Short: "Remove logical containers", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		failures := []error{}
		for _, value := range args {
			if err := cmd.Context().Err(); err != nil {
				return errors.Join(append(failures, err)...)
			}
			name, err := resolveName(cmd.Context(), opts, value)
			if err == nil {
				var uid types.UID
				uid, err = removeContainer(cmd.Context(), opts, name, force)
				if err == nil {
					err = waitForDeletionOf(cmd.Context(), opts, name, uid, 30*time.Second)
				}
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", value, err))
				continue
			}
			fmt.Fprintln(opts.out, name)
		}
		return errors.Join(failures...)
	}}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "remove an active/uncertain execution using Kubernetes force deletion")
	return cmd
}

func removeContainer(ctx context.Context, opts *options, name string, force bool) (types.UID, error) {
	resource := opts.client.Resource(api.GVR).Namespace(opts.namespace)
	var uid types.UID
	for attempt := 0; attempt < 5; attempt++ {
		obj, err := resource.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return uid, err
		}
		if uid == "" {
			uid = obj.GetUID()
		} else if uid != obj.GetUID() {
			return uid, fmt.Errorf("container %s was replaced during removal", name)
		}
		if !force {
			if err := checkRemovable(ctx, opts, obj); err != nil {
				return uid, err
			}
		}
		preconditions := &metav1.Preconditions{UID: &uid}
		if !force {
			version := obj.GetResourceVersion()
			preconditions.ResourceVersion = &version
		}
		err = resource.Delete(ctx, name, metav1.DeleteOptions{Preconditions: preconditions})
		if err == nil {
			return uid, nil
		}
		if !apierrors.IsConflict(err) {
			return uid, err
		}
	}
	return uid, fmt.Errorf("could not remove %s after concurrent changes; retry the command", name)
}

func containerStopWaitTimeout(ctx context.Context, opts *options, name string) (time.Duration, error) {
	obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	spec, err := api.Spec(obj)
	if err != nil {
		return 0, err
	}
	return stopWaitTimeout(api.EffectiveStopTimeout(spec)), nil
}

func checkRemovable(ctx context.Context, opts *options, obj *unstructured.Unstructured) error {
	active := func() error {
		return fmt.Errorf("container %s has an active or uncertain execution; stop it first or use rm -f", obj.GetName())
	}
	spec, err := api.Spec(obj)
	if err != nil {
		return err
	}
	status := api.Status(obj)
	created := spec.DesiredState == "Created" && status.ExecutionID == ""
	stopped := status.Phase == "Stopped"
	terminal := status.HasExitCode && (status.Phase == "Succeeded" || status.Phase == "Failed")
	if !created && (status.ObservedGeneration < obj.GetGeneration() || (!stopped && !terminal)) {
		return active()
	}
	podName := status.PodName
	if podName == "" {
		podName = api.PodName(obj.GetName(), string(obj.GetUID()))
	}
	pod, err := opts.core.CoreV1().Pods(opts.namespace).Get(ctx, podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(pod, obj) {
		return fmt.Errorf("Pod %s is owned by another resource", podName)
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name == "main" && container.State.Terminated != nil && container.State.Terminated.Reason != "ContainerStatusUnknown" {
			return nil
		}
	}
	return active()
}
