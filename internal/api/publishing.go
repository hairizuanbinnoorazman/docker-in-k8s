package api

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/docker/go-connections/nat"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// PublishedPort describes a Service mapping, not a node hostPort binding.
type PublishedPort struct {
	Target    int32           `json:"target"`
	Published int32           `json:"published,omitempty"`
	Protocol  corev1.Protocol `json:"protocol"`
}

func ParsePublishedPorts(values []string, mode string) ([]PublishedPort, error) {
	if mode != "nodeport" && mode != "loadbalancer" && mode != "clusterip" {
		return nil, fmt.Errorf("invalid publish mode %q: use nodeport, loadbalancer, or clusterip", mode)
	}
	var ports []PublishedPort
	seen := map[string]bool{}
	for _, value := range values {
		mappings, err := nat.ParsePortSpec(value)
		if err != nil {
			return nil, fmt.Errorf("invalid publish %q: %w", value, err)
		}
		for _, mapping := range mappings {
			if mapping.Binding.HostIP != "" {
				return nil, fmt.Errorf("publish %q: host IP bindings are unsupported by Kubernetes Services; use port-forward --address for local TCP access", value)
			}
			proto := corev1.Protocol(strings.ToUpper(mapping.Port.Proto()))
			if proto != corev1.ProtocolTCP && proto != corev1.ProtocolUDP {
				return nil, fmt.Errorf("publish %q: only TCP and UDP are supported", value)
			}
			published := 0
			if mapping.Binding.HostPort != "" {
				published, err = strconv.Atoi(mapping.Binding.HostPort)
				if err != nil {
					return nil, fmt.Errorf("publish %q: host port ranges must match container port ranges", value)
				}
			}
			target := mapping.Port.Int()
			if target < 1 || target > 65535 || published < 0 || published > 65535 {
				return nil, fmt.Errorf("publish %q: ports must be between 1 and 65535", value)
			}
			if published == 0 && mode != "nodeport" {
				return nil, fmt.Errorf("publish %q: automatic port allocation requires nodeport mode", value)
			}
			key := fmt.Sprintf("%d/%s", published, proto)
			if published != 0 && seen[key] {
				return nil, fmt.Errorf("duplicate published port %s", key)
			}
			seen[key] = true
			ports = append(ports, PublishedPort{Target: int32(target), Published: int32(published), Protocol: proto})
		}
	}
	return ports, nil
}

func PublishingServiceName(obj *unstructured.Unstructured) string {
	return "dockube-" + ContainerID(string(obj.GetUID()))
}

func PublishingService(obj *unstructured.Unstructured, spec ContainerSpec) *corev1.Service {
	owner := true
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: PublishingServiceName(obj), Namespace: obj.GetNamespace(),
		Labels:          map[string]string{ManagedByLabel: ManagedByValue, NameLabel: obj.GetName()},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: Group + "/" + Version, Kind: Kind, Name: obj.GetName(), UID: obj.GetUID(), Controller: &owner}},
	}, Spec: corev1.ServiceSpec{Selector: map[string]string{NameLabel: obj.GetName()}}}
	switch spec.PublishMode {
	case "loadbalancer":
		service.Spec.Type = corev1.ServiceTypeLoadBalancer
	case "clusterip":
		service.Spec.Type = corev1.ServiceTypeClusterIP
	default:
		service.Spec.Type = corev1.ServiceTypeNodePort
	}
	used := map[string]bool{}
	for _, port := range spec.PublishedPorts {
		if port.Published > 0 {
			used[fmt.Sprintf("%d/%s", port.Published, port.Protocol)] = true
		}
	}
	for i, port := range spec.PublishedPorts {
		sp := corev1.ServicePort{Name: fmt.Sprintf("p%d", i), Protocol: port.Protocol, Port: port.Published, TargetPort: intstr.FromInt32(port.Target)}
		if sp.Port == 0 {
			sp.Port = port.Target
			// Repeated automatic publications can target the same container port.
			// Give each a distinct internal Service port; NodePorts remain server allocated.
			for attempts := 0; attempts < 65535 && used[fmt.Sprintf("%d/%s", sp.Port, sp.Protocol)]; attempts++ {
				sp.Port = sp.Port%65535 + 1
			}
			used[fmt.Sprintf("%d/%s", sp.Port, sp.Protocol)] = true
		}
		if service.Spec.Type == corev1.ServiceTypeNodePort {
			sp.NodePort = port.Published
		}
		service.Spec.Ports = append(service.Spec.Ports, sp)
	}
	return service
}
