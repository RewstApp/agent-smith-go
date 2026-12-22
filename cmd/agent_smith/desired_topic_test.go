package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

// Runtime settings from a generic broker's retained document (sc-143995).

const testDesiredTopic = "agents/dev-1/desired"

// settingsBroker is a stateBroker that holds a retained settings document:
// delivered on every subscribe to its topic, and to the live subscriber when
// it is replaced.
type settingsBroker struct {
	stateBroker
	docMu    sync.Mutex
	retained []string
	handlers map[string]pahomqtt.MessageHandler
	// refusals is how many subscriptions to the settings topic are refused
	// the way paho reports it: no error, return code 0x80.
	refusals atomic.Int32
	acked    atomic.Int32
}

type brokerMessage struct {
	twinMessage
	acked *atomic.Int32
}

func (m *brokerMessage) Ack() { m.acked.Add(1) }

type subscribeToken struct {
	mockMQTTToken
	result map[string]byte
}

func (t *subscribeToken) Result() map[string]byte { return t.result }

func (b *settingsBroker) deliver(topic, payload string) {
	b.docMu.Lock()
	handler := b.handlers[topic]
	b.docMu.Unlock()
	if handler != nil {
		handler(b, &brokerMessage{
			twinMessage: twinMessage{topic: topic, payload: []byte(payload)}, acked: &b.acked,
		})
	}
}

// retain replaces the retained document, as mosquitto_pub -r does.
func (b *settingsBroker) retain(doc string) {
	b.docMu.Lock()
	b.retained = []string{doc}
	b.docMu.Unlock()
	b.deliver(testDesiredTopic, doc)
}

func (b *settingsBroker) Subscribe(
	topic string,
	qos byte,
	handler pahomqtt.MessageHandler,
) pahomqtt.Token {
	b.record(stateOp{what: "subscribe", topic: topic, qos: qos})
	if topic == testDesiredTopic && b.refusals.Add(-1) >= 0 {
		return &subscribeToken{result: map[string]byte{topic: 0x80}}
	}
	b.docMu.Lock()
	if b.handlers == nil {
		b.handlers = map[string]pahomqtt.MessageHandler{}
	}
	b.handlers[topic] = handler
	docs := b.retained
	b.docMu.Unlock()
	if topic == testDesiredTopic {
		for _, doc := range docs {
			b.deliver(topic, doc)
		}
	}
	return &subscribeToken{result: map[string]byte{topic: qos}}
}

// count is how many operations of a kind named topic.
func (b *settingsBroker) count(what, topic string) int {
	n := 0
	for _, op := range b.operations() {
		if op.what == what && op.topic == topic {
			n++
		}
	}
	return n
}

// acks is settings_ack in the document last published, the retained one.
func (b *settingsBroker) acks(t *testing.T) map[string]inmqtt.SettingAck {
	t.Helper()
	published := b.on(testReportedTopic)
	if len(published) == 0 {
		return nil
	}
	var props inmqtt.ReportedProperties
	if err := json.Unmarshal([]byte(published[len(published)-1].payload), &props); err != nil {
		t.Fatal(err)
	}
	if props.Health == nil || props.Commands == nil {
		t.Fatalf("not the whole document: %s", published[len(published)-1].payload)
	}
	return props.SettingsAck
}

func settingsDevice() agent.Device {
	device := stateDevice()
	device.MqttDesiredTopic = agent.DefaultMqttDesiredTopic
	return device
}

func savedDevice(t *testing.T, dir string) agent.Device {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var device agent.Device
	if err := json.Unmarshal(data, &device); err != nil {
		t.Fatal(err)
	}
	return device
}

// The retained document applies on the subscribe, is acknowledged in the
// reported document and kept in config.json; its replacement is the whole
// desired state again, so a key it leaves out is cleared.
func TestExecute_AGenericBrokersSettingsDocument(t *testing.T) {
	client := &settingsBroker{retained: []string{
		`{"$version":3,"logging_level":"debug","command_timeout_seconds":300,` +
			`"worker_count":"ten","maxoutput":1}`,
	}}
	_, stop, dir := runStateService(t, settingsDevice(), client)
	waitUntil(t, "the acknowledgement", func() bool { return len(client.acks(t)) == 4 })

	want := map[string]inmqtt.SettingAck{
		"logging_level":           {Value: json.RawMessage(`"debug"`), Status: "applied"},
		"command_timeout_seconds": {Value: json.RawMessage(`300`), Status: "applied"},
		"worker_count":            {Value: json.RawMessage(`10`), Status: "rejected"},
		"maxoutput":               {Value: json.RawMessage(`null`), Status: "unsupported"},
	}
	for key, w := range want {
		got := client.acks(t)[key]
		if got.Status != w.Status || string(got.Value) != string(w.Value) ||
			got.DesiredVersion != 3 {
			t.Errorf("settings_ack.%s = %+v, want %s %s at version 3", key, got, w.Status, w.Value)
		}
	}
	saved := savedDevice(t, dir)
	if saved.LoggingLevel != "debug" || saved.CommandTimeoutSeconds == nil ||
		*saved.CommandTimeoutSeconds != 300 || saved.WorkerCount != nil ||
		saved.MqttPassword != "secret" {
		t.Errorf("config.json: %+v", saved)
	}

	client.retain(`{"$version":4,"logging_level":"debug"}`)
	waitUntil(t, "the cleared key", func() bool {
		return client.acks(t)["command_timeout_seconds"].Status == settingCleared
	})
	acks := client.acks(t)
	if got := acks["command_timeout_seconds"]; string(got.Value) != "300" ||
		got.DesiredVersion != 4 {
		t.Errorf("a cleared key must name the value kept: %+v", got)
	}
	if acks["logging_level"].Status != settingApplied ||
		acks["worker_count"].Status != settingCleared {
		t.Errorf("acknowledgements of the second document: %+v", acks)
	}
	if _, kept := acks["maxoutput"]; kept {
		t.Error("an unknown key no longer in the document is still acknowledged")
	}

	// Nothing but the acknowledgements changed, and --diagnostic's copy of the
	// document follows them.
	waitUntil(t, "health.json to follow the acknowledgements", func() bool {
		h, err := readHealthFileFrom(dir)
		return err == nil && h.SettingsAck["command_timeout_seconds"].Status == settingCleared
	})

	if got := client.acked.Load(); got != 2 {
		t.Errorf("%d of 2 documents were acknowledged to the broker", got)
	}
	for _, op := range client.operations() {
		if op.what == "subscribe" && op.topic == testDesiredTopic && op.qos != 1 {
			t.Errorf("subscribed at QoS %d", op.qos)
		}
	}
	log := stop()
	for _, want := range []string{
		"Runtime settings are read from the broker: topic=" + testDesiredTopic + " qos=1",
		"Subscribed to runtime settings: topic=" + testDesiredTopic,
		"Applied runtime settings from the broker",
		"Rejected a runtime setting from the broker; the value in effect is kept: setting=worker_count",
		"Read the settings document from the broker; no setting changed: desired_version=4",
		"[DEBUG]",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log has no %q:\n%s", want, log)
		}
	}
	for _, unwanted := range []string{"device twin", "mqtt_desired_topic is not set"} {
		if strings.Contains(log, unwanted) {
			t.Errorf("the log says %q:\n%s", unwanted, log)
		}
	}
}

// worker_count and proxy_url end the connection cycle, once: the document
// the broker delivers again to the next one changes nothing. The command that
// was running is not interrupted, and the proxy's password reaches neither
// the reported document nor the log.
func TestExecute_SettingsThatReconnectLeaveARunningCommandAlone(t *testing.T) {
	client := &settingsBroker{}
	started, release := make(chan struct{}), make(chan struct{})
	var interrupted atomic.Bool
	exec := &funcExecutor{fn: func(ctx context.Context) []byte {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			interrupted.Store(true)
		}
		return []byte(`{}`)
	}}
	device := settingsDevice()
	device.DisableAgentPostback = true
	_, stop, dir := runStateService(t, device, client, func(svc *serviceContext) {
		svc.Executor = exec
	})
	waitUntil(t, "the subscriptions", func() bool {
		return client.count("subscribe", testDesiredTopic) == 1
	})
	client.deliver("agents/dev-1/commands", `{"post_id":"run-1","commands":"ZQBjAGgAbwA="}`)
	<-started

	client.retain(`{"worker_count":4,"proxy_url":"http://agent:hunter2@127.0.0.1:3128"}`)
	waitUntil(t, "the next connection's subscription", func() bool {
		return client.count("subscribe", testDesiredTopic) == 2
	})
	waitUntil(t, "the acknowledgement", func() bool {
		acks := client.acks(t)
		return acks["worker_count"].Status == settingApplied &&
			acks["proxy_url"].Status == settingApplied
	})
	if got := string(client.acks(t)["proxy_url"].Value); !strings.Contains(got, "agent:xxxxx@") {
		t.Errorf("the acknowledged proxy_url is %s", got)
	}
	if interrupted.Load() {
		t.Error("the running command was cancelled")
	}
	close(release)
	if saved := savedDevice(t, dir); *saved.WorkerCount != 4 ||
		saved.ProxyURL != "http://agent:hunter2@127.0.0.1:3128" {
		t.Errorf("config.json: worker_count %v, proxy_url %q", saved.WorkerCount, saved.ProxyURL)
	}
	log := stop()
	if n := client.count("subscribe", testDesiredTopic); n != 2 {
		t.Errorf("subscribed %d times; the redelivered document must not end the cycle again", n)
	}
	if strings.Contains(log, "hunter2") {
		t.Errorf("the proxy's password is in the log:\n%s", log)
	}
	for _, op := range client.operations() {
		if strings.Contains(op.payload, "hunter2") {
			t.Errorf("the proxy's password was published: %+v", op)
		}
	}
}

func newDocumentTestService(t *testing.T) (*serviceContext, func(doc string) string) {
	t.Helper()
	svc, _ := newSettingsTestService(t, settingsTestConfig)
	svc.settingsAcked = make(chan struct{}, 1)
	return svc, func(doc string) string {
		var buf bytes.Buffer
		svc.applySettingsDocument(
			context.Background(),
			[]byte(doc), hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Debug}),
		)
		return buf.String()
	}
}

// woken reports whether the reporter was told to publish, once.
func woken(svc *serviceContext) bool {
	select {
	case <-svc.settingsAcked:
		return true
	default:
		return false
	}
}

func TestApplySettingsDocument_VersionRules(t *testing.T) {
	svc, apply := newDocumentTestService(t)
	timeout := func() int { return *svc.currentDevice().CommandTimeoutSeconds }

	apply(`{"$version":5,"command_timeout_seconds":50}`)
	if timeout() != 50 || !woken(svc) {
		t.Fatalf("the first document: timeout %d", timeout())
	}
	// The same document again, as every reconnect delivers it.
	log := apply(`{"$version":5,"command_timeout_seconds":50}`)
	if woken(svc) || !strings.Contains(log, "no setting changed") {
		t.Errorf("an unchanged document woke the reporter, or was not logged:\n%s", log)
	}
	// The same version, edited without raising it.
	if apply(`{"$version":5,"command_timeout_seconds":55}`); timeout() != 55 || !woken(svc) {
		t.Errorf("a document at the applied version was skipped: timeout %d", timeout())
	}

	log = apply(`{"$version":4,"command_timeout_seconds":40}`)
	acks := svc.settingsAcks()
	if timeout() != 55 || !woken(svc) || acks[documentAckKey].Status != settingRejected ||
		acks[documentAckKey].DesiredVersion != 4 ||
		acks["command_timeout_seconds"].DesiredVersion != 5 {
		t.Errorf("an older document: timeout %d, acknowledged %+v", timeout(), acks)
	}
	if !strings.Contains(log, "[WARN]") || !strings.Contains(log, "applied_version=5") {
		t.Errorf("an older document was not warned about:\n%s", log)
	}

	// Without a version it applies, and does not move the version back.
	apply(`{"command_timeout_seconds":60}`)
	acks = svc.settingsAcks()
	if _, refused := acks[documentAckKey]; timeout() != 60 || refused ||
		acks["command_timeout_seconds"].DesiredVersion != 0 {
		t.Errorf("a document without a version: timeout %d, acknowledged %+v", timeout(), acks)
	}
	if apply(`{"$version":4,"command_timeout_seconds":40}`); timeout() != 60 {
		t.Errorf("the applied version moved back: timeout %d", timeout())
	}
}

// A document that cannot be applied changes nothing, is one Error, and says
// why beside the acknowledgements of the one still in effect.
func TestApplySettingsDocument_RefusesWhatItCannotRead(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"not JSON":         {`{"command_timeout_seconds":60`, "not a JSON object"},
		"an array":         {`[]`, "not a JSON object"},
		"null":             {`null`, "not a JSON object: null"},
		"a text version":   {`{"$version":"6","command_timeout_seconds":60}`, "invalid $version"},
		"a fraction":       {`{"$version":6.5,"command_timeout_seconds":60}`, "invalid $version"},
		"larger than read": {`{"x":"` + strings.Repeat("a", maxDesiredBytes) + `"}`, "at most 32768 are read"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, apply := newDocumentTestService(t)
			apply(`{"$version":5,"command_timeout_seconds":50}`)
			log := apply(tc.doc)
			acks := svc.settingsAcks()
			if *svc.currentDevice().CommandTimeoutSeconds != 50 ||
				acks["command_timeout_seconds"].Status != settingApplied {
				t.Errorf("a refused document changed the settings: %+v", acks)
			}
			if got := acks[documentAckKey]; got.Status != settingRejected ||
				!strings.Contains(got.Detail, tc.want) {
				t.Errorf("settings_ack.%s = %+v, want %q", documentAckKey, got, tc.want)
			}
			if strings.Count(log, "[ERROR]") != 1 {
				t.Errorf("want one Error:\n%s", log)
			}
			// The next good one replaces the refusal.
			apply(`{"$version":6,"command_timeout_seconds":70}`)
			if _, kept := svc.settingsAcks()[documentAckKey]; kept {
				t.Error("the refusal outlived the document it was about")
			}
		})
	}

	// The first document there ever was.
	svc, apply := newDocumentTestService(t)
	apply(`nope`)
	if acks := svc.settingsAcks(); len(acks) != 1 || !woken(svc) {
		t.Errorf("acknowledged %+v", acks)
	}
}

// Removing the retained message (an empty payload) clears every key and keeps
// the values; with nothing to clear it is nothing to report.
func TestApplySettingsDocument_RemovedDocumentClearsEveryKey(t *testing.T) {
	svc, apply := newDocumentTestService(t)
	if apply(
		``,
	); svc.reportedBase().SettingsAck != nil && len(svc.settingsAcks()) != 0 ||
		woken(svc) {
		t.Errorf("an empty topic was acknowledged: %+v", svc.settingsAcks())
	}
	apply(`{"$version":5,"command_timeout_seconds":50,"worker_count":0,"junk":1}`)
	for range 2 { // and it stays cleared
		apply(``)
		acks := svc.settingsAcks()
		if len(acks) != 2 || acks["command_timeout_seconds"].Status != settingCleared ||
			acks["worker_count"].Status != settingCleared {
			t.Errorf("acknowledged %+v, want both settings cleared", acks)
		}
	}
	if got := *svc.currentDevice().CommandTimeoutSeconds; got != 50 {
		t.Errorf("the value in effect changed to %d", got)
	}
}

// A refused subscription is logged once and tried again; with more documents
// than the backlog holds, the newest is the one that stays.
func TestDesiredTopicLoop_RetriesTheSubscriptionAndKeepsTheNewest(t *testing.T) {
	svc, _ := newDocumentTestService(t)
	client := &settingsBroker{}
	client.refusals.Store(2)
	for n := 1; n <= 3*desiredBacklog; n++ {
		client.retained = append(
			client.retained, fmt.Sprintf(`{"$version":%d,"command_timeout_seconds":%d}`, n, 100+n),
		)
	}
	var buf syncBuffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	device := settingsDevice()
	one := 1
	device.HealthReportIntervalSeconds = &one
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.desiredTopicLoop(ctx, client, device, logger)
	}()
	waitUntil(t, "the newest document", func() bool {
		return *svc.currentDevice().CommandTimeoutSeconds == 100+3*desiredBacklog
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop outlived the cycle")
	}
	log := buf.String()
	if strings.Count(log, "Runtime settings from the broker are unavailable") != 1 ||
		!strings.Contains(log, "the broker refused the subscription") {
		t.Errorf("the refusal must be logged once:\n%s", log)
	}
	if n := client.count("subscribe", testDesiredTopic); n != 3 {
		t.Errorf("subscribed %d times, want 3", n)
	}
}

// An acknowledgement that lands inside the spacing floor, beside a finished
// command whose own publish would not go out, is still published; and one
// the broker did not acknowledge goes out with the next report.
func TestHealthLoop_PublishesTheAcknowledgements(t *testing.T) {
	svc, _ := newHealthTestService(t)
	svc.publishHealth = nil
	svc.settingsAcked = make(chan struct{}, 1)
	svc.setLiveDevice(settingsDevice())
	client := &settingsBroker{}
	client.failures = map[string][]error{
		testReportedTopic: {nil, context.DeadlineExceeded},
	}
	device := settingsDevice()
	one := 1
	device.HealthReportIntervalSeconds = &one
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	svc.reportHealth(ctx, client, &mockNotifierWrapper{}, hclog.NewNullLogger(), reportConnected)
	go func() {
		defer close(done)
		svc.healthLoop(ctx, client, device, &mockNotifierWrapper{}, hclog.NewNullLogger())
	}()
	waitUntil(t, "the reporter", func() bool {
		svc.healthMu.Lock()
		defer svc.healthMu.Unlock()
		return svc.healthKick != nil
	})
	svc.kickHealth()
	svc.setSettingsAcks(map[string]inmqtt.SettingAck{"syslog": {Status: settingApplied}})
	waitUntil(t, "the acknowledgement after a failed publish", func() bool {
		return len(client.on(testReportedTopic)) >= 3
	})
	cancel()
	<-done
	for i, op := range client.on(testReportedTopic)[1:3] {
		if !strings.Contains(op.payload, `"settings_ack":{"syslog":`) {
			t.Errorf("publish %d carries no acknowledgement: %s", i+2, op.payload)
		}
	}
	if h, err := readHealthFileFrom(svc.healthDir()); err != nil || len(h.SettingsAck) != 1 {
		t.Errorf("health.json is not what was published: %+v %v", h, err)
	}
}
