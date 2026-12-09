package api

import (
	"fmt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"strconv"
	"strings"
)

type RestartPolicy struct {
	Name              string `json:"name"`
	MaximumRetryCount int64  `json:"maximumRetryCount,omitempty"`
}

func ParseRestartPolicy(value string) (*RestartPolicy, error) {
	if value == "" || value == "no" {
		return nil, nil
	}
	parts := strings.Split(value, ":")
	policy := &RestartPolicy{Name: parts[0]}
	if len(parts) > 2 || (len(parts) == 2 && (parts[0] != "on-failure" || parts[1] == "")) {
		return nil, fmt.Errorf("invalid restart policy %q", value)
	}
	if len(parts) == 2 {
		for _, c := range parts[1] {
			if c < '0' || c > '9' {
				return nil, fmt.Errorf("invalid restart retry count %q", parts[1])
			}
		}
		n, err := strconv.ParseInt(parts[1], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid restart retry count: %w", err)
		}
		policy.MaximumRetryCount = n
	}
	return policy, ValidateRestartPolicy(policy)
}
func ValidateRestartPolicy(p *RestartPolicy) error {
	if p == nil {
		return nil
	}
	switch p.Name {
	case "no", "on-failure", "always", "unless-stopped":
	default:
		return fmt.Errorf("unsupported restart policy %q", p.Name)
	}
	if p.MaximumRetryCount < 0 || p.MaximumRetryCount > 2147483647 || (p.Name != "on-failure" && p.MaximumRetryCount != 0) {
		return fmt.Errorf("restart retry count must be between 0 and 2147483647 and only applies to on-failure")
	}
	return nil
}
func EffectiveRestartPolicy(spec ContainerSpec) RestartPolicy {
	if spec.RestartPolicy == nil {
		return RestartPolicy{Name: "no"}
	}
	return *spec.RestartPolicy
}

// CopyRestartStatus preserves the controller's durable retry decision across
// status projections. An explicit start changes launchHash and resets the epoch.
func CopyRestartStatus(obj *unstructured.Unstructured, status map[string]any) {
	for _, key := range []string{"launchHash", "restartEpoch", "restartCount", "restartBackoff", "restartFor", "nextRestartAt"} {
		if value, ok, _ := unstructured.NestedFieldCopy(obj.Object, "status", key); ok {
			status[key] = value
		}
	}
}
