package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/hairizuanbinnoorazman/docker-in-k8s/internal/api"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func newLogsCommand(opts *options) *cobra.Command {
	var follow, timestamps bool
	var tail, sinceValue, untilValue string
	cmd := &cobra.Command{Use: "logs [flags] CONTAINER", Short: "Fetch container logs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		now := time.Now()
		var since, until *time.Time
		if sinceValue != "" {
			parsed, err := parseLogTime(sinceValue, now)
			if err != nil {
				return fmt.Errorf("--since: %w", err)
			}
			since = &parsed
		}
		if untilValue != "" {
			parsed, err := parseLogTime(untilValue, now)
			if err != nil {
				return fmt.Errorf("--until: %w", err)
			}
			if untilValue != "0" {
				until = &parsed
			}
		}
		name, err := resolveName(cmd.Context(), opts, args[0])
		if err != nil {
			return err
		}
		obj, err := opts.client.Resource(api.GVR).Namespace(opts.namespace).Get(cmd.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		desired, _, _ := unstructured.NestedString(obj.Object, "spec", "desiredState")
		if desired == "Created" {
			return nil
		}
		status := api.Status(obj)
		podName := status.PodName
		if podName == "" {
			podName = api.PodName(name, string(obj.GetUID()))
		}
		filtered := timestamps || since != nil || until != nil
		logOptions := &corev1.PodLogOptions{Container: "main", Follow: follow, Timestamps: filtered}
		// Docker normalizes negative/non-integer tails to all, including "all".
		if n, err := strconv.ParseInt(tail, 10, 64); err == nil && n >= 0 {
			logOptions.TailLines = &n
		}
		if since != nil {
			logOptions.SinceTime = &metav1.Time{Time: *since}
		}
		ctx := cmd.Context()
		cancel := func() {}
		if follow && until != nil {
			if until.After(now) {
				ctx, cancel = context.WithDeadline(ctx, *until)
			} else {
				logOptions.Follow = false
			}
		}
		defer cancel()
		stream, err := opts.core.CoreV1().Pods(opts.namespace).GetLogs(podName, logOptions).Stream(ctx)
		if err != nil {
			if untilReached(cmd.Context(), ctx, err) {
				return nil
			}
			return err
		}
		defer stream.Close()
		if filtered {
			err = copyFilteredLogs(opts.out, stream, since, until, timestamps)
		} else {
			_, err = io.Copy(opts.out, stream)
		}
		if untilReached(cmd.Context(), ctx, err) {
			return nil
		}
		return err
	}}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow log output")
	cmd.Flags().BoolVarP(&timestamps, "timestamps", "t", false, "show timestamps padded to nanosecond precision")
	cmd.Flags().StringVarP(&tail, "tail", "n", "all", "number of trailing lines (all for unlimited)")
	cmd.Flags().StringVar(&sinceValue, "since", "", "show logs since a timestamp, Unix seconds or duration ago")
	cmd.Flags().StringVar(&untilValue, "until", "", "show logs up to a timestamp, Unix seconds or duration ago")
	return cmd
}

func untilReached(parent, ctx context.Context, err error) bool {
	return parent.Err() == nil && ctx.Err() == context.DeadlineExceeded && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
}

func parseLogTime(value string, now time.Time) (time.Time, error) {
	if value == "" {
		return time.Time{}, fmt.Errorf("time value cannot be empty")
	}

	whole, fraction, decimal := strings.Cut(value, ".")
	numeric := true
	for i, digit := range value {
		if (digit >= '0' && digit <= '9') || digit == '.' || (i == 0 && (digit == '-' || digit == '+')) {
			continue
		}
		numeric = false
		break
	}
	if seconds, err := strconv.ParseInt(whole, 10, 64); numeric && err == nil {
		nanos := int64(0)
		if decimal {
			if fraction == "" || len(fraction) > 9 {
				return time.Time{}, fmt.Errorf("invalid Unix fractional seconds %q", value)
			}
			for _, digit := range fraction {
				if digit < '0' || digit > '9' {
					return time.Time{}, fmt.Errorf("invalid Unix timestamp %q", value)
				}
			}
			nanos, err = strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			if strings.HasPrefix(whole, "-") {
				nanos = -nanos
			}
		}
		parsed := time.Unix(seconds, nanos)
		if parsed.Year() < 1 || parsed.Year() > 9999 {
			return time.Time{}, fmt.Errorf("timestamp out of range %q", value)
		}
		return parsed, nil
	}
	if duration, err := time.ParseDuration(value); err == nil {
		return now.Add(-duration), nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"} {
		if parsed, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q; use RFC3339, Unix seconds, a local date/time or a duration", value)
}

// Parse only the timestamp prefix, then stream message fragments. Large lines
// neither hit Scanner's token limit nor require buffering the complete message.
func copyFilteredLogs(dst io.Writer, src io.Reader, since, until *time.Time, timestamps bool) error {
	reader := bufio.NewReader(src)
	for {
		prefix := make([]byte, 0, 40)
		for {
			b, err := reader.ReadByte()
			if err != nil {
				if err == io.EOF && len(prefix) == 0 {
					return nil
				}
				return fmt.Errorf("read log timestamp: %w", err)
			}
			if b == ' ' {
				break
			}
			prefix = append(prefix, b)
			if len(prefix) > 64 {
				return fmt.Errorf("invalid log timestamp prefix")
			}
		}
		instant, err := time.Parse(time.RFC3339Nano, string(prefix))
		if err != nil {
			return fmt.Errorf("invalid log timestamp: %w", err)
		}
		emit := (since == nil || !instant.Before(*since)) && (until == nil || !instant.After(*until))
		if emit && timestamps {
			if err := writeLogChunk(dst, []byte(instant.Format("2006-01-02T15:04:05.000000000Z07:00")+" ")); err != nil {
				return err
			}
		}
		for {
			fragment, err := reader.ReadSlice('\n')
			if emit && len(fragment) > 0 {
				if writeErr := writeLogChunk(dst, fragment); writeErr != nil {
					return writeErr
				}
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read log message: %w", err)
			}
			break
		}
	}
}

func writeLogChunk(dst io.Writer, chunk []byte) error {
	n, err := dst.Write(chunk)
	if err == nil && n != len(chunk) {
		return io.ErrShortWrite
	}
	return err
}
