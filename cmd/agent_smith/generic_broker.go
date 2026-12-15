package main

import (
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

// genericBrokerSkips names what only IoT Hub provides and device's
// connection to a generic MQTT broker therefore goes without (sc-139471): the
// token renewal and the runtime settings always, and the agent's state and
// presence when their topics are off (sc-143992).
func genericBrokerSkips(device agent.Device) []string {
	skips := []string{
		"SAS token renewal",
		"runtime settings from the twin's desired properties and their settings_ack",
	}
	if device.ReportedTopic() == "" {
		skips = append(
			skips,
			"the agent's reported state: version, channel, fleet health and command progress "+
				"(mqtt_reported_topic is not set; health.json is still written)",
		)
	}
	if device.StatusTopic() == "" {
		skips = append(skips, "the agent's presence (mqtt_status_topic is not set)")
	}
	return skips
}

// noteGenericBroker logs, once per process, the IoT Hub features a connection
// to a generic MQTT broker skips, so their absence reads as configuration
// rather than as a fault.
func (svc *serviceContext) noteGenericBroker(device agent.Device, logger hclog.Logger) {
	if !svc.genericNoted.CompareAndSwap(false, true) {
		return
	}
	logger.Info(
		"Connected to a generic MQTT broker; IoT Hub features are skipped",
		"skipped", genericBrokerSkips(device),
	)
}

// sasRenewal is how long a connection cycle runs before it ends to mint a
// fresh SAS token, a safety margin ahead of the token's expiry, and whether
// it renews at all: a generic MQTT broker has no token (sc-139471).
func sasRenewal(device agent.Device) (time.Duration, bool) {
	if device.GenericBroker() {
		return 0, false
	}
	lifetime := device.SasTokenLifetime()
	return lifetime - utils.SasTokenRenewMargin(lifetime), true
}
