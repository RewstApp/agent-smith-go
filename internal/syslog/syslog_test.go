package syslog

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestExtractMessage(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "info prefix",
			input:    "[INFO] some message",
			expected: "some message",
		},
		{
			name:     "debug prefix",
			input:    "[DEBUG] debug output",
			expected: "debug output",
		},
		{
			name:     "warn prefix",
			input:    "[WARN] something went wrong",
			expected: "something went wrong",
		},
		{
			name:     "error prefix",
			input:    "[ERROR] fatal error occurred",
			expected: "fatal error occurred",
		},
		{
			name:     "message with brackets in content",
			input:    "[INFO] result [ok]",
			expected: "result [ok]",
		},
		{
			name:     "no bracket in line",
			input:    "no bracket here",
			expected: "no bracket here",
		},
		{
			name:     "bracket is last character",
			input:    "2024-01-01 [ERROR]",
			expected: "2024-01-01 [ERROR]",
		},
		{
			name:     "bracket followed by exactly one character",
			input:    "[INFO]x",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractMessage(tt.input)
			if got != tt.expected {
				t.Errorf("extractMessage(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestLevelForLine(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected logLevel
	}{
		// hclog writes "[WARN] ", never "[WARNING]", so this spelling is the
		// one that actually reaches the writer in production.
		{
			name:     "hclog warn bracket",
			input:    "2024-01-01T00:00:00.000Z [WARN]  agent_smith: disk space low",
			expected: levelWarning,
		},
		{
			name:     "spelled-out warning bracket",
			input:    "[WARNING] disk space low",
			expected: levelWarning,
		},
		{
			name:     "error bracket",
			input:    "2024-01-01T00:00:00.000Z [ERROR] agent_smith: it broke",
			expected: levelError,
		},
		{
			name:     "info bracket",
			input:    "[INFO] hello",
			expected: levelInfo,
		},
		{
			name:     "debug bracket falls back to info",
			input:    "[DEBUG] hello",
			expected: levelInfo,
		},
		{
			name:     "no bracket falls back to info",
			input:    "plain line",
			expected: levelInfo,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := levelForLine(tt.input); got != tt.expected {
				t.Errorf("levelForLine(%q) = %v, want %v", tt.input, got, tt.expected)
			}
		})
	}
}

// The Windows writer's schedule (sc-139470): a second after the first
// failure, doubling to the minute; Linux and macOS keep a flat minute.
func TestRetrySchedule_After(t *testing.T) {
	windows := retrySchedule{first: time.Second, max: time.Minute}
	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, time.Minute, time.Minute,
	}
	for i, w := range want {
		if got := windows.after(i + 1); got != w {
			t.Errorf("after %d failure(s): %s, want %s", i+1, got, w)
		}
	}
	if got := windows.after(1000); got != time.Minute {
		t.Errorf("after 1000 failures: %s, want the minute cap", got)
	}

	flat := flatSchedule(time.Minute)
	for _, n := range []int{1, 2, 10} {
		if got := flat.after(n); got != time.Minute {
			t.Errorf("flat schedule after %d failure(s): %s, want 1m0s", n, got)
		}
	}
	if got := (retrySchedule{max: time.Minute}).after(1); got != time.Minute {
		t.Errorf("a schedule without a first delay: %s, want its max", got)
	}
}

func TestForwardHealth_ReportsAnOutageOnceAndItsEnd(t *testing.T) {
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := forwardHealth{now: func() time.Time { return clock }}
	schedule := retrySchedule{first: time.Second, max: time.Minute}
	boom := errors.New("boom")

	if c := h.record(nil, schedule); c != (healthChange{}) {
		t.Fatalf("a success while healthy changed %+v", c)
	}

	c := h.record(boom, schedule)
	if !c.failing || c.err != boom || c.retryIn != time.Second {
		t.Fatalf("first failure: %+v, want failing with a 1s retry", c)
	}
	if h.begin() {
		t.Fatal("a line inside the suppression was let through")
	}

	clock = clock.Add(time.Second)
	if !h.begin() {
		t.Fatal("the line at the retry was not let through as a probe")
	}
	c = h.record(boom, schedule)
	if c.failing || c.retryIn != 2*time.Second {
		t.Fatalf("second failure: %+v, want no new outage and a 2s retry", c)
	}

	clock = clock.Add(2 * time.Second)
	c = h.record(nil, schedule)
	if !c.recovered || c.failures != 2 || c.skipped != 1 || c.outage != 3*time.Second {
		t.Fatalf("recovery: %+v, want 2 failures, 1 skipped line over 3s", c)
	}
	if c := h.record(boom, schedule); c.retryIn != time.Second {
		t.Errorf("a new outage restarts the schedule: %+v", c)
	}
}

func TestHealthChange_FlatNoteKeepsTheLinuxAndMacOSWording(t *testing.T) {
	failing := healthChange{
		failing: true,
		err:     errors.New("logger timed out"),
		retryIn: time.Minute,
	}
	if got, want := failing.flatNote("syslog forwarding"),
		"syslog forwarding failed, suppressing it for 1m0s (log lines still reach this file): logger timed out"; got != want {
		t.Errorf("failing note %q, want %q", got, want)
	}
	recovered := healthChange{recovered: true, failures: 1, skipped: 128}
	if got, want := recovered.flatNote("syslog forwarding"),
		"syslog forwarding recovered after 1 failure(s); 128 line(s) reached this log only"; got != want {
		t.Errorf("recovered note %q, want %q", got, want)
	}
	if got := (healthChange{retryIn: time.Minute}).flatNote("syslog forwarding"); got != "" {
		t.Errorf("a failed probe inside an outage wrote %q", got)
	}
}

func TestHeldLines_KeepsTheNewestWithinBothBounds(t *testing.T) {
	h := heldLines{maxLines: 3, maxBytes: 10}
	for _, l := range []string{"a\n", "b\n", "c\n", "d\n"} {
		h.push(l)
	}
	if got := strings.Join(h.lines, ""); got != "b\nc\nd\n" {
		t.Fatalf("held %q, want the newest three lines", got)
	}

	h.push("0123456\n") // 8 bytes: with "d\n" that is 10, with "c\n" too 12
	if got := strings.Join(h.lines, ""); got != "d\n0123456\n" {
		t.Fatalf("held %q, want the byte bound kept", got)
	}
	if got := h.takeDropped(); got != 3 {
		t.Errorf("dropped %d, want 3", got)
	}
	if got := h.takeDropped(); got != 0 {
		t.Errorf("the dropped count was not reset: %d", got)
	}

	taken := h.take()
	if len(taken) != 2 || len(h.lines) != 0 || h.bytes != 0 {
		t.Fatalf("take left %v (%d bytes) and returned %v", h.lines, h.bytes, taken)
	}

	// A forward that got through the first line puts the rest back ahead of
	// a line held meanwhile, oldest first.
	h.push("e\n")
	h.restore(taken[1:])
	if got := strings.Join(h.lines, ""); got != "0123456\ne\n" {
		t.Errorf("restored %q, want the unreported line ahead of the newer one", got)
	}
	if h.bytes != 10 {
		t.Errorf("restored %d bytes, want 10", h.bytes)
	}
}

func TestEventMessage(t *testing.T) {
	line := "2026-11-24T00:56:32.003Z [INFO]  agent_smith: Starting auto updater: version=v1.10.0\n"
	if got, want := eventMessage(
		line,
		false,
	), " agent_smith: Starting auto updater: version=v1.10.0\n"; got != want {
		t.Errorf("live message %q, want %q", got, want)
	}
	if got, want := eventMessage(line, true),
		"[replayed; logged at 2026-11-24T00:56:32.003Z] agent_smith: Starting auto updater: version=v1.10.0\n"; got != want {
		t.Errorf("replayed message %q, want %q", got, want)
	}
	if got, want := eventMessage("[ERROR] first\n", true), "[replayed] first\n"; got != want {
		t.Errorf("replayed line without a timestamp %q, want %q", got, want)
	}
	if got, want := eventMessage("[INFO] a\x00b", false), "a�b"; got != want {
		t.Errorf("a NUL reached the event log: %q, want %q", got, want)
	}

	long := "[INFO] " + strings.Repeat("x", maxEventMessageChars+10)
	got := eventMessage(long, false)
	if len(got) != maxEventMessageChars || !strings.HasSuffix(got, truncatedSuffix) {
		t.Errorf("a %d-character line became %d characters ending %q",
			len(long), len(got), got[len(got)-20:])
	}
}

func TestTruncateUTF16_CountsCodeUnitsAndCutsAtACharacter(t *testing.T) {
	// U+1F600 is two UTF-16 code units, U+00E9 one.
	s := "é😀é😀"
	if got := truncateUTF16(s, 6); got != s {
		t.Errorf("a string of 6 code units was cut: %q", got)
	}
	got := truncateUTF16(strings.Repeat("😀", 20), 2*5+len(truncatedSuffix))
	if got != strings.Repeat("😀", 5)+truncatedSuffix {
		t.Errorf("cut to %q, want five whole characters and the mark", got)
	}
}
