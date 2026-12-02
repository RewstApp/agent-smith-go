//go:build windows

package syslog

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"syscall"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/eventlog"
)

type eventLogger interface {
	Info(eid uint32, msg string) error
	Warning(eid uint32, msg string) error
	Error(eid uint32, msg string) error
	Close() error
}

type eventLogFactory interface {
	OpenKey(name string) (io.Closer, error)
	Install(name string) error
	Open(name string) (eventLogger, error)
}

type windowsEventLogFactory struct{}

func (f *windowsEventLogFactory) OpenKey(name string) (io.Closer, error) {
	return registry.OpenKey(
		registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\EventLog\Application\`+name,
		registry.READ,
	)
}

func (f *windowsEventLogFactory) Install(name string) error {
	return eventlog.InstallAsEventCreate(name, eventlog.Info|eventlog.Error|eventlog.Warning)
}

func (f *windowsEventLogFactory) Open(name string) (eventLogger, error) {
	return eventlog.Open(name)
}

// windowsRetrySchedule is how long event log forwarding is suppressed after a
// failure: a second after the first, doubling to the minute every platform
// waits at most (sc-139470). Before, the first failure cost the whole minute,
// and a denial at startup kept everything the agent logged in that minute out
// of the event log.
var windowsRetrySchedule = retrySchedule{first: time.Second, max: syslogSuppressWindow}

// stopFunc cancels a scheduled retry, reporting whether it was still pending.
type stopFunc func() bool

// windowsSyslog forwards each log line to the Application event log and
// writes it to the agent's own log file. The two writes are independent by
// design; see Write.
type windowsSyslog struct {
	out     io.Writer
	source  string
	factory eventLogFactory

	// schedule overrides windowsRetrySchedule when its max is positive.
	// afterFunc overrides time.AfterFunc. Tests only.
	schedule  retrySchedule
	afterFunc func(time.Duration, func()) stopFunc

	// mu serializes forwarding, and is held across a whole forward so a
	// replay keeps its order. It guards log, the event source handle (nil
	// until the source is registered and opened, and nil again after a report
	// through it fails); held, the lines suppressed since forwarding failed;
	// stopRetry, the timer that replays them when no new line comes; and
	// installedAt, when this process installed the source's registry key.
	mu          sync.Mutex
	log         eventLogger
	held        heldLines
	stopRetry   stopFunc
	retryGen    uint64
	installedAt time.Time
	closed      bool

	health forwardHealth
}

const (
	infoEventId    = 100
	warningEventId = 200
	errorEventId   = 300
)

// Write forwards the line to the event log on a best-effort basis and always
// writes it to the underlying log file.
//
// The event-log outcome never reaches the caller, and - since sc-133002 -
// neither does the outcome of registering the event source. New used to open
// the source up front and fail when any of the three steps (reading the
// registry key, installing it, RegisterEventSource) failed, and the service
// then exited with LogFileError before it had logged a single line. The
// source is now opened on the first write, and a failure at any step is
// handled like a failed `logger` call on Linux and macOS: the line still
// reaches the log file, the failure is recorded there once per transition in
// hclog's format, and forwarding is suppressed and retried from registration.
//
// Since sc-139470 the retry comes a second after the first failure, doubling
// to a minute, and the lines suppressed meanwhile are not lost to the event
// log: they are held (the last heldLinesMax lines or heldBytesMax bytes) and
// replayed in order, ahead of the line that finds forwarding working again,
// or by a timer at the retry when no line comes - an idle agent logs nothing
// to retry with. The returned (n, err) always describe the on-disk write.
func (s *windowsSyslog) Write(data []byte) (int, error) {
	if note := s.forward(string(data)); note != "" {
		// Best effort: a diagnostic about logging must never displace the log
		// line it is describing.
		_, _ = io.WriteString(s.out, note)
	}

	return s.out.Write(data)
}

// forward reports one line to the event log, after any held lines, unless
// forwarding is suppressed, in which case the line is held. It returns the
// note - empty unless the health state changed - to record in the log file.
func (s *windowsSyslog) forward(line string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.health.begin() {
		s.held.push(line)
		return ""
	}

	return s.flushLocked(line)
}

// flushLocked reports the held lines and then line, if it is not empty, and
// folds the outcome into the health state. Lines a failure leaves unreported
// go back to the buffer, and a retry is scheduled for them. The caller holds
// s.mu.
func (s *windowsSyslog) flushLocked(line string) string {
	batch := s.held.take()
	replaying := len(batch)
	if line != "" {
		batch = append(batch, line)
	}

	sent, err := s.reportAll(batch, replaying)
	if err != nil {
		s.held.restore(batch[sent:])
	}

	change := s.health.record(err, s.resolveSchedule())
	if err != nil {
		s.scheduleRetryLocked(change.retryIn)
	} else {
		s.cancelRetryLocked()
	}

	note := s.note(change, replaying)
	if note == "" {
		return ""
	}

	// Formatted the way hclog formats its own entries so it does not break
	// tooling that parses the log file.
	return utils.HclogWarnLine(time.Now(), s.source, note)
}

// reportAll reports lines in order, the first replaying of them as held
// lines, and stops at the first failure. It returns how many were reported.
func (s *windowsSyslog) reportAll(lines []string, replaying int) (int, error) {
	for i, line := range lines {
		if err := s.report(line, i < replaying); err != nil {
			return i, err
		}
	}

	return len(lines), nil
}

// note is the line recorded in the log file for a change: one when
// forwarding starts failing and one when it recovers, nothing in between.
func (s *windowsSyslog) note(change healthChange, replayed int) string {
	switch {
	case change.failing:
		return fmt.Sprintf(
			"event log forwarding failed; retrying in %s, backing off to %s, "+
				"and holding the lines it skips for replay (the last %d lines or %d KiB); "+
				"every line still reaches this file: %v",
			change.retryIn, s.resolveSchedule().max, heldLinesMax, heldBytesMax>>10, change.err,
		)
	case change.recovered:
		return fmt.Sprintf(
			"event log forwarding recovered after %d failure(s) over %s; "+
				"replayed %d held line(s), %d fell out of the buffer and reached this log only",
			change.failures,
			change.outage.Round(time.Millisecond),
			replayed,
			s.held.takeDropped(),
		)
	default:
		return ""
	}
}

// scheduleRetryLocked arranges for the held lines to be replayed once the
// suppression ends, whether or not the agent logs anything by then. One
// timer at a time: a newer failure replaces the pending retry.
func (s *windowsSyslog) scheduleRetryLocked(after time.Duration) {
	s.cancelRetryLocked()
	if s.closed {
		return
	}

	schedule := s.afterFunc
	if schedule == nil {
		schedule = func(d time.Duration, f func()) stopFunc {
			return time.AfterFunc(d, f).Stop
		}
	}
	gen := s.retryGen
	s.stopRetry = schedule(after, func() { s.retryHeld(gen) })
}

// cancelRetryLocked stops the pending retry and retires it: a timer that has
// already fired and waits for s.mu finds its generation gone and does
// nothing, rather than replaying ahead of the retry that replaced it.
func (s *windowsSyslog) cancelRetryLocked() {
	if s.stopRetry != nil {
		s.stopRetry()
		s.stopRetry = nil
	}
	s.retryGen++
}

// retryHeld is the scheduled retry of generation gen: it replays the held
// lines and writes the resulting note, if any, to the log file.
func (s *windowsSyslog) retryHeld(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if gen != s.retryGen || s.closed {
		return
	}
	s.stopRetry = nil
	if len(s.held.lines) == 0 {
		return
	}

	if note := s.flushLocked(""); note != "" {
		_, _ = io.WriteString(s.out, note)
	}
}

// report writes one line to the event log, opening the event source first if
// it is not open. A failed report drops the handle so the next attempt starts
// over from registration: ReportEvent fails through a handle the EventLog
// service no longer knows (it restarted, or the source was removed) and no
// amount of retrying through that same handle would recover.
func (s *windowsSyslog) report(line string, replayed bool) error {
	if s.log == nil {
		log, err := s.openLocked()
		if err != nil {
			return err
		}
		s.log = log
	}

	message := eventMessage(line, replayed)

	var err error
	switch levelForLine(line) {
	case levelError:
		err = s.log.Error(errorEventId, message)
	case levelWarning:
		err = s.log.Warning(warningEventId, message)
	default:
		err = s.log.Info(infoEventId, message)
	}

	if err != nil {
		_ = s.log.Close()
		s.log = nil
		return &eventLogError{step: "ReportEvent", source: s.source, err: err}
	}

	return nil
}

func (s *windowsSyslog) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	s.cancelRetryLocked()

	if n := len(s.held.take()); n > 0 {
		// The failure note promised a replay that will not come now.
		_, _ = io.WriteString(s.out, utils.HclogWarnLine(time.Now(), s.source, fmt.Sprintf(
			"event log forwarding stopped with %d held line(s) not replayed; they reached this log only",
			n,
		)))
	}

	if s.log == nil {
		return nil
	}

	err := s.log.Close()
	s.log = nil

	return err
}

func (s *windowsSyslog) resolveSchedule() retrySchedule {
	if s.schedule.max > 0 {
		return s.schedule
	}

	return windowsRetrySchedule
}

// keyProvenance is how the event source's registry key came to be there when
// this process opened the source.
type keyProvenance int

const (
	keyFound     keyProvenance = iota // it was already there
	keyInstalled                      // this process installed it
	keyRaced                          // another process installed it as this one tried
)

// openLocked registers the event source if it is not registered and opens a
// handle to it. A failed RegisterEventSource names where the source's key
// came from, and when this process installed it: the failure sc-139470 was
// opened for came 40 ms after this process had installed the key, on a fresh
// runner. The caller holds s.mu.
func (s *windowsSyslog) openLocked() (eventLogger, error) {
	provenance, err := ensureEventSource(s.source, s.factory)
	if err != nil {
		return nil, err
	}
	if provenance != keyFound && s.installedAt.IsZero() {
		s.installedAt = s.health.clock()
	}

	log, err := s.factory.Open(s.source)
	if err != nil {
		return nil, &eventLogError{
			step:   "RegisterEventSource",
			source: s.source,
			key:    s.keyNote(provenance),
			err:    err,
		}
	}

	return log, nil
}

func (s *windowsSyslog) keyNote(provenance keyProvenance) string {
	switch {
	case provenance == keyRaced:
		return "another process installed the source key as this one tried to"
	case !s.installedAt.IsZero():
		return fmt.Sprintf(
			"this process installed the source key %s earlier",
			s.health.clock().Sub(s.installedAt).Round(time.Millisecond),
		)
	default:
		return "the source key was already there"
	}
}

// eventLogError is one failed step of forwarding a line to the event log. Its
// message names the step and the Win32 error code, and for a failed
// RegisterEventSource where the source's registry key came from, so the note
// in the log file says what failed rather than only "Access is denied."
type eventLogError struct {
	step   string
	source string
	key    string
	err    error
}

func (e *eventLogError) Error() string {
	msg := fmt.Sprintf("%s %s: %v", e.step, e.source, e.err)

	var errno syscall.Errno
	if errors.As(e.err, &errno) {
		msg += fmt.Sprintf(" (Win32 error %d)", uint32(errno))
	}
	if e.key != "" {
		msg += "; " + e.key
	}

	return msg
}

func (e *eventLogError) Unwrap() error {
	return e.err
}

// ensureEventSource makes sure the registry key that declares the event
// source exists, installing it when it does not, and says how it came to be.
func ensureEventSource(name string, factory eventLogFactory) (keyProvenance, error) {
	k, err := factory.OpenKey(name)
	if err == nil {
		if err := k.Close(); err != nil {
			return keyFound, &eventLogError{step: "close the source key", source: name, err: err}
		}
		return keyFound, nil
	}
	if !errors.Is(err, registry.ErrNotExist) && !errors.Is(err, syscall.ERROR_PATH_NOT_FOUND) {
		return keyFound, &eventLogError{step: "read the source key", source: name, err: err}
	}

	installErr := factory.Install(name)
	if installErr == nil {
		return keyInstalled, nil
	}

	// InstallAsEventCreate refuses a key that already exists. If the key
	// appeared between the read above and the install - another agent process
	// for the same service registering the same name - the source is
	// registered, which is all this needed; only a key that is still missing
	// is a failure.
	if k, err := factory.OpenKey(name); err == nil {
		_ = k.Close()
		return keyRaced, nil
	}

	return keyFound, &eventLogError{step: "install the source key", source: name, err: installErr}
}

// New returns the event-log writer. It never fails: the event source is
// opened on the first write, and a failure there degrades forwarding rather
// than the service (see Write).
func New(name string, out io.Writer) (Syslog, error) {
	return newWithFactory(name, out, &windowsEventLogFactory{}), nil
}

func newWithFactory(name string, out io.Writer, factory eventLogFactory) Syslog {
	return &windowsSyslog{out: out, source: name, factory: factory}
}
