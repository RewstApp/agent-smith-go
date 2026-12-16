package mqtt

import (
	"errors"
	"fmt"
	"time"
)

// DesiredQoS is the QoS a generic broker's mqtt_desired_topic is subscribed
// at (sc-143995).
const DesiredQoS byte = 1

// subackFailure is the SUBACK return code for a subscription the broker
// refused (MQTT 3.1.1 section 3.9.3).
const subackFailure byte = 0x80

// SubscribeDesired subscribes to topic, the generic broker's counterpart of
// the twin's desired properties (sc-143995), waiting at most timeout for the
// broker's acknowledgement and giving up early when interrupt fires. A
// refusal is an error here: paho completes the token without one and leaves
// the return code in its result.
//
// handler gets each message's payload - the retained document first, when the
// topic holds one, then each that replaces it - on paho's delivery goroutine
// and must not block. A message is acknowledged once handler returns: the
// document is the broker's to keep, and one left unacknowledged would take a
// place in the window commands are delivered through.
func SubscribeDesired(
	client Client,
	topic string,
	timeout time.Duration,
	interrupt <-chan struct{},
	handler func(payload []byte),
) error {
	token := client.Subscribe(topic, DesiredQoS, func(_ Client, msg Message) {
		handler(msg.Payload())
		msg.Ack()
	})
	switch WaitToken(token, timeout, interrupt) {
	case TokenTimedOut:
		return fmt.Errorf("timed out after %v waiting for the subscription", timeout)
	case TokenInterrupted:
		return errors.New("subscription abandoned: the connection cycle ended")
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("failed to subscribe: %w", err)
	}
	if granted, ok := token.(interface{ Result() map[string]byte }); ok &&
		granted.Result()[topic] == subackFailure {
		return errors.New("the broker refused the subscription; check its access rules")
	}
	return nil
}
