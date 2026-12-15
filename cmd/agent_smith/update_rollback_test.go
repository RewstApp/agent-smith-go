package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

// lockedBuffer is a log sink safe to read while a logger writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func bufferLogger(out *lockedBuffer) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{Output: out, Level: hclog.Debug})
}

// guardFixture is an update guard over real files in a temp directory: the
// installed executable (already the new release), the kept previous one, and
// the update record, with the wait on a fake clock.
type guardFixture struct {
	guard   *updateGuard
	clock   *fakeClock
	log     *lockedBuffer
	updates string
	exe     string
}

func newGuardFixture(t *testing.T) *guardFixture {
	t.Helper()
	root := t.TempDir()
	f := &guardFixture{
		clock:   newFakeClock(),
		log:     &lockedBuffer{},
		updates: filepath.Join(root, "updates"),
		exe:     filepath.Join(root, "program", "agent"),
	}
	if err := os.MkdirAll(f.updates, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(f.exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.exe, []byte("new release"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.guard = &updateGuard{
		logger:     bufferLogger(f.log),
		fs:         utils.NewFileSystem(),
		updatesDir: f.updates,
		exePath:    f.exe,
		from:       "v1.11.0",
		to:         "v1.12.0",
		previous:   []byte("previous release"),
		window:     5 * time.Minute,
		exitWait:   stubExitWait(),
		now:        f.clock.Now,
		sleep:      f.clock.Sleep,
	}
	return f
}

func (f *guardFixture) record(t *testing.T) *agent.LastUpdate {
	t.Helper()
	rec, err := agent.ReadLastUpdate(f.updates)
	if err != nil || rec == nil {
		t.Fatalf("no readable update record: %+v, %v", rec, err)
	}
	return rec
}

func (f *guardFixture) installed(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.exe)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// states answers Status from a script, repeating its last entry.
func states(seq ...service.State) func(context.Context) (service.Status, error) {
	i := 0
	return func(context.Context) (service.Status, error) {
		s := seq[min(i, len(seq)-1)]
		i++
		return service.Status{State: s, Raw: s.String()}, nil
	}
}

func TestKeepPreviousExecutable_KeepsOneCopyAndTheBytes(t *testing.T) {
	root := t.TempDir()
	updates := filepath.Join(root, "updates")
	exe := filepath.Join(root, "agent")
	if err := os.WriteFile(exe, []byte("installed agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	older := filepath.Join(agent.PreviousBinaryDir(updates), "v1.0.0")
	if err := os.MkdirAll(filepath.Dir(older), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(older, []byte("an older copy"), 0o755); err != nil {
		t.Fatal(err)
	}

	log := &lockedBuffer{}
	guard, err := keepPreviousExecutable(
		bufferLogger(log),
		utils.NewFileSystem(),
		updates,
		exe,
		agent.UpdateTriggerAuto,
	)
	if err != nil {
		t.Fatal(err)
	}
	if guard.trigger != agent.UpdateTriggerAuto {
		t.Errorf("trigger %q, want auto", guard.trigger)
	}
	// A text file carries no version stamp: the copy is kept as unknown and
	// the update goes ahead.
	if guard.from != unknownVersion || guard.to != version.Version {
		t.Errorf(
			"versions %q -> %q, want %q -> %q",
			guard.from,
			guard.to,
			unknownVersion,
			version.Version,
		)
	}
	if string(guard.previous) != "installed agent" {
		t.Errorf("the guard holds %q, want the installed executable", guard.previous)
	}
	entries, err := os.ReadDir(agent.PreviousBinaryDir(updates))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != unknownVersion {
		t.Fatalf("previous/ holds %v, want only the copy just kept", entries)
	}
	kept, err := os.ReadFile(filepath.Join(agent.PreviousBinaryDir(updates), unknownVersion))
	if err != nil || string(kept) != "installed agent" {
		t.Errorf("kept copy %q, %v", kept, err)
	}
	if guard.window != agent.DefaultUpdateVerifyTimeout {
		t.Errorf("window %s, want the default %s", guard.window, agent.DefaultUpdateVerifyTimeout)
	}
	if !strings.Contains(log.String(), "Could not read the installed agent's version") {
		t.Errorf("the unknown version was not reported:\n%s", log.String())
	}
}

func TestKeepPreviousExecutable_FailsWhenTheExecutableCannotBeRead(t *testing.T) {
	root := t.TempDir()
	_, err := keepPreviousExecutable(
		hclog.NewNullLogger(), utils.NewFileSystem(), filepath.Join(root, "updates"),
		filepath.Join(root, "missing"), agent.UpdateTriggerAuto,
	)
	if err == nil {
		t.Fatal("a missing executable was kept")
	}
}

func TestPreviousBinaryName_KeepsATagAndNothingElse(t *testing.T) {
	cases := map[string]string{
		"v1.12.0":        "v1.12.0",
		"v1.12.0-beta.1": "v1.12.0-beta.1",
		"v0.0.0-it":      "v0.0.0-it",
		"../../etc":      ".._.._etc",
		"":               unknownVersion,
		"..":             unknownVersion,
		`a\b:c`:          "a_b_c",
	}
	for in, want := range cases {
		if got := previousBinaryName(in); got != want {
			t.Errorf("previousBinaryName(%q) = %q, want %q", in, got, want)
		}
	}
}

// The service confirming the pending update is what ends the wait.
func TestUpdateGuard_VerifyEndsWhenTheServiceConfirms(t *testing.T) {
	f := newGuardFixture(t)
	if err := f.guard.markPending(); err != nil {
		t.Fatal(err)
	}
	if rec := f.record(t); rec.Outcome != agent.UpdatePending || rec.From != "v1.11.0" ||
		rec.To != "v1.12.0" {
		t.Fatalf("pending record %+v", rec)
	}
	calls := 0
	svc := &mockService{statusFunc: func(context.Context) (service.Status, error) {
		calls++
		if calls == 3 {
			rec := *f.record(t)
			rec.Outcome = agent.UpdateSucceeded
			if err := agent.WriteLastUpdate(utils.NewFileSystem(), f.updates, rec); err != nil {
				t.Error(err)
			}
		}
		return service.Status{State: service.StateRunning, Raw: "running"}, nil
	}}

	ok, reason := f.guard.verify(svc)
	if !ok {
		t.Fatalf("verify failed: %s", reason)
	}
	// Confirmed during the third service query, read on the pass after it.
	if f.clock.slept != 3*updateVerifyPollInterval {
		t.Errorf("waited %s, want three polls", f.clock.slept)
	}
	if !strings.Contains(f.log.String(), "Update verified: the updated agent subscribed") {
		t.Errorf("the verification was not logged:\n%s", f.log.String())
	}
}

func TestUpdateGuard_VerifyGivesUp(t *testing.T) {
	cases := []struct {
		name    string
		states  []service.State
		confirm string // a confirmation for this version is written up front
		want    string
		maxWait time.Duration
	}{
		{
			name:    "never subscribes",
			states:  []service.State{service.StatePending, service.StateRunning},
			want:    "it did not subscribe within 5m0s",
			maxWait: 5*time.Minute + updateVerifyPollInterval,
		},
		{
			name:    "a confirmation by another version is not this one's",
			states:  []service.State{service.StateRunning},
			confirm: "v1.11.0",
			want:    "it did not subscribe within 5m0s",
			maxWait: 5*time.Minute + updateVerifyPollInterval,
		},
		{
			name: "keeps stopping",
			states: []service.State{
				service.StateRunning, service.StateStopped,
				service.StateRunning, service.StatePending,
				service.StateRunning, service.StateStopped,
			},
			want:    "it stopped 3 times",
			maxWait: 10 * time.Second,
		},
		{
			name:    "stays stopped",
			states:  []service.State{service.StateRunning, service.StateStopped},
			want:    "it stayed stopped for 30s",
			maxWait: 40 * time.Second,
		},
		{
			name:    "never seen running and stopped throughout",
			states:  []service.State{service.StateStopped},
			want:    "it stayed stopped for 30s",
			maxWait: 40 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGuardFixture(t)
			if err := f.guard.markPending(); err != nil {
				t.Fatal(err)
			}
			if tc.confirm != "" {
				rec := *f.record(t)
				rec.To, rec.Outcome = tc.confirm, agent.UpdateSucceeded
				if err := agent.WriteLastUpdate(utils.NewFileSystem(), f.updates, rec); err != nil {
					t.Fatal(err)
				}
			}
			ok, reason := f.guard.verify(&mockService{statusFunc: states(tc.states...)})
			if ok {
				t.Fatal("verify succeeded")
			}
			if reason != tc.want {
				t.Errorf("reason %q, want %q", reason, tc.want)
			}
			if f.clock.slept > tc.maxWait {
				t.Errorf("waited %s, want at most %s", f.clock.slept, tc.maxWait)
			}
		})
	}
}

// A status query that fails neither counts as a stop nor ends the wait early.
func TestUpdateGuard_VerifyIgnoresAFailingStatusQuery(t *testing.T) {
	f := newGuardFixture(t)
	f.guard.window = 10 * time.Second
	svc := &mockService{statusErr: errors.New("systemctl show: D-Bus timeout")}
	ok, reason := f.guard.verify(svc)
	if ok || reason != "it did not subscribe within 10s" {
		t.Fatalf("verify = %t, %q; want the window's end", ok, reason)
	}
}

func TestUpdateGuard_RollbackReinstallsThePreviousRelease(t *testing.T) {
	f := newGuardFixture(t)
	svc := &mockService{isActive: true}
	f.guard.rollback(svc, "it stopped 3 times")

	if got := f.installed(t); got != "previous release" {
		t.Fatalf("installed %q, want the previous release", got)
	}
	if !svc.stopCalled || !svc.startCalled {
		t.Errorf("stop called %t, start called %t; want both", svc.stopCalled, svc.startCalled)
	}
	rec := f.record(t)
	if rec.Outcome != agent.UpdateRolledBack || rec.From != "v1.11.0" || rec.To != "v1.12.0" ||
		rec.Reason != "it stopped 3 times" || rec.At.IsZero() {
		t.Errorf("record %+v", rec)
	}
	out := f.log.String()
	if n := strings.Count(out, "[ERROR]"); n != 1 {
		t.Errorf("%d Error lines, want exactly one:\n%s", n, out)
	}
	for _, want := range []string{
		"Update rolled back: the updated agent failed verification and the previous version was reinstalled",
		"from=v1.11.0", "to=v1.12.0", `reason="it stopped 3 times"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
}

// A stop that fails because the service is already stopped is not a failed
// rollback: whether the process is gone is what decides.
func TestUpdateGuard_RollbackToleratesAFailedStopOfAStoppedService(t *testing.T) {
	f := newGuardFixture(t)
	svc := &mockService{stopErr: errors.New("service not active")}
	f.guard.rollback(svc, "it stayed stopped for 30s")
	if got := f.installed(t); got != "previous release" {
		t.Fatalf("installed %q, want the previous release", got)
	}
	if rec := f.record(t); rec.Outcome != agent.UpdateRolledBack {
		t.Errorf("outcome %s, want rolled_back", rec.Outcome)
	}
}

// failWriteFS fails writes under one path prefix and passes the rest to the
// real filesystem.
type failWriteFS struct {
	utils.FileSystem
	prefix string
}

func (f failWriteFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	if strings.HasPrefix(name, f.prefix) {
		return errors.New("disk full")
	}
	return f.FileSystem.WriteFile(name, data, perm)
}

func TestUpdateGuard_RollbackFailures(t *testing.T) {
	t.Run("the previous release cannot be written back", func(t *testing.T) {
		f := newGuardFixture(t)
		f.guard.fs = failWriteFS{FileSystem: utils.NewFileSystem(), prefix: f.exe}
		svc := &mockService{}
		f.guard.rollback(svc, "it stopped 3 times")
		if got := f.installed(t); got != "new release" {
			t.Errorf("installed %q, want the new release left in place", got)
		}
		if !svc.startCalled {
			t.Error("the new release was not started again; the endpoint is left with no agent")
		}
		rec := f.record(t)
		if rec.Outcome != agent.UpdateRollbackFailed ||
			!strings.Contains(rec.Reason, "the previous version could not be written back") {
			t.Errorf("record %+v", rec)
		}
		if !strings.Contains(f.log.String(), "Update rollback failed") {
			t.Errorf("the failure was not logged:\n%s", f.log.String())
		}
	})
	t.Run("the previous release does not start", func(t *testing.T) {
		f := newGuardFixture(t)
		svc := &mockService{startErr: errors.New("start refused")}
		f.guard.rollback(svc, "it stopped 3 times")
		if got := f.installed(t); got != "previous release" {
			t.Errorf("installed %q, want the previous release", got)
		}
		rec := f.record(t)
		if rec.Outcome != agent.UpdateRollbackFailed ||
			!strings.Contains(rec.Reason, "reinstalled but did not start: start refused") {
			t.Errorf("record %+v", rec)
		}
	})
	t.Run("the updated agent does not exit", func(t *testing.T) {
		f := newGuardFixture(t)
		f.guard.exitWait = f.clock.options(time.Minute, time.Second)
		svc := &mockService{isActive: true, stopErr: errors.New("stop timed out")}
		f.guard.rollback(svc, "it stopped 3 times")
		if got := f.installed(t); got != "new release" {
			t.Errorf("installed %q, want nothing written over a running agent", got)
		}
		if rec := f.record(t); rec.Outcome != agent.UpdateRollbackFailed ||
			!strings.Contains(rec.Reason, "the updated agent did not exit") {
			t.Errorf("record %+v", rec)
		}
	})
}

// remapFS runs the update against a temp directory: it moves the org's real
// data and program directories under root and reports self as the running
// executable, so runUpdate can be driven end to end as the auto-updater's
// helper without touching the system paths.
type remapFS struct {
	utils.FileSystem
	self  string
	pairs [][2]string
}

func (r remapFS) m(p string) string {
	for _, pair := range r.pairs {
		if strings.HasPrefix(p, pair[0]) {
			return pair[1] + strings.TrimPrefix(p, pair[0])
		}
	}
	return p
}

func (r remapFS) Executable() (string, error)          { return r.self, nil }
func (r remapFS) ReadFile(name string) ([]byte, error) { return r.FileSystem.ReadFile(r.m(name)) }
func (r remapFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	return r.FileSystem.WriteFile(r.m(name), data, perm)
}
func (r remapFS) MkdirAll(path string) error  { return r.FileSystem.MkdirAll(r.m(path)) }
func (r remapFS) RemoveAll(path string) error { return r.FileSystem.RemoveAll(r.m(path)) }
func (r remapFS) Rename(oldPath, newPath string) error {
	return r.FileSystem.Rename(r.m(oldPath), r.m(newPath))
}
func (r remapFS) Remove(name string) error { return r.FileSystem.Remove(r.m(name)) }
func (r remapFS) Sync(name string) error   { return r.FileSystem.Sync(r.m(name)) }
func (r remapFS) ExecutableInUse(name string) (bool, error) {
	return r.FileSystem.ExecutableInUse(r.m(name))
}

func (r remapFS) EnsureSecureDir(path string) error {
	return r.FileSystem.EnsureSecureDir(r.m(path))
}

func (r remapFS) EnsureSecureFile(path string) error {
	return r.FileSystem.EnsureSecureFile(r.m(path))
}

// autoUpdateFixture is an installation in a temp directory with the helper
// running from the updates directory under a downloaded installer's name.
type autoUpdateFixture struct {
	params  *updateContext
	svc     *mockService
	log     *lockedBuffer
	exe     string
	config  string
	updates string
	clock   *fakeClock
}

func newAutoUpdateFixture(t *testing.T) *autoUpdateFixture {
	t.Helper()
	const org = "test-org"
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	programDir := filepath.Join(root, "program")
	updates := filepath.Join(root, "updates")
	for _, d := range []string{dataDir, programDir, updates} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	realExe := agent.GetAgentExecutablePath(org)
	realConfig := agent.GetConfigFilePath(org)
	fsys := remapFS{
		FileSystem: utils.NewFileSystem(),
		self:       filepath.Join(updates, "installer-42.bin"),
		pairs: [][2]string{
			{filepath.Dir(realExe), programDir},
			{filepath.Dir(realConfig), dataDir},
		},
	}
	exe := fsys.m(realExe)
	for path, content := range map[string][]byte{
		exe:                validDeviceJSON(org), // replaced below
		fsys.m(realConfig): validDeviceJSON(org),
		fsys.self:          []byte("new release"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(exe, []byte("previous release"), 0o755); err != nil {
		t.Fatal(err)
	}

	f := &autoUpdateFixture{
		// Running throughout, as a release that starts but never subscribes
		// is; tests that need it to subscribe replace statusFunc.
		svc:     &mockService{isActive: true, statusFunc: states(service.StateRunning)},
		log:     &lockedBuffer{},
		exe:     exe,
		config:  fsys.m(realConfig),
		updates: updates,
		clock:   newFakeClock(),
	}
	f.params = newBaseUpdateParams()
	f.params.OrgId = org
	f.params.FS = fsys
	f.params.ServiceManager = &mockServiceManager{openService: f.svc}
	f.params.updatesDir = updates
	f.params.guardHook = func(g *updateGuard) {
		g.logger = bufferLogger(f.log)
		g.now = f.clock.Now
		g.sleep = f.clock.Sleep
	}
	return f
}

func (f *autoUpdateFixture) installed(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(f.exe)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f *autoUpdateFixture) configBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newManualUpdateFixture is the same installation with --update run by hand:
// the helper is a release downloaded somewhere outside the updates directory,
// as an operator or an RMM script runs it.
func newManualUpdateFixture(t *testing.T) *autoUpdateFixture {
	t.Helper()
	f := newAutoUpdateFixture(t)
	fsys := f.params.FS.(remapFS)
	fsys.self = filepath.Join(t.TempDir(), "rewst_agent_config.linux.bin")
	if err := os.WriteFile(fsys.self, []byte("new release"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.params.FS = fsys
	return f
}

// confirmPending makes the fixture's service subscribe: each status query
// confirms a pending record, as the new release does once it subscribes.
func (f *autoUpdateFixture) confirmPending(t *testing.T) {
	f.svc.statusFunc = func(context.Context) (service.Status, error) {
		rec, err := agent.ReadLastUpdate(f.updates)
		if err == nil && rec != nil && rec.Outcome == agent.UpdatePending {
			rec.Outcome = agent.UpdateSucceeded
			if err := agent.WriteLastUpdate(utils.NewFileSystem(), f.updates, *rec); err != nil {
				t.Error(err)
			}
		}
		return service.Status{State: service.StateRunning, Raw: "running"}, nil
	}
}

// The auto-updater's helper keeps the installed binary, installs itself and,
// when the new release never subscribes, reinstalls the one it kept.
func TestRunUpdate_AutoUpdateRollsBackAReleaseThatNeverSubscribes(t *testing.T) {
	f := newAutoUpdateFixture(t)
	f.params.LoggingLevel = string(utils.Debug)
	before := f.configBytes(t)
	if result := runUpdate(f.params); result != updateRolledBack {
		t.Errorf("result %d, want updateRolledBack", result)
	}

	if got := f.installed(t); got != "previous release" {
		t.Fatalf("installed %q, want the previous release reinstalled", got)
	}
	kept, err := os.ReadFile(filepath.Join(agent.PreviousBinaryDir(f.updates), unknownVersion))
	if err != nil || string(kept) != "previous release" {
		t.Errorf("kept copy %q, %v", kept, err)
	}
	rec, err := agent.ReadLastUpdate(f.updates)
	if err != nil || rec == nil {
		t.Fatalf("no record: %v", err)
	}
	if rec.Outcome != agent.UpdateRolledBack || rec.To != version.Version ||
		rec.Reason != "it did not subscribe within 5m0s" || rec.Trigger != agent.UpdateTriggerAuto {
		t.Errorf("record %+v", rec)
	}
	// The run saved --logging-level debug into config.json; the rollback puts
	// the file back byte for byte (sc-141247).
	if got := f.configBytes(t); !bytes.Equal(got, before) {
		t.Errorf("config.json after the rollback:\n%s\nwant it as before:\n%s", got, before)
	}
	if !f.svc.startCalled {
		t.Error("the service was not started")
	}
	if !strings.Contains(f.log.String(), "Update rolled back") {
		t.Errorf("the rollback was not logged:\n%s", f.log.String())
	}
}

// The window is the device's update_verify_seconds.
func TestRunUpdate_AutoUpdateWaitsTheConfiguredWindow(t *testing.T) {
	f := newAutoUpdateFixture(t)
	f.params.Tuning.UpdateVerifySeconds = 20
	runUpdate(f.params)
	rec, _ := agent.ReadLastUpdate(f.updates)
	if rec == nil || rec.Reason != "it did not subscribe within 20s" {
		t.Fatalf("record %+v, want the 20 s window", rec)
	}
}

// A release that subscribes stays installed and its confirmation stands.
func TestRunUpdate_AutoUpdateKeepsAReleaseThatSubscribes(t *testing.T) {
	f := newAutoUpdateFixture(t)
	f.svc.statusFunc = func(context.Context) (service.Status, error) {
		rec, err := agent.ReadLastUpdate(f.updates)
		if err == nil && rec != nil && rec.Outcome == agent.UpdatePending {
			rec.Outcome = agent.UpdateSucceeded
			if err := agent.WriteLastUpdate(utils.NewFileSystem(), f.updates, *rec); err != nil {
				t.Error(err)
			}
		}
		return service.Status{State: service.StateRunning, Raw: "running"}, nil
	}
	runUpdate(f.params)

	if got := f.installed(t); got != "new release" {
		t.Fatalf("installed %q, want the new release", got)
	}
	rec, _ := agent.ReadLastUpdate(f.updates)
	if rec == nil || rec.Outcome != agent.UpdateSucceeded {
		t.Errorf("record %+v, want updated", rec)
	}
}

// A new release that does not even start is rolled back at once.
func TestRunUpdate_AutoUpdateRollsBackWhenTheStartFails(t *testing.T) {
	f := newAutoUpdateFixture(t)
	f.svc.startErr = errors.New("exec format error")
	runUpdate(f.params)
	if got := f.installed(t); got != "previous release" {
		t.Fatalf("installed %q, want the previous release", got)
	}
	rec, _ := agent.ReadLastUpdate(f.updates)
	// The previous release's start fails too in this fixture, so the record
	// says the rollback could not complete - with the first reason kept.
	if rec == nil || rec.Outcome != agent.UpdateRollbackFailed ||
		!strings.HasPrefix(rec.Reason, "it did not start: exec format error") {
		t.Errorf("record %+v", rec)
	}
}

// A copy that cannot be kept aborts the update before the service is stopped.
func TestRunUpdate_AutoUpdateAbortsWhenThePreviousCannotBeKept(t *testing.T) {
	f := newAutoUpdateFixture(t)
	fsys := f.params.FS.(remapFS)
	f.params.FS = failingKeepFS{remapFS: fsys, prefix: agent.PreviousBinaryDir(f.updates)}
	runUpdate(f.params)
	if f.svc.stopCalled {
		t.Error("the service was stopped although the update was aborted")
	}
	if got := f.installed(t); got != "previous release" {
		t.Errorf("installed %q, want the installation untouched", got)
	}
	if rec, _ := agent.ReadLastUpdate(f.updates); rec != nil {
		t.Errorf("an aborted update left a record: %+v", rec)
	}
}

// failingKeepFS fails writes under prefix.
type failingKeepFS struct {
	remapFS
	prefix string
}

func (f failingKeepFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	if strings.HasPrefix(f.m(name), f.prefix) {
		return errors.New("disk full")
	}
	return f.remapFS.WriteFile(name, data, perm)
}

// An update run by hand is not verified: nothing is kept and no record is
// written, whatever the service does afterwards.
func TestRunUpdate_ManualUpdateIsNotVerified(t *testing.T) {
	f := newManualUpdateFixture(t)
	if result := runUpdate(f.params); result != updateInstalled {
		t.Errorf("result %d, want updateInstalled", result)
	}
	if got := f.installed(t); got != "new release" {
		t.Fatalf("installed %q, want the new release", got)
	}
	if _, err := os.Stat(agent.PreviousBinaryDir(f.updates)); !os.IsNotExist(err) {
		t.Errorf("a manual update kept a previous copy: %v", err)
	}
	if rec, _ := agent.ReadLastUpdate(f.updates); rec != nil {
		t.Errorf("a manual update left a record: %+v", rec)
	}
}

// The record the helper writes is the JSON the service and the updater read.
func TestUpdateGuard_RecordIsTheDocumentedJSON(t *testing.T) {
	f := newGuardFixture(t)
	if err := f.guard.markPending(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(agent.LastUpdatePath(f.updates))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["from"] != "v1.11.0" || doc["to"] != "v1.12.0" || doc["outcome"] != "pending" {
		t.Errorf("record %s", raw)
	}
	if _, ok := doc["reason"]; ok {
		t.Errorf("a pending record carries a reason: %s", raw)
	}
}

// --update --verify-update run by hand verifies like the auto-updater's
// helper: when the new release never subscribes it reinstalls the previous
// binary and config.json and reports the rollback (sc-141247).
func TestRunUpdate_ManualVerifyUpdateRollsBackTheBinaryAndConfig(t *testing.T) {
	f := newManualUpdateFixture(t)
	f.params.VerifyUpdate = true
	f.params.LoggingLevel = string(utils.Debug)
	f.params.Tuning.UpdateVerifySeconds = 20
	before := f.configBytes(t)

	var result updateResult
	out := captureStdout(t, func() { result = runUpdate(f.params) })

	if result != updateRolledBack || result.exitCode() != exitUpdateRolledBack {
		t.Fatalf("result %d (exit %d), want rolled back (exit %d)",
			result, result.exitCode(), exitUpdateRolledBack)
	}
	if got := f.installed(t); got != "previous release" {
		t.Errorf("installed %q, want the previous release", got)
	}
	if got := f.configBytes(t); !bytes.Equal(got, before) {
		t.Errorf("config.json after the rollback:\n%s\nwant it as before:\n%s", got, before)
	}
	rec, err := agent.ReadLastUpdate(f.updates)
	if err != nil || rec == nil {
		t.Fatalf("no record: %v", err)
	}
	if rec.Outcome != agent.UpdateRolledBack || rec.Trigger != agent.UpdateTriggerManual ||
		rec.To != version.Version || rec.Reason != "it did not subscribe within 20s" {
		t.Errorf("record %+v", rec)
	}
	kept, err := os.ReadFile(filepath.Join(agent.PreviousBinaryDir(f.updates), unknownVersion))
	if err != nil || string(kept) != "previous release" {
		t.Errorf("kept copy %q, %v", kept, err)
	}
	// The opening lines say how long to allow the command: the window plus
	// updateVerifyRunMargin.
	for _, want := range []string{
		"Verifying this update", "window=20s", "timeout_to_allow=5m20s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the run's output lacks %q:\n%s", want, out)
		}
	}
}

// A verified manual update that subscribes exits 0 and keeps what it saved.
func TestRunUpdate_ManualVerifyUpdateKeepsAReleaseThatSubscribes(t *testing.T) {
	f := newManualUpdateFixture(t)
	f.params.VerifyUpdate = true
	f.params.LoggingLevel = string(utils.Debug)
	f.confirmPending(t)

	var result updateResult
	captureStdout(t, func() { result = runUpdate(f.params) })

	if result != updateInstalled || result.exitCode() != 0 {
		t.Fatalf("result %d (exit %d), want installed (exit 0)", result, result.exitCode())
	}
	if got := f.installed(t); got != "new release" {
		t.Errorf("installed %q, want the new release", got)
	}
	var saved agent.Device
	if err := json.Unmarshal(f.configBytes(t), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.LoggingLevel != utils.Debug {
		t.Errorf("saved logging level %q, want the run's debug", saved.LoggingLevel)
	}
	rec, _ := agent.ReadLastUpdate(f.updates)
	if rec == nil || rec.Outcome != agent.UpdateSucceeded ||
		rec.Trigger != agent.UpdateTriggerManual {
		t.Errorf("record %+v, want updated by a manual run", rec)
	}
}

// A verified run whose binary cannot be written puts config.json back, so
// "not applied" means the installation is exactly as it was.
func TestRunUpdate_VerifiedRunPutsTheConfigBackWhenTheBinaryCannotBeWritten(t *testing.T) {
	f := newManualUpdateFixture(t)
	f.params.VerifyUpdate = true
	f.params.LoggingLevel = string(utils.Debug)
	f.params.FS = failingKeepFS{remapFS: f.params.FS.(remapFS), prefix: f.exe}
	before := f.configBytes(t)

	var result updateResult
	captureStdout(t, func() { result = runUpdate(f.params) })

	if result != updateNotApplied || result.exitCode() != exitUpdateNotApplied {
		t.Fatalf("result %d (exit %d), want not applied (exit %d)",
			result, result.exitCode(), exitUpdateNotApplied)
	}
	if got := f.installed(t); got != "previous release" {
		t.Errorf("installed %q, want the previous release untouched", got)
	}
	if got := f.configBytes(t); !bytes.Equal(got, before) {
		t.Errorf("config.json:\n%s\nwant it as before:\n%s", got, before)
	}
	if !f.svc.startCalled {
		t.Error("the previous agent was not started again")
	}
	if rec, _ := agent.ReadLastUpdate(f.updates); rec != nil {
		t.Errorf("an update that never started left a record: %+v", rec)
	}
}

// A manual run asked to verify cannot go ahead unverified when the pending
// record cannot be written: it puts the previous version back.
func TestRunUpdate_ManualVerifyUpdateRollsBackWhenItCannotRecordThePendingUpdate(t *testing.T) {
	f := newManualUpdateFixture(t)
	f.params.VerifyUpdate = true
	f.params.LoggingLevel = string(utils.Debug)
	f.params.FS = failingKeepFS{
		remapFS: f.params.FS.(remapFS),
		prefix:  agent.LastUpdatePath(f.updates),
	}
	f.confirmPending(t)
	before := f.configBytes(t)

	var result updateResult
	captureStdout(t, func() { result = runUpdate(f.params) })

	if result != updateRolledBack {
		t.Fatalf("result %d, want rolled back", result)
	}
	if got := f.installed(t); got != "previous release" {
		t.Errorf("installed %q, want the previous release", got)
	}
	if got := f.configBytes(t); !bytes.Equal(got, before) {
		t.Errorf("config.json:\n%s\nwant it as before:\n%s", got, before)
	}
	if !strings.Contains(f.log.String(), "the update could not be recorded for verification") {
		t.Errorf("the rollback does not say why:\n%s", f.log.String())
	}
}

// A verified run that cannot re-register the service for --service-username
// reinstalls the previous version instead of starting the new one unverified.
func TestRunUpdate_ManualVerifyUpdateRollsBackWhenReRegistrationFails(t *testing.T) {
	f := newManualUpdateFixture(t)
	f.params.VerifyUpdate = true
	f.params.ServiceUsername = "svc-agent"
	f.svc.deleteErr = errors.New("access denied")
	before := f.configBytes(t)

	var result updateResult
	captureStdout(t, func() { result = runUpdate(f.params) })

	if result != updateRolledBack {
		t.Fatalf("result %d, want rolled back", result)
	}
	if got := f.installed(t); got != "previous release" {
		t.Errorf("installed %q, want the previous release", got)
	}
	if got := f.configBytes(t); !bytes.Equal(got, before) {
		t.Errorf("config.json:\n%s\nwant it as before:\n%s", got, before)
	}
	rec, _ := agent.ReadLastUpdate(f.updates)
	if rec == nil || rec.Outcome != agent.UpdateRolledBack ||
		!strings.HasPrefix(rec.Reason, "the service could not be re-registered: access denied") {
		t.Errorf("record %+v", rec)
	}
}

// The rollback writes config.json back before the binary, so a binary that
// cannot be written back still leaves the configuration restored.
func TestUpdateGuard_RollbackPutsTheConfigBackFirst(t *testing.T) {
	setup := func(t *testing.T) (*guardFixture, string) {
		f := newGuardFixture(t)
		config := filepath.Join(filepath.Dir(f.exe), "config.json")
		if err := os.WriteFile(config, []byte(`{"logging_level":"debug"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		f.guard.keepConfig(config, []byte(`{"logging_level":"info"}`))
		return f, config
	}
	read := func(t *testing.T, path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("both are put back", func(t *testing.T) {
		f, config := setup(t)
		if result := f.guard.rollback(
			&mockService{},
			"it stopped 3 times",
		); result != updateRolledBack {
			t.Errorf("result %d, want rolled back", result)
		}
		if got := read(t, config); got != `{"logging_level":"info"}` {
			t.Errorf("config.json %q, want the previous one", got)
		}
		if got := f.installed(t); got != "previous release" {
			t.Errorf("installed %q, want the previous release", got)
		}
	})
	t.Run("the binary cannot be written back", func(t *testing.T) {
		f, config := setup(t)
		f.guard.fs = failWriteFS{FileSystem: utils.NewFileSystem(), prefix: f.exe}
		svc := &mockService{}
		if result := f.guard.rollback(svc, "it stopped 3 times"); result != updateRollbackFailed {
			t.Errorf("result %d, want rollback failed", result)
		}
		if got := read(t, config); got != `{"logging_level":"info"}` {
			t.Errorf("config.json %q, want the previous one written first", got)
		}
		if rec := f.record(t); !strings.Contains(rec.Reason, "(the previous configuration was)") {
			t.Errorf("record %+v", rec)
		}
		if !svc.startCalled {
			t.Error("the updated agent was not started again")
		}
	})
	t.Run("the configuration cannot be written back", func(t *testing.T) {
		f, config := setup(t)
		f.guard.fs = failWriteFS{FileSystem: utils.NewFileSystem(), prefix: config}
		svc := &mockService{}
		if result := f.guard.rollback(svc, "it stopped 3 times"); result != updateRollbackFailed {
			t.Errorf("result %d, want rollback failed", result)
		}
		if got := f.installed(t); got != "new release" {
			t.Errorf("installed %q, want the new release left with its configuration", got)
		}
		rec := f.record(t)
		if rec.Outcome != agent.UpdateRollbackFailed ||
			!strings.Contains(rec.Reason, "the previous configuration could not be written back") {
			t.Errorf("record %+v", rec)
		}
		if !svc.startCalled {
			t.Error("the updated agent was not started again")
		}
	})
}

// Every outcome of a verified run has its own exit status, and 2 - the Go
// runtime's status for a panic - is none of them.
func TestUpdateResult_ExitCodes(t *testing.T) {
	want := map[updateResult]int{
		updateInstalled:      0,
		updateNotApplied:     1,
		updateRolledBack:     3,
		updateRollbackFailed: 4,
		updateStartFailed:    4,
	}
	for result, code := range want {
		if got := result.exitCode(); got != code {
			t.Errorf("result %d exits %d, want %d", result, got, code)
		}
	}
}

// --verify-update belongs to update mode: it is parsed there, off by
// default, and every other mode refuses it.
func TestVerifyUpdateFlag(t *testing.T) {
	const org = "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	ctx, err := newUpdateContext(
		[]string{"--org-id", org, "--update", "--verify-update"}, nil, nil, nil, nil,
	)
	if err != nil || !ctx.VerifyUpdate {
		t.Fatalf("--verify-update: %+v, %v", ctx, err)
	}
	ctx, err = newUpdateContext([]string{"--org-id", org, "--update"}, nil, nil, nil, nil)
	if err != nil || ctx.VerifyUpdate {
		t.Fatalf(
			"without the flag: VerifyUpdate %t, %v; want off",
			ctx != nil && ctx.VerifyUpdate,
			err,
		)
	}

	refused := map[string]error{}
	_, refused["config"] = newConfigContext([]string{
		"--org-id", org, "--config-url", "https://example.com/config", "--config-secret", "s",
		"--verify-update",
	}, nil, nil, nil, nil)
	_, refused["uninstall"] = newUninstallContext(
		[]string{"--org-id", org, "--uninstall", "--verify-update"}, nil, nil,
	)
	_, refused["service"] = newServiceContext([]string{
		"--org-id", org, "--config-file", "config.json", "--log-file", "agent.log",
		"--verify-update",
	}, nil, nil, nil)
	_, refused["diagnostic"] = newDiagnosticContext(
		[]string{"--diagnostic", "--verify-update"},
		&mockSystemInfoProvider{}, &mockDomainInfoProvider{}, &mockServiceManager{},
		&mockFileSystem{},
	)
	for mode, err := range refused {
		if err == nil || !strings.Contains(err.Error(), "verify-update") {
			t.Errorf("%s mode: %v, want --verify-update refused", mode, err)
		}
	}
}
