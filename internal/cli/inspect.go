package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// These fields are the documented inspect subset, not an Engine API response.
// Go field spelling intentionally matches Docker's JSON/template field names.
type containerInspection struct {
	RestartCount int64
	HostConfig   inspectionHostConfig
	Id           string
	Name         string
	Created      string
	State        inspectionState
	Config       inspectionConfig
	Dockube      inspectionDetails
}
type inspectionRestartPolicy struct {
	Name              string
	MaximumRetryCount int64
}
type inspectionHostConfig struct{ RestartPolicy inspectionRestartPolicy }
type inspectionState struct {
	Restarting bool
	Status     string
	Running    bool
	ExitCode   *int64
	Error      string
	StartedAt  string
	FinishedAt string
}
type inspectionConfig struct {
	Image       string
	StopTimeout *int64 `json:"StopTimeout,omitempty"`
	Entrypoint  []string
	Cmd         []string
	Env         []string
	WorkingDir  string
	OpenStdin   bool
	Tty         bool
	Labels      map[string]string
}
type inspectionDetails struct {
	StopTimeoutSeconds     int64
	StopGracePeriodSeconds *int64
	SchemaVersion          string
	Namespace              string
	Phase                  string
	DesiredState           string
	Generation             int64
	ObservedGeneration     int64
	StatusCurrent          bool
	HasExitCode            bool
	ExecutionID            string
	Pod                    *inspectionPod
	PublishedPorts         []api.PublishedPort
	PublishMode            string
	Mounts                 []api.Mount
	EnvReferences          []corev1.EnvVar
}
type inspectionPod struct {
	Name     string
	UID      string
	Phase    corev1.PodPhase
	IP       string
	NodeName string
}

func newInspectCommand(opts *options) *cobra.Command {
	var format, kind string
	cmd := &cobra.Command{
		Use:   "inspect [flags] CONTAINER [CONTAINER...]",
		Short: "Inspect logical containers as JSON or a Go template",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if kind != "" && kind != "container" {
				return fmt.Errorf("inspect supports only --type=container")
			}
			var tmpl *template.Template
			if format != "" && format != "json" {
				var err error
				tmpl, err = template.New("inspect").Option("missingkey=error").Funcs(template.FuncMap{
					"json": func(value any) (string, error) { data, err := json.Marshal(value); return string(data), err },
					"join": strings.Join, "lower": strings.ToLower, "upper": strings.ToUpper,
				}).Parse(format)
				if err != nil {
					return fmt.Errorf("inspect format: %w", err)
				}
			}
			records := make([]containerInspection, 0, len(args))
			for _, value := range args {
				name, err := resolveName(cmd.Context(), opts, value)
				if err != nil {
					return err
				}
				obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(cmd.Context(), name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				record, err := inspectionFor(obj)
				if err != nil {
					return err
				}
				status := api.Status(obj)
				if status.PodName != "" {
					pod, err := opts.core.CoreV1().Pods(opts.namespace).Get(cmd.Context(), status.PodName, metav1.GetOptions{})
					if err != nil && !apierrors.IsNotFound(err) {
						return err
					}
					if err == nil && metav1.IsControlledBy(pod, obj) && (status.ExecutionID == "" || status.ExecutionID == string(pod.UID)) {
						record.Dockube.Pod = &inspectionPod{Name: pod.Name, UID: string(pod.UID), Phase: pod.Status.Phase, IP: pod.Status.PodIP, NodeName: pod.Spec.NodeName}
					} else {
						record.Dockube.StatusCurrent = false
					}
				}
				records = append(records, record)
			}
			var output bytes.Buffer
			if format == "" {
				encoder := json.NewEncoder(&output)
				encoder.SetIndent("", "    ")
				if err := encoder.Encode(records); err != nil {
					return err
				}
			} else {
				for _, record := range records {
					if format == "json" {
						if err := json.NewEncoder(&output).Encode(record); err != nil {
							return err
						}
					} else {
						if err := tmpl.Execute(&output, record); err != nil {
							return fmt.Errorf("inspect format: %w", err)
						}
						output.WriteByte('\n')
					}
				}
			}
			_, err := output.WriteTo(opts.out)
			return err
		},
	}
	cmd.Flags().StringVarP(&format, "format", "f", "", "Go template per container, or json for one JSON object per line")
	cmd.Flags().StringVar(&kind, "type", "", "object type (container only)")
	return cmd
}

func inspectionFor(obj *unstructured.Unstructured) (containerInspection, error) {
	spec, err := api.Spec(obj)
	if err != nil {
		return containerInspection{}, err
	}
	status := api.Status(obj)
	phase := status.Phase
	if phase == "" && spec.DesiredState == "Created" {
		phase = "Created"
	}
	state := inspectionState{Restarting: phase == "Restarting", Status: inspectionStatus(phase), Running: phase == "Running" || phase == "Restarting", StartedAt: inspectTime(status.StartedAt), FinishedAt: inspectTime(status.FinishedAt)}
	if status.HasExitCode {
		code := status.ExitCode
		state.ExitCode = &code
	} else if phase == "Created" || phase == "Running" || phase == "Pending" || phase == "" {
		// Docker uses zero before a process exits. This is not a recorded result;
		// Dockube.HasExitCode distinguishes that default from an observed exit.
		zero := int64(0)
		state.ExitCode = &zero
	}
	if !status.HasExitCode {
		state.Error = status.Reason
	}
	config := inspectionConfig{StopTimeout: spec.StopTimeoutSeconds, Image: spec.Image, Entrypoint: spec.Command, Cmd: spec.Args, Env: []string{}, WorkingDir: spec.WorkingDir, OpenStdin: spec.Stdin, Tty: spec.TTY, Labels: obj.GetLabels()}
	references := []corev1.EnvVar{}
	for _, env := range spec.Env {
		if env.ValueFrom != nil {
			references = append(references, env)
		} else {
			config.Env = append(config.Env, env.Name+"="+env.Value)
		}
	}
	restartCount, _, _ := unstructured.NestedInt64(obj.Object, "status", "restartCount")
	return containerInspection{
		RestartCount: restartCount, HostConfig: inspectionHostConfig{RestartPolicy: inspectionRestartPolicy(api.EffectiveRestartPolicy(spec))}, Id: status.ID, Name: "/" + obj.GetName(), Created: obj.GetCreationTimestamp().UTC().Format(time.RFC3339Nano), State: state, Config: config,
		Dockube: inspectionDetails{StopTimeoutSeconds: api.DefaultStopTimeout(spec), StopGracePeriodSeconds: spec.StopGracePeriodSeconds, SchemaVersion: "dockube.inspect/v1alpha1", Namespace: obj.GetNamespace(), Phase: phase, DesiredState: spec.DesiredState, Generation: obj.GetGeneration(), ObservedGeneration: status.ObservedGeneration, StatusCurrent: status.ObservedGeneration >= obj.GetGeneration(), HasExitCode: status.HasExitCode, ExecutionID: status.ExecutionID, PublishedPorts: spec.PublishedPorts, PublishMode: spec.PublishMode, Mounts: spec.Mounts, EnvReferences: references},
	}, nil
}

func inspectionStatus(phase string) string {
	switch phase {
	case "Created":
		return "created"
	case "Running":
		return "running"
	case "Succeeded", "Failed", "Stopped":
		return "exited"
	case "":
		return "pending"
	default:
		return strings.ToLower(phase)
	}
}
func inspectTime(value string) string {
	if value == "" {
		return "0001-01-01T00:00:00Z"
	}
	return value
}
