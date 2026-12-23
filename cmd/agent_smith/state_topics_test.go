package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

// stateBroker is a paho Client that keeps, in order, every operation a
// connection cycle makes, and answers the publishes to a topic with that
// topic's next scripted error (nil once the script runs out: a PUBACK).
type stateBroker struct {
	mockMQTTClient
	mu       sync.Mutex
	failures map[string][]error
	ops      []stateOp
	lost     bool
}

// stateOp is one operation: "subscribe", "unsubscribe" and "disconnect", or
// "publish" with what was published.
type stateOp struct {
	what     string
	topic    string
	qos      byte
	retained bool
	payload  string
}

func (b *stateBroker) record(op stateOp) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, op)
}

func (b *stateBroker) IsConnected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.lost
}

func (b *stateBroker) setLost(lost bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lost = lost
}

func (b *stateBroker) Connect() pahomqtt.Token {
	b.setLost(false)
	return &mockMQTTToken{}
}

func (b *stateBroker) Subscribe(topic string, _ byte, _ pahomqtt.MessageHandler) pahomqtt.Token {
	b.record(stateOp{what: "subscribe", topic: topic})
	return &mockMQTTToken{}
}

func (b *stateBroker) Unsubscribe(topics ...string) pahomqtt.Token {
	b.record(stateOp{what: "unsubscribe", topic: strings.Join(topics, ",")})
	return &mockMQTTToken{}
}

func (b *stateBroker) Disconnect(uint) { b.record(stateOp{what: "disconnect"}) }

func (b *stateBroker) Publish(
	topic string,
	qos byte,
	retained bool,
	payload interface{},
) pahomqtt.Token {
	data, _ := payload.([]byte)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ops = append(b.ops, stateOp{"publish", topic, qos, retained, string(data)})
	var err error
	if script := b.failures[topic]; len(script) > 0 {
		err, b.failures[topic] = script[0], script[1:]
	}
	return &mockMQTTToken{err: err}
}

func (b *stateBroker) operations() []stateOp {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.ops)
}

// on lists what was published to topic, in order.
func (b *stateBroker) on(topic string) []stateOp {
	var out []stateOp
	for _, op := range b.operations() {
		if op.what == "publish" && op.topic == topic {
			out = append(out, op)
		}
	}
	return out
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond) // sleep-ok: poll interval inside a bounded wait
	}
}

const (
	testReportedTopic = "agents/dev-1/reported"
	testStatusTopic   = "agents/dev-1/status"
)

// stateDevice is a generic-broker device with both state topics on.
func stateDevice() agent.Device {
	return agent.Device{
		DeviceId:           "dev-1",
		RewstEngineHost:    "engine.example",
		Broker:             agent.BrokerMQTT,
		MqttBrokerURL:      "tls://broker.example:8883",
		MqttUsername:       "agent",
		MqttPassword:       "secret",
		MqttReportedTopic:  agent.DefaultMqttReportedTopic,
		MqttStatusTopic:    agent.DefaultMqttStatusTopic,
		LoggingLevel:       "info",
		DisableAutoUpdates: true,
	}
}

// runStateService runs the service for device against client and returns the
// options each connection was made with, a function that stops it and returns
// its log, and its health directory, which holds its config.json too.
func runStateService(
	t *testing.T,
	device agent.Device,
	client pahomqtt.Client,
	change ...func(*serviceContext),
) (options func() []*pahomqtt.ClientOptions, stop func() string, healthDir string) {
	t.Helper()
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.json")
	logPath := filepath.Join(tmpDir, "test.log")
	configBytes, _ := json.Marshal(device)
	if err := os.WriteFile(configPath, configBytes, utils.DefaultFileMod); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var opts []*pahomqtt.ClientOptions
	origNewClient := inmqtt.NewClient
	inmqtt.NewClient = func(o *pahomqtt.ClientOptions) pahomqtt.Client {
		mu.Lock()
		defer mu.Unlock()
		opts = append(opts, o)
		return client
	}
	t.Cleanup(func() { inmqtt.NewClient = origNewClient })

	svc := &serviceContext{
		ConfigFile:    configPath,
		LogFile:       logPath,
		OrgId:         "test-org",
		Executor:      &mockExecutor{},
		updatesDir:    filepath.Join(tmpDir, "updates"),
		healthFileDir: tmpDir,
	}
	for _, c := range change {
		c(svc)
	}
	stopCh := make(chan struct{})
	done := make(chan service.ServiceExitCode, 1)
	go func() { done <- svc.Execute(stopCh, make(chan struct{}, 1)) }()
	var once sync.Once
	stop = func() string {
		once.Do(func() {
			close(stopCh)
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Error("Execute did not exit within timeout")
			}
		})
		log, _ := os.ReadFile(logPath)
		return string(log)
	}
	t.Cleanup(func() { _ = stop() })
	options = func() []*pahomqtt.ClientOptions {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(opts)
	}
	return options, stop, tmpDir
}

// A cycle on a generic broker (sc-143992) publishes the twin's sections whole
// and retained, says online after the subscribe, and on a service stop says
// stopped as its last message, before it unsubscribes and disconnects.
func TestExecute_AGenericBrokerKeepsItsStateAndPresence(t *testing.T) {
	client := &stateBroker{}
	options, stop, healthDir := runStateService(t, stateDevice(), client)
	waitUntil(t, "the state and the presence", func() bool {
		return len(client.on(testReportedTopic)) > 0 && len(client.on(testStatusTopic)) > 0
	})
	log := stop()

	if o := options()[0]; !o.WillEnabled || o.WillTopic != testStatusTopic {
		t.Errorf("the connection has no last will on the status topic: %+v", o)
	}

	reported := client.on(testReportedTopic)[0]
	if reported.qos != 1 || !reported.retained {
		t.Errorf("the state was published at QoS %d, retained %t", reported.qos, reported.retained)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(reported.payload), &doc); err != nil {
		t.Fatalf("the state is not JSON: %v\n%s", err, reported.payload)
	}
	for _, section := range []string{"agent_version", "release_channel", "health", "commands"} {
		if _, ok := doc[section]; !ok {
			t.Errorf("the state has no %s: %s", section, reported.payload)
		}
	}
	var health inmqtt.Health
	if err := json.Unmarshal(doc["health"], &health); err != nil || health.ConnectedAt == "" ||
		health.Process == nil {
		t.Errorf("health section %s: %v", doc["health"], err)
	}

	status := client.on(testStatusTopic)
	var online inmqtt.Presence
	if err := json.Unmarshal([]byte(status[0].payload), &online); err != nil || !online.Online ||
		online.AgentVersion != version.Version || status[0].qos != 1 || !status[0].retained {
		t.Errorf("online presence %+v (%v)", status[0], err)
	}
	if _, err := time.Parse(time.RFC3339, online.Since); err != nil {
		t.Errorf("since %q: %v", online.Since, err)
	}
	last := status[len(status)-1]
	if last.payload != `{"online":false,"reason":"stopped"}` || !last.retained || last.qos != 1 {
		t.Errorf("the last presence is %+v, want stopped", last)
	}

	ops := client.operations()
	if ops[0].what != "subscribe" {
		t.Errorf("published before the subscribe: %+v", ops[0])
	}
	tail := ops[len(ops)-3:]
	if tail[0] != last || tail[1].what != "unsubscribe" || tail[2].what != "disconnect" {
		t.Errorf("the stop ended with %+v, want stopped, unsubscribe, disconnect", tail)
	}
	for _, op := range ops {
		if strings.HasPrefix(op.topic, "$iothub/") {
			t.Errorf("an IoT Hub topic was used: %+v", op)
		}
	}
	if _, err := os.Stat(filepath.Join(healthDir, healthFileName)); err != nil {
		t.Errorf("health.json: %v", err)
	}
	for _, want := range []string{
		"The agent's state is published to the broker, retained: topic=" + testReportedTopic,
		"The agent's presence is published to the broker, retained: topic=" + testStatusTopic,
		"Presence published: topic=" + testStatusTopic + " online=true",
		"Presence published: topic=" + testStatusTopic + " online=false reason=stopped",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log has no %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "mqtt_reported_topic is not set") {
		t.Errorf("the published state was listed as skipped:\n%s", log)
	}
}

// A lost connection is the last will's to report: the agent publishes no
// "stopped", and says online again once the next cycle subscribes. A stop
// while the connection is gone publishes nothing either.
func TestExecute_ALostConnectionLeavesThePresenceToTheWill(t *testing.T) {
	client := &stateBroker{}
	options, stop, _ := runStateService(t, stateDevice(), client)
	waitUntil(t, "the first online", func() bool { return len(client.on(testStatusTopic)) == 1 })

	client.setLost(true)
	options()[0].OnConnectionLost(client, errors.New("EOF"))
	waitUntil(t, "the second online", func() bool { return len(client.on(testStatusTopic)) == 2 })
	for _, op := range client.on(testStatusTopic) {
		if !strings.Contains(op.payload, `"online":true`) {
			t.Errorf("published %s after a lost connection", op.payload)
		}
	}

	client.setLost(true)
	if log := stop(); len(client.on(testStatusTopic)) != 2 {
		t.Errorf("a stop without a connection published %+v\n%s",
			client.on(testStatusTopic)[2:], log)
	}
}

// A cycle ended to apply a worker_count or proxy_url says so before its
// clean DISCONNECT drops the last will (sc-151163): otherwise a next
// connection that cannot be made leaves the presence saying online. The next
// cycle says online again once it subscribes, and a stop still says stopped.
func TestExecute_AReconfigureSaysOfflineBeforeItDisconnects(t *testing.T) {
	client := &stateBroker{}
	var svc *serviceContext
	_, stop, _ := runStateService(t, stateDevice(), client, func(s *serviceContext) { svc = s })
	waitUntil(t, "the first online", func() bool { return len(client.on(testStatusTopic)) == 1 })

	svc.requestReconfigure()
	waitUntil(t, "the next cycle's online", func() bool {
		return len(client.on(testStatusTopic)) == 3
	})
	log := stop()

	status := client.on(testStatusTopic)
	want := []string{`"online":true`, `{"online":false,"reason":"reconfiguring"}`, `"online":true`}
	for i, w := range want {
		if !strings.Contains(status[i].payload, w) || !status[i].retained || status[i].qos != 1 {
			t.Errorf("presence %d is %+v, want %s retained at QoS 1", i, status[i], w)
		}
	}
	if last := status[len(status)-1]; last.payload != `{"online":false,"reason":"stopped"}` {
		t.Errorf("the last presence is %+v, want stopped", last)
	}

	ops := client.operations()
	at := slices.Index(ops, status[1])
	if at < 0 || at+2 >= len(ops) || ops[at+1].what != "unsubscribe" ||
		ops[at+2].what != "disconnect" {
		t.Errorf("the reconfigure's presence is not followed by the unsubscribe and the "+
			"disconnect: %+v", ops[max(at, 0):])
	}
	for _, op := range ops[:max(at, 0)] {
		if op.what == "disconnect" {
			t.Errorf("disconnected before saying reconfiguring: %+v", ops)
		}
	}
	if want := "Presence published: topic=" + testStatusTopic +
		" online=false reason=reconfiguring"; !strings.Contains(log, want) {
		t.Errorf("the log has no %q:\n%s", want, log)
	}
}

// With neither topic in config.json - an agent installed before they existed
// - nothing is published, there is no last will, and the log says which
// settings would turn them on.
func TestExecute_AGenericBrokerWithoutStateTopicsPublishesNothing(t *testing.T) {
	device := stateDevice()
	device.MqttReportedTopic, device.MqttStatusTopic = "", ""
	client := &stateBroker{}
	options, stop, healthDir := runStateService(t, device, client)
	waitUntil(t, "health.json", func() bool {
		_, err := os.Stat(filepath.Join(healthDir, healthFileName))
		return err == nil
	})
	log := stop()
	for _, op := range client.operations() {
		if op.what == "publish" {
			t.Errorf("published %+v", op)
		}
	}
	if options()[0].WillEnabled {
		t.Error("the connection has a last will")
	}
	for _, op := range client.operations() {
		if op.what == "subscribe" && op.topic != "agents/dev-1/commands" {
			t.Errorf("subscribed to %q", op.topic)
		}
	}
	for _, want := range []string{
		"mqtt_reported_topic is not set", "mqtt_status_topic is not set",
		"mqtt_desired_topic is not set",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the skipped features do not name %q:\n%s", want, log)
		}
	}
}

// A publish the broker did not acknowledge is logged once, tried again at
// the next tick though nothing changed since, and never costs health.json.
func TestReportHealth_AGenericBrokersFailedPublishIsRetriedAtTheNextTick(t *testing.T) {
	svc, _ := newHealthTestService(t)
	svc.publishHealth = nil // publish through the client
	svc.setLiveDevice(stateDevice())
	failure := errors.New("no PUBACK")
	client := &stateBroker{failures: map[string][]error{testReportedTopic: {nil, failure, failure}}}
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	ctx := context.Background()
	report := func(reason reportReason) bool {
		return svc.reportHealth(ctx, client, &mockNotifierWrapper{}, logger, reason)
	}

	if !report(reportConnected) {
		t.Fatal("the first publish failed")
	}
	if report(reportHealthTick) {
		t.Fatal("an unchanged state was published again")
	}

	// The journal degrades; the publish that says so is not acknowledged.
	svc.journalDegraded.Store(true)
	if report(reportHealthTick) {
		t.Fatal("an unacknowledged publish counted as published")
	}
	if h, err := readHealthFileFrom(svc.healthDir()); err != nil || !h.Health.Journal.Degraded {
		t.Errorf("health.json was not written with the failed publish: %+v %v", h, err)
	}
	// It recovers: the state is what was last acknowledged, but the broker
	// may hold the degraded one.
	svc.journalDegraded.Store(false)
	if report(reportHealthTick) {
		t.Fatal("the second failure counted as published")
	}
	if !report(reportHealthTick) {
		t.Fatal("a failed publish was not tried again at the next tick")
	}
	if report(reportHealthTick) {
		t.Error("the recovered state was published twice")
	}
	if h, err := readHealthFileFrom(svc.healthDir()); err != nil || h.Health.Journal.Degraded {
		t.Errorf("health.json after the recovery: %+v %v", h, err)
	}
	if n := len(client.on(testReportedTopic)); n != 4 {
		t.Errorf("published %d times, want 4", n)
	}
	log := buf.String()
	if strings.Count(log, "Failed to publish the agent's state") != 1 ||
		strings.Count(log, "The agent's state is published again") != 1 ||
		strings.Contains(log, "device twin") {
		t.Errorf("the failure and the recovery must each be logged once:\n%s", log)
	}
}

// Running commands are in the retained document, and the publish that clears
// them follows the last one finishing.
func TestReportHealth_AGenericBrokersStateListsTheRunningCommands(t *testing.T) {
	svc, _ := newHealthTestService(t)
	svc.publishHealth = nil
	svc.setLiveDevice(stateDevice())
	exec := &progressExecutor{}
	svc.Executor = exec
	client := &stateBroker{}
	ctx := context.Background()
	report := func(reason reportReason) bool {
		return svc.reportHealth(
			ctx, client, &mockNotifierWrapper{}, hclog.NewNullLogger(), reason,
		)
	}
	report(reportConnected)
	exec.set(interpreter.Progress{PostID: "run-1", StartedAt: time.Now(), LastOutputLine: "50%"})
	report(reportHeartbeat)
	exec.set()
	report(reportFinished)

	got := client.on(testReportedTopic)
	if len(got) != 3 {
		t.Fatalf("%d publishes, want 3", len(got))
	}
	for i, op := range got {
		var props inmqtt.ReportedProperties
		if err := json.Unmarshal([]byte(op.payload), &props); err != nil {
			t.Fatal(err)
		}
		// Retained, each replaces the one before it: every section, every time.
		if props.AgentVersion == "" || props.ReleaseChannel == "" || props.Health == nil ||
			props.Commands == nil {
			t.Errorf("publish %d is not the whole document: %s", i, op.payload)
			continue
		}
		running := len(props.Commands.InFlight)
		if want := []int{0, 1, 0}[i]; running != want {
			t.Errorf("publish %d lists %d running commands, want %d", i, running, want)
		}
	}
}

func TestAnnounceOnline_RetriesUntilAcknowledged(t *testing.T) {
	failure := errors.New("no PUBACK")
	client := &stateBroker{failures: map[string][]error{testStatusTopic: {failure, failure}}}
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	since := time.Date(2026, 12, 15, 10, 0, 0, 0, time.FixedZone("", 3600))
	announceOnline(
		context.Background(), client, testStatusTopic, since, time.Millisecond, logger,
	)
	got := client.on(testStatusTopic)
	if len(got) != 3 || !strings.Contains(got[2].payload, `"since":"2026-12-15T09:00:00Z"`) {
		t.Errorf("published %+v, want the same presence three times", got)
	}
	if strings.Count(buf.String(), "Failed to publish the agent's presence") != 1 {
		t.Errorf("the failure must be logged once:\n%s", buf.String())
	}

	// The cycle ending stops the retries.
	ctx, cancel := context.WithCancel(context.Background())
	client = &stateBroker{failures: map[string][]error{testStatusTopic: {failure}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		announceOnline(ctx, client, testStatusTopic, since, time.Hour, hclog.NewNullLogger())
	}()
	waitUntil(t, "the first attempt", func() bool { return len(client.on(testStatusTopic)) == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the retries outlived the cycle")
	}
}

func TestAnnounceOffline_AFailureIsLoggedAndReturns(t *testing.T) {
	client := &stateBroker{
		failures: map[string][]error{testStatusTopic: {errors.New("no PUBACK")}},
	}
	var buf bytes.Buffer
	announceOffline(
		client, testStatusTopic, inmqtt.StoppedReason,
		hclog.New(&hclog.LoggerOptions{Output: &buf}),
	)
	if !strings.Contains(buf.String(), "its retained presence may still say online") {
		t.Errorf("log:\n%s", buf.String())
	}
}

func TestValidTopics_IgnoresAnInvalidOneOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	device := stateDevice()
	device.MqttDesiredTopic = agent.DefaultMqttDesiredTopic
	device.MqttCommandTopic = "agents/{device_id}/#"
	got := validTopics(device, logger)
	if got.MqttReportedTopic != "" || got.MqttStatusTopic != "" || got.MqttDesiredTopic != "" {
		t.Errorf("topics the agent would read back were kept: %+v", got)
	}
	for _, key := range []string{"mqtt_reported_topic", "mqtt_status_topic", "mqtt_desired_topic"} {
		if strings.Count(buf.String(), "Ignoring the configured "+key) != 1 {
			t.Errorf("%s was not refused once:\n%s", key, buf.String())
		}
	}

	// The settings on the state's topic: the state stays, the settings go.
	shared := stateDevice()
	shared.MqttDesiredTopic = shared.MqttReportedTopic
	if got := validTopics(shared, hclog.NewNullLogger()); got.MqttReportedTopic == "" ||
		got.MqttDesiredTopic != "" {
		t.Errorf("one topic for both: %q and %q", got.MqttReportedTopic, got.MqttDesiredTopic)
	}

	buf.Reset()
	hub := agent.Device{DeviceId: "d", SharedAccessKey: "k", AzureIotHubHost: "h"}
	if got := validTopics(hub, logger); got.MqttReportedTopic != "" || buf.Len() != 0 {
		t.Errorf("IoT Hub: %+v\n%s", got, buf.String())
	}
}

// An install writes the default topics into config.json; the service never
// assumes them.
func TestRunConfig_SavesTheStateTopics(t *testing.T) {
	install := func(t *testing.T, change func(*agent.Device)) (agent.Device, string, error) {
		t.Helper()
		device := stateDevice()
		device.MqttReportedTopic, device.MqttStatusTopic = "", ""
		change(&device)
		doc, err := json.Marshal(map[string]any{"configuration": device})
		if err != nil {
			t.Fatal(err)
		}
		params := jsonParams(writeConfigDoc(t, string(doc)))
		saved := savedConfig(params)
		var runErr error
		log := captureStdout(t, func() { runErr = runConfig(params) })
		var got agent.Device
		if runErr == nil {
			if err := json.Unmarshal(*saved, &got); err != nil {
				t.Fatalf("saved config: %v", err)
			}
		}
		return got, log, runErr
	}

	got, _, err := install(t, func(*agent.Device) {})
	if err != nil || got.MqttReportedTopic != agent.DefaultMqttReportedTopic ||
		got.MqttStatusTopic != agent.DefaultMqttStatusTopic ||
		got.MqttDesiredTopic != agent.DefaultMqttDesiredTopic {
		t.Errorf("defaults: %q, %q, %q, %v",
			got.MqttReportedTopic, got.MqttStatusTopic, got.MqttDesiredTopic, err)
	}

	got, log, err := install(t, func(d *agent.Device) {
		d.MqttCommandTopic = "agents/{device_id}/#"
	})
	if err != nil || got.MqttReportedTopic != "" || got.MqttStatusTopic != "" ||
		got.MqttDesiredTopic != "" {
		t.Errorf("a command topic over the defaults: %q, %q, %q, %v",
			got.MqttReportedTopic, got.MqttStatusTopic, got.MqttDesiredTopic, err)
	}
	if strings.Count(log, "A default topic does not fit this configuration") != 3 {
		t.Errorf("the topics left off were not named:\n%s", log)
	}

	for want, change := range map[string]func(*agent.Device){
		"mqtt_reported_topic": func(d *agent.Device) { d.MqttReportedTopic = "agents/#" },
		"mqtt_status_topic":   func(d *agent.Device) { d.MqttStatusTopic = "agents/{device_id}/commands" },
		"mqtt_desired_topic":  func(d *agent.Device) { d.MqttDesiredTopic = "agents/+/desired" },
	} {
		if _, _, err := install(t, change); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("an invalid %s: %v", want, err)
		}
	}
}
