package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

type Reconciler struct {
	LoadBalancerClass string
	dynamic           dynamic.Interface
	core              kubernetes.Interface
	namespace         string
}

func New(dynamicClient dynamic.Interface, coreClient kubernetes.Interface, namespace string) *Reconciler {
	return &Reconciler{dynamic: dynamicClient, core: coreClient, namespace: namespace}
}

func (r *Reconciler) Run(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := r.ReconcileAll(ctx); err != nil {
			fmt.Printf("reconcile error: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *Reconciler) ReconcileAll(ctx context.Context) error {
	list, err := r.dynamic.Resource(api.GVR).Namespace(r.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: api.ManagedByLabel + "=" + api.ManagedByValue,
	})
	if err != nil {
		return err
	}
	var result error
	for i := range list.Items {
		if err := r.Reconcile(ctx, &list.Items[i]); err != nil {
			result = errors.Join(result, fmt.Errorf("%s/%s: %w", list.Items[i].GetNamespace(), list.Items[i].GetName(), err))
		}
	}
	return result
}

func (r *Reconciler) Reconcile(ctx context.Context, obj *unstructured.Unstructured) error {
	if !obj.GetDeletionTimestamp().IsZero() {
		return r.finalize(ctx, obj)
	}
	if !containsString(obj.GetFinalizers(), api.Finalizer) {
		copy := obj.DeepCopy()
		copy.SetFinalizers(append(copy.GetFinalizers(), api.Finalizer))
		_, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).Update(ctx, copy, metav1.UpdateOptions{})
		return err
	}

	spec, err := api.Spec(obj)
	if err != nil {
		return err
	}
	pods := r.core.CoreV1().Pods(obj.GetNamespace())
	podName := api.PodName(obj.GetName(), string(obj.GetUID()))

	if spec.DesiredState != "Running" {
		_, err := pods.Get(ctx, podName, metav1.GetOptions{})
		if err == nil {
			if err := pods.Delete(ctx, podName, metav1.DeleteOptions{}); err != nil {
				return err
			}
			return r.updatePhase(ctx, obj, "Stopping")
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		return r.updateStoppedStatus(ctx, obj)
	}

	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		_ = r.updatePhase(ctx, obj, "PublishError", err.Error())
		return fmt.Errorf("publish ports: %w", err)
	}

	pod, err := pods.Get(ctx, podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		pod, err = pods.Create(ctx, api.PodFor(obj, spec), metav1.CreateOptions{})
	} else if err == nil && pod.Annotations[api.ConfigHashAnno] != api.SpecHash(spec) {
		if err := pods.Delete(ctx, podName, metav1.DeleteOptions{}); err != nil {
			return err
		}
		return r.updatePhase(ctx, obj, "Updating")
	}
	if err != nil {
		return err
	}
	return r.updateStatus(ctx, obj, pod)
}

func (r *Reconciler) updatePhase(ctx context.Context, obj *unstructured.Unstructured, phase string, reason ...string) error {
	copy := obj.DeepCopy()
	copy.Object["status"] = map[string]any{
		"containerID": api.ContainerID(string(obj.GetUID())),
		"phase":       phase,
	}
	if len(reason) > 0 {
		copy.Object["status"].(map[string]any)["reason"] = reason[0]
	}
	_, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{})
	return err
}

func (r *Reconciler) finalize(ctx context.Context, obj *unstructured.Unstructured) error {
	if !containsString(obj.GetFinalizers(), api.Finalizer) {
		return nil
	}
	if err := r.deletePublishing(ctx, obj); err != nil {
		return err
	}
	podName := api.PodName(obj.GetName(), string(obj.GetUID()))
	pods := r.core.CoreV1().Pods(obj.GetNamespace())
	_, err := pods.Get(ctx, podName, metav1.GetOptions{})
	if err == nil {
		zero := int64(0)
		return pods.Delete(ctx, podName, metav1.DeleteOptions{GracePeriodSeconds: &zero})
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	copy := obj.DeepCopy()
	finalizers := make([]string, 0, len(copy.GetFinalizers()))
	for _, finalizer := range copy.GetFinalizers() {
		if finalizer != api.Finalizer {
			finalizers = append(finalizers, finalizer)
		}
	}
	copy.SetFinalizers(finalizers)
	_, err = r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).Update(ctx, copy, metav1.UpdateOptions{})
	return err
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (r *Reconciler) updateStatus(ctx context.Context, obj *unstructured.Unstructured, pod *corev1.Pod) error {
	copy := obj.DeepCopy()
	copy.Object["status"] = api.StatusMap(obj, pod)
	_, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{})
	return err
}

func (r *Reconciler) updateStoppedStatus(ctx context.Context, obj *unstructured.Unstructured) error {
	copy := obj.DeepCopy()
	copy.Object["status"] = map[string]any{
		"containerID": api.ContainerID(string(obj.GetUID())),
		"phase":       "Stopped",
	}
	_, err := r.dynamic.Resource(api.GVR).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{})
	return err
}

func (r *Reconciler) deletePublishing(ctx context.Context, obj *unstructured.Unstructured) error {
	services := r.core.CoreV1().Services(obj.GetNamespace())
	current, err := services.Get(ctx, api.PublishingServiceName(obj), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(current, obj) {
		return fmt.Errorf("publishing Service is owned by another resource")
	}
	err = services.Delete(ctx, current.Name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *Reconciler) reconcilePublishing(ctx context.Context, obj *unstructured.Unstructured, spec api.ContainerSpec) error {
	if len(spec.PublishedPorts) == 0 {
		return r.deletePublishing(ctx, obj)
	}
	services := r.core.CoreV1().Services(obj.GetNamespace())
	desired := api.PublishingService(obj, spec)
	if desired.Spec.Type == corev1.ServiceTypeLoadBalancer && r.LoadBalancerClass != "" {
		desired.Spec.LoadBalancerClass = &r.LoadBalancerClass
	}
	current, err := services.Get(ctx, desired.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = services.Create(ctx, desired, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(current, obj) {
		return fmt.Errorf("publishing Service is owned by another resource")
	}
	// Preserve allocated node ports, ClusterIP, and provider annotations on each resync.
	copy := current.DeepCopy()
	copy.Spec.Type = desired.Spec.Type
	if desired.Spec.LoadBalancerClass != nil || desired.Spec.Type != corev1.ServiceTypeLoadBalancer {
		copy.Spec.LoadBalancerClass = desired.Spec.LoadBalancerClass
	}
	if desired.Spec.Type != corev1.ServiceTypeLoadBalancer {
		copy.Spec.AllocateLoadBalancerNodePorts = nil
		copy.Spec.LoadBalancerIP = ""
		copy.Spec.LoadBalancerSourceRanges = nil
	}
	if desired.Spec.Type == corev1.ServiceTypeClusterIP {
		copy.Spec.ExternalTrafficPolicy = ""
		copy.Spec.HealthCheckNodePort = 0
	}
	copy.Spec.Selector = desired.Spec.Selector
	copy.Spec.Ports = desired.Spec.Ports
	reserved := map[string]bool{}
	for _, port := range copy.Spec.Ports {
		if port.NodePort > 0 {
			reserved[fmt.Sprintf("%d/%s", port.NodePort, port.Protocol)] = true
		}
	}
	for i := range copy.Spec.Ports {
		if copy.Spec.Type != corev1.ServiceTypeClusterIP && copy.Spec.Ports[i].NodePort == 0 {
			for _, old := range current.Spec.Ports {
				key := fmt.Sprintf("%d/%s", old.NodePort, old.Protocol)
				if old.TargetPort == copy.Spec.Ports[i].TargetPort && old.Protocol == copy.Spec.Ports[i].Protocol && !reserved[key] {
					copy.Spec.Ports[i].NodePort = old.NodePort
					reserved[key] = true
					break
				}
			}
		}
	}
	if equality.Semantic.DeepEqual(current.Spec, copy.Spec) {
		return nil
	}
	_, err = services.Update(ctx, copy, metav1.UpdateOptions{})
	return err
}
