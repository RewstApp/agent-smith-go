package mqtt

import (
	"encoding/json"
	"fmt"
	"time"
)

// StateQoS is the QoS the agent's state and presence are published at on a
// generic broker (sc-143992), the last will's too.
const StateQoS byte = 1

// The presence's reason while the agent is offline; the last will has none.
const (
	// StoppedReason follows a clean service stop.
	StoppedReason = "stopped"
	// SubscriptionRefusedReason says the agent is running and connected but
	// the broker refused its command subscription, so no command can reach
	// it (sc-149475).
	SubscriptionRefusedReason = "subscription_refused"
)

// Presence is the message the agent keeps, retained, on a generic broker's
// mqtt_status_topic (sc-143992), one of four:
//
//	{"online":true,"since":"<RFC 3339>","agent_version":"v1.15.0"}  after each subscribe
//	{"online":false,"reason":"stopped"}                             a clean service stop
//	{"online":false,"reason":"subscription_refused"}                a refused command subscription
//	{"online":false}                                                the last will
//
// The broker publishes the last will itself when the connection ends without
// a DISCONNECT, so a reader tells a stopped agent from a lost one by the
// reason.
type Presence struct {
	Online       bool   `json:"online"`
	Since        string `json:"since,omitempty"`
	AgentVersion string `json:"agent_version,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// PublishState publishes doc as JSON to topic, retained at StateQoS, and
// waits for the broker's PUBACK as PublishResult does. A retained message
// replaces the topic's last one whole - nothing is merged the way IoT Hub
// merges a twin PATCH - so doc is always the complete document.
func PublishState(
	client Client,
	topic string,
	doc any,
	timeout time.Duration,
	interrupt <-chan struct{},
) error {
	payload, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("failed to marshal the message: %w", err)
	}
	return publishAcknowledged(client, topic, StateQoS, true, payload, timeout, interrupt)
}
