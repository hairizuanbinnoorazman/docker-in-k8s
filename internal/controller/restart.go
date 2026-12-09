package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func terminalPod(pod *corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == "main" && s.State.Terminated != nil {
			return true
		}
	}
	return false
}
func (r *Reconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// count includes an already authorized pending restart. Persist authorization
// before deleting the old execution; retries and controller restarts reuse it.
func restartAllowed(spec api.ContainerSpec, status map[string]any, pending bool) bool {
	p := api.EffectiveRestartPolicy(spec)
	switch p.Name {
	case "always", "unless-stopped":
		return true
	case "on-failure":
		code, known := status["exitCode"].(int64)
		if !known || code == 0 {
			return false
		}
		count, _ := status["restartCount"].(int64)
		return p.MaximumRetryCount == 0 || count < p.MaximumRetryCount || (pending && count == p.MaximumRetryCount)
	}
	return false
}

func restartDelay(streak int64) time.Duration {
	if streak >= 11 {
		return time.Minute
	}
	if streak < 1 {
		streak = 1
	}
	d := 100 * time.Millisecond * time.Duration(int64(1)<<(streak-1))
	if d > time.Minute {
		return time.Minute
	}
	return d
}

func (r *Reconciler) saveExecutionStatus(ctx context.Context, obj *unstructured.Unstructured, status map[string]any) error {
	copy := obj.DeepCopy()
	copy.Object["status"] = status
	_, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{})
	return err
}

// reconcileExit also handles a missing Pod using the last durable status. No
// exit code is fabricated for lost executions; only unconditional policies
// recover them automatically.
func (r *Reconciler) reconcileExit(ctx context.Context, obj *unstructured.Unstructured, spec api.ContainerSpec, pod *corev1.Pod) error {
	status, _, _ := unstructured.NestedMap(obj.Object, "status")
	if status == nil {
		status = map[string]any{}
	}
	if pod != nil {
		status = api.StatusMap(obj, pod)
	}
	execution, _ := status["executionID"].(string)
	// A publishing error may have replaced the status projection, but a matching
	// retained termination still proves this execution's exit code.
	if _, known := status["exitCode"]; !known {
		if previous, ok := status["lastTermination"].(map[string]any); ok && previous["executionID"] == execution {
			if code, ok := previous["exitCode"].(int64); ok {
				status["exitCode"] = code
			}
		}
	}
	pendingFor, _ := status["restartFor"].(string)
	pending := execution != "" && pendingFor == execution
	if !restartAllowed(spec, status, pending) {
		delete(status, "restartFor")
		delete(status, "nextRestartAt")
		if _, known := status["exitCode"]; known {
			if status["exitCode"] == int64(0) {
				status["phase"] = "Succeeded"
			} else {
				status["phase"] = "Failed"
			}
		} else {
			status["phase"] = "Failed"
			status["reason"] = "ExecutionLostWithoutExitCode"
		}
		status["observedGeneration"] = obj.GetGeneration()
		if pod == nil {
			delete(status, "currentPodName")
		}
		if err := r.saveExecutionStatus(ctx, obj, status); err != nil {
			return err
		}
		if pod != nil && !pod.DeletionTimestamp.IsZero() {
			return r.releaseExecution(ctx, pod)
		}
		return nil
	}
	if !pending {
		count, _ := status["restartCount"].(int64)
		streak, _ := status["restartBackoff"].(int64)
		started, _ := status["startedAt"].(string)
		finished, _ := status["finishedAt"].(string)
		start, se := time.Parse(time.RFC3339Nano, started)
		end, ee := time.Parse(time.RFC3339Nano, finished)
		if se == nil && ee == nil && end.Sub(start) >= 10*time.Second {
			streak = 0
		}
		if streak < 11 {
			streak++
		}
		status["restartCount"] = count + 1
		status["restartBackoff"] = streak
		status["restartFor"] = execution
		status["nextRestartAt"] = r.clock().Add(restartDelay(streak)).UTC().Format(time.RFC3339Nano)
	}
	status["phase"] = "Restarting"
	status["observedGeneration"] = obj.GetGeneration()
	if pod == nil {
		delete(status, "currentPodName")
	}
	if err := r.saveExecutionStatus(ctx, obj, status); err != nil {
		return err
	}
	deadline, err := time.Parse(time.RFC3339Nano, fmt.Sprint(status["nextRestartAt"]))
	if err != nil {
		return fmt.Errorf("invalid persisted restart deadline: %w", err)
	}
	if r.clock().Before(deadline) {
		return nil
	}
	if pod != nil {
		if err := r.releaseExecution(ctx, pod); err != nil {
			return err
		}
		if pod.DeletionTimestamp.IsZero() {
			zero := int64(0)
			err := r.core.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: &zero, Preconditions: &metav1.Preconditions{UID: &pod.UID}})
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	}
	// Fetch current desired state before creating after the status mutation. The
	// API does not offer a cross-resource transaction; recheck on every attempt.
	latest, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).Get(ctx, obj.GetName(), metav1.GetOptions{})
	if err != nil {
		return err
	}
	freshSpec, err := api.Spec(latest)
	if err != nil {
		return err
	}
	if latest.GetUID() != obj.GetUID() || !latest.GetDeletionTimestamp().IsZero() || freshSpec.DesiredState != "Running" || api.SpecHash(freshSpec) != api.SpecHash(spec) {
		return nil
	}
	if !restartAllowed(freshSpec, status, true) {
		return nil
	}
	created, err := r.core.CoreV1().Pods(obj.GetNamespace()).Create(ctx, api.PodFor(latest, freshSpec), metav1.CreateOptions{})
	if err != nil {
		return err
	}
	return r.updateStatus(ctx, latest, created)
}

func (r *Reconciler) reconcileMissing(ctx context.Context, obj *unstructured.Unstructured, spec api.ContainerSpec) error {
	status := api.Status(obj)
	hash, _, _ := unstructured.NestedString(obj.Object, "status", "launchHash")
	// A new runRequest/configuration authorizes a new execution. A disappeared
	// completed Pod by itself does not authorize re-running completed work.
	fresh := status.ExecutionID == "" || (hash != "" && hash != api.SpecHash(spec)) || (hash == "" && spec.RunRequest != "" && status.ObservedGeneration < obj.GetGeneration())
	if !fresh {
		return r.reconcileExit(ctx, obj, spec, nil)
	}
	pod, err := r.core.CoreV1().Pods(obj.GetNamespace()).Create(ctx, api.PodFor(obj, spec), metav1.CreateOptions{})
	if err != nil {
		return err
	}
	return r.updateStatus(ctx, obj, pod)
}
