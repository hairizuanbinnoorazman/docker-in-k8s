package cli

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestDetachReaderPreservesInput(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		detached    bool
	}{
		{"ordinary\n", "ordinary\n", false},
		{"before\x10\x11after", "before", true},
		{"before\x10", "before\x10", false},
		{"\x10x\x11", "\x10x\x11", false},
		{"\x10\x10\x11", "\x10", true},
		{"\x10\x10x", "\x10\x10x", false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			detached := false
			r := &detachReader{source: bufio.NewReader(strings.NewReader(tc.input)), detach: func() { detached = true }}
			// Read using a one-byte buffer to check partial sequences and mismatches.
			var got bytes.Buffer
			_, err := io.CopyBuffer(&got, r, make([]byte, 1))
			if err != nil || got.String() != tc.want || detached != tc.detached {
				t.Fatalf("output=%q detached=%v err=%v", got.String(), detached, err)
			}
		})
	}
}

func TestTerminalValidation(t *testing.T) {
	opts := &options{in: strings.NewReader("piped")}
	if err := validateTerminalInput(opts, true, true); err == nil {
		t.Fatal("TTY with piped stdin must fail")
	}
	if err := validateTerminalInput(opts, true, false); err != nil {
		t.Fatal(err)
	}
	if err := validateTerminalInput(opts, false, true); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalSizesStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q := &terminalSizes{ctx: ctx, fd: -1}
	if size := q.Next(); size != nil {
		t.Fatalf("size=%v", size)
	}
}

func TestMainTerminatedIgnoresOtherContainers(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
		{Name: "main", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}}}
	if mainTerminated(pod) {
		t.Fatal("sidecar is not the workload process")
	}
	pod.Status.ContainerStatuses[1].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	if !mainTerminated(pod) {
		t.Fatal("main has terminated")
	}
}
