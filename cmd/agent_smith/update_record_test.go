package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

func writeRecord(t *testing.T, dir string, rec agent.LastUpdate) {
	t.Helper()
	if err := agent.WriteLastUpdate(utils.NewFileSystem(), dir, rec); err != nil {
		t.Fatal(err)
	}
}

func TestLoadLastUpdate_NoRecordReportsNothing(t *testing.T) {
	svc := &serviceContext{}
	svc.loadLastUpdate(t.TempDir(), hclog.NewNullLogger())
	if h := svc.lastUpdateHealth(); h != nil {
		t.Errorf("health %+v, want none before any auto-update", h)
	}
	svc.confirmUpdate(hclog.NewNullLogger())
}

// The release a pending update waits on confirms it on its first subscribe,
// once; the health object reports it from then on.
func TestConfirmUpdate_ConfirmsAPendingUpdateToThisReleaseOnce(t *testing.T) {
	dir := t.TempDir()
	pendingAt := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	writeRecord(t, dir, agent.LastUpdate{
		From: "v1.11.0", To: version.Version, At: pendingAt, Outcome: agent.UpdatePending,
		Trigger: agent.UpdateTriggerManual,
	})
	log := &lockedBuffer{}
	logger := bufferLogger(log)
	svc := &serviceContext{}
	svc.loadLastUpdate(dir, logger)
	if h := svc.lastUpdateHealth(); h == nil || h.Outcome != "pending" {
		t.Fatalf("before the subscribe: %+v, want pending", h)
	}

	svc.confirmUpdate(logger)
	rec, err := agent.ReadLastUpdate(dir)
	if err != nil || rec == nil || rec.Outcome != agent.UpdateSucceeded || rec.From != "v1.11.0" ||
		!rec.At.After(pendingAt) || rec.Trigger != agent.UpdateTriggerManual {
		t.Fatalf("record %+v, %v; want updated, confirmed now, the trigger kept", rec, err)
	}
	h := svc.lastUpdateHealth()
	if h == nil || h.Outcome != "updated" || h.From != "v1.11.0" || h.To != version.Version ||
		h.At == "" || h.Trigger != "manual" {
		t.Errorf("health %+v", h)
	}

	// A later subscribe (a reconnect) writes nothing again.
	if err := os.Remove(agent.LastUpdatePath(dir)); err != nil {
		t.Fatal(err)
	}
	svc.confirmUpdate(logger)
	if rec, _ := agent.ReadLastUpdate(dir); rec != nil {
		t.Errorf("a second subscribe wrote the record again: %+v", rec)
	}
	if n := strings.Count(log.String(), "Auto-update confirmed"); n != 1 {
		t.Errorf("confirmed %d times, want once:\n%s", n, log.String())
	}
}

// A record the helper left for another release - a rollback, or an update
// still pending for the release that was rolled back from - is reported,
// never confirmed by this one.
func TestConfirmUpdate_LeavesOtherReleasesRecordsAlone(t *testing.T) {
	for _, rec := range []agent.LastUpdate{
		{From: version.Version, To: "v99.0.0", Outcome: agent.UpdatePending},
		{From: version.Version, To: "v99.0.0", Outcome: agent.UpdateRolledBack, Reason: "it stopped 3 times"},
		{From: "v1.10.0", To: version.Version, Outcome: agent.UpdateSucceeded},
	} {
		dir := t.TempDir()
		writeRecord(t, dir, rec)
		svc := &serviceContext{}
		svc.loadLastUpdate(dir, hclog.NewNullLogger())
		svc.confirmUpdate(hclog.NewNullLogger())
		got, _ := agent.ReadLastUpdate(dir)
		if got == nil || got.Outcome != rec.Outcome {
			t.Errorf("record %+v changed to %+v", rec, got)
		}
		if h := svc.lastUpdateHealth(); h == nil || h.Outcome != string(rec.Outcome) ||
			h.Reason != rec.Reason {
			t.Errorf("health %+v for record %+v", h, rec)
		}
	}
}

// A confirmation that cannot be written is tried again at the next
// subscribe, and said loudly: without it the helper rolls the release back.
func TestConfirmUpdate_AFailedWriteIsRetried(t *testing.T) {
	dir := t.TempDir()
	writeRecord(
		t,
		dir,
		agent.LastUpdate{From: "v1.11.0", To: version.Version, Outcome: agent.UpdatePending},
	)
	log := &lockedBuffer{}
	logger := bufferLogger(log)
	svc := &serviceContext{}
	svc.loadLastUpdate(dir, logger)
	svc.lastUpdateDir = filepath.Join(dir, "missing")

	svc.confirmUpdate(logger)
	if !strings.Contains(log.String(), "Failed to confirm the auto-update") {
		t.Fatalf("the failed confirmation was not reported:\n%s", log.String())
	}
	if h := svc.lastUpdateHealth(); h.Outcome != "pending" {
		t.Errorf("health %+v after a failed confirmation, want still pending", h)
	}

	svc.lastUpdateDir = dir
	svc.confirmUpdate(logger)
	if rec, _ := agent.ReadLastUpdate(dir); rec == nil || rec.Outcome != agent.UpdateSucceeded {
		t.Errorf("the retry did not confirm: %+v", rec)
	}
}

func TestLoadLastUpdate_ACorruptRecordIsAWarnAndNoReport(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(agent.LastUpdatePath(dir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := &lockedBuffer{}
	svc := &serviceContext{}
	svc.loadLastUpdate(dir, bufferLogger(log))
	if svc.lastUpdateHealth() != nil {
		t.Error("a corrupt record was reported")
	}
	if !strings.Contains(log.String(), "Failed to read the last update record") {
		t.Errorf("the corrupt record was not reported:\n%s", log.String())
	}
}

// The health object carries the record, and a change to it is a change the
// reporter publishes.
func TestReportHealth_PublishesTheLastUpdate(t *testing.T) {
	svc, pub := newHealthTestService(t)
	svc.sampleProcess = func(context.Context) (agent.ProcessUsage, error) {
		return agent.ProcessUsage{}, nil
	}
	dir := t.TempDir()
	writeRecord(t, dir, agent.LastUpdate{
		From:    "v1.11.0",
		To:      version.Version,
		At:      time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC),
		Outcome: agent.UpdatePending,
	})
	logger := hclog.NewNullLogger()
	svc.loadLastUpdate(dir, logger)
	notifier := &mockNotifierWrapper{}
	if !svc.reportHealth(context.Background(), nil, notifier, logger, reportConnected) {
		t.Fatal("the connected report was not published")
	}
	if got := pub.last().Health.LastUpdate; got == nil || got.Outcome != "pending" ||
		got.At != "2026-11-30T09:00:00Z" {
		t.Fatalf("published %+v", got)
	}
	svc.confirmUpdate(logger)
	if !svc.reportHealth(context.Background(), nil, notifier, logger, reportHealthTick) {
		t.Fatal("the confirmation was not published")
	}
	if got := pub.last().Health.LastUpdate; got == nil || got.Outcome != "updated" {
		t.Errorf("published %+v, want updated", got)
	}

	raw, err := json.Marshal(pub.last().Health)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"last_update":{"from":"v1.11.0","to":"`+version.Version) {
		t.Errorf("the twin shape is not last_update {from, to, at, outcome}: %s", raw)
	}
}

func TestHealthSame_SeesALastUpdateChange(t *testing.T) {
	a := &inmqtt.Health{
		LastUpdate: &inmqtt.LastUpdateHealth{From: "v1", To: "v2", Outcome: "pending"},
	}
	b := &inmqtt.Health{
		LastUpdate: &inmqtt.LastUpdateHealth{From: "v1", To: "v2", Outcome: "pending"},
	}
	if !a.Same(b) {
		t.Error("equal records read as a change")
	}
	b.LastUpdate.Outcome = "updated"
	if a.Same(b) {
		t.Error("a changed outcome read as the same")
	}
	if a.Same(&inmqtt.Health{}) {
		t.Error("a record on one side only read as the same")
	}
}

// End to end through Execute: a service started with a pending update to its
// own release confirms it once it has subscribed.
func TestExecute_ConfirmsAPendingAutoUpdateOnSubscribe(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.json")
	logPath := filepath.Join(tmpDir, "test.log")
	updates := filepath.Join(tmpDir, "updates")
	if err := os.MkdirAll(updates, 0o700); err != nil {
		t.Fatal(err)
	}
	writeRecord(t, updates, agent.LastUpdate{
		From: "v1.11.0", To: version.Version, Outcome: agent.UpdatePending,
	})
	device := agent.Device{
		DeviceId:             "test-device",
		SharedAccessKey:      "dGVzdC1zaGFyZWQta2V5LXRoYXQtaXMtbG9uZy1lbm91Z2gtZm9yLWJhc2U2NC1kZWNvZGluZw==",
		AzureIotHubHost:      "test.azure-devices.net",
		LoggingLevel:         "info",
		DisableAutoUpdates:   true,
		DisableAgentPostback: true,
	}
	configBytes, _ := json.Marshal(device)
	if err := os.WriteFile(configPath, configBytes, utils.DefaultFileMod); err != nil {
		t.Fatal(err)
	}
	origNewClient := inmqtt.NewClient
	inmqtt.NewClient = func(_ *pahomqtt.ClientOptions) pahomqtt.Client {
		return &mockMQTTClient{}
	}
	defer func() { inmqtt.NewClient = origNewClient }()

	svc := &serviceContext{
		ConfigFile: configPath,
		LogFile:    logPath,
		OrgId:      "test-org",
		Executor:   &mockExecutor{},
		updatesDir: updates,
	}
	stop := make(chan struct{})
	running := make(chan struct{}, 1)
	done := make(chan service.ServiceExitCode, 1)
	go func() { done <- svc.Execute(stop, running) }()

	deadline := time.Now().Add(10 * time.Second)
	confirmed := false
	for time.Now().Before(deadline) {
		if rec, _ := agent.ReadLastUpdate(updates); rec != nil &&
			rec.Outcome == agent.UpdateSucceeded {
			confirmed = true
			break
		}
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval inside a bounded wait
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not exit within timeout")
	}
	if !confirmed {
		logBytes, _ := os.ReadFile(logPath)
		t.Fatalf("the pending update was never confirmed:\n%s", logBytes)
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(logBytes)
	subscribed := strings.Index(log, "Subscribed to messages")
	confirmedAt := strings.Index(log, "Auto-update confirmed")
	if subscribed < 0 || confirmedAt < subscribed {
		t.Errorf("the update was confirmed before the subscribe:\n%s", log)
	}
}
