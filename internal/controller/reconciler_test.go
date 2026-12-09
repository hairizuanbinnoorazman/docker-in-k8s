package controller

import (
	"context"
	"testing"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
)

func TestReconcileCreatesPod(t *testing.T) {
	obj := api.NewContainer("web", "workloads", api.ContainerSpec{
		Image:        "example.test/web:1",
		DesiredState: "Running",
	})
	obj.SetUID(types.UID("container-uid"))

	scheme := runtime.NewScheme()
	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme, obj)
	coreClient := kubernetesfake.NewSimpleClientset()
	reconciler := New(dynamicClient, coreClient, "workloads")

	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	updated, err := dynamicClient.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(context.Background(), updated); err != nil {
		t.Fatal(err)
	}
	podName := api.PodName("web", "container-uid")
	pod, err := coreClient.CoreV1().Pods("workloads").Get(context.Background(), podName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.Containers[0].Image != "example.test/web:1" {
		t.Fatalf("image = %q", pod.Spec.Containers[0].Image)
	}
}

func TestReconcileStoppedDeletesPod(t *testing.T) {
	obj := api.NewContainer("web", "workloads", api.ContainerSpec{
		Image:        "example.test/web:1",
		DesiredState: "Stopped",
	})
	obj.SetUID(types.UID("container-uid"))
	pod := api.PodFor(obj, api.ContainerSpec{Image: "example.test/web:1"})

	scheme := runtime.NewScheme()
	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme, obj)
	coreClient := kubernetesfake.NewSimpleClientset(pod)
	reconciler := New(dynamicClient, coreClient, "workloads")

	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	updated, err := dynamicClient.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(context.Background(), updated); err != nil {
		t.Fatal(err)
	}
	_, err = coreClient.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err == nil {
		t.Fatal("pod was not deleted")
	}
}

func TestReconcileFinalizerDeletesPod(t *testing.T) {
	obj := api.NewContainer("web", "workloads", api.ContainerSpec{Image: "example.test/web:1"})
	obj.SetUID(types.UID("container-uid"))
	obj.SetFinalizers([]string{api.Finalizer})
	now := metav1.Now()
	obj.SetDeletionTimestamp(&now)
	pod := api.PodFor(obj, api.ContainerSpec{Image: "example.test/web:1"})

	scheme := runtime.NewScheme()
	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme, obj)
	coreClient := kubernetesfake.NewSimpleClientset(pod)
	reconciler := New(dynamicClient, coreClient, "workloads")

	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	if _, err := coreClient.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{}); err == nil {
		t.Fatal("pod was not deleted during finalization")
	}
	updated, err := dynamicClient.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(updated.GetFinalizers(), api.Finalizer) {
		t.Fatal("finalizer was removed before pod deletion was confirmed")
	}
	if err := reconciler.Reconcile(context.Background(), updated); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileReplacesPodWhenConfigurationChanges(t *testing.T) {
	obj := api.NewContainer("web", "workloads", api.ContainerSpec{Image: "example.test/web:2", DesiredState: "Running"})
	obj.SetUID(types.UID("container-uid"))
	obj.SetFinalizers([]string{api.Finalizer})
	oldSpec := api.ContainerSpec{Image: "example.test/web:1", DesiredState: "Running"}
	pod := api.PodFor(obj, oldSpec)

	scheme := runtime.NewScheme()
	dynamicClient := dynamicfake.NewSimpleDynamicClient(scheme, obj)
	coreClient := kubernetesfake.NewSimpleClientset(pod)
	reconciler := New(dynamicClient, coreClient, "workloads")

	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	if _, err := coreClient.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{}); err == nil {
		t.Fatal("stale Pod was not deleted")
	}
	updated, err := dynamicClient.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if api.Status(updated).Phase != "Updating" {
		t.Fatalf("phase = %q", api.Status(updated).Phase)
	}
	if err := reconciler.Reconcile(context.Background(), updated); err != nil {
		t.Fatal(err)
	}
	created, err := coreClient.CoreV1().Pods("workloads").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if created.Spec.Containers[0].Image != "example.test/web:2" {
		t.Fatalf("image = %q", created.Spec.Containers[0].Image)
	}
}

func TestPublishingPreservesAllocationAndCleansUp(t *testing.T) {
	ctx := context.Background()
	ports, _ := api.ParsePublishedPorts([]string{"8080"}, "nodeport")
	spec := api.ContainerSpec{Image: "busybox", PublishedPorts: ports, PublishMode: "nodeport"}
	obj := api.NewContainer("web", "workloads", spec)
	obj.SetUID(types.UID("uid"))
	obj.SetFinalizers([]string{api.Finalizer})
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	kc := kubernetesfake.NewSimpleClientset()
	r := New(dc, kc, "workloads")
	if err := r.Reconcile(ctx, obj); err != nil {
		t.Fatal(err)
	}
	svc, err := kc.CoreV1().Services("workloads").Get(ctx, api.PublishingServiceName(obj), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc.Spec.Ports[0].NodePort = 32123
	svc.Spec.ClusterIP = "10.0.0.8"
	svc.Annotations = map[string]string{"provider": "retained"}
	if _, err := kc.CoreV1().Services("workloads").Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		t.Fatal(err)
	}
	current, _ := kc.CoreV1().Services("workloads").Get(ctx, svc.Name, metav1.GetOptions{})
	if current.Spec.Ports[0].NodePort != 32123 || current.Spec.ClusterIP != "10.0.0.8" || current.Annotations["provider"] != "retained" {
		t.Fatal("lost allocated Service state")
	}
	// A stopped workload retains its Service allocation for the next start.
	spec.DesiredState = "Stopped"
	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		t.Fatal(err)
	}
	if err := r.deletePublishing(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.CoreV1().Services("workloads").Get(ctx, svc.Name, metav1.GetOptions{}); err == nil {
		t.Fatal("Service was not deleted")
	}
	// Refuse to adopt/delete unrelated resources even if their name matches.
	svc.OwnerReferences = nil
	if _, err := kc.CoreV1().Services("workloads").Create(ctx, svc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcilePublishing(ctx, obj, spec); err == nil {
		t.Fatal("adopted foreign Service")
	}
	if err := r.deletePublishing(ctx, obj); err == nil {
		t.Fatal("deleted foreign Service")
	}
}

func TestLoadBalancerClassAndProviderDefaults(t *testing.T) {
	ctx := context.Background()
	ports, _ := api.ParsePublishedPorts([]string{"8080:80"}, "loadbalancer")
	spec := api.ContainerSpec{Image: "busybox", PublishedPorts: ports, PublishMode: "loadbalancer"}
	obj := api.NewContainer("web", "workloads", spec)
	obj.SetUID(types.UID("uid"))
	kc := kubernetesfake.NewSimpleClientset()
	r := New(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj), kc, "workloads")
	r.LoadBalancerClass = "eks.amazonaws.com/nlb"
	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		t.Fatal(err)
	}
	svc, _ := kc.CoreV1().Services("workloads").Get(ctx, api.PublishingServiceName(obj), metav1.GetOptions{})
	if svc.Spec.LoadBalancerClass == nil || *svc.Spec.LoadBalancerClass != r.LoadBalancerClass {
		t.Fatal("lost EKS load balancer class")
	}
	if svc.Spec.Ports[0].Port != 8080 || svc.Spec.Ports[0].TargetPort.IntVal != 80 {
		t.Fatal("lost LoadBalancer frontend/target mapping")
	}
	// A mutating provider's default class must not be cleared on the next resync.
	r.LoadBalancerClass = ""
	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		t.Fatal(err)
	}
	svc, _ = kc.CoreV1().Services("workloads").Get(ctx, svc.Name, metav1.GetOptions{})
	if svc.Spec.LoadBalancerClass == nil {
		t.Fatal("cleared provider-assigned class")
	}
}

func TestReorderedAutomaticPublication(t *testing.T) {
	ctx := context.Background()
	ports, _ := api.ParsePublishedPorts([]string{"8080", "32000:8081"}, "nodeport")
	spec := api.ContainerSpec{Image: "busybox", PublishedPorts: ports, PublishMode: "nodeport"}
	obj := api.NewContainer("web", "workloads", spec)
	obj.SetUID(types.UID("uid"))
	svc := api.PublishingService(obj, spec)
	svc.Spec.Ports[0].NodePort = 32123
	kc := kubernetesfake.NewSimpleClientset(svc)
	r := New(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj), kc, "workloads")
	spec.PublishedPorts[0], spec.PublishedPorts[1] = spec.PublishedPorts[1], spec.PublishedPorts[0]
	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		t.Fatal(err)
	}
	current, _ := kc.CoreV1().Services("workloads").Get(ctx, svc.Name, metav1.GetOptions{})
	if current.Spec.Ports[0].NodePort != 32000 || current.Spec.Ports[1].NodePort != 32123 {
		t.Fatal("reordering changed or duplicated the automatic allocation")
	}
}

func TestPublishingBackendTransitionClearsProviderFields(t *testing.T) {
	ctx := context.Background()
	ports, _ := api.ParsePublishedPorts([]string{"8080:80"}, "loadbalancer")
	spec := api.ContainerSpec{Image: "busybox", PublishedPorts: ports, PublishMode: "loadbalancer"}
	obj := api.NewContainer("web", "workloads", spec)
	obj.SetUID(types.UID("uid"))
	svc := api.PublishingService(obj, spec)
	allocate := true
	class := "provider/class"
	svc.Spec.AllocateLoadBalancerNodePorts = &allocate
	svc.Spec.LoadBalancerClass = &class
	svc.Spec.ExternalTrafficPolicy = "Local"
	svc.Spec.HealthCheckNodePort = 32199
	svc.Spec.Ports[0].NodePort = 32123
	kc := kubernetesfake.NewSimpleClientset(svc)
	r := New(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj), kc, "workloads")
	spec.PublishMode = "clusterip"
	if err := r.reconcilePublishing(ctx, obj, spec); err != nil {
		t.Fatal(err)
	}
	current, _ := kc.CoreV1().Services("workloads").Get(ctx, svc.Name, metav1.GetOptions{})
	if current.Spec.AllocateLoadBalancerNodePorts != nil || current.Spec.LoadBalancerClass != nil || current.Spec.ExternalTrafficPolicy != "" || current.Spec.HealthCheckNodePort != 0 || current.Spec.Ports[0].NodePort != 0 {
		t.Fatal("retained fields invalid for a ClusterIP Service")
	}
}

func TestCreatedDoesNotAllocateWorkloadResources(t *testing.T) {
	spec := api.ContainerSpec{Image: "busybox", DesiredState: "Created", PublishedPorts: []api.PublishedPort{{Target: 80, Protocol: "TCP"}}, PublishMode: "nodeport"}
	obj := api.NewContainer("created", "workloads", spec)
	obj.SetUID(types.UID("created"))
	obj.SetFinalizers([]string{api.Finalizer})
	dynamic := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	core := kubernetesfake.NewSimpleClientset()
	reconciler := New(dynamic, core, "workloads")
	if err := reconciler.Reconcile(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	saved, err := dynamic.Resource(api.GVR).Namespace("workloads").Get(context.Background(), "created", metav1.GetOptions{})
	if err != nil || api.Status(saved).Phase != "Created" {
		t.Fatalf("status=%v err=%v", saved, err)
	}
	for _, action := range core.Actions() {
		if action.GetVerb() != "get" {
			t.Fatalf("create allocated resource: %v", action)
		}
	}
	if err := api.RequestState(saved, "Running"); err != nil {
		t.Fatal(err)
	}
	if _, err := dynamic.Resource(api.GVR).Namespace("workloads").Update(context.Background(), saved, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Reconcile(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	if _, err := core.CoreV1().Pods("workloads").Get(context.Background(), api.PodName("created", "created"), metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
}
