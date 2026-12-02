package syslog

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
)

type Syslog interface {
	Write(p []byte) (int, error)
	Close() error
}

// syslogSuppressWindow is how long forwarding to the system log is skipped
// after a failed attempt, on every platform. Bounding a single attempt is not
// enough on its own: the forward runs once per log line, so a sink that keeps
// failing would cost every line the full price of the failure (a `logger`
// timeout on Linux and macOS, an RPC round trip to a wedged EventLog service
// on Windows) and, with hclog serializing writers, all logging on the agent
// would crawl. After a failure the writer stops forwarding entirely for this
// window and lets one line through afterwards as a probe, so a degraded sink
// costs at most one failure per window while the on-disk log keeps every line
// at full speed.
const syslogSuppressWindow = time.Minute

// retrySchedule is how long forwarding stays suppressed after the n-th
// failure in a row: first, doubled with each further failure, capped at max.
// Linux and macOS keep a flat minute (flatSchedule), because each attempt
// there can cost a `logger` timeout of 5 s. The Windows writer starts at a
// second (sc-139470): its attempt is one RPC to the EventLog service, and the
// failure it meets most, a source registered a moment earlier that the
// service has not picked up yet, clears within that second. Waiting a whole
// minute after it left everything the agent logged in that minute out of the
// event log.
type retrySchedule struct {
	first time.Duration
	max   time.Duration
}

func flatSchedule(d time.Duration) retrySchedule {
	return retrySchedule{first: d, max: d}
}

// after is the suppression that follows the given number of consecutive
// failures (1 for the first).
func (r retrySchedule) after(failures int) time.Duration {
	if r.first <= 0 {
		return r.max
	}
	d := r.first
	for i := 1; i < failures && d < r.max; i++ {
		d *= 2
	}
	return min(d, r.max)
}

// forwardHealth is the forwarding health state the platform writers share:
// whether forwarding is currently suppressed, when the next probe is due and
// the counts the recovery note reports. Each writer feeds it the outcome of
// one forward and writes a note about the change it hands back into the log
// file. The state machine lives here, rather than once per writer, so the two
// sinks cannot drift apart: the Windows writer used to have none of it
// (sc-133002) and failed the whole service start instead.
type forwardHealth struct {
	// mu guards everything below. Write is called from every goroutine that
	// logs; hclog serializes its own calls, but nothing guarantees a writer is
	// only ever reached through one logger.
	mu       sync.Mutex
	degraded bool
	retryAt  time.Time
	since    time.Time
	failures int
	skipped  int

	// now overrides time.Now when set. Tests only: Go's monotonic clock on
	// Windows advances at the clock-interrupt rate, so a test that waits for
	// a real window to elapse is not deterministic there.
	now func() time.Time
}

// healthChange is what one recorded outcome changed: nothing, the start of an
// outage, or its end.
type healthChange struct {
	// retryIn is the suppression that follows any failure.
	retryIn time.Duration

	// failing: this failure started an outage.
	failing bool
	err     error

	// recovered: this success ended an outage of failures attempts and
	// skipped suppressed lines that began outage ago.
	recovered bool
	failures  int
	skipped   int
	outage    time.Duration
}

// flatNote is the note Linux and macOS write for a change: one line when
// forwarding starts failing, one when it recovers, and nothing in between so
// a lasting outage cannot flood the log it is already the only copy of. what
// names the sink ("syslog forwarding").
func (c healthChange) flatNote(what string) string {
	switch {
	case c.failing:
		return fmt.Sprintf(
			"%s failed, suppressing it for %s (log lines still reach this file): %v",
			what, c.retryIn, c.err,
		)
	case c.recovered:
		return fmt.Sprintf(
			"%s recovered after %d failure(s); %d line(s) reached this log only",
			what, c.failures, c.skipped,
		)
	default:
		return ""
	}
}

func (h *forwardHealth) clock() time.Time {
	if h.now != nil {
		return h.now()
	}

	return time.Now()
}

// begin reports whether this line should be forwarded. While forwarding is
// suppressed after a failure it returns false; the first line after the window
// elapses is allowed through as a probe.
func (h *forwardHealth) begin() bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.degraded && h.clock().Before(h.retryAt) {
		h.skipped++
		return false
	}

	return true
}

// record folds the outcome of one forward into the health state and returns
// what changed. A failure suppresses forwarding for the schedule's delay after
// this many failures in a row; only the first failure of an outage and the
// success that ends it are changes worth a note.
func (h *forwardHealth) record(err error, schedule retrySchedule) healthChange {
	h.mu.Lock()
	defer h.mu.Unlock()

	now := h.clock()

	if err == nil {
		if !h.degraded {
			return healthChange{}
		}

		change := healthChange{
			recovered: true,
			failures:  h.failures,
			skipped:   h.skipped,
			outage:    now.Sub(h.since),
		}

		h.degraded = false
		h.failures = 0
		h.skipped = 0
		h.retryAt = time.Time{}
		h.since = time.Time{}

		return change
	}

	h.failures++
	wait := schedule.after(h.failures)
	h.retryAt = now.Add(wait)

	if h.degraded {
		// Already reported; this failed probe only extends the suppression.
		return healthChange{retryIn: wait}
	}

	h.degraded = true
	h.since = now

	return healthChange{failing: true, err: err, retryIn: wait}
}

// Bounds on the lines the Windows writer holds while forwarding is
// suppressed, replayed in order once it recovers: whichever is reached first.
// A minute of a busy agent's lines fits; an outage long enough to overrun them
// keeps the newest, and the recovery note counts the rest.
const (
	heldLinesMax = 256
	heldBytesMax = 64 << 10
)

// heldLines is a bounded first-in, first-out buffer of log lines that were
// not forwarded. It is not safe for concurrent use; the writer that owns it
// serializes access.
type heldLines struct {
	// maxLines and maxBytes override heldLinesMax and heldBytesMax when
	// positive. Tests only.
	maxLines int
	maxBytes int

	lines   []string
	bytes   int
	dropped int
}

func (h *heldLines) limits() (int, int) {
	lines, bytes := heldLinesMax, heldBytesMax
	if h.maxLines > 0 {
		lines = h.maxLines
	}
	if h.maxBytes > 0 {
		bytes = h.maxBytes
	}
	return lines, bytes
}

// push holds a line, dropping the oldest held lines past either bound.
func (h *heldLines) push(line string) {
	h.lines = append(h.lines, line)
	h.bytes += len(line)
	h.trim()
}

// take removes and returns every held line, oldest first.
func (h *heldLines) take() []string {
	lines := h.lines
	h.lines = nil
	h.bytes = 0
	return lines
}

// restore puts back lines a forward did not get through, ahead of anything
// held since: they are older.
func (h *heldLines) restore(lines []string) {
	if len(lines) == 0 {
		return
	}
	h.lines = append(append([]string(nil), lines...), h.lines...)
	h.bytes = 0
	for _, l := range h.lines {
		h.bytes += len(l)
	}
	h.trim()
}

// takeDropped returns how many lines fell out of the buffer since it was last
// asked, and starts counting again.
func (h *heldLines) takeDropped() int {
	n := h.dropped
	h.dropped = 0
	return n
}

func (h *heldLines) trim() {
	maxLines, maxBytes := h.limits()
	for len(h.lines) > 0 && (len(h.lines) > maxLines || h.bytes > maxBytes) {
		h.bytes -= len(h.lines[0])
		h.lines = h.lines[1:]
		h.dropped++
	}
}

// logLevel is the severity a formatted log line carries, recovered from the
// level bracket hclog writes into it. Every platform maps this onto its own
// sink (syslog priorities on Linux/macOS, event log severities on Windows);
// the classification itself lives here so the three writers cannot drift apart
// again - each used to match the bracket text itself, and all three looked for
// "[WARNING]", which hclog never emits (it writes "[WARN] "), so warnings were
// silently logged as informational on every platform.
type logLevel int

const (
	levelInfo logLevel = iota
	levelWarning
	levelError
)

func levelForLine(line string) logLevel {
	switch {
	case strings.Contains(line, "[ERROR]"):
		return levelError
	// "[WARNING]" is not what hclog emits, but it costs nothing to keep
	// honouring the spelling this code has always looked for.
	case strings.Contains(line, "[WARN]"), strings.Contains(line, "[WARNING]"):
		return levelWarning
	default:
		return levelInfo
	}
}

const (
	// maxEventMessageChars is the longest string ReportEvent accepts, in
	// UTF-16 code units. A longer line used to fail the report, drop the
	// handle and suppress forwarding for everything after it; it is cut
	// instead. A held line that failed this way would otherwise fail every
	// replay until it fell out of the buffer.
	maxEventMessageChars = 31839
	truncatedSuffix      = " [truncated]"
)

// eventMessage is the event log entry for a log line: its message without
// hclog's timestamp and level, marked with the line's own time when it is
// replayed after an outage (the event log stamps it with the replay's), with
// NUL characters replaced, since a Windows string cannot carry one, and cut
// to what ReportEvent accepts.
func eventMessage(line string, replayed bool) string {
	msg := extractMessage(line)
	if replayed {
		mark := "[replayed]"
		if ts, _, ok := strings.Cut(line, " "); ok && isHclogTime(ts) {
			mark = "[replayed; logged at " + ts + "]"
		}
		msg = mark + " " + strings.TrimLeft(msg, " ")
	}
	msg = strings.ReplaceAll(msg, "\x00", "�")

	return truncateUTF16(msg, maxEventMessageChars)
}

func isHclogTime(s string) bool {
	_, err := time.Parse(hclog.TimeFormat, s)
	return err == nil
}

// truncateUTF16 cuts s at a character boundary so it holds at most max UTF-16
// code units, marking the cut.
func truncateUTF16(s string, max int) string {
	units := 0
	for _, r := range s {
		units += utf16Len(r)
	}
	if units <= max {
		return s
	}

	budget := max - len(truncatedSuffix)
	units = 0
	for i, r := range s {
		n := utf16Len(r)
		if units+n > budget {
			return s[:i] + truncatedSuffix
		}
		units += n
	}

	return s
}

func utf16Len(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

func extractMessage(line string) string {
	idx := strings.Index(line, "]")
	if idx < 0 || idx+2 > len(line) {
		return line
	}
	return line[idx+2:]
}
