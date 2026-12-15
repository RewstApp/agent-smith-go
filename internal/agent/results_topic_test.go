package agent

import (
	"strings"
	"testing"
)

func resultsDevice() Device {
	return Device{
		DeviceId:         "dev-1",
		Broker:           BrokerMQTT,
		MqttBrokerURL:    "tls://broker.example:8883",
		MqttUsername:     "agent",
		MqttPassword:     "secret",
		MqttResultsTopic: "agents/{device_id}/results",
	}
}

func TestResultsTopic(t *testing.T) {
	d := resultsDevice()
	if got := d.ResultsTopic(); got != "agents/dev-1/results" {
		t.Errorf("ResultsTopic = %q, want agents/dev-1/results", got)
	}
	d.MqttResultsTopic = "fleet/{device_id}/out/{device_id}"
	if got := d.ResultsTopic(); got != "fleet/dev-1/out/dev-1" {
		t.Errorf("every {device_id} is substituted: %q", got)
	}
	d.MqttResultsTopic = ""
	if got := d.ResultsTopic(); got != "" {
		t.Errorf("unset: %q, want empty (results are POSTed)", got)
	}
	hub := Device{DeviceId: "dev-1", MqttResultsTopic: "agents/{device_id}/results"}
	if got := hub.ResultsTopic(); got != "" {
		t.Errorf("IoT Hub: %q, want empty (IoT Hub has no results topic)", got)
	}
}

func TestValidateResultsTopic(t *testing.T) {
	cases := []struct {
		name   string
		modify func(*Device)
		want   string // substring of the error; empty for valid
	}{
		{"unset", func(d *Device) { d.MqttResultsTopic = "" }, ""},
		{"unset on IoT Hub", func(d *Device) { d.Broker = ""; d.MqttResultsTopic = "" }, ""},
		{"the suggested value", func(*Device) {}, ""},
		{"a fixed topic", func(d *Device) { d.MqttResultsTopic = "results" }, ""},
		{"IoT Hub", func(d *Device) { d.Broker = "" }, `needs broker "mqtt"`},
		{
			"IoT Hub by name",
			func(d *Device) { d.Broker = BrokerAzureIotHub },
			`needs broker "mqtt"`,
		},
		{
			"beside postback_url",
			func(d *Device) { d.PostbackURL = "https://results.example/{post_id}" },
			"set one",
		},
		{"a + wildcard", func(d *Device) { d.MqttResultsTopic = "agents/+/results" }, "wildcard"},
		{
			"a # wildcard",
			func(d *Device) { d.MqttResultsTopic = "agents/{device_id}/#" },
			"wildcard",
		},
		{
			"a wildcard in the device id",
			func(d *Device) { d.DeviceId = "dev#1" },
			"wildcard",
		},
		{"empty once substituted", func(d *Device) {
			d.DeviceId = ""
			d.MqttResultsTopic = "{device_id}"
		}, "empty once {device_id} is substituted"},
		{
			"a NUL",
			func(d *Device) { d.MqttResultsTopic = "agents/\x00/results" },
			"not a valid MQTT topic",
		},
		{
			"not UTF-8",
			func(d *Device) { d.MqttResultsTopic = "agents/\xff/results" },
			"not a valid MQTT topic",
		},
		{"too long", func(d *Device) {
			d.MqttResultsTopic = strings.Repeat("a", maxTopicBytes+1)
		}, "MQTT allows 65535"},
		{
			"the command topic itself",
			func(d *Device) { d.MqttResultsTopic = DefaultMqttCommandTopic },
			"read its own results as commands",
		},
		{
			"under a command filter's #",
			func(d *Device) {
				d.MqttCommandTopic = "agents/{device_id}/#"
				d.MqttResultsTopic = "agents/{device_id}/results"
			},
			"read its own results as commands",
		},
		{
			"under a command filter's +",
			func(d *Device) {
				d.MqttCommandTopic = "agents/{device_id}/+"
				d.MqttResultsTopic = "agents/{device_id}/results"
			},
			"read its own results as commands",
		},
		{
			"beside a command filter's +",
			func(d *Device) {
				d.MqttCommandTopic = "agents/{device_id}/commands/+"
				d.MqttResultsTopic = "agents/{device_id}/results"
			},
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := resultsDevice()
			tc.modify(&d)
			err := d.ValidateResultsTopic()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("error %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestTopicMatches(t *testing.T) {
	cases := []struct {
		filter, topic string
		want          bool
	}{
		{"a/b/c", "a/b/c", true},
		{"a/b/c", "a/b/d", false},
		{"a/b", "a/b/c", false},
		{"a/b/c", "a/b", false},
		{"a/+/c", "a/b/c", true},
		{"a/+/c", "a/b/d", false},
		{"a/+", "a/b/c", false},
		{"+", "a", true},
		{"+/+", "a", false},
		{"a/#", "a/b/c", true},
		{"a/#", "a", true},
		{"a/#", "b/c", false},
		{"#", "anything/at/all", true},
		{"a/+/#", "a/b", true},
		{"/a", "/a", true},
		{"+/a", "/a", true},
		{"a/", "a", false},
	}
	for _, tc := range cases {
		if got := TopicMatches(tc.filter, tc.topic); got != tc.want {
			t.Errorf("TopicMatches(%q, %q) = %t, want %t", tc.filter, tc.topic, got, tc.want)
		}
	}
}
