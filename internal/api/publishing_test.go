package api

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"testing"
)

func TestPublishedPortParsing(t *testing.T) {
	for _, test := range []struct {
		value, mode string
		count       int
		bad         bool
	}{
		{"32080:8080", "nodeport", 1, false}, {"8080", "nodeport", 1, false},
		{"32080-32082:8080-8082/udp", "nodeport", 3, false},
		{"8080:80", "loadbalancer", 1, false},
		{"127.0.0.1:8080:80", "loadbalancer", 0, true},
		{"[::1]:8080:80", "nodeport", 0, true},
		{"80", "loadbalancer", 0, true}, {"80", "invalid", 0, true},
		{"0", "nodeport", 0, true}, {"65536:80", "nodeport", 0, true},
		{"80/sctp", "nodeport", 0, true}, {"32000-32010:80", "nodeport", 0, true},
	} {
		t.Run(test.value+test.mode, func(t *testing.T) {
			ports, err := ParsePublishedPorts([]string{test.value}, test.mode)
			if (err != nil) != test.bad {
				t.Fatalf("ports=%v err=%v", ports, err)
			}
			if !test.bad && len(ports) != test.count {
				t.Fatalf("ports=%v", ports)
			}
		})
	}
	if _, err := ParsePublishedPorts([]string{"32080:80", "32080:81"}, "nodeport"); err == nil {
		t.Fatal("duplicate published port accepted")
	}
	ports, err := ParsePublishedPorts([]string{"32080:80/tcp", "32080:80/udp"}, "nodeport")
	if err != nil || len(ports) != 2 {
		t.Fatalf("TCP/UDP sharing: %v %v", ports, err)
	}
}

func TestPublishingRoundTripAndService(t *testing.T) {
	ports, _ := ParsePublishedPorts([]string{"32080:8080/tcp", "53/udp"}, "nodeport")
	spec := ContainerSpec{Image: "busybox", PublishedPorts: ports, PublishMode: "nodeport"}
	obj := NewContainer("web", "test", spec)
	obj.SetUID(types.UID("uid"))
	decoded, err := Spec(obj)
	if err != nil {
		t.Fatal(err)
	}
	service := PublishingService(obj, decoded)
	if service.Spec.Type != corev1.ServiceTypeNodePort || service.Spec.Ports[0].NodePort != 32080 || service.Spec.Ports[1].NodePort != 0 || service.Spec.Ports[1].Protocol != corev1.ProtocolUDP {
		t.Fatalf("bad service: %+v", service.Spec)
	}
	if service.Spec.Ports[0].TargetPort.IntVal != 8080 || service.OwnerReferences[0].UID != obj.GetUID() {
		t.Fatal("lost target or owner")
	}
	if len(PodFor(obj, decoded).Spec.Containers[0].Ports) != 0 {
		t.Fatal("publishing must not use host ports")
	}
	decoded.PublishMode = "loadbalancer"
	if SpecHash(spec) != SpecHash(decoded) {
		t.Fatal("publishing-only change restarts Pod")
	}
}

func TestRepeatedAutomaticPublication(t *testing.T) {
	ports, err := ParsePublishedPorts([]string{"8080", "8080", "8080:8081"}, "nodeport")
	if err != nil {
		t.Fatal(err)
	}
	svc := PublishingService(NewContainer("web", "test", ContainerSpec{}), ContainerSpec{PublishedPorts: ports, PublishMode: "nodeport"})
	seen := map[int32]bool{}
	for _, port := range svc.Spec.Ports {
		if seen[port.Port] {
			t.Fatal("automatic mappings have duplicate Service ports")
		}
		seen[port.Port] = true
	}
	if svc.Spec.Ports[0].TargetPort.IntVal != 8080 || svc.Spec.Ports[1].TargetPort.IntVal != 8080 {
		t.Fatal("automatic mapping changed container targets")
	}
}
