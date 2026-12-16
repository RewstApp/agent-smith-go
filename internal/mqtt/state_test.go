package mqtt

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
)

func TestPublishState_RetainedAtQoS1AndWhole(t *testing.T) {
	tok := newFakeToken()
	close(tok.done)
	c := &resultClient{token: tok}
	doc := ReportedProperties{
		AgentVersion:   "v1.2.3",
		ReleaseChannel: "stable",
		Health:         &Health{Plugins: []PluginHealth{}},
		Commands:       &CommandsProgress{InFlight: []CommandProgress{}},
	}
	if err := PublishState(c, "agents/d/reported", doc, time.Second, nil); err != nil {
		t.Fatalf("an acknowledged publish failed: %v", err)
	}
	if c.topic != "agents/d/reported" || c.qos != 1 || !c.retained {
		t.Errorf("published to %q at QoS %d, retained %t", c.topic, c.qos, c.retained)
	}
	want, _ := json.Marshal(doc)
	if string(c.payload) != string(want) {
		t.Errorf("payload\n got %s\nwant %s", c.payload, want)
	}
}

func TestPublishState_FailsWithoutAPuback(t *testing.T) {
	c := &resultClient{token: newFakeToken()}
	if err := PublishState(c, "t", Presence{}, 10*time.Millisecond, nil); err == nil ||
		!strings.Contains(err.Error(), "no PUBACK") {
		t.Errorf("an unacknowledged publish: %v", err)
	}
	stop := make(chan struct{})
	close(stop)
	if err := PublishState(c, "t", Presence{}, time.Minute, stop); err == nil {
		t.Error("an interrupted publish succeeded")
	}
	tok := newFakeToken()
	tok.err = errors.New("not Connected")
	close(tok.done)
	if err := PublishState(
		&resultClient{token: tok},
		"t",
		Presence{},
		time.Second,
		nil,
	); err == nil {
		t.Error("a failed publish succeeded")
	}
	if err := PublishState(c, "t", make(chan int), time.Second, nil); err == nil {
		t.Error("a document that is not JSON succeeded")
	}
}

// The three presence messages are the documented contract.
func TestPresence_Shapes(t *testing.T) {
	for want, p := range map[string]Presence{
		`{"online":true,"since":"2026-12-15T10:00:00Z","agent_version":"v1.2.3"}`: {
			Online: true, Since: "2026-12-15T10:00:00Z", AgentVersion: "v1.2.3",
		},
		`{"online":false,"reason":"stopped"}`: {Reason: StoppedReason},
		`{"online":false}`:                    {},
	} {
		if got, _ := json.Marshal(p); string(got) != want {
			t.Errorf("presence %s, want %s", got, want)
		}
	}
}

// The last will says offline, retained, on the status topic; with the topic
// off, and on IoT Hub, there is none.
func TestNewClientOptions_TheLastWill(t *testing.T) {
	device := agent.Device{
		DeviceId:        "web-01",
		Broker:          agent.BrokerMQTT,
		MqttBrokerURL:   "tls://broker.example",
		MqttUsername:    "agent",
		MqttPassword:    "s3cret",
		MqttStatusTopic: agent.DefaultMqttStatusTopic,
	}
	opts, err := NewClientOptions(device, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.WillEnabled || opts.WillTopic != "agents/web-01/status" || !opts.WillRetained ||
		opts.WillQos != 1 || string(opts.WillPayload) != `{"online":false}` {
		t.Errorf("last will %t %q retained=%t qos=%d %s", opts.WillEnabled, opts.WillTopic,
			opts.WillRetained, opts.WillQos, opts.WillPayload)
	}

	device.MqttStatusTopic = ""
	if opts, err = NewClientOptions(device, noProxy); err != nil || opts.WillEnabled {
		t.Errorf("with mqtt_status_topic off: will %t, %v", opts.WillEnabled, err)
	}

	hub := agent.Device{
		DeviceId: "web-01", SharedAccessKey: "a2V5", AzureIotHubHost: "hub.azure-devices.net",
		MqttStatusTopic: agent.DefaultMqttStatusTopic,
	}
	if opts, err = NewClientOptions(hub, noProxy); err != nil || opts.WillEnabled {
		t.Errorf("IoT Hub: will %t, %v", opts.WillEnabled, err)
	}
}

// The sizes the README gives for the reported document: a retained message
// carries it whole, and a broker drops a client whose packet is over its
// limit (1 MB on EMQX, 2,000,000 bytes on Mosquitto 2.1, 128 KB on AWS IoT
// Core by default). The last output line is at most 256 bytes, each of which
// JSON can turn into six.
func TestReportedProperties_LargestDocument(t *testing.T) {
	// Every runtime setting acknowledged with a long reason (sc-143995).
	acks := map[string]SettingAck{}
	for i := range 16 {
		acks[fmt.Sprintf("postback_base_retry_backoff_second%d", i)] = SettingAck{
			Value:          json.RawMessage(`2147483647`),
			Status:         "unsupported",
			DesiredVersion: 1 << 40,
			Detail:         strings.Repeat("d", 80),
		}
	}
	data, _ := json.Marshal(acks)
	t.Logf("16 acknowledgements: %d bytes", len(data))
	if len(data) > 4<<10 {
		t.Errorf("16 acknowledgements: %d bytes, over the 4 KB the README allows for", len(data))
	}
	size := func(commands int, line string) int {
		progress := &CommandsProgress{}
		for range commands {
			progress.InFlight = append(progress.InFlight, CommandProgress{
				PostID:         "0b1f6a52-7a0e-4b58-9d0f-3f5f0e3c9a11",
				StartedAt:      "2026-12-15T10:00:00Z",
				ElapsedSeconds: 86400,
				StdoutBytes:    1 << 40,
				StderrBytes:    1 << 40,
				LastOutputLine: line,
			})
		}
		data, err := json.Marshal(ReportedProperties{
			AgentVersion: "v1.2.3",
			Health:       &Health{LastConnectionError: strings.Repeat("e", 1024)},
			Commands:     progress,
			SettingsAck:  acks,
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(data)
	}
	plain, escaped := strings.Repeat("x", 256), strings.Repeat("<", 256)
	for _, tc := range []struct {
		name     string
		commands int
		line     string
		max      int
	}{
		{"the default 10 workers", agent.DefaultWorkerCount, escaped, 24 << 10},
		{"AWS IoT Core's 128 KB, 30 workers twice over a reconnect", 60, escaped, 128 << 10},
		{"256 workers, plain output", agent.MaxWorkerCount, plain, 128 << 10},
		{"256 workers, every byte escaped", agent.MaxWorkerCount, escaped, 500 << 10},
	} {
		got := size(tc.commands, tc.line)
		t.Logf("%s: %d bytes", tc.name, got)
		if got > tc.max {
			t.Errorf("%s: %d bytes, over the %d the README allows for", tc.name, got, tc.max)
		}
	}
}
