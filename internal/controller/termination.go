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

// Hold deletion until kubelet's terminal state has been durably recorded. The
// extra 30 seconds bounds retention when a node cannot report an exit status.
func (r *Reconciler) terminatePod(ctx context.Context, obj *unstructured.Unstructured, pod *corev1.Pod, phase string) error {
	if !metav1.IsControlledBy(pod, obj) {
		return fmt.Errorf("Pod %s is owned by another resource", pod.Name)
	}
	terminal := pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
	for _, state := range pod.Status.ContainerStatuses {
		if state.Name == "main" && state.State.Terminated != nil {
			terminal = true
		}
	}
	status := api.StatusMap(obj, pod)
	status["phase"] = phase
	expired := false
	if !pod.DeletionTimestamp.IsZero() {
		// deletionTimestamp is the API's grace-period deadline, not its start time.
		expired = time.Now().After(pod.DeletionTimestamp.Add(30 * time.Second))
	}
	neverScheduled := pod.Spec.NodeName == "" && !pod.DeletionTimestamp.IsZero()
	if expired || neverScheduled {
		if _, found := status["exitCode"]; !found {
			status["reason"] = "TerminationStatusUnavailable"
		}
	}
	copy := obj.DeepCopy()
	copy.Object["status"] = status
	if _, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{}); err != nil {
		return err
	}

	pods := r.core.CoreV1().Pods(obj.GetNamespace())
	if terminal || expired || neverScheduled {
		// Save succeeded above; a conflict/failure must never release the finalizer.
		if err := r.releaseExecution(ctx, pod); err != nil {
			return err
		}
		if pod.DeletionTimestamp.IsZero() {
			zero := int64(0)
			err := pods.Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: &zero, Preconditions: &metav1.Preconditions{UID: &pod.UID}})
			if !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	}
	if pod.DeletionTimestamp.IsZero() {
		if !containsString(pod.Finalizers, api.ExecutionFinalizer) {
			// Adopt legacy Pods before requesting deletion, while metadata is mutable.
			copy := pod.DeepCopy()
			copy.Finalizers = append(copy.Finalizers, api.ExecutionFinalizer)
			if _, err := pods.Update(ctx, copy, metav1.UpdateOptions{}); err != nil {
				return err
			}
		}
		spec, err := api.Spec(obj)
		if err != nil {
			return err
		}
		grace := api.EffectiveStopTimeout(spec)
		err = pods.Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: &grace, Preconditions: &metav1.Preconditions{UID: &pod.UID}})
		if !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (r *Reconciler) releaseExecution(ctx context.Context, pod *corev1.Pod) error {
	if !containsString(pod.Finalizers, api.ExecutionFinalizer) {
		return nil
	}
	copy := pod.DeepCopy()
	copy.Finalizers = nil
	for _, value := range pod.Finalizers {
		if value != api.ExecutionFinalizer {
			copy.Finalizers = append(copy.Finalizers, value)
		}
	}
	_, err := r.core.CoreV1().Pods(pod.Namespace).Update(ctx, copy, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
