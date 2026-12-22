package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/hashicorp/go-hclog"
)

// Runtime settings from a generic broker's mqtt_desired_topic (sc-143995). The
// topic holds one retained document, what the twin's desired section carries on
// IoT Hub, and the broker delivers it on every subscribe and whenever it is
// replaced. Each delivery is therefore read as the twin's whole GET answer,
// never as a PATCH, and validated and applied by the twin's own code
// (validateDesired, applyUpdate). The acknowledgements ride in the reported
// document, which the health reporter alone publishes.

// documentAckKey is the settings_ack entry about the document itself, when it
// was refused whole. No setting can have the name: a key starting with $ is
// metadata.
const documentAckKey = "$document"

// maxDesiredBytes is the largest settings document that is read, what IoT Hub
// allows a twin's desired properties. Unknown keys are echoed in the
// acknowledgement, so it bounds the reported document too.
const maxDesiredBytes = 32 << 10

// desiredBacklog is how many settings documents wait while one is applied.
const desiredBacklog = 16

// settingsAcks is the acknowledgement of the settings document, nil before one
// arrived and on IoT Hub. The map is shared and must not be changed.
func (svc *serviceContext) settingsAcks() map[string]mqtt.SettingAck {
	svc.settings.mu.RLock()
	defer svc.settings.mu.RUnlock()
	return svc.settings.acks
}

// setSettingsAcks replaces the acknowledgements every reported document
// carries from now on, and wakes the health reporter to publish them when they
// changed: the document the broker delivers again on a reconnect is usually
// the one already acknowledged. A publish that fails is the reporter's to
// repeat.
func (svc *serviceContext) setSettingsAcks(acks map[string]mqtt.SettingAck) {
	svc.settings.mu.Lock()
	changed := len(acks) != len(svc.settings.acks) ||
		(len(acks) > 0 && !reflect.DeepEqual(acks, svc.settings.acks))
	svc.settings.acks = acks
	svc.settings.mu.Unlock()
	if !changed || svc.settingsAcked == nil {
		return
	}
	select {
	case svc.settingsAcked <- struct{}{}:
	default:
	}
}

// desiredTopicLoop subscribes to the settings document and applies each one
// the broker delivers, for the life of the connection cycle. A subscription
// that fails is a Warn, tried again every health interval; until then, and
// without a document, the settings stay what the config file says, and the
// command path is never affected.
func (svc *serviceContext) desiredTopicLoop(
	ctx context.Context,
	client mqtt.Client,
	device agent.Device,
	logger hclog.Logger,
) {
	topic := device.DesiredTopic()
	docs := make(chan []byte, desiredBacklog)
	handler := func(payload []byte) {
		// paho's delivery goroutine must not block. Each document replaces
		// the one before it, so with the backlog full the oldest is the one
		// to lose.
		for {
			select {
			case docs <- payload:
				return
			default:
			}
			select {
			case <-docs:
			default:
			}
		}
	}

	retry := device.ResolvedHealthReportInterval()
	for failed := false; ; failed = true {
		err := mqtt.SubscribeDesired(
			client, topic, device.MqttSubscribeTimeout(), ctx.Done(), handler,
		)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		if !failed {
			logger.Warn(
				"Runtime settings from the broker are unavailable; trying the subscription again",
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
	logger.Info("Subscribed to runtime settings", "topic", topic, "qos", mqtt.DesiredQoS)

	for {
		select {
		case <-ctx.Done():
			return
		case doc := <-docs:
			svc.applySettingsDocument(ctx, doc, logger)
		}
	}
}

// applySettingsDocument applies one settings document and stores its
// acknowledgements. The rules are the twin GET's: the document is the whole
// desired state, so a key an earlier one set and this one does not is
// acknowledged as cleared, keeping the value in effect; one whose $version is
// older than the applied one changes nothing, and one at the same version, or
// without any, is applied. An empty payload is how MQTT removes a retained
// message: a document with no keys.
//
// A document that cannot be applied at all - too large, not a JSON object, a
// $version that is no integer, or an older one - changes nothing and is
// acknowledged under documentAckKey beside the last document's
// acknowledgements, which still describe what is in effect. Unlike on the
// twin, whose hub numbers the versions and may deliver a PATCH twice, an older
// version here is the publisher's mistake, so it is said aloud.
func (svc *serviceContext) applySettingsDocument(
	ctx context.Context,
	payload []byte,
	logger hclog.Logger,
) {
	svc.settings.mu.RLock()
	current, applied := svc.settings.device, svc.settings.version
	svc.settings.mu.RUnlock()
	previous := svc.settingsAcks()

	if len(payload) == 0 {
		payload = []byte("{}")
	}
	refuse := func(version int64, err error) {
		acks := maps.Clone(previous)
		if acks == nil {
			acks = map[string]mqtt.SettingAck{}
		}
		acks[documentAckKey] = mqtt.SettingAck{
			Status:         settingRejected,
			DesiredVersion: version,
			Detail:         err.Error(),
		}
		svc.setSettingsAcks(acks)
	}
	if len(payload) > maxDesiredBytes {
		err := fmt.Errorf("the settings document is %d bytes; at most %d are read",
			len(payload), maxDesiredBytes)
		logger.Error("Ignored the settings document from the broker", "error", err)
		refuse(0, err)
		return
	}
	doc, version, err := parseDesired(payload)
	if err != nil {
		logger.Error("Ignored the settings document from the broker", "error", err)
		refuse(0, err)
		return
	}
	if version != 0 && version < applied {
		err := errors.New("its $version is older than the one applied; nothing was changed")
		logger.Warn(
			"Ignored the settings document from the broker",
			"desired_version", version,
			"applied_version", applied,
			"error", err,
		)
		refuse(version, err)
		return
	}

	update := validateDesired(doc, version, current)
	update.full = true
	for key := range previous {
		setting, known := runtimeSettings[key]
		if _, named := doc[key]; known && !named {
			update.acks[key] = clearedAck(setting, update.device, version)
		}
	}
	acks := svc.applyUpdate(ctx, update, "the broker", logger)
	if len(update.changed) == 0 {
		logger.Info(
			"Read the settings document from the broker; no setting changed",
			"desired_version", version,
		)
	}
	svc.setSettingsAcks(acks)
}
