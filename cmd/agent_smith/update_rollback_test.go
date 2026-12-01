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
	guard, err := keepPreviousExecutable(bufferLogger(log), utils.NewFileSystem(), updates, exe)
	if err != nil {
		t.Fatal(err)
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
		filepath.Join(root, "missing"),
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

// The auto-updater's helper keeps the installed binary, installs itself and,
// when the new release never subscribes, reinstalls the one it kept.
func TestRunUpdate_AutoUpdateRollsBackAReleaseThatNeverSubscribes(t *testing.T) {
	f := newAutoUpdateFixture(t)
	runUpdate(f.params)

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
		rec.Reason != "it did not subscribe within 5m0s" {
		t.Errorf("record %+v", rec)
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
	f := newAutoUpdateFixture(t)
	fsys := f.params.FS.(remapFS)
	fsys.self = filepath.Join(t.TempDir(), "rewst_agent_config.linux.bin")
	if err := os.WriteFile(fsys.self, []byte("new release"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.params.FS = fsys
	runUpdate(f.params)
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
