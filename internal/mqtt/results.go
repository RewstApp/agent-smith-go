package mqtt

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

// ResultQoS is the QoS a command result is published at (sc-143991): the
// broker's PUBACK is the acknowledgement the HTTPS postback's 200 was.
const ResultQoS byte = 1

// ResultEnvelope is the message a command result is published as on a
// generic broker's results topic (sc-143991):
//
//	{"post_id":"<id>","result":<the postback body>}
//
// The body is carried byte for byte: it has no post id of its own, and a
// post id may hold '/', '+' or '#', so the id travels in the message rather
// than in the topic. A body that is not JSON - the agent never produces one -
// is carried as a JSON string, so the envelope is always JSON.
func ResultEnvelope(postID string, result []byte) []byte {
	// Marshalling a string cannot fail.
	id, _ := json.Marshal(postID)
	body := result
	if !json.Valid(body) {
		body, _ = json.Marshal(string(result))
	}
	// append grows the slice itself: no size is computed here that could
	// overflow on a huge body.
	out := append([]byte(`{"post_id":`), id...)
	out = append(out, `,"result":`...)
	out = append(out, body...)
	return append(out, '}')
}

// PublishResult publishes payload to topic at ResultQoS, not retained, and
// waits for the broker's PUBACK as publishAcknowledged does.
func PublishResult(
	client Client,
	topic string,
	payload []byte,
	timeout time.Duration,
	interrupt <-chan struct{},
) error {
	return publishAcknowledged(client, topic, ResultQoS, false, payload, timeout, interrupt)
}

// publishAcknowledged publishes payload to topic and waits for the broker's
// PUBACK: up to timeout (utils.MqttPublishTimeout when not positive), or until
// interrupt fires. Nil means the broker acknowledged it; any error means it
// may not have arrived and the caller tries again.
func publishAcknowledged(
	client Client,
	topic string,
	qos byte,
	retained bool,
	payload []byte,
	timeout time.Duration,
	interrupt <-chan struct{},
) error {
	if timeout <= 0 {
		timeout = utils.MqttPublishTimeout
	}
	token := client.Publish(topic, qos, retained, payload)
	switch WaitToken(token, timeout, interrupt) {
	case TokenTimedOut:
		return fmt.Errorf("no PUBACK from the broker within %s", timeout)
	case TokenInterrupted:
		return errors.New("abandoned waiting for the PUBACK: the service is stopping")
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("publish failed: %w", err)
	}
	return nil
}
