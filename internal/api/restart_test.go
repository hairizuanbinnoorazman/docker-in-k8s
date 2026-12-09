package api

import "testing"

func TestRestartPolicyParsingAndHash(t *testing.T) {
	for _, value := range []string{"", "no", "always", "unless-stopped", "on-failure", "on-failure:0", "on-failure:2"} {
		p, err := ParseRestartPolicy(value)
		if err != nil {
			t.Fatalf("%s: %v", value, err)
		}
		spec := ContainerSpec{Image: "busybox:1.36", RestartPolicy: p}
		obj := NewContainer("x", "ns", spec)
		decoded, err := Spec(obj)
		if err != nil || EffectiveRestartPolicy(decoded) != EffectiveRestartPolicy(spec) {
			t.Fatalf("roundtrip %s: %+v %v", value, decoded, err)
		}
		plain := spec
		plain.RestartPolicy = nil
		if SpecHash(plain) != SpecHash(spec) {
			t.Fatalf("policy %s replaced live execution", value)
		}
	}
	for _, value := range []string{"bad", "no:0", "always:2", "on-failure:", "on-failure:-1", "on-failure:+1", "on-failure:1:2", "on-failure:2147483648"} {
		if _, err := ParseRestartPolicy(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestStartDuringBackoffDoesNotResetPolicy(t *testing.T) {
	obj := NewContainer("x", "ns", ContainerSpec{Image: "busybox", DesiredState: "Running"})
	obj.Object["status"] = map[string]any{"phase": "Restarting", "exitCode": int64(7)}
	if err := RequestState(obj, "Running"); err != nil {
		t.Fatal(err)
	}
	spec, _ := Spec(obj)
	if spec.RunRequest != "" {
		t.Fatal("start reset pending retry budget")
	}
}
