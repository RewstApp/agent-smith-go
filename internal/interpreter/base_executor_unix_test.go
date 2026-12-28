//go:build darwin || linux

package interpreter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

// newCountingExecutor returns a bash-backed executor whose shell-version check
// appends a byte to counterFile each time it actually runs as a subprocess.
// Counting the version check is sufficient to prove how many times the cached
// diagnostics were computed, because the version check and whoami share a single
// sync.Once. The real script execution writes the user commands to a temp file
// and never touches counterFile, so it does not interfere with the count.
func newCountingExecutor(counterFile string) *baseExecutor {
	return &baseExecutor{
		Shell:                    "bash",
		ShellVersionCheckCommand: "printf x >> " + counterFile + "; echo 1.0",
		WriteUtf8BOM:             false,
		BuildExecuteCommandArgs:  func(command string) []string { return []string{"-c", command} },
		BuildExecuteFileArgs:     func(path string) []string { return []string{path} },
		FS:                       utils.NewFileSystem(),
	}
}

func countSubprocessRuns(t *testing.T, counterFile string) int {
	t.Helper()
	data, err := os.ReadFile(counterFile)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("failed to read counter file: %v", err)
	}
	return len(data)
}

func TestBaseExecutor_Diagnostics_CachedAcrossCommands(t *testing.T) {
	counterFile := filepath.Join(t.TempDir(), "version-runs")
	executor := newCountingExecutor(counterFile)

	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Debug})
	device := agent.Device{RewstOrgId: "test-org-cache"}

	const commandCount = 3
	for i := 0; i < commandCount; i++ {
		msg := Message{PostId: "test:cache", Commands: encodeCommand("echo hello")}
		executor.Execute(context.Background(), &msg, device, logger, nil, nil)
	}

	if runs := countSubprocessRuns(t, counterFile); runs != 1 {
		t.Errorf("expected version-check subprocess to run once, ran %d times", runs)
	}

	logs := strings.ToLower(buf.String())
	// Each command still logs the (cached) diagnostics, so debug output is unchanged.
	if got := strings.Count(logs, "[debug] shell version"); got != commandCount {
		t.Errorf("expected %d shell version log lines, got %d", commandCount, got)
	}
	if got := strings.Count(logs, "[debug] whoami"); got != commandCount {
		t.Errorf("expected %d whoami log lines, got %d", commandCount, got)
	}
}

// newBashExecutor returns a bash-backed executor that runs the user script file
// directly, mirroring the production Bash executor without the plugin wiring.
func newBashExecutor() *baseExecutor {
	return &baseExecutor{
		Shell:                    "bash",
		ShellVersionCheckCommand: "echo 1.0",
		WriteUtf8BOM:             false,
		BuildExecuteCommandArgs:  func(command string) []string { return []string{"-c", command} },
		BuildExecuteFileArgs:     func(path string) []string { return []string{path} },
		FS:                       utils.NewFileSystem(),
	}
}

// waitForChildPid polls pidFile until the spawned child has recorded its pid,
// then returns it. The wait is on the test's own deadline, not the command's
// timeout budget, for the reason the Windows twin spells out: nothing tears
// the command down until the test asks, so a slow runner cannot turn
// "the shell had not written the file yet" into a kill-path failure.
func waitForChildPid(t *testing.T, pidFile string) int {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil {
				return pid
			}
			// The file exists but the write is still in flight; keep polling.
		} else if !os.IsNotExist(err) {
			t.Fatalf("failed to read child pid file: %v", err)
		}

		if time.Now().After(deadline) {
			t.Fatalf("child pid file %s was never written; the child never started", pidFile)
		}
		time.Sleep(100 * time.Millisecond) // sleep-ok: poll interval
	}
}

// processExists reports whether pid is still in the process table. Signal 0
// delivers nothing and only checks that the target exists; EPERM would still
// mean it exists, but every process here runs as the test user.
func processExists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// TestBaseExecutor_ContextCancel_KillsChildProcess is the Unix twin of the
// Windows test of the same name: it pins configureProcessGroup's group kill.
// A script that backgrounds a child and then hangs must, once the command's
// context is torn down, leave that child dead too. Without Setpgid and the
// negative-pid SIGKILL, cancelling the context would signal only the shell;
// the child would be reparented, keep running, and - because it inherits the
// shell's output pipe - keep cmd.Wait blocked until WaitDelay gave up.
//
// Cancellation rather than the per-command timeout triggers the teardown, so
// the shell is guaranteed the time it needs to start the child and record its
// pid; both funnel through the same cmd.Cancel.
func TestBaseExecutor_ContextCancel_KillsChildProcess(t *testing.T) {
	executor := newBashExecutor()

	logger := hclog.NewNullLogger()
	// Far longer than any deadline this test waits on, so the timeout can never
	// be the thing that ends the command. Cancellation below is the trigger.
	timeout := 600
	device := agent.Device{RewstOrgId: "test-org-unix-child", CommandTimeoutSeconds: &timeout}

	pidFile := filepath.Join(t.TempDir(), "child.pid")

	// A non-interactive bash has no job control, so the backgrounded sleep
	// stays in the shell's process group - the group the kill targets.
	script := "sleep 120 & printf %s $! > '" + pidFile + "'; sleep 120"
	msg := Message{PostId: "test:unix-child", Commands: encodeCommand(script)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan []byte, 1)
	go func() {
		done <- executor.Execute(ctx, &msg, device, logger, nil, nil)
	}()

	// Wait for the child to exist on the test's own deadline and confirm it is
	// genuinely running before anything kills it, so a child that never
	// started cannot pass as a successful teardown.
	pid := waitForChildPid(t, pidFile)
	if !processExists(pid) {
		t.Fatalf("child process %d was not running before cancellation", pid)
	}

	cancel()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Execute did not return; command was not killed by cancellation")
	}

	// SIGKILL to the group is delivered before Execute returns; what remains
	// is the kernel tearing the child down and init reaping it (it was
	// reparented when the shell died), after which signal 0 reports ESRCH.
	// Bounded poll on that observable rather than a fixed sleep.
	deadline := time.Now().Add(30 * time.Second)
	for processExists(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond) // sleep-ok: poll interval
	}
	if processExists(pid) {
		t.Errorf("child process %d survived the parent's cancellation kill", pid)
	}
}

func TestBaseExecutor_CommandTimeout_KillsHungScript(t *testing.T) {
	executor := newBashExecutor()

	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Error})
	timeout := 1
	device := agent.Device{RewstOrgId: "test-org-timeout", CommandTimeoutSeconds: &timeout}

	// A script that would otherwise block a worker indefinitely.
	msg := Message{PostId: "test:timeout", Commands: encodeCommand("sleep 30")}

	start := time.Now()
	done := make(chan []byte, 1)
	go func() {
		done <- executor.Execute(context.Background(), &msg, device, logger, nil, nil)
	}()

	var resultJSON []byte
	select {
	case resultJSON = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not return; command was not killed by timeout")
	}

	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Errorf("command took %v to be killed; expected roughly the 1s timeout", elapsed)
	}

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}
	if !r.TimedOut {
		t.Errorf("expected timed_out=true, got result %s", resultJSON)
	}
	if !strings.Contains(r.Error, "timed out") {
		t.Errorf("expected error to mention timeout, got %q", r.Error)
	}

	// The timeout must be logged at Error level with the post_id for diagnosis.
	logs := buf.String()
	if !strings.Contains(logs, "Command timed out") {
		t.Errorf("expected an Error-level timeout log, got %q", logs)
	}
	if !strings.Contains(logs, "test:timeout") {
		t.Errorf("expected the timeout log to include the post_id, got %q", logs)
	}
}

func TestBaseExecutor_CommandTimeout_FastCommandUnaffected(t *testing.T) {
	executor := newBashExecutor()

	logger := hclog.New(&hclog.LoggerOptions{Output: &bytes.Buffer{}, Level: hclog.Error})
	timeout := 30
	device := agent.Device{RewstOrgId: "test-org-fast", CommandTimeoutSeconds: &timeout}

	msg := Message{PostId: "test:fast", Commands: encodeCommand("echo hello")}
	resultJSON := executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}
	if r.TimedOut {
		t.Errorf("fast command should not be flagged as timed out: %s", resultJSON)
	}
	if !strings.Contains(r.Output, "hello") {
		t.Errorf("expected command output to contain 'hello', got %q", r.Output)
	}
}

func TestBaseExecutor_CommandTimeout_DefaultAppliesWhenUnconfigured(t *testing.T) {
	executor := newBashExecutor()

	logger := hclog.New(&hclog.LoggerOptions{Output: &bytes.Buffer{}, Level: hclog.Error})
	// No CommandTimeoutSeconds set: the agent falls back to
	// agent.DefaultCommandTimeout (30 minutes), which does not affect a fast
	// command like this one.
	device := agent.Device{RewstOrgId: "test-org-default-timeout"}

	msg := Message{PostId: "test:default-timeout", Commands: encodeCommand("sleep 1; echo done")}
	resultJSON := executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}
	if r.TimedOut {
		t.Errorf("command should not be timed out under the default timeout: %s", resultJSON)
	}
	if !strings.Contains(r.Output, "done") {
		t.Errorf("expected command output to contain 'done', got %q", r.Output)
	}
}

// TestBaseExecutor_OutputBelowCeiling_Unchanged pins the no-regression case: a
// command whose output fits under the ceiling produces exactly the result it
// produced before the bound existed, with no truncation keys on the wire.
func TestBaseExecutor_OutputBelowCeiling_Unchanged(t *testing.T) {
	executor := newBashExecutor()

	logger := hclog.New(&hclog.LoggerOptions{Output: &bytes.Buffer{}, Level: hclog.Warn})
	device := agent.Device{RewstOrgId: "test-org-below-ceiling"}

	msg := Message{
		PostId:   "test:below-ceiling",
		Commands: encodeCommand("printf 'hello\\n'; printf 'oops\\n' >&2"),
	}
	resultJSON := executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	if want := `{"error":"oops\n","output":"hello\n"}`; string(resultJSON) != want {
		t.Errorf("result = %s, want %s", resultJSON, want)
	}
}

// TestBaseExecutor_OutputAboveCeiling_TruncatedAndFlagged covers the OOM case: a
// script writing far more than the ceiling must not be buffered in full, the
// command must still succeed, and the result must say what was dropped.
func TestBaseExecutor_OutputAboveCeiling_TruncatedAndFlagged(t *testing.T) {
	executor := newBashExecutor()

	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Warn})
	maxOutput := 1024
	device := agent.Device{RewstOrgId: "test-org-truncate", MaxOutputBytes: &maxOutput}

	// ~100 KB of stdout against a 1 KB ceiling, then a successful exit.
	msg := Message{
		PostId:   "test:truncate",
		Commands: encodeCommand("for i in $(seq 1 100); do printf 'x%.0s' $(seq 1 1024); done"),
	}
	resultJSON := executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if !r.Truncated {
		t.Errorf("expected truncated=true, got %s", resultJSON)
	}
	if got := len(r.Output); got != maxOutput {
		t.Errorf("kept %d bytes of output, want the %d-byte ceiling", got, maxOutput)
	}
	if r.Output != strings.Repeat("x", maxOutput) {
		t.Error("kept output is not the leading bytes the command produced")
	}
	if r.OutputBytesKept != int64(maxOutput) {
		t.Errorf("output_bytes_kept = %d, want %d", r.OutputBytesKept, maxOutput)
	}
	if want := int64(100 * 1024); r.OutputBytesProduced != want {
		t.Errorf("output_bytes_produced = %d, want %d", r.OutputBytesProduced, want)
	}
	// A verbose command is not a failed command: it ran to completion, so no
	// timeout flag and no error.
	if r.TimedOut {
		t.Errorf("verbose command flagged as timed out: %s", resultJSON)
	}
	if r.Error != "" {
		t.Errorf("expected no error for a successful verbose command, got %q", r.Error)
	}

	// Exactly one Warn for the command, carrying the message id and both counts.
	logs := buf.String()
	if got := strings.Count(logs, "Command output truncated"); got != 1 {
		t.Errorf("expected exactly 1 truncation warning, got %d in %q", got, logs)
	}
	if !strings.Contains(logs, "[WARN]") {
		t.Errorf("expected the truncation log at Warn level, got %q", logs)
	}
	for _, want := range []string{
		"test:truncate",
		"output_bytes_produced=102400",
		"output_bytes_kept=1024",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected truncation log to contain %q, got %q", want, logs)
		}
	}
}

// TestBaseExecutor_StderrBoundedIndependently proves one flooding stream cannot
// consume the other's budget, and that the result still tells them apart.
func TestBaseExecutor_StderrBoundedIndependently(t *testing.T) {
	executor := newBashExecutor()

	logger := hclog.New(&hclog.LoggerOptions{Output: &bytes.Buffer{}, Level: hclog.Warn})
	maxOutput := 512
	device := agent.Device{RewstOrgId: "test-org-stderr-bound", MaxOutputBytes: &maxOutput}

	// ~50 KB to stderr, a short line to stdout.
	msg := Message{
		PostId: "test:stderr-bound",
		Commands: encodeCommand(
			"for i in $(seq 1 50); do printf 'e%.0s' $(seq 1 1024) >&2; done; printf 'kept-stdout'",
		),
	}
	resultJSON := executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if !r.Truncated {
		t.Errorf("expected truncated=true, got %s", resultJSON)
	}
	// stdout kept its own (small) output despite stderr blowing past the ceiling.
	if r.Output != "kept-stdout" {
		t.Errorf("output = %q, want %q", r.Output, "kept-stdout")
	}
	if got := len(r.Error); got != maxOutput {
		t.Errorf("kept %d bytes of stderr, want the %d-byte ceiling", got, maxOutput)
	}
	if r.Error != strings.Repeat("e", maxOutput) {
		t.Error("kept stderr is not the leading bytes the command produced")
	}
	if want := int64(50*1024 + len("kept-stdout")); r.OutputBytesProduced != want {
		t.Errorf("output_bytes_produced = %d, want %d (both streams)", r.OutputBytesProduced, want)
	}
	if want := int64(maxOutput + len("kept-stdout")); r.OutputBytesKept != want {
		t.Errorf("output_bytes_kept = %d, want %d (both streams)", r.OutputBytesKept, want)
	}
}

// TestBaseExecutor_TruncationComposesWithTimeout covers the interaction of the two
// bounds: a script that floods output and then hangs must be killed at its
// deadline and report both flags, with its worker released.
//
// The flood is one printf builtin, 20 KiB of zeros, so it is out before the
// deadline even on a loaded machine (sc-151165). It used to be 20 loops forking
// seq, which on a macOS host with every core busy took 4-6 s to print, and the
// 1 s deadline then killed a command that had printed nothing: rightly not
// truncated, so the test failed. One builtin write takes under 2 s there, and
// the deadline leaves it 5.
func TestBaseExecutor_TruncationComposesWithTimeout(t *testing.T) {
	executor := newBashExecutor()

	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Warn})
	timeout := 5
	maxOutput := 1024
	device := agent.Device{
		RewstOrgId:            "test-org-truncate-timeout",
		CommandTimeoutSeconds: &timeout,
		MaxOutputBytes:        &maxOutput,
	}

	msg := Message{
		PostId:   "test:truncate-timeout",
		Commands: encodeCommand("printf '%020480d' 0; sleep 30"),
	}

	done := make(chan []byte, 1)
	go func() {
		done <- executor.Execute(context.Background(), &msg, device, logger, nil, nil)
	}()

	var resultJSON []byte
	select {
	case resultJSON = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Execute did not return; the worker was not released")
	}

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if !r.TimedOut {
		t.Errorf("expected timed_out=true, got %s", resultJSON)
	}
	if !r.Truncated {
		t.Errorf("expected truncated=true, got %s", resultJSON)
	}
	if got := len(r.Output); got != maxOutput {
		t.Errorf("kept %d bytes of output, want the %d-byte ceiling", got, maxOutput)
	}
	if r.OutputBytesProduced <= int64(maxOutput) {
		t.Errorf(
			"output_bytes_produced = %d, want more than the %d-byte ceiling",
			r.OutputBytesProduced,
			maxOutput,
		)
	}
	if got := strings.Count(buf.String(), "Command output truncated"); got != 1 {
		t.Errorf("expected exactly 1 truncation warning, got %d in %q", got, buf.String())
	}
}

// TestBaseExecutor_DefaultCeilingKeepsLargeLegitimateOutput checks the default is
// permissive enough that output a real workflow might return is kept in full when
// max_output_bytes is left unset.
func TestBaseExecutor_DefaultCeilingKeepsLargeLegitimateOutput(t *testing.T) {
	executor := newBashExecutor()

	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Warn})
	device := agent.Device{RewstOrgId: "test-org-default-ceiling"}

	// 1 MB, well under the 10 MiB default.
	msg := Message{
		PostId:   "test:default-ceiling",
		Commands: encodeCommand("for i in $(seq 1 1024); do printf 'x%.0s' $(seq 1 1024); done"),
	}
	resultJSON := executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if r.Truncated {
		t.Errorf("1 MB of output was truncated under the default ceiling: %s", resultJSON[:64])
	}
	if got, want := len(r.Output), 1024*1024; got != want {
		t.Errorf("kept %d bytes, want all %d", got, want)
	}
	if strings.Contains(buf.String(), "Command output truncated") {
		t.Errorf("unexpected truncation warning: %q", buf.String())
	}
}

func TestBaseExecutor_Diagnostics_DisabledAtInfoLevel(t *testing.T) {
	counterFile := filepath.Join(t.TempDir(), "version-runs")
	executor := newCountingExecutor(counterFile)

	logger := hclog.New(&hclog.LoggerOptions{Output: &bytes.Buffer{}, Level: hclog.Info})
	device := agent.Device{RewstOrgId: "test-org-info"}

	msg := Message{PostId: "test:info", Commands: encodeCommand("echo hello")}
	executor.Execute(context.Background(), &msg, device, logger, nil, nil)

	if runs := countSubprocessRuns(t, counterFile); runs != 0 {
		t.Errorf("expected no diagnostic subprocess at info level, ran %d times", runs)
	}
}

func TestBaseExecutor_Diagnostics_ConcurrentCachedOnce(t *testing.T) {
	counterFile := filepath.Join(t.TempDir(), "version-runs")
	executor := newCountingExecutor(counterFile)

	logger := hclog.New(&hclog.LoggerOptions{Output: &bytes.Buffer{}, Level: hclog.Debug})
	device := agent.Device{RewstOrgId: "test-org-concurrent"}

	const workers = 10
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msg := Message{PostId: "test:concurrent", Commands: encodeCommand("echo hello")}
			executor.Execute(context.Background(), &msg, device, logger, nil, nil)
		}()
	}
	wg.Wait()

	if runs := countSubprocessRuns(t, counterFile); runs != 1 {
		t.Errorf(
			"expected version-check subprocess to run once under concurrency, ran %d times",
			runs,
		)
	}
}

// TestBaseExecutor_ExecutionStats_ClassifiesEveryOutcome pins what the twin's
// command counters mean: a command that ran to its own end is completed
// whatever its exit code, one killed at the deadline is timed out, one that
// could not be run at all is failed, and one interrupted by the service
// stopping is counted by none of them.
func TestBaseExecutor_ExecutionStats_ClassifiesEveryOutcome(t *testing.T) {
	executor := newBashExecutor()
	logger := hclog.NewNullLogger()
	timeout := 1
	device := agent.Device{RewstOrgId: "test-org-stats", CommandTimeoutSeconds: &timeout}
	run := func(ctx context.Context, e *baseExecutor, commands string) {
		msg := Message{PostId: "test:stats", Commands: encodeCommand(commands)}
		e.Execute(ctx, &msg, device, logger, nil, nil)
	}
	want := func(step string, completed, timedOut, failed int64) {
		t.Helper()
		got := executor.ExecutionStats()
		if got != (ExecutionStats{Completed: completed, TimedOut: timedOut, Failed: failed}) {
			t.Errorf("%s: stats %+v, want completed=%d timed_out=%d failed=%d",
				step, got, completed, timedOut, failed)
		}
	}

	run(context.Background(), executor, "exit 0")
	want("exit 0", 1, 0, 0)
	run(context.Background(), executor, "exit 3")
	want("non-zero exit still completed", 2, 0, 0)
	run(context.Background(), executor, "sleep 30")
	want("timed out", 2, 1, 0)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond) // sleep-ok: lets the command start before the stop
		cancel()
	}()
	run(ctx, executor, "sleep 5")
	want("interrupted by the service stopping counts as nothing", 2, 1, 0)

	// A command that never ran: the message does not decode.
	msg := Message{PostId: "test:stats", Commands: "not base64!"}
	executor.Execute(context.Background(), &msg, device, logger, nil, nil)
	want("undecodable command failed", 2, 1, 1)

	// A shell that cannot be started.
	missing := newBashExecutor()
	missing.Shell = filepath.Join(t.TempDir(), "no-such-shell")
	run(context.Background(), missing, "exit 0")
	if got := missing.ExecutionStats(); got != (ExecutionStats{Failed: 1}) {
		t.Errorf("missing shell: stats %+v, want failed=1 only", got)
	}
}

// TestBaseExecutor_CancelRequest_KillsTheTreeAndPostsCancelled pins the
// executor's side of a cancel request (sc-132990): the caller cancels the
// command's context with ErrCommandCancelled, the same group kill a timeout
// uses tears down the shell and its child, and the result carries cancelled
// with the output written so far and the truncation signal - not timed_out,
// and not the nothing a service stop leaves behind.
func TestBaseExecutor_CancelRequest_KillsTheTreeAndPostsCancelled(t *testing.T) {
	executor := newBashExecutor()
	logger := hclog.NewNullLogger()
	timeout := 600
	maxOutput := 1024
	device := agent.Device{
		RewstOrgId:            "test-org-unix-cancel",
		CommandTimeoutSeconds: &timeout,
		MaxOutputBytes:        &maxOutput,
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// 2 KiB of stdout against a 1 KiB ceiling, then a child and a hang. The
	// hang is exec'd: a shell left waiting on a foreground sleep can see that
	// sleep die before its own SIGKILL lands (macOS signals the group one
	// process at a time) and print "Killed: 9" to stderr, which the result
	// rightly carries but this test's exact error and byte counts do not
	// expect. The background child is still in the group the cancel kills.
	script := "printf 'y%.0s' $(seq 1 2048); sleep 120 & printf %s $! > '" + pidFile +
		"'; exec sleep 120"
	msg := Message{PostId: "test:unix-cancel", Commands: encodeCommand(script)}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan []byte, 1)
	go func() {
		done <- executor.Execute(ctx, &msg, device, logger, nil, nil)
	}()

	pid := waitForChildPid(t, pidFile)
	if !processExists(pid) {
		t.Fatalf("child process %d was not running before the cancel", pid)
	}
	cancel(ErrCommandCancelled)

	var resultJSON []byte
	select {
	case resultJSON = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Execute did not return; the cancel did not kill the command")
	}

	var r result
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatalf("unmarshal %s: %v", resultJSON, err)
	}
	if !r.Cancelled || r.TimedOut || r.Interrupted {
		t.Errorf("want cancelled only, got %s", resultJSON)
	}
	if r.Error != "command cancelled" {
		t.Errorf("error %q, want %q", r.Error, "command cancelled")
	}
	if r.Output != strings.Repeat("y", 1024) {
		t.Errorf("output %d bytes, want the 1024 kept before the cancel", len(r.Output))
	}
	if !r.Truncated || r.OutputBytesProduced != 2048 || r.OutputBytesKept != 1024 {
		t.Errorf("want the truncation signal 2048/1024, got %s", resultJSON)
	}
	if got := executor.ExecutionStats(); got != (ExecutionStats{Cancelled: 1}) {
		t.Errorf("stats %+v, want cancelled=1 only", got)
	}

	deadline := time.Now().Add(30 * time.Second)
	for processExists(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond) // sleep-ok: poll interval
	}
	if processExists(pid) {
		t.Errorf("child process %d survived the cancel", pid)
	}
}

// A cancel that lands before the shell starts still posts back cancelled, and
// one that lands after the command finished leaves its own result.
func TestBaseExecutor_CancelRequest_BeforeStartAndAfterExit(t *testing.T) {
	executor := newBashExecutor()
	logger := hclog.NewNullLogger()
	device := agent.Device{RewstOrgId: "test-org-unix-cancel-edges"}

	early, cancelEarly := context.WithCancelCause(context.Background())
	cancelEarly(ErrCommandCancelled)
	msg := Message{PostId: "test:early", Commands: encodeCommand("echo never")}
	var r result
	earlyJSON := executor.Execute(early, &msg, device, logger, nil, nil)
	if err := json.Unmarshal(earlyJSON, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Cancelled || r.Output != "" {
		t.Errorf("cancelled before start: %+v", r)
	}

	late, cancelLate := context.WithCancelCause(context.Background())
	msg = Message{PostId: "test:late", Commands: encodeCommand("echo done")}
	resultJSON := executor.Execute(late, &msg, device, logger, nil, nil)
	cancelLate(ErrCommandCancelled)
	r = result{}
	if err := json.Unmarshal(resultJSON, &r); err != nil {
		t.Fatal(err)
	}
	if r.Cancelled || r.Output != "done\n" {
		t.Errorf("finished before the cancel: %s", resultJSON)
	}
	if got := executor.ExecutionStats(); got != (ExecutionStats{Completed: 1, Cancelled: 1}) {
		t.Errorf("stats %+v, want completed=1 cancelled=1", got)
	}
}
