package cli

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

func newPortCommand(opts *options) *cobra.Command {
	return &cobra.Command{Use: "port CONTAINER [PRIVATE_PORT[/tcp|udp]]", Short: "Show published Service endpoints", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		name, err := resolveName(cmd.Context(), opts, args[0])
		if err != nil {
			return err
		}
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(cmd.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if status := api.Status(obj); status.Phase == "PublishError" {
			return fmt.Errorf("port publishing failed: %s", status.Reason)
		}
		spec, err := api.Spec(obj)
		if err != nil {
			return err
		}
		if len(spec.PublishedPorts) == 0 {
			return fmt.Errorf("container %s has no published ports", name)
		}
		service, err := opts.core.CoreV1().Services(opts.namespace).Get(cmd.Context(), api.PublishingServiceName(obj), metav1.GetOptions{})
		if err != nil {
			return err
		}
		var host string
		if service.Spec.Type == corev1.ServiceTypeNodePort {
			pod, err := opts.core.CoreV1().Pods(opts.namespace).Get(cmd.Context(), api.PodName(name, string(obj.GetUID())), metav1.GetOptions{})
			if err != nil {
				return err
			}
			host = pod.Status.HostIP
			if host == "" {
				return fmt.Errorf("container has not been scheduled yet")
			}
		}
		found := false
		for _, port := range service.Spec.Ports {
			key := fmt.Sprintf("%d/%s", port.TargetPort.IntVal, strings.ToLower(string(port.Protocol)))
			if len(args) == 2 {
				filter := args[1]
				if !strings.Contains(filter, "/") {
					filter += "/tcp"
				}
				if filter != key {
					continue
				}
			}
			found = true
			endpoints := []string{}
			switch service.Spec.Type {
			case corev1.ServiceTypeNodePort:
				endpoints = append(endpoints, net.JoinHostPort(host, fmt.Sprint(port.NodePort)))
			case corev1.ServiceTypeLoadBalancer:
				for _, ingress := range service.Status.LoadBalancer.Ingress {
					address := ingress.IP
					if address == "" {
						address = ingress.Hostname
					}
					if address != "" {
						endpoints = append(endpoints, net.JoinHostPort(address, fmt.Sprint(port.Port)))
					}
				}
				if len(endpoints) == 0 {
					return fmt.Errorf("load balancer address is pending; on Minikube run minikube tunnel")
				}
			default:
				endpoints = append(endpoints, net.JoinHostPort(service.Spec.ClusterIP, fmt.Sprint(port.Port)))
			}
			for _, endpoint := range endpoints {
				if len(args) == 2 {
					fmt.Fprintln(opts.out, endpoint)
				} else {
					fmt.Fprintf(opts.out, "%s -> %s\n", key, endpoint)
				}
			}
		}
		if !found {
			return fmt.Errorf("no matching published port")
		}
		return nil
	}}
}

func newPortForwardCommand(opts *options) *cobra.Command {
	var addresses []string
	cmd := &cobra.Command{Use: "port-forward CONTAINER [LOCAL_PORT:]CONTAINER_PORT [...]", Short: "Forward TCP ports to this machine until interrupted", Args: cobra.MinimumNArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		name, err := resolveName(cmd.Context(), opts, args[0])
		if err != nil {
			return err
		}
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(cmd.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		pod, err := runningPodName(obj)
		if err != nil {
			return err
		}
		request := opts.core.CoreV1().RESTClient().Post().Resource("pods").Namespace(opts.namespace).Name(pod).SubResource("portforward")
		transport, upgrader, err := spdy.RoundTripperFor(opts.config)
		if err != nil {
			return err
		}
		dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, "POST", request.URL())
		forwarder, err := portforward.NewOnAddresses(dialer, addresses, args[1:], cmd.Context().Done(), make(chan struct{}), opts.out, opts.errOut)
		if err != nil {
			return err
		}
		return forwarder.ForwardPorts()
	}}
	cmd.Flags().StringSliceVar(&addresses, "address", []string{"localhost"}, "local addresses to listen on")
	return cmd
}

// ps shows requested mappings; port resolves allocated ports and actual endpoints.
func publishedSummary(spec api.ContainerSpec) string {
	var values []string
	for _, port := range spec.PublishedPorts {
		published := fmt.Sprint(port.Published)
		if port.Published == 0 {
			published = "auto"
		}
		values = append(values, fmt.Sprintf("%s:%s->%d/%s", spec.PublishMode, published, port.Target, strings.ToLower(string(port.Protocol))))
	}
	return strings.Join(values, ", ")
}
