package main

import (
	"context"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

// validTopics returns device with a saved mqtt_reported_topic,
// mqtt_status_topic (sc-143992) or mqtt_desired_topic (sc-143995) that is not
// valid cleared - nothing is published there, or read from it - with one
// Error each. A valid one is named once, {device_id} substituted. An empty
// one is off: the install fills the defaults in, so a configuration saved
// before the fields existed keeps using none of them.
func validTopics(device agent.Device, logger hclog.Logger) agent.Device {
	if err := device.ValidateReportedTopic(); err != nil {
		logger.Error(
			"Ignoring the configured mqtt_reported_topic; the agent's state is not published",
			"error", err,
		)
		device.MqttReportedTopic = ""
	}
	if err := device.ValidateStatusTopic(); err != nil {
		logger.Error(
			"Ignoring the configured mqtt_status_topic; the agent's presence is not published",
			"error", err,
		)
		device.MqttStatusTopic = ""
	}
	if err := device.ValidateDesiredTopic(); err != nil {
		logger.Error(
			"Ignoring the configured mqtt_desired_topic; no runtime settings are read from the broker",
			"error",
			err,
		)
		device.MqttDesiredTopic = ""
	}
	if topic := device.ReportedTopic(); topic != "" {
		logger.Info("The agent's state is published to the broker, retained",
			"topic", topic, "qos", mqtt.StateQoS)
	}
	if topic := device.StatusTopic(); topic != "" {
		logger.Info("The agent's presence is published to the broker, retained",
			"topic", topic, "qos", mqtt.StateQoS)
	}
	if topic := device.DesiredTopic(); topic != "" {
		logger.Info("Runtime settings are read from the broker",
			"topic", topic, "qos", mqtt.DesiredQoS)
	}
	return device
}

// announceOnline publishes the online presence for a cycle that subscribed
// at since, and tries again every retry until the broker acknowledges it or
// the cycle ends: the retained message before it may say offline, the last
// will of the connection this one replaces. The first failure is logged.
func announceOnline(
	ctx context.Context,
	client mqtt.Client,
	topic string,
	since time.Time,
	retry time.Duration,
	logger hclog.Logger,
) {
	online := mqtt.Presence{
		Online:       true,
		Since:        since.UTC().Format(time.RFC3339),
		AgentVersion: version.Version,
	}
	for failed := false; ; failed = true {
		err := mqtt.PublishState(client, topic, online, utils.MqttPublishTimeout, ctx.Done())
		if err == nil {
			logger.Info("Presence published", "topic", topic, "online", true)
			return
		}
		if ctx.Err() != nil {
			return
		}
		if !failed {
			logger.Warn(
				"Failed to publish the agent's presence; trying again until it arrives",
				"topic", topic,
				"retry_in", retry,
				"error", err,
			)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// announceOffline publishes the presence of a cycle about to disconnect that
// no command can reach afterwards: the service is stopping, the broker
// refused the command subscription (sc-149475), or the agent is reconnecting
// to apply a setting (sc-151163). The DISCONNECT that follows
// makes the broker discard the last will, so without this the retained
// presence would keep saying what it said before - online, after a stop or a
// reconnect the agent itself asked for. The wait is bounded like the
// unsubscribe beside it: a stop never hangs on the broker.
func announceOffline(client mqtt.Client, topic, reason string, logger hclog.Logger) {
	if !client.IsConnected() {
		// The broker publishes, or has published, the last will.
		return
	}
	err := mqtt.PublishState(
		client,
		topic,
		mqtt.Presence{Online: false, Reason: reason},
		utils.MqttUnsubscribeTimeout,
		nil,
	)
	if err != nil {
		logger.Warn(
			"Failed to publish that the agent is offline; its retained presence may still say online",
			"topic",
			topic,
			"reason",
			reason,
			"error",
			err,
		)
		return
	}
	logger.Info("Presence published", "topic", topic, "online", false, "reason", reason)
}
