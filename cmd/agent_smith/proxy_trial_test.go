package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

// sc-151162: a proxy_url from the settings is checked against the broker
// before it is applied, then tried: saved once a connection subscribes
// through it, reverted when none does within the trial, and not tried again
// while the desired value still names the URL reverted from.

const (
	trialProxyPass = "s3cret-trial"
	// trialPrevious is the proxy the config file holds; trialBad and
	// trialOther are what the settings ask for.
	trialPrevious = "http://agent:" + trialProxyPass + "@proxy-a.corp:3128"
	trialBad      = "http://agent:" + trialProxyPass + "@proxy-b.corp:3128"
	trialOther    = "http://agent:" + trialProxyPass + "@proxy-c.corp:3128"
)

const trialTestConfig = `{
  "device_id": "dev-1",
  "rewst_org_id": "org-1",
  "shared_access_key": "c2VjcmV0",
  "azure_iot_hub_host": "hub.example.net",
  "proxy_url": "` + trialPrevious + `"
}`

// probeRecorder stands in for mqtt.ProbeBrokers: it records the proxy each
// check was for and answers with err.
type probeRecorder struct {
	mu     sync.Mutex
	err    error
	checks []string
}

func (p *probeRecorder) probe(_ context.Context, device agent.Device, _ utils.ProxyFunc) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checks = append(p.checks, device.ProxyURL)
	return p.err
}

func (p *probeRecorder) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.checks)
}

func (p *probeRecorder) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

type trialService struct {
	svc   *serviceContext
	probe *probeRecorder
	logs  *syncBuffer
	log   hclog.Logger
}

func newTrialService(t *testing.T, config string) *trialService {
	t.Helper()
	clearRuntimeProxyEnv(t)
	svc, _ := newSettingsTestService(t, config)
	return startTrialService(t, svc)
}

// startTrialService does what Execute does at start for a proxy: resolve
// the configured one and read the record of the one last reverted from.
func startTrialService(t *testing.T, svc *serviceContext) *trialService {
	t.Helper()
	ts := &trialService{svc: svc, probe: &probeRecorder{}, logs: &syncBuffer{}}
	ts.log = hclog.New(&hclog.LoggerOptions{Output: ts.logs, Level: hclog.Debug})
	svc.probeBrokers = ts.probe.probe
	proxy, err := utils.ResolveProxy(svc.currentDevice().ProxyURL)
	if err != nil {
		t.Fatal(err)
	}
	svc.proxyFn.Store(&proxy)
	svc.loadRevertedProxy(ts.log)
	return ts
}

// restart is a new process on the same config file.
func (ts *trialService) restart(t *testing.T) *trialService {
	t.Helper()
	svc := &serviceContext{ConfigFile: ts.svc.ConfigFile}
	device, err := svc.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	svc.setLiveDevice(device)
	svc.reconfigure = make(chan struct{}, 1)
	return startTrialService(t, svc)
}

// patch applies a twin PATCH; get a whole-twin GET answer.
func (ts *trialService) patch(doc string) map[string]mqtt.SettingAck {
	return ts.svc.applyDesired(context.Background(), []byte(doc), false, ts.log)
}

func (ts *trialService) get(doc string) map[string]mqtt.SettingAck {
	return ts.svc.applyDesired(context.Background(), []byte(doc), true, ts.log)
}

func (ts *trialService) live() string { return ts.svc.currentDevice().ProxyURL }

func (ts *trialService) saved(t *testing.T) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(
		configFileValues(t, ts.svc.ConfigFile)["proxy_url"],
		&value,
	); err != nil {
		t.Fatal(err)
	}
	return value
}

func (ts *trialService) reconfigured() bool {
	select {
	case <-ts.svc.reconfigure:
		return true
	default:
		return false
	}
}

func (ts *trialService) recordPath() string {
	return filepath.Join(filepath.Dir(ts.svc.ConfigFile), proxyRevertedFile)
}

// expireTrial moves the running trial's deadline into the past, as if its
// time had run out without a subscribe.
func expireTrial(svc *serviceContext) {
	svc.proxyTrials.mu.Lock()
	defer svc.proxyTrials.mu.Unlock()
	if svc.proxyTrials.active != nil {
		svc.proxyTrials.active.deadline = time.Now().Add(-time.Second)
	}
}

func proxyValue(raw string) string { return `"` + utils.RedactURL(raw) + `"` }

func noPassword(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, trialProxyPass) {
		t.Errorf("the proxy password reached %s: %s", where, text)
	}
}

// A proxy the broker cannot be reached through is refused before anything
// changes: acknowledged rejected with why, the proxy in effect kept, the
// cycle left running, the config file untouched and no trial started.
func TestProxyURL_RefusedWhenTheBrokerCannotBeReachedThroughIt(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ts.probe.fail(errors.New(
		"MQTT over WebSocket (443): the proxy http://agent:xxxxx@proxy-b.corp:3128 " +
			"refused CONNECT hub.example.net:443 with status 407"))
	before, _ := os.ReadFile(ts.svc.ConfigFile)

	ack := ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)["proxy_url"]
	if ack.Status != settingRejected || !strings.Contains(ack.Detail, "407") ||
		!strings.Contains(ack.Detail, "could not be reached through it") ||
		string(ack.Value) != proxyValue(trialPrevious) {
		t.Errorf("ack %+v value %s", ack, ack.Value)
	}
	noPassword(t, "the acknowledgement", ack.Detail+string(ack.Value))
	if ts.probe.count() != 1 || ts.probe.checks[0] != trialBad {
		t.Errorf("checks %v, want one for the new proxy", ts.probe.checks)
	}
	if ts.live() != trialPrevious {
		t.Errorf("the proxy in effect became %s", utils.RedactURL(ts.live()))
	}
	if got := proxyFor(
		t,
		ts.svc.liveProxy,
		"https://engine.example.com/",
	); got != utils.RedactURL(
		trialPrevious,
	) {
		t.Errorf("the postback client would use %s", got)
	}
	if ts.reconfigured() {
		t.Error("a refused proxy ended the connection cycle")
	}
	after, _ := os.ReadFile(ts.svc.ConfigFile)
	if string(before) != string(after) {
		t.Error("a refused proxy rewrote the config file")
	}
	if _, ok := ts.svc.proxyTrialDeadline(); ok {
		t.Error("a refused proxy started a trial")
	}
	noPassword(t, "the log", ts.logs.String())

	// Refused is not remembered: the next document is checked again.
	ts.probe.fail(nil)
	if ack := ts.get(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)["proxy_url"]; ack.Status != settingApplied {
		t.Errorf("the same proxy once the check passes: %+v", ack)
	}
}

// A proxy that passes is applied at once for the next connection, the
// postbacks and the updater, but saved only when a connection subscribes
// through it; a cycle that started before the change confirms nothing.
func TestProxyURL_TrialSavedOnceAConnectionSubscribesThroughIt(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)

	ack := ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)["proxy_url"]
	if ack.Status != settingApplied || !strings.HasPrefix(ack.Detail, "on trial:") ||
		string(ack.Value) != proxyValue(trialBad) {
		t.Errorf("ack %+v value %s", ack, ack.Value)
	}
	if ts.live() != trialBad || !ts.reconfigured() {
		t.Errorf("not applied for the next connection: live %s", utils.RedactURL(ts.live()))
	}
	if ts.saved(t) != trialPrevious {
		t.Error("the proxy on trial was saved before a connection subscribed through it")
	}
	if _, ok := ts.svc.proxyTrialDeadline(); !ok {
		t.Fatal("no trial started")
	}

	ts.svc.confirmProxyTrial(trialPrevious, ts.log)
	if ts.saved(t) != trialPrevious {
		t.Error("a cycle through the previous proxy confirmed the trial")
	}
	ts.svc.confirmProxyTrial(trialBad, ts.log)
	if ts.saved(t) != trialBad {
		t.Errorf("config file proxy_url %s after the subscribe", utils.RedactURL(ts.saved(t)))
	}
	if _, ok := ts.svc.proxyTrialDeadline(); ok {
		t.Error("the trial outlived the subscribe")
	}
	if ts.svc.revertExpiredProxyTrial(ts.log) {
		t.Error("a confirmed trial was reverted")
	}
	if !strings.Contains(ts.logs.String(), "Kept proxy_url") {
		t.Errorf("the kept proxy was not logged: %s", ts.logs.String())
	}
	noPassword(t, "the log", ts.logs.String())

	// The next connection's GET re-acknowledges it without the trial note.
	if ack := ts.get(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)["proxy_url"]; ack.Status != settingApplied ||
		ack.Detail != "" {
		t.Errorf("after the trial: %+v", ack)
	}
}

// With no subscribe within the trial the agent goes back to the previous
// proxy everywhere, logs one Error naming both with the passwords masked,
// leaves the config file as it was, and records the URL without its
// credentials.
func TestProxyURL_RevertedWhenNoConnectionSubscribesInTime(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	before, _ := os.ReadFile(ts.svc.ConfigFile)
	ts.patch(`{"$version": 7, "proxy_url": "` + trialBad + `"}`)
	ts.reconfigured()

	expireTrial(ts.svc)
	if !ts.svc.revertExpiredProxyTrial(ts.log) {
		t.Fatal("an expired trial was not reverted")
	}
	if ts.live() != trialPrevious {
		t.Errorf("live proxy %s after the revert", utils.RedactURL(ts.live()))
	}
	for _, fn := range []utils.ProxyFunc{ts.svc.liveProxy, ts.svc.currentProxy()} {
		if got := proxyFor(
			t,
			fn,
			"https://hub.example.net/",
		); got != utils.RedactURL(
			trialPrevious,
		) {
			t.Errorf("a client would use %s after the revert", got)
		}
	}
	after, _ := os.ReadFile(ts.svc.ConfigFile)
	if string(before) != string(after) {
		t.Error("the revert rewrote the config file")
	}
	if ts.svc.revertExpiredProxyTrial(ts.log) {
		t.Error("reverted twice")
	}

	log := ts.logs.String()
	if strings.Count(log, "[ERROR]") != 1 || !strings.Contains(log, "Reverted proxy_url") ||
		!strings.Contains(log, "proxy-b.corp:3128") || !strings.Contains(log, "proxy-a.corp:3128") {
		t.Errorf("want one Error naming both proxies:\n%s", log)
	}
	noPassword(t, "the log", log)

	data, err := os.ReadFile(ts.recordPath())
	if err != nil {
		t.Fatalf("no record of the revert: %v", err)
	}
	noPassword(t, proxyRevertedFile, string(data))
	var record revertedProxy
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.ProxyURL != utils.RedactURL(trialBad) || record.DesiredVersion != 7 ||
		record.SHA256 != proxyDigest(
			trialBad,
		) || !strings.Contains(record.Reason, "no connection subscribed") {
		t.Errorf("record %+v", record)
	}
	if info, err := os.Stat(ts.recordPath()); err == nil && info.Mode().Perm()&0o077 != 0 &&
		runtime.GOOS != "windows" {
		t.Errorf("the record is readable by others: %v", info.Mode())
	}
}

// After a revert, a document that still names the URL - the next GET at the
// same version, or one raised by a change to another key - is acknowledged
// reverted without a check or a trial, also after a restart. A different
// URL, or the key removed and set again, is tried as new.
func TestProxyURL_TheURLRevertedFromIsNotTriedAgainUntilTheDesiredValueChanges(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ts.patch(`{"$version": 3, "proxy_url": "` + trialBad + `"}`)
	expireTrial(ts.svc)
	ts.svc.revertExpiredProxyTrial(ts.log)
	ts.reconfigured()
	checks := ts.probe.count()

	assertReverted := func(
		t *testing.T,
		ts *trialService,
		acks map[string]mqtt.SettingAck,
		version int64,
		checks int,
	) {
		t.Helper()
		ack := acks["proxy_url"]
		if ack.Status != settingReverted || ack.DesiredVersion != version ||
			string(ack.Value) != proxyValue(trialPrevious) ||
			!strings.Contains(ack.Detail, "no connection subscribed") ||
			!strings.Contains(ack.Detail, "remove it and set it again") {
			t.Errorf("ack %+v value %s", ack, ack.Value)
		}
		noPassword(t, "the acknowledgement", ack.Detail)
		if ts.live() != trialPrevious || ts.reconfigured() || ts.probe.count() != checks {
			t.Errorf("the URL reverted from was tried again (checks %d)", ts.probe.count())
		}
	}
	assertReverted(t, ts, ts.get(`{"$version": 3, "proxy_url": "`+trialBad+`"}`), 3, checks)
	// Another key's change raises the version; proxy_url is still the URL.
	acks := ts.get(`{"$version": 4, "proxy_url": "` + trialBad + `", "logging_level": "debug"}`)
	assertReverted(t, ts, acks, 4, checks)
	if acks["logging_level"].Status != settingApplied {
		t.Errorf("the other key: %+v", acks["logging_level"])
	}
	// A PATCH without proxy_url says nothing about it.
	ts.patch(`{"$version": 5, "logging_level": "info"}`)
	ts.reconfigured()
	restarted := ts.restart(t)
	assertReverted(
		t,
		restarted,
		restarted.get(`{"$version": 5, "proxy_url": "`+trialBad+`"}`),
		5,
		0,
	)

	// Removed: forgotten, and setting it again is a new check and trial.
	if ack := ts.patch(`{"$version": 6, "proxy_url": null}`)["proxy_url"]; ack.Status != settingCleared {
		t.Errorf("removed: %+v", ack)
	}
	if _, err := os.Stat(ts.recordPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record outlived the removal: %v", err)
	}
	if ack := ts.patch(`{"$version": 7, "proxy_url": "` + trialBad + `"}`)["proxy_url"]; ack.Status != settingApplied ||
		ts.probe.count() != checks+1 ||
		ts.live() != trialBad {
		t.Errorf("set again: %+v, checks %d", ack, ts.probe.count())
	}
}

// A different URL forgets the one reverted from; so does a whole document
// that no longer names proxy_url, which is how a removal made while the
// agent was offline arrives.
func TestProxyURL_ADifferentURLOrAWholeDocumentWithoutItForgetsTheRevert(t *testing.T) {
	revert := func(t *testing.T) *trialService {
		t.Helper()
		ts := newTrialService(t, trialTestConfig)
		ts.patch(`{"$version": 3, "proxy_url": "` + trialBad + `"}`)
		expireTrial(ts.svc)
		ts.svc.revertExpiredProxyTrial(ts.log)
		ts.reconfigured()
		return ts
	}
	t.Run("a different URL", func(t *testing.T) {
		ts := revert(t)
		if ack := ts.get(`{"$version": 4, "proxy_url": "` + trialOther + `"}`)["proxy_url"]; ack.Status != settingApplied ||
			ts.live() != trialOther {
			t.Errorf("a different URL: %+v", ack)
		}
		if ts.svc.revertedProxyRecord() != nil {
			t.Error("the record outlived a different URL")
		}
	})
	t.Run("a GET without proxy_url", func(t *testing.T) {
		ts := revert(t)
		ts.get(`{"$version": 4, "logging_level": "debug"}`)
		if ts.svc.revertedProxyRecord() != nil {
			t.Error("the record outlived a whole document without proxy_url")
		}
	})
	t.Run("the previous URL asked for again", func(t *testing.T) {
		ts := revert(t)
		if ack := ts.get(`{"$version": 4, "proxy_url": "` + trialPrevious + `"}`)["proxy_url"]; ack.Status != settingApplied {
			t.Errorf("the proxy in effect: %+v", ack)
		}
		if ts.svc.revertedProxyRecord() != nil {
			t.Error("the record outlived a document asking for the proxy in effect")
		}
	})
}

// A restart during a trial comes back on the previous proxy, which the
// config file still holds, and the proxy that was on trial is checked and
// tried again: nothing was reverted.
func TestProxyURL_ARestartDuringTheTrialComesBackOnThePreviousProxy(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)

	next := ts.restart(t)
	if next.live() != trialPrevious {
		t.Errorf("a restart during the trial came back on %s", utils.RedactURL(next.live()))
	}
	ack := next.get(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)["proxy_url"]
	if ack.Status != settingApplied || !strings.HasPrefix(ack.Detail, "on trial:") ||
		next.probe.count() != 1 {
		t.Errorf("after the restart: %+v, checks %d", ack, next.probe.count())
	}
}

// A second change during a trial is tried against the proxy the config file
// holds, not the one on trial.
func TestProxyURL_ASecondChangeDuringTheTrialRevertsToTheSavedProxy(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)
	ts.patch(`{"$version": 3, "proxy_url": "` + trialOther + `"}`)
	expireTrial(ts.svc)
	if !ts.svc.revertExpiredProxyTrial(ts.log) || ts.live() != trialPrevious {
		t.Errorf("reverted to %s, want the saved proxy", utils.RedactURL(ts.live()))
	}
	if !ts.svc.revertedProxyRecord().matches(trialOther) {
		t.Error("the record is not of the proxy last on trial")
	}
}

// During a trial a change is compared with the saved proxy, not the one on
// trial: going back to the saved proxy needs no check, ends the trial and is
// saved, while anything else is checked and tried.
func TestProxyURL_DuringATrialAChangeIsComparedWithTheSavedProxy(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)
	ack := ts.patch(`{"$version": 3, "proxy_url": "` + trialPrevious + `"}`)["proxy_url"]
	if ack.Status != settingApplied || ack.Detail != "" {
		t.Errorf("ack %+v", ack)
	}
	if ts.probe.count() != 1 {
		t.Errorf("checked %d times, want once: the saved proxy needs no check", ts.probe.count())
	}
	if _, running := ts.svc.proxyTrialDeadline(); running {
		t.Error("the trial is still running")
	}
	if ts.saved(t) != trialPrevious || ts.live() != trialPrevious {
		t.Errorf("saved %s, live %s", utils.RedactURL(ts.saved(t)), utils.RedactURL(ts.live()))
	}
}

// A change that does not alter how the agent reaches its broker cannot cut
// it off: it is applied and saved at once, with no check and no trial - a
// generic broker on tls://, which never goes through a proxy, and a hub
// NO_PROXY exempts.
func TestProxyURL_AChangeThatLeavesTheBrokerRouteAloneIsSavedAtOnce(t *testing.T) {
	cases := map[string]struct {
		config  string
		noProxy string
	}{
		"a generic broker on tls://": {config: `{
  "device_id": "dev-1",
  "rewst_org_id": "org-1",
  "broker": "mqtt",
  "mqtt_broker_url": "tls://broker.example",
  "mqtt_username": "agent",
  "mqtt_password": "pw",
  "proxy_url": "` + trialPrevious + `"
}`},
		"a hub NO_PROXY exempts": {config: trialTestConfig, noProxy: "hub.example.net"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ts := newTrialService(t, c.config)
			t.Setenv("NO_PROXY", c.noProxy)
			ack := ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)["proxy_url"]
			if ack.Status != settingApplied || ack.Detail != "" {
				t.Errorf("ack %+v", ack)
			}
			if ts.probe.count() != 0 {
				t.Error("checked a proxy the broker connection does not go through")
			}
			if ts.saved(t) != trialBad || ts.live() != trialBad {
				t.Error("not saved at once")
			}
			if _, ok := ts.svc.proxyTrialDeadline(); ok {
				t.Error("started a trial")
			}
		})
	}
}

// A generic broker's settings document arrives again on every subscribe;
// the one after a revert is acknowledged reverted in the reported document.
func TestApplySettingsDocument_AcknowledgesTheRevert(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ts.svc.settingsAcked = make(chan struct{}, 1)
	doc := []byte(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)
	ts.svc.applySettingsDocument(context.Background(), doc, ts.log)
	if ack := ts.svc.settingsAcks()["proxy_url"]; !strings.HasPrefix(ack.Detail, "on trial:") {
		t.Errorf("during the trial: %+v", ack)
	}
	expireTrial(ts.svc)
	ts.svc.revertExpiredProxyTrial(ts.log)

	ts.svc.applySettingsDocument(context.Background(), doc, ts.log)
	if ack := ts.svc.settingsAcks()["proxy_url"]; ack.Status != settingReverted {
		t.Errorf("after the revert: %+v", ack)
	}
	if ts.live() != trialPrevious {
		t.Errorf("the redelivered document applied %s", utils.RedactURL(ts.live()))
	}
}

// The check runs under the settings loop's context: a connection that ends
// meanwhile leaves the proxy unapplied, to be checked on the next one.
func TestProxyURL_TheCheckEndsWithTheConnection(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	ctx, cancel := context.WithCancel(context.Background())
	ts.svc.probeBrokers = func(ctx context.Context, _ agent.Device, _ utils.ProxyFunc) error {
		cancel()
		return ctx.Err()
	}
	acks := ts.svc.applyDesired(
		ctx,
		[]byte(`{"$version": 2, "proxy_url": "`+trialBad+`"}`),
		false,
		ts.log,
	)
	if ack := acks["proxy_url"]; ack.Status != settingRejected ||
		!strings.Contains(ack.Detail, "checked again on the next connection") {
		t.Errorf("ack %+v", ack)
	}
	if ts.live() != trialPrevious {
		t.Error("applied a proxy whose check never finished")
	}
}

// A record a previous process left is read at start; one that cannot be
// read is a Warn and remembers nothing.
func TestLoadRevertedProxy(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	if err := os.WriteFile(ts.recordPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := ts.restart(t)
	if next.svc.revertedProxyRecord() != nil || !strings.Contains(next.logs.String(), "[WARN]") {
		t.Errorf("an unreadable record: %v\n%s", next.svc.revertedProxyRecord(), next.logs.String())
	}
}

// proxyGatedClient connects only when the cycle's proxy is not the one it
// refuses, and records the proxy of every connection that got through.
type proxyGatedClient struct {
	mockMQTTClient
	svc     *serviceContext
	refuse  string
	mu      *sync.Mutex
	through *[]string
	refused *atomic.Int32
}

func (c *proxyGatedClient) Connect() pahomqtt.Token {
	proxy := c.svc.currentDevice().ProxyURL
	if proxy == c.refuse {
		c.refused.Add(1)
		return &mockMQTTToken{err: errors.New("the proxy dropped the tunnel")}
	}
	c.mu.Lock()
	*c.through = append(*c.through, proxy)
	c.mu.Unlock()
	return &mockMQTTToken{}
}

// The service loop end to end: a proxy that carries the next connection to
// the subscription is saved, and one that never does is reverted before the
// next connection, which then goes through the proxy the file holds.
func TestExecute_AProxyOnTrialIsKeptOrRevertedByTheConnections(t *testing.T) {
	for _, works := range []bool{true, false} {
		name := map[bool]string{true: "kept", false: "reverted"}[works]
		t.Run(name, func(t *testing.T) {
			clearRuntimeProxyEnv(t)
			old := proxyTrialTimeout
			proxyTrialTimeout = 3 * time.Second
			t.Cleanup(func() { proxyTrialTimeout = old })

			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.json")
			config := `{
  "device_id": "test-device",
  "shared_access_key": "dGVzdC1zaGFyZWQta2V5",
  "azure_iot_hub_host": "test.azure-devices.net",
  "logging_level": "info",
  "disable_auto_updates": true,
  "disable_agent_postback": true,
  "proxy_url": "` + trialPrevious + `"
}`
			if err := os.WriteFile(configPath, []byte(config), utils.DefaultFileMod); err != nil {
				t.Fatal(err)
			}
			svc := &serviceContext{
				ConfigFile: configPath,
				LogFile:    filepath.Join(tmpDir, "test.log"),
				OrgId:      "test-org",
				Executor:   &mockExecutor{},
			}
			probe := &probeRecorder{}
			svc.probeBrokers = probe.probe
			refuse := ""
			if !works {
				refuse = trialBad
			}
			var mu sync.Mutex
			var through []string
			var refused atomic.Int32
			origNewClient := mqtt.NewClient
			mqtt.NewClient = func(_ *pahomqtt.ClientOptions) pahomqtt.Client {
				return &proxyGatedClient{
					svc: svc, refuse: refuse, mu: &mu, through: &through, refused: &refused,
				}
			}
			defer func() { mqtt.NewClient = origNewClient }()
			connected := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return append([]string(nil), through...)
			}
			waitFor := func(what string, ok func() bool) {
				t.Helper()
				deadline := time.Now().Add(15 * time.Second)
				for !ok() && time.Now().Before(deadline) {
					// sleep-ok: poll interval inside a bounded wait
					time.Sleep(20 * time.Millisecond)
				}
				if !ok() {
					t.Fatalf("%s; connections through %v", what, connected())
				}
			}

			stop := make(chan struct{})
			running := make(chan struct{}, 1)
			done := make(chan service.ServiceExitCode, 1)
			go func() { done <- svc.Execute(stop, running) }()
			<-running
			defer func() {
				close(stop)
				select {
				case <-done:
				case <-time.After(15 * time.Second):
					t.Error("Execute did not exit")
				}
			}()
			waitFor("the service never connected", func() bool { return len(connected()) >= 1 })

			svc.applyDesired(
				context.Background(),
				[]byte(`{"$version": 2, "proxy_url": "`+trialBad+`"}`),
				false,
				hclog.NewNullLogger(),
			)
			saved := func() string {
				var value string
				_ = json.Unmarshal(configFileValues(t, configPath)["proxy_url"], &value)
				return value
			}
			if works {
				waitFor(
					"the proxy on trial was never saved",
					func() bool { return saved() == trialBad },
				)
				if got := connected(); got[len(got)-1] != trialBad {
					t.Errorf("connections through %v", got)
				}
				return
			}
			waitFor("no connection went back through the previous proxy", func() bool {
				return len(connected()) >= 2
			})
			if refused.Load() == 0 {
				t.Error("reverted before any connection tried the proxy on trial")
			}
			if saved() != trialPrevious || svc.currentDevice().ProxyURL != trialPrevious {
				t.Errorf("saved %s, live %s", utils.RedactURL(saved()),
					utils.RedactURL(svc.currentDevice().ProxyURL))
			}
			if _, err := os.Stat(filepath.Join(tmpDir, proxyRevertedFile)); err != nil {
				t.Errorf("no record of the revert: %v", err)
			}
			log, _ := os.ReadFile(svc.LogFile)
			if !strings.Contains(string(log), "Reverted proxy_url") {
				t.Errorf("the revert was not logged:\n%s", log)
			}
			noPassword(t, "the log", string(log))
			// Every backoff slot is at least 1.5 * InitialReconnectInterval:
			// a shorter wait is the one the trial's deadline cut short.
			shortest := time.Duration(float64(utils.InitialReconnectInterval) * 1.5)
			cut := false
			for _, m := range regexp.MustCompile(`Reconnecting in: timeout=(\S+)`).
				FindAllStringSubmatch(string(log), -1) {
				if wait, err := time.ParseDuration(m[1]); err == nil && wait < shortest {
					cut = true
				}
			}
			if !cut {
				t.Errorf("no reconnect wait ended at the trial's deadline:\n%s", log)
			}
		})
	}
}

// The wait before the next connection ends at the trial's deadline, so a
// long reconnect backoff cannot keep a proxy no connection got through in
// effect past its trial.
func TestReconnectWait_EndsAtTheTrialDeadline(t *testing.T) {
	ts := newTrialService(t, trialTestConfig)
	if got := ts.svc.reconnectWait(time.Minute); got != time.Minute {
		t.Errorf("without a trial: %s, want the backoff", got)
	}
	ts.patch(`{"$version": 2, "proxy_url": "` + trialBad + `"}`)
	if got := ts.svc.reconnectWait(time.Hour); got > proxyTrialTimeout || got <= 0 {
		t.Errorf("during the trial: %s, want at most %s", got, proxyTrialTimeout)
	}
	if got := ts.svc.reconnectWait(time.Millisecond); got != time.Millisecond {
		t.Errorf("a backoff shorter than the trial: %s, want the backoff", got)
	}
	expireTrial(ts.svc)
	if got := ts.svc.reconnectWait(time.Hour); got != 0 {
		t.Errorf("after the deadline: %s, want 0", got)
	}
}
