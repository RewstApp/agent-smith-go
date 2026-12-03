package main

import (
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

// genericBrokerSkips names what only IoT Hub provides and a generic MQTT
// broker's connection therefore goes without (sc-139471). Mapping the twin's
// features onto plain topics is a follow-up.
var genericBrokerSkips = []string{
	"SAS token renewal",
	"device twin reported properties (agent_version, release_channel)",
	"runtime settings from the twin's desired properties and their settings_ack",
	"fleet-health and command-progress publishes (health.json is still written)",
}

// noteGenericBroker logs, once per process, the IoT Hub features a connection
// to a generic MQTT broker skips, so their absence reads as configuration
// rather than as a fault.
func (svc *serviceContext) noteGenericBroker(logger hclog.Logger) {
	if !svc.genericNoted.CompareAndSwap(false, true) {
		return
	}
	logger.Info(
		"Connected to a generic MQTT broker; IoT Hub features are skipped",
		"skipped", genericBrokerSkips,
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
