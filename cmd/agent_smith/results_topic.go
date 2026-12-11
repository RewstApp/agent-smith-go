package main

import (
	"context"
	"errors"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

// resultsClient is the connection cycle's MQTT client as serviceContext
// holds it for publishing results (sc-143991): a struct, so the service can
// swap it atomically and a cycle can clear only the one it stored.
type resultsClient struct {
	client mqtt.Client
}

// errNotConnected is the delivery error of a result finished while no cycle
// is subscribed: the in-line retry and the spool treat it as an unreachable
// broker.
var errNotConnected = errors.New("not connected to the broker")

// validResultsTopic returns the saved mqtt_results_topic, or empty - results
// posted over HTTPS - with one Error when it is not valid (sc-143991): set on
// IoT Hub, beside a postback_url (an --update --postback-url can add one),
// with a wildcard, or on a topic the command subscription receives. A valid
// one is named once, {device_id} substituted, so where results go is in the
// log.
func validResultsTopic(device agent.Device, logger hclog.Logger) string {
	if device.MqttResultsTopic == "" {
		return ""
	}
	if err := device.ValidateResultsTopic(); err != nil {
		logger.Error(
			"Ignoring the configured mqtt_results_topic; posting results over HTTPS",
			"error", err,
		)
		return ""
	}
	logger.Info(
		"Command results are published to the broker",
		"topic", device.ResultsTopic(),
		"qos", mqtt.ResultQoS,
	)
	return device.MqttResultsTopic
}

// attemptPublishResult is attemptPostback for a device whose results go to
// the generic broker's mqtt_results_topic (sc-143991): one QoS 1 publish of
// the result's envelope (mqtt.ResultEnvelope) through the subscribed cycle's
// client.
//
// The outcomes are the postback's: the broker's PUBACK within
// utils.MqttPublishTimeout is deliveryDone; no subscribed cycle, a publish
// error or no PUBACK in time is deliveryUnreachable, so the in-line retry
// budget and then the spool take over exactly as they do for an engine that
// does not answer, and the flush after the next subscribe publishes what was
// spooled. MQTT 3.1.1 has no reason codes, so nothing is ever
// deliveryRetryEntry or deliveryThrottled: a spooled result waits until the
// broker takes it or the spool's age and size bounds discard it, and its
// attempt count never moves.
//
// ctx's end abandons the wait for the PUBACK; a result published but not yet
// acknowledged may then arrive twice, which a reader tells by its post_id,
// as the engine tells a repeated postback.
func (svc *serviceContext) attemptPublishResult(
	ctx context.Context,
	message *interpreter.Message,
	topic string,
	resultBytes []byte,
	logger hclog.Logger,
	attempt int,
) (deliveryOutcome, error) {
	if attempt == 1 {
		logger.Info("Publishing result", "post_id", message.PostId, "topic", topic)
	}

	err := errNotConnected
	if conn := svc.resultsConn.Load(); conn != nil && conn.client.IsConnected() {
		err = mqtt.PublishResult(
			conn.client,
			topic,
			mqtt.ResultEnvelope(message.PostId, resultBytes),
			utils.MqttPublishTimeout,
			ctx.Done(),
		)
	}
	if err != nil {
		logger.Error(
			"Failed to publish result",
			"post_id", message.PostId,
			"topic", topic,
			"attempt", attempt,
			"error", err,
		)
		return deliveryUnreachable, err
	}

	logger.Info("Result published", "post_id", message.PostId, "topic", topic, "attempt", attempt)
	return deliveryDone, nil
}
