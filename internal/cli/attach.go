package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
)

func newAttachCommand(opts *options) *cobra.Command {
	var noStdin bool
	cmd := &cobra.Command{
		Use:   "attach [flags] CONTAINER",
		Short: "Attach to a running container's process streams",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := resolveName(cmd.Context(), opts, args[0])
			if err != nil {
				return err
			}
			obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(cmd.Context(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			podName, err := runningPodName(obj)
			if err != nil {
				return err
			}
			pod, err := opts.core.CoreV1().Pods(opts.namespace).Get(cmd.Context(), podName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if pod.Status.Phase != corev1.PodRunning {
				return fmt.Errorf("container %s has no running Pod", name)
			}
			main := mainContainer(pod)
			if main == nil {
				return fmt.Errorf("container %s has no main process", name)
			}
			interactive := main.Stdin && !noStdin
			if err := validateTerminalInput(opts, interactive, main.TTY); err != nil {
				return err
			}
			detached, err := attachPod(cmd.Context(), opts, podName, interactive, main.TTY)
			if err != nil || detached {
				return err
			}
			return workloadExit(cmd.Context(), opts, name, string(pod.UID))
		},
	}
	cmd.Flags().BoolVar(&noStdin, "no-stdin", false, "do not attach stdin")
	return cmd
}

func mainContainer(pod *corev1.Pod) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "main" {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}

func attachPod(ctx context.Context, opts *options, podName string, interactive, tty bool) (bool, error) {
	request := opts.core.CoreV1().RESTClient().Post().Resource("pods").Name(podName).Namespace(opts.namespace).SubResource("attach").VersionedParams(&corev1.PodAttachOptions{
		Container: "main", Stdin: interactive, Stdout: true, Stderr: !tty, TTY: tty,
	}, clientscheme.ParameterCodec)
	return streamRemote(ctx, opts, request.URL(), interactive, tty, true)
}

func runInteractive(ctx context.Context, opts *options, name string, tty bool) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		status := api.Status(obj)
		switch status.Phase {
		case "PublishError":
			return fmt.Errorf("port publishing failed: %s", status.Reason)
		case "Stopped":
			return fmt.Errorf("container %s stopped before attach", name)
		}
		podName := api.PodName(name, string(obj.GetUID()))
		pod, err := opts.core.CoreV1().Pods(opts.namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil && podHasStarted(pod) {
			// A short-lived process may have exited before an attach was possible.
			if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed || mainTerminated(pod) {
				return runForeground(ctx, opts, name)
			}
			detached, err := attachPod(ctx, opts, podName, true, tty)
			if err != nil || detached {
				return err
			}
			return workloadExit(ctx, opts, name, string(pod.UID))
		}
		if err == nil && (pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed) {
			return fmt.Errorf("container %s terminated before starting: %s", name, pod.Status.Reason)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func mainTerminated(pod *corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "main" {
			return status.State.Terminated != nil
		}
	}
	return false
}

func workloadExit(ctx context.Context, opts *options, name, executionID string) error {
	code, err := waitForExecution(ctx, opts, name, executionID)
	if err != nil {
		return err
	}
	if code != 0 {
		return processExit(code)
	}
	return nil
}

type terminalFile interface{ Fd() uintptr }

func validateTerminalInput(opts *options, interactive, tty bool) error {
	if !interactive || !tty {
		return nil
	}
	input, ok := opts.in.(terminalFile)
	if !ok || !term.IsTerminal(int(input.Fd())) {
		return fmt.Errorf("stdin is not a terminal; omit -t for piped input")
	}
	return nil
}

// streamRemote restores terminal state on completion, detachment and cancellation.
// TTY control characters are sent to the remote terminal; OS signals are not proxied.
func streamRemote(ctx context.Context, opts *options, target *url.URL, interactive, tty, allowDetach bool) (bool, error) {
	if err := validateTerminalInput(opts, interactive, tty); err != nil {
		return false, err
	}
	executor, err := remotecommand.NewSPDYExecutor(opts.config, "POST", target)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := remotecommand.StreamOptions{Stdout: opts.out, Stderr: opts.errOut, Tty: tty}
	var detached atomic.Bool
	if interactive {
		stream.Stdin = opts.in
	}
	if tty {
		stream.Stderr = nil
		var terminal terminalFile
		if interactive {
			terminal, _ = opts.in.(terminalFile)
		} else {
			terminal, _ = opts.out.(terminalFile)
		}
		if terminal != nil && term.IsTerminal(int(terminal.Fd())) {
			fd := int(terminal.Fd())
			if interactive {
				previous, err := term.MakeRaw(fd)
				if err != nil {
					return false, fmt.Errorf("set terminal raw mode: %w", err)
				}
				defer term.Restore(fd, previous)
			}
			stream.TerminalSizeQueue = &terminalSizes{ctx: ctx, fd: fd, initial: true}
		}
		if interactive && allowDetach {
			stream.Stdin = &detachReader{source: bufio.NewReader(opts.in), detach: func() { detached.Store(true); cancel() }}
		}
	}
	err = executor.StreamWithContext(ctx, stream)
	if detached.Load() {
		return true, nil
	}
	return false, err
}

// Next polls terminal dimensions without leaving a signal handler or goroutine
// behind after the stream ends. The first size is delivered immediately.
type terminalSizes struct {
	ctx      context.Context
	fd       int
	initial  bool
	previous remotecommand.TerminalSize
}

func (q *terminalSizes) Next() *remotecommand.TerminalSize {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if q.ctx.Err() != nil {
			return nil
		}
		if !q.initial {
			select {
			case <-q.ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
		q.initial = false
		width, height, err := term.GetSize(q.fd)
		if err != nil {
			return nil
		}
		size := remotecommand.TerminalSize{Width: uint16(width), Height: uint16(height)}
		if size != q.previous {
			q.previous = size
			return &size
		}
	}
}

// Recognize Docker's default Ctrl-P Ctrl-Q sequence even across source reads.
// A partial or mismatching sequence is preserved as process input.
type detachReader struct {
	source     *bufio.Reader
	detach     func()
	prefix     bool
	pending    *byte
	pendingErr error
}

func (r *detachReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.pending != nil {
		p[0] = *r.pending
		r.pending = nil
		return 1, nil
	}
	if r.pendingErr != nil {
		return 0, r.pendingErr
	}
	for {
		b, err := r.source.ReadByte()
		if r.prefix {
			if err != nil {
				r.prefix = false
				r.pendingErr = err
				p[0] = 16
				return 1, nil
			}
			if b == 17 {
				r.detach()
				r.pendingErr = io.EOF
				return 0, io.EOF
			}
			p[0] = 16
			if b != 16 {
				r.prefix = false
				r.pending = &b
			}
			return 1, nil
		}
		if err != nil {
			return 0, err
		}
		if b == 16 {
			r.prefix = true
			continue
		}
		p[0] = b
		return 1, nil
	}
}
