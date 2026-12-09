package api

import (
	"fmt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/uuid"
)

// RequestState starts a fresh execution after a stop or natural completion.
// Starting an already running or pending container is idempotent.
func RequestState(obj *unstructured.Unstructured, state string) error {
	return RequestStateWithTimeout(obj, state, nil)
}

func RequestStateWithTimeout(obj *unstructured.Unstructured, state string, timeout *int64) error {
	if timeout != nil && state != "Stopped" {
		return fmt.Errorf("timeout override only applies when stopping")
	}
	if timeout != nil {
		if err := ValidateStopTimeout(*timeout); err != nil {
			return err
		}
	}
	if state != "Running" && state != "Stopped" {
		return fmt.Errorf("invalid desired state %q", state)
	}
	previous, _, _ := unstructured.NestedString(obj.Object, "spec", "desiredState")
	if previous == "Created" && state == "Stopped" {
		return nil
	}
	if state == "Stopped" && timeout != nil {
		if err := unstructured.SetNestedField(obj.Object, *timeout, "spec", "stopGracePeriodSeconds"); err != nil {
			return err
		}
	} else {
		unstructured.RemoveNestedField(obj.Object, "spec", "stopGracePeriodSeconds")
	}
	status := Status(obj)
	phase := status.Phase
	request, _, _ := unstructured.NestedString(obj.Object, "spec", "runRequest")
	fresh := status.ObservedGeneration >= obj.GetGeneration()
	terminal := phase != "Restarting" && (status.HasExitCode || phase == "Stopped" || phase == "Succeeded" || phase == "Failed")
	if state == "Running" && (previous == "Stopped" || previous == "Created" || (terminal && (fresh || request == ""))) {
		if err := unstructured.SetNestedField(obj.Object, string(uuid.NewUUID()), "spec", "runRequest"); err != nil {
			return err
		}
	}
	return unstructured.SetNestedField(obj.Object, state, "spec", "desiredState")
}

// Reserve one day of duration headroom for CLI/controller and runtime request
// overhead. This is a representation limit, not an administrator policy.
const MaxStopTimeoutSeconds int64 = 9223285636

func ValidateStopTimeout(seconds int64) error {
	if seconds < 0 {
		return fmt.Errorf("stop timeout must be finite and nonnegative; Kubernetes cannot express Docker's infinite -1 grace")
	}
	if seconds > MaxStopTimeoutSeconds {
		return fmt.Errorf("stop timeout exceeds the supported duration range (maximum %d seconds)", MaxStopTimeoutSeconds)
	}
	return nil
}
func DefaultStopTimeout(spec ContainerSpec) int64 {
	if spec.StopTimeoutSeconds != nil {
		return *spec.StopTimeoutSeconds
	}
	return 10
}
func EffectiveStopTimeout(spec ContainerSpec) int64 {
	if spec.DesiredState == "Stopped" && spec.StopGracePeriodSeconds != nil {
		return *spec.StopGracePeriodSeconds
	}
	return DefaultStopTimeout(spec)
}
