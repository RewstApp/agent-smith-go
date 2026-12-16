package agent

import (
	"strings"
	"testing"
)

func TestStateTopics(t *testing.T) {
	d := genericDevice()
	d.DeviceId = "web-01"
	if d.ReportedTopic() != "" || d.StatusTopic() != "" {
		t.Errorf("unset topics must be off, got %q and %q", d.ReportedTopic(), d.StatusTopic())
	}
	d.MqttReportedTopic = DefaultMqttReportedTopic
	d.MqttStatusTopic = "fleet/{device_id}/{device_id}/up"
	if got := d.ReportedTopic(); got != "agents/web-01/reported" {
		t.Errorf("reported topic %q", got)
	}
	if got := d.StatusTopic(); got != "fleet/web-01/web-01/up" {
		t.Errorf("status topic %q", got)
	}
	d.Broker = BrokerAzureIotHub
	if d.ReportedTopic() != "" || d.StatusTopic() != "" {
		t.Error("IoT Hub has the device twin; it has no state topics")
	}
}

func TestValidateStateTopics(t *testing.T) {
	cases := []struct {
		name     string
		change   func(*Device)
		reported string
		status   string
	}{
		{name: "both unset", change: func(*Device) {}},
		{name: "the defaults", change: func(d *Device) {
			d.MqttReportedTopic, d.MqttStatusTopic = DefaultMqttReportedTopic, DefaultMqttStatusTopic
		}},
		{
			name: "on IoT Hub",
			change: func(d *Device) {
				d.Broker = ""
				d.MqttReportedTopic, d.MqttStatusTopic = "a/r", "a/s"
			},
			reported: `mqtt_reported_topic needs broker "mqtt"`,
			status:   `mqtt_status_topic needs broker "mqtt"`,
		},
		{
			name: "wildcards",
			change: func(d *Device) {
				d.MqttReportedTopic, d.MqttStatusTopic = "a/+/reported", "a/#"
			},
			reported: "holds a wildcard (+ or #); the state is published to one topic",
			status:   "holds a wildcard (+ or #); the presence is published to one topic",
		},
		{
			name: "topics the command subscription receives",
			change: func(d *Device) {
				d.MqttCommandTopic = "agents/{device_id}/#"
				d.MqttReportedTopic, d.MqttStatusTopic = DefaultMqttReportedTopic, DefaultMqttStatusTopic
			},
			reported: "the agent would read its own state as commands",
			status:   "the agent would read its own presence as commands",
		},
		{
			name: "one topic for both",
			change: func(d *Device) {
				d.MqttReportedTopic, d.MqttStatusTopic = "a/{device_id}", "a/{device_id}"
			},
			reported: "mqtt_reported_topic and mqtt_status_topic are both",
			status:   "mqtt_status_topic and mqtt_reported_topic are both",
		},
		{
			name: "the results topic",
			change: func(d *Device) {
				d.MqttResultsTopic = "a/out"
				d.MqttReportedTopic, d.MqttStatusTopic = "a/out", "a/status"
			},
			reported: "mqtt_reported_topic and mqtt_results_topic are both",
		},
		{
			name: "empty once substituted",
			change: func(d *Device) {
				d.DeviceId = ""
				d.MqttReportedTopic, d.MqttStatusTopic = "{device_id}", "a/status"
			},
			reported: "mqtt_reported_topic is empty once {device_id} is substituted",
		},
		{
			name: "too long, and a NUL",
			change: func(d *Device) {
				d.MqttReportedTopic, d.MqttStatusTopic = strings.Repeat("a", 65536), "a/\x00"
			},
			reported: "mqtt_reported_topic is 65536 bytes; MQTT allows 65535",
			status:   "is not a valid MQTT topic",
		},
	}
	check := func(t *testing.T, what string, err error, want string) {
		t.Helper()
		if want == "" && err != nil {
			t.Errorf("%s refused: %v", what, err)
		}
		if want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want an error containing %q", what, err, want)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := genericDevice()
			tc.change(&d)
			check(t, "reported", d.ValidateReportedTopic(), tc.reported)
			check(t, "status", d.ValidateStatusTopic(), tc.status)
		})
	}
}

func TestWithStateTopicDefaults(t *testing.T) {
	got, left := genericDevice().WithStateTopicDefaults()
	if got.MqttReportedTopic != DefaultMqttReportedTopic ||
		got.MqttStatusTopic != DefaultMqttStatusTopic || len(left) != 0 {
		t.Errorf("defaults %q, %q, left out %v", got.MqttReportedTopic, got.MqttStatusTopic, left)
	}

	named := genericDevice()
	named.MqttReportedTopic, named.MqttStatusTopic = "x/r", "x/s"
	if got, left = named.WithStateTopicDefaults(); got.MqttReportedTopic != "x/r" ||
		got.MqttStatusTopic != "x/s" || len(left) != 0 {
		t.Errorf("configured topics were replaced: %+v %v", got, left)
	}

	// A command topic that would receive the defaults installed before the
	// fields existed, and still does: without them.
	wide := genericDevice()
	wide.MqttCommandTopic = "agents/{device_id}/#"
	if got, left = wide.WithStateTopicDefaults(); got.MqttReportedTopic != "" ||
		got.MqttStatusTopic != "" || len(left) != 2 {
		t.Errorf("colliding defaults kept: %q, %q, left out %v",
			got.MqttReportedTopic, got.MqttStatusTopic, left)
	}

	// The status topic was given the reported topic's default.
	taken := genericDevice()
	taken.MqttStatusTopic = DefaultMqttReportedTopic
	if got, left = taken.WithStateTopicDefaults(); got.MqttReportedTopic != "" ||
		got.MqttStatusTopic != DefaultMqttReportedTopic || len(left) != 1 {
		t.Errorf("a default took a configured topic: %q, %q, left out %v",
			got.MqttReportedTopic, got.MqttStatusTopic, left)
	}

	hub := Device{DeviceId: "d", SharedAccessKey: "k", AzureIotHubHost: "h"}
	if got, left = hub.WithStateTopicDefaults(); got.MqttReportedTopic != "" ||
		got.MqttStatusTopic != "" || len(left) != 0 {
		t.Errorf("IoT Hub was given state topics: %+v %v", got, left)
	}
}
