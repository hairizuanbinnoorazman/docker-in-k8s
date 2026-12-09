package cli

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestParseLogTime(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 123456789, time.UTC)
	for _, test := range []struct {
		value string
		want  time.Time
	}{
		{"0", time.Unix(0, 0)}, {"1760000000.000000001", time.Unix(1760000000, 1)},
		{"-0.5", time.Unix(0, -500000000)}, {"1.5h", now.Add(-90 * time.Minute)},
		{"-1s", now.Add(time.Second)}, {"2026-12-08T12:00:00.123456789Z", now},
	} {
		actual, err := parseLogTime(test.value, now)
		if err != nil || !actual.Equal(test.want) {
			t.Fatalf("%s => %v err=%v want=%v", test.value, actual, err, test.want)
		}
	}
	for _, value := range []string{"", "nope", "12.1234567890", "2026-99-08", "999999999999999999999999999"} {
		if _, err := parseLogTime(value, now); err == nil {
			t.Fatalf("invalid time accepted: %s", value)
		}
	}
}

func TestFilteredLogPrecisionAndLargeLines(t *testing.T) {
	since := time.Date(2026, 12, 8, 12, 0, 0, 123456789, time.UTC)
	until := since.Add(time.Nanosecond)
	large := strings.Repeat("x", 128*1024)
	source := "2026-12-08T12:00:00.123456788Z old\n2026-12-08T12:00:00.123456789Z first\n2026-12-08T12:00:00.123456790Z " + large + "\n2026-12-08T12:00:00.123456791Z future\n"
	var out bytes.Buffer
	if err := copyFilteredLogs(&out, strings.NewReader(source), &since, &until, false); err != nil {
		t.Fatal(err)
	}
	if out.String() != "first\n"+large+"\n" {
		t.Fatalf("filtered size=%d", out.Len())
	}
	out.Reset()
	if err := copyFilteredLogs(&out, strings.NewReader("2026-12-08T12:00:00Z partial"), nil, nil, true); err != nil {
		t.Fatal(err)
	}
	if out.String() != "2026-12-08T12:00:00.000000000Z partial" {
		t.Fatalf("timestamp=%q", out.String())
	}
}

type failingLogWriter struct{}

func (failingLogWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

type shortLogWriter struct{}

func (shortLogWriter) Write([]byte) (int, error) { return 0, nil }
func TestFilteredLogsPropagateFailures(t *testing.T) {
	for _, writer := range []io.Writer{failingLogWriter{}, shortLogWriter{}} {
		err := copyFilteredLogs(writer, strings.NewReader("2026-12-08T12:00:00Z message\n"), nil, nil, false)
		if !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("err=%v", err)
		}
	}
	if err := copyFilteredLogs(io.Discard, strings.NewReader("not-a-timestamp message\n"), nil, nil, false); err == nil {
		t.Fatal("invalid timestamp accepted")
	}
}
