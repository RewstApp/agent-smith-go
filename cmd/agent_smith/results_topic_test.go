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
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

// resultsBroker is a paho Client that records each publish and answers it
// with the next scripted error (nil once the script runs out: a PUBACK).
type resultsBroker struct {
	mockMQTTClient
	mu           sync.Mutex
	disconnected bool
	failures     []error
	published    []publishedResult
}

type publishedResult struct {
	topic    string
	qos      byte
	retained bool
	payload  string
}

func (b *resultsBroker) IsConnected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.disconnected
}

func (b *resultsBroker) Publish(
	topic string,
	qos byte,
	retained bool,
	payload interface{},
) pahomqtt.Token {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, _ := payload.([]byte)
	b.published = append(b.published, publishedResult{topic, qos, retained, string(data)})
	var err error
	if len(b.failures) > 0 {
		err, b.failures = b.failures[0], b.failures[1:]
	}
	return &mockMQTTToken{err: err}
}

func (b *resultsBroker) results() []publishedResult {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]publishedResult(nil), b.published...)
}

// resultsTopicDevice is a generic-broker device whose results go to
// agents/dev-1/results. It names no engine host: a delivery that fell back
// to HTTPS could not build its request.
func resultsTopicDevice() agent.Device {
	return agent.Device{
		DeviceId:         "dev-1",
		Broker:           agent.BrokerMQTT,
		MqttBrokerURL:    "tls://broker.example:8883",
		MqttUsername:     "agent",
		MqttPassword:     "secret",
		MqttResultsTopic: "agents/{device_id}/results",
	}
}

// svcWithBroker is a service whose subscribed cycle's client is b. Its
// HTTPClient is nil, so any HTTPS postback would panic.
func svcWithBroker(b *resultsBroker) *serviceContext {
	svc := newTestSvc(&mockExecutor{})
	svc.PostbackMaxAttempts = 3
	svc.PostbackBaseRetryBackoff = time.Millisecond
	if b != nil {
		svc.resultsConn.Store(&resultsClient{client: b})
	}
	return svc
}

func envelopeOf(t *testing.T, payload string) (string, json.RawMessage) {
	t.Helper()
	var env map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &env); err != nil {
		t.Fatalf("the published message is not JSON: %v\n%s", err, payload)
	}
	if len(env) != 2 {
		t.Errorf("the envelope has keys %v, want post_id and result only", env)
	}
	var postID string
	if err := json.Unmarshal(env["post_id"], &postID); err != nil {
		t.Errorf("post_id %s: %v", env["post_id"], err)
	}
	return postID, env["result"]
}

func TestValidateConfiguration_ResultsTopic(t *testing.T) {
	device := resultsTopicDevice()
	if err := validateConfiguration(device); err != nil {
		t.Errorf("a results topic makes rewst_engine_host optional: %v", err)
	}

	device.PostbackURL = "https://results.example/{post_id}"
	if err := validateConfiguration(
		device,
	); err == nil ||
		!strings.Contains(err.Error(), "set one") {
		t.Errorf("beside postback_url: %v", err)
	}

	hub := agent.Device{
		DeviceId:         "dev-1",
		RewstEngineHost:  "engine.example",
		SharedAccessKey:  "a2V5",
		AzureIotHubHost:  "hub.example",
		MqttResultsTopic: "agents/{device_id}/results",
	}
	if err := validateConfiguration(hub); err == nil ||
		!strings.Contains(err.Error(), `mqtt_results_topic needs broker "mqtt"`) {
		t.Errorf("on IoT Hub: %v", err)
	}

	device = resultsTopicDevice()
	device.MqttResultsTopic = ""
	if err := validateConfiguration(device); err == nil ||
		err.Error() != "missing required field: rewst_engine_host" {
		t.Errorf("no results topic, no engine host: %v", err)
	}
}

func TestValidResultsTopic_NamesTheTopicOrIgnoresAnInvalidOneOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	if got := validResultsTopic(
		resultsTopicDevice(),
		logger,
	); got != "agents/{device_id}/results" ||
		!strings.Contains(buf.String(), "Command results are published to the broker") ||
		!strings.Contains(buf.String(), "topic=agents/dev-1/results") {
		t.Errorf("a valid topic: %q\n%s", got, buf.String())
	}

	buf.Reset()
	device := resultsTopicDevice()
	device.PostbackURL = "https://results.example/{post_id}"
	if got := validResultsTopic(device, logger); got != "" ||
		strings.Count(buf.String(), "Ignoring the configured mqtt_results_topic") != 1 {
		t.Errorf("beside postback_url: %q\n%s", got, buf.String())
	}

	buf.Reset()
	if got := validResultsTopic(agent.Device{}, logger); got != "" || buf.Len() != 0 {
		t.Errorf("unset: %q\n%s", got, buf.String())
	}
}

// A result is published once, at QoS 1 and not retained, as the envelope
// around the unchanged body, and the log names the topic rather than a URL.
func TestAttemptPostback_PublishesTheEnvelopeToTheResultsTopic(t *testing.T) {
	broker := &resultsBroker{}
	svc := svcWithBroker(broker)
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	body := []byte("{\n  \"output\": \"hello\\n\",\n  \"error\": \"\"\n}")

	outcome, err := svc.attemptPostback(
		context.Background(),
		&interpreter.Message{PostId: "wf:123/a+b"},
		resultsTopicDevice(),
		body,
		logger,
		1,
	)
	if outcome != deliveryDone || err != nil {
		t.Fatalf("outcome %v, %v; want delivered", outcome, err)
	}
	got := broker.results()
	if len(got) != 1 {
		t.Fatalf("%d publishes, want 1", len(got))
	}
	if got[0].topic != "agents/dev-1/results" || got[0].qos != 1 || got[0].retained {
		t.Errorf("published %+v, want agents/dev-1/results at QoS 1, not retained", got[0])
	}
	if got[0].payload != `{"post_id":"wf:123/a+b","result":`+string(body)+`}` {
		t.Errorf("payload %s", got[0].payload)
	}
	log := buf.String()
	for _, want := range []string{
		`Publishing result: post_id="wf:123/a+b" topic=agents/dev-1/results`,
		`Result published: post_id="wf:123/a+b" topic=agents/dev-1/results attempt=1`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "url=") {
		t.Errorf("the log names a URL:\n%s", log)
	}
}

func TestAttemptPostback_NoSubscribedCycleIsUnreachable(t *testing.T) {
	for name, svc := range map[string]*serviceContext{
		"between cycles":    svcWithBroker(nil),
		"a dropped connect": svcWithBroker(&resultsBroker{disconnected: true}),
	} {
		t.Run(name, func(t *testing.T) {
			outcome, err := svc.attemptPostback(
				context.Background(),
				&interpreter.Message{PostId: "p"},
				resultsTopicDevice(),
				[]byte(`{}`),
				hclog.NewNullLogger(),
				1,
			)
			if outcome != deliveryUnreachable || !errors.Is(err, errNotConnected) {
				t.Errorf("outcome %v, %v; want unreachable, not connected", outcome, err)
			}
			if conn := svc.resultsConn.Load(); conn != nil {
				if n := len(conn.client.(*resultsBroker).results()); n != 0 {
					t.Errorf("%d publishes through a disconnected client", n)
				}
			}
		})
	}
}

func TestSendPostbackWithRetry_AFailedPublishIsRetriedThenSpooled(t *testing.T) {
	refused := errors.New("not Connected")
	broker := &resultsBroker{failures: []error{refused, refused, refused}}
	svc := svcWithBroker(broker)
	svc.spool = newPostbackSpool(t.TempDir(), 0, 0, 0, hclog.NewNullLogger())
	notifier := &recordingNotifierWrapper{}
	body := []byte(`{"output":"ok\n","error":""}`)

	settled := svc.sendPostbackWithRetry(
		context.Background(),
		&interpreter.Message{PostId: "p-1"},
		resultsTopicDevice(),
		body,
		hclog.NewNullLogger(),
		notifier,
	)
	if !settled {
		t.Fatal("a spooled result did not settle")
	}
	if n := len(broker.results()); n != 3 {
		t.Errorf("%d publishes, want the whole budget of 3", n)
	}
	entries := readSpoolEntries(t, svc.spool.dir)
	if len(entries) != 1 || entries[0].PostId != "p-1" ||
		string(entries[0].Result) != string(body) ||
		entries[0].Attempts != 0 {
		t.Errorf("spool %+v, want the unchanged body under p-1 with no attempt counted", entries)
	}
	if has(notifier.all(), "AgentPostbackFailed:p-1") != 1 {
		t.Errorf("notifications %v", notifier.all())
	}
}

func TestSendPostbackWithRetry_APublishThatFailsOnceIsDeliveredOnTheRetry(t *testing.T) {
	broker := &resultsBroker{
		failures: []error{errors.New("connection lost before Publish completed")},
	}
	svc := svcWithBroker(broker)
	svc.spool = newPostbackSpool(t.TempDir(), 0, 0, 0, hclog.NewNullLogger())

	if !svc.sendPostbackWithRetry(
		context.Background(),
		&interpreter.Message{PostId: "p-1"},
		resultsTopicDevice(),
		[]byte(`{}`),
		hclog.NewNullLogger(),
		&recordingNotifierWrapper{},
	) {
		t.Fatal("not settled")
	}
	if n := len(broker.results()); n != 2 {
		t.Errorf("%d publishes, want 2", n)
	}
	if entries := readSpoolEntries(t, svc.spool.dir); len(entries) != 0 {
		t.Errorf("a delivered result was spooled: %+v", entries)
	}
}

func TestFlushPostbackSpool_PublishesTheSpooledResultsOldestFirst(t *testing.T) {
	svc := svcWithBroker(nil)
	svc.spool = newPostbackSpool(t.TempDir(), 0, 0, 0, hclog.NewNullLogger())
	base := time.Now()
	for i, id := range []string{"first", "second"} {
		if err := svc.spool.enqueue(spoolEntry{
			PostId:    id,
			Result:    []byte(`{"output":"` + id + `"}`),
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	device := resultsTopicDevice()

	// While no cycle is subscribed nothing is published and nothing counted.
	svc.flushPostbackSpool(context.Background(), device, hclog.NewNullLogger(), nil)
	entries := readSpoolEntries(t, svc.spool.dir)
	if len(entries) != 2 || entries[0].Attempts != 0 || entries[1].Attempts != 0 {
		t.Fatalf("spool after a flush with no broker: %+v", entries)
	}

	broker := &resultsBroker{}
	svc.resultsConn.Store(&resultsClient{client: broker})
	svc.flushPostbackSpool(context.Background(), device, hclog.NewNullLogger(), nil)
	got := broker.results()
	if len(got) != 2 {
		t.Fatalf("%d publishes, want 2", len(got))
	}
	for i, want := range []string{"first", "second"} {
		postID, result := envelopeOf(t, got[i].payload)
		if got[i].topic != "agents/dev-1/results" || postID != want ||
			string(result) != `{"output":"`+want+`"}` {
			t.Errorf("publish %d: %+v", i, got[i])
		}
	}
	if entries := readSpoolEntries(t, svc.spool.dir); len(entries) != 0 {
		t.Errorf("published entries are still spooled: %+v", entries)
	}
}

// The replay's reports take the same path: a command a stopped process had
// started is reported interrupted, and one a cancel reached before it started
// is reported cancelled, both on the topic. An expired entry is discarded
// with a notification and posts nothing on either path.
func TestReplayJournal_ReportsReachTheResultsTopic(t *testing.T) {
	svc := svcWithJournal(t, &countingExecutor{})
	svc.PostbackMaxAttempts = 1
	svc.PostbackBaseRetryBackoff = time.Millisecond
	broker := &resultsBroker{}
	svc.resultsConn.Store(&resultsClient{client: broker})

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	svc.journal.now = func() time.Time { return now }
	expiredPayload := postbackPayload("echo old", "id:expired")
	if _, err := svc.journal.put(journalKey(expiredPayload), expiredPayload); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	startedPayload := postbackPayload("echo started", "id:started")
	if _, err := svc.journal.put(journalKey(startedPayload), startedPayload); err != nil {
		t.Fatal(err)
	}
	if err := svc.journal.markStarted(journalKey(startedPayload)); err != nil {
		t.Fatal(err)
	}
	cancelledPayload := postbackPayload("echo cancelled", "id:cancelled")
	if _, err := svc.journal.put(journalKey(cancelledPayload), cancelledPayload); err != nil {
		t.Fatal(err)
	}
	if marked, err := svc.journal.cancelQueued(
		journalKey(cancelledPayload),
	); !marked ||
		err != nil {
		t.Fatalf("cancelQueued: %t, %v", marked, err)
	}

	q := newCycleQueue(4)
	fresh, expired := svc.snapshotJournal(hclog.NewNullLogger())
	svc.replayJournal(
		context.Background(),
		fresh,
		expired,
		q,
		4,
		resultsTopicDevice(),
		hclog.NewNullLogger(),
		&recordingNotifierWrapper{},
	)

	got := map[string]map[string]any{}
	for _, p := range broker.results() {
		if p.topic != "agents/dev-1/results" {
			t.Errorf("published to %s", p.topic)
		}
		postID, result := envelopeOf(t, p.payload)
		var body map[string]any
		if err := json.Unmarshal(result, &body); err != nil {
			t.Fatalf("result %s: %v", result, err)
		}
		got[postID] = body
	}
	if len(got) != 2 {
		t.Fatalf("published %v, want the interrupted and the cancelled reports", got)
	}
	if got["id:started"]["interrupted"] != true {
		t.Errorf("id:started: %v, want interrupted", got["id:started"])
	}
	if got["id:cancelled"]["cancelled"] != true {
		t.Errorf("id:cancelled: %v, want cancelled", got["id:cancelled"])
	}
	for _, payload := range [][]byte{startedPayload, cancelledPayload} {
		if !fileExists(svc.journal.donePath(journalKey(payload))) {
			t.Errorf("%s was not completed after its report was published", payload)
		}
	}
}

// With a results topic the engine probes give way to one advisory line and
// the spool's size; nothing is dialled or published. A topic the service
// would ignore is named, and the HTTPS path it falls back to is checked.
func TestRunEngineTest_AResultsTopicReplacesTheEngineProbes(t *testing.T) {
	sections, _ := captureDiagnostic(t)
	dialer := &mockTLSDialer{}
	target := agentInfo{OrgId: "org-1", DataDir: t.TempDir()}
	device := resultsTopicDevice()
	target.Device = &device

	checks := recordChecks(func() { runEngineTestWith(target, dialer, time.Now()) })
	if len(dialer.calls) != 0 {
		t.Errorf("dialled %v", dialer.calls)
	}
	names := make([]string, 0, len(checks))
	for _, c := range checks {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != checkEngineResultsTopic+","+checkEngineSpool {
		t.Fatalf("checks %v, want the results topic and the spool", names)
	}
	if c := checks[0]; !c.OK || !c.Advisory ||
		c.Detail != "Results go to the broker topic agents/dev-1/results" ||
		c.Fields["topic"] != "agents/dev-1/results" {
		t.Errorf("results topic check %+v", c)
	}
	if !strings.Contains(sections.String(), "Results go to the broker topic agents/dev-1/results") {
		t.Errorf("output:\n%s", sections.String())
	}

	device.RewstEngineHost = "engine.example"
	device.PostbackURL = "https://results.example/{post_id}"
	checks = recordChecks(func() { runEngineTestWith(target, dialer, time.Now()) })
	if len(checks) == 0 || checks[0].Name != checkEngineResultsTopic || checks[0].OK ||
		!checks[0].Advisory || !strings.Contains(checks[0].Detail, "is invalid and is ignored") {
		t.Fatalf("an ignored topic: %+v", checks)
	}
	found := false
	for _, c := range checks {
		found = found || c.Name == checkEngineReachable
	}
	if !found {
		t.Errorf("the HTTPS path was not checked: %+v", checks)
	}
}

// The cycle hands its client to the results path once it has subscribed and
// takes it back before it disconnects.
func TestExecute_TheSubscribedCycleCarriesTheResults(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.json")
	logPath := filepath.Join(tmpDir, "test.log")
	device := resultsTopicDevice()
	device.MqttCommandTopic = "fleet/{device_id}/commands"
	device.MqttResultsTopic = "fleet/{device_id}/results"
	device.LoggingLevel = "info"
	device.DisableAutoUpdates = true
	configBytes, _ := json.Marshal(device)
	if err := os.WriteFile(configPath, configBytes, utils.DefaultFileMod); err != nil {
		t.Fatal(err)
	}

	client := &recordingMQTTClient{}
	origNewClient := inmqtt.NewClient
	inmqtt.NewClient = func(*pahomqtt.ClientOptions) pahomqtt.Client { return client }
	defer func() { inmqtt.NewClient = origNewClient }()

	svc := &serviceContext{
		ConfigFile:    configPath,
		LogFile:       logPath,
		OrgId:         "test-org",
		Executor:      &mockExecutor{},
		updatesDir:    filepath.Join(tmpDir, "updates"),
		healthFileDir: tmpDir,
	}
	stop := make(chan struct{})
	running := make(chan struct{}, 1)
	done := make(chan service.ServiceExitCode, 1)
	go func() { done <- svc.Execute(stop, running) }()

	var held *resultsClient
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && held == nil {
		held = svc.resultsConn.Load()
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval inside a bounded wait
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not exit within timeout")
	}

	logBytes, _ := os.ReadFile(logPath)
	if held == nil || held.client != client {
		t.Fatalf("the subscribed cycle's client was not handed over:\n%s", logBytes)
	}
	if svc.resultsConn.Load() != nil {
		t.Error("the client was still held after the cycle ended")
	}
	if !strings.Contains(
		string(logBytes),
		"Command results are published to the broker: topic=fleet/dev-1/results qos=1",
	) {
		t.Errorf("the start did not name the results topic:\n%s", logBytes)
	}
}
