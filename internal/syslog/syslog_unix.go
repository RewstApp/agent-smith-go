//go:build darwin || linux

package syslog

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

const (
	// syslogCommandTimeout bounds each `logger` invocation. Forwarding happens
	// synchronously inside Write, which hclog calls from whatever goroutine is
	// logging (MQTT handling, command workers, the plugin supervisor), so an
	// unbounded exec.Command here meant a wedged syslog daemon - or a `logger`
	// blocked writing to /dev/log - froze that goroutine forever, with no
	// timeout to recover: the same failure class already fixed for the
	// systemctl/launchctl/sc query shell-outs. Five seconds is enormously
	// generous for a one-shot that normally completes in single-digit
	// milliseconds, and short enough that it needs no -ldflags override the way
	// the multi-minute service timeouts do.
	syslogCommandTimeout = 5 * time.Second

	// syslogWaitDelay bounds how long cmd.Wait may keep waiting once the context
	// has expired and the process group has been killed. The group kill covers
	// the descendant that inherits the output pipe, but only while that
	// descendant stays in the group: anything that calls setsid, or is re-homed
	// by an init system, escapes it, keeps the pipe open and leaves Wait blocked
	// forever - reinstating, through the pipe, the exact freeze this timeout
	// exists to prevent. WaitDelay makes the bound unconditional: Wait closes
	// the pipes and returns rather than trusting the kill to have worked.
	syslogWaitDelay = time.Second
)

type commandRunner interface {
	Run(priority, source, message string) error
}

type loggerCommandRunner struct {
	// binary is the executable Run invokes. Empty selects "logger"; tests point
	// it at a fixture to exercise the timeout and failure paths without
	// depending on a real syslog daemon.
	binary string

	// timeout overrides syslogCommandTimeout when positive. Tests only.
	timeout time.Duration
}

func (r *loggerCommandRunner) Run(priority, source, message string) error {
	binary := r.binary
	if binary == "" {
		binary = "logger"
	}

	timeout := r.timeout
	if timeout <= 0 {
		timeout = syslogCommandTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := newLoggerCommand(ctx, binary, priority, source, message)

	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf(
				"logger -p %s -t %s timed out after %s: %s",
				priority, source, timeout, out,
			)
		}
		return fmt.Errorf("logger -p %s -t %s failed: %w: %s", priority, source, err, out)
	}

	return nil
}

// newLoggerCommand builds the bounded `logger` invocation: the command itself,
// plus the two mechanisms that guarantee Run returns even when `logger` or
// something it spawned refuses to.
//
// Killing only `logger` is not enough to unblock the caller: anything it
// spawned inherits the pipe CombinedOutput reads, so cmd.Wait keeps blocking
// until that descendant exits - the timeout would elapse and Run would still
// hang, which is the bug this bound exists to prevent. Cancel therefore kills
// the whole process group, mirroring interpreter.configureProcessGroup, which
// tears down command trees for the same reason. WaitDelay then covers what the
// group kill cannot: a descendant that left the group still holding the pipe.
func newLoggerCommand(ctx context.Context, binary, priority, source, message string) *exec.Cmd {
	//nolint:gosec // G204: binary is the resolved logger path and every value is its own argument; no shell is involved
	cmd := exec.CommandContext(ctx, binary, "-p", priority, "-t", source, message)

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true

	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// A negative pid targets the entire process group led by `logger`.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	cmd.WaitDelay = syslogWaitDelay

	return cmd
}

// unixSyslog forwards each log line to the system logger and writes it to the
// agent's own log file. The two writes are independent by design; see Write.
type unixSyslog struct {
	out    io.Writer
	source string
	runner commandRunner

	// suppressWindow overrides syslogSuppressWindow when positive. Tests only.
	suppressWindow time.Duration

	health forwardHealth
}

// Write forwards the line to syslog on a best-effort basis and always writes it
// to the underlying log file.
//
// The syslog outcome deliberately never reaches the caller. This used to return
// (0, err) as soon as `logger` failed, which skipped the on-disk write
// entirely - a transient syslog hiccup (daemon restart, missing binary) also
// punched a hole in the log file operators read afterwards, precisely when
// something was already going wrong. hclog has no way to react to a writer
// error beyond discarding the line, so surfacing one buys nothing and costs the
// record. Syslog failures are instead swallowed and reported into the log file
// itself, once per transition, the same "counted, not fatal" treatment plugin
// notify failures get. The returned (n, err) always describe the on-disk write,
// so a genuine short write or file error still surfaces.
func (s *unixSyslog) Write(data []byte) (int, error) {
	if note := s.forward(string(data)); note != "" {
		// Best effort: a diagnostic about logging must never displace the log
		// line it is describing.
		_, _ = io.WriteString(s.out, note)
	}

	return s.out.Write(data)
}

func (s *unixSyslog) Close() error {
	return nil
}

// forward sends one line to the system logger unless forwarding is currently
// suppressed, and returns the diagnostic line - empty unless the health state
// changed - to record in the log file.
func (s *unixSyslog) forward(line string) string {
	if !s.health.begin() {
		return ""
	}

	message := syslogMessage(s.source, extractMessage(line))
	err := s.runner.Run(priorityForLine(line), s.source, message)

	change := s.health.record(err, flatSchedule(s.resolveSuppressWindow()))
	if note := change.flatNote("syslog forwarding"); note != "" {
		// Formatted the way hclog formats its own entries so it does not break
		// tooling that parses the log file.
		return utils.HclogWarnLine(time.Now(), s.source, note)
	}

	return ""
}

func (s *unixSyslog) resolveSuppressWindow() time.Duration {
	if s.suppressWindow > 0 {
		return s.suppressWindow
	}

	return syslogSuppressWindow
}

func priorityForLine(line string) string {
	switch levelForLine(line) {
	case levelError:
		return "daemon.err"
	case levelWarning:
		return "daemon.warning"
	default:
		return "daemon.info"
	}
}

func New(name string, out io.Writer) (Syslog, error) {
	return newWithRunner(name, out, &loggerCommandRunner{}), nil
}

func newWithRunner(name string, out io.Writer, runner commandRunner) Syslog {
	return &unixSyslog{out: out, source: name, runner: runner}
}
