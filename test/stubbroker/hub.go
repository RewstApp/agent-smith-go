//go:build integration

// The hub half of the fixture (sc-117887): a minimal Azure IoT Hub stand-in
// that can *deliver* cloud-to-device messages, plus a stand-in Rewst engine.
//
// The broker keeps, per device (MQTT client id), a queue of messages waiting
// for a subscriber and a set of messages in flight (published at QoS 1, PUBACK
// not yet seen). A SUBSCRIBE that is acknowledged registers the connection as
// the device's live subscriber and flushes the queue to it; a PUBACK retires
// the in-flight message; a connection that closes with messages in flight puts
// them back on the queue, so the next subscriber receives them again with the
// DUP flag set - the redelivery the agent's command journal (sc-115628) is
// built around.
//
// The engine answers the two endpoints the suite's send-command action and the
// agent talk to: the trigger (multipart form, device_id + commands) enqueues a
// command for the device and blocks until the matching postback arrives,
// answering in the real engine's envelope or with its 408 timeout body; the
// postback receiver records each result once and refuses a duplicate with the
// real engine's 400 "fulfilled" body. A control surface lets the harness
// enqueue without waiting and read what has been posted back.
package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding/unicode"
)

// pendingMessage is one C2D message the broker owes a device.
type pendingMessage struct {
	ID       string          `json:"id"`
	Payload  json.RawMessage `json:"payload"`
	Attempts int             `json:"attempts"`
}

// deviceState is everything the broker tracks for one device.
type deviceState struct {
	queue      []*pendingMessage
	inflight   map[uint16]*pendingMessage
	subscriber *clientConn
	delivered  int
	nextPacket uint16
	// conns is every accepted connection claiming this device id, subscribed
	// or not, so an offline control can drop all of them.
	conns map[*clientConn]struct{}
	// offlineUntil, while in the future, makes the broker refuse the device's
	// CONNECT (close without CONNACK) - the hermetic stand-in for severing the
	// device's network path to the hub (sc-126319).
	offlineUntil time.Time
	connects     int
	// pubacks counts every PUBACK the device sent, honoured or not.
	pubacks int
	// authRefusals counts CONNECTs refused for a wrong login in generic mode.
	authRefusals int
	// refuseCommands makes the broker answer the device's command subscription
	// with the return code 0x80, as one whose access rules forbid the topic
	// does, and subscribeRefusals counts those answers (sc-149475).
	refuseCommands    bool
	subscribeRefusals int
	// loseNextPuback makes the broker ignore the device's next PUBACK: the
	// message stays in flight, is requeued when the connection drops, and is
	// redelivered with DUP on the next subscribe - the lost-acknowledgement
	// case the command journal's tombstones exist for (sc-126322).
	loseNextPuback bool
	// twin holds the device's reported properties as the PATCHes left them:
	// each reported-properties publish is merged in as a JSON merge patch
	// (objects merge key by key, null removes a key), the way IoT Hub's twin
	// accumulates them (sc-129687), so a per-key acknowledgement object grows
	// rather than being replaced (sc-129688). reportedVersion counts them.
	twin            map[string]json.RawMessage
	reportedVersion int64
	// desired is the twin's desired properties as the control surface set
	// them, desiredVersion their $version, and twinSubscriber the connection
	// listening on the desired-properties PATCH topic (sc-129688).
	desired        map[string]json.RawMessage
	desiredVersion int64
	twinSubscriber *clientConn
	// desiredSubscriber is the connection subscribed to the device's settings
	// document in generic mode (sc-143995).
	desiredSubscriber *clientConn
}

// clientConn is one accepted MQTT connection.
type clientConn struct {
	conn     net.Conn
	writeMu  sync.Mutex
	clientID string
	// twinResponses is set once the connection subscribes to the twin
	// response topic; only then are GETs and reported PATCHes answered. It is
	// read and written on the connection's own goroutine only.
	twinResponses bool
	// will is the last will the CONNECT left, published when the connection
	// ends; nil once the client sent a DISCONNECT, which discards it. Like
	// twinResponses it belongs to the connection's own goroutine.
	will *lastWill
}

func (c *clientConn) write(packetType, flags byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writePacket(c.conn, packetType, flags, payload)
}

// publish sends a QoS 0 PUBLISH of body on topic to the client.
func (c *clientConn) publish(topic string, body []byte) error {
	payload := make([]byte, 0, 2+len(topic)+len(body))
	payload = append(payload, byte(len(topic)>>8), byte(len(topic)))
	payload = append(payload, topic...)
	payload = append(payload, body...)
	return c.write(pktPublish, 0, payload)
}

// publishQoS1 sends a QoS 1 PUBLISH of body on topic to the client under the
// packet id pid; retained marks a retained message sent to a new subscription.
func (c *clientConn) publishQoS1(topic string, pid uint16, retained bool, body []byte) error {
	payload := make([]byte, 0, 4+len(topic)+len(body))
	payload = append(payload, byte(len(topic)>>8), byte(len(topic)))
	payload = append(payload, topic...)
	payload = append(payload, byte(pid>>8), byte(pid))
	payload = append(payload, body...)
	flags := byte(0x02)
	if retained {
		flags |= 0x01
	}
	return c.write(pktPublish, flags, payload)
}

// postback is one result the engine received.
type postback struct {
	PostID     string          `json:"post_id"`
	Body       json.RawMessage `json:"body"`
	ReceivedAt time.Time       `json:"received_at"`
	// Path is the request path the postback arrived on, so a scenario can
	// assert a postback_url template was followed (sc-139472).
	Path string `json:"path"`
}

// hub is the shared state behind the broker and the engine.
type hub struct {
	mu      sync.Mutex
	devices map[string]*deviceState
	// Generic MQTT broker mode (sc-139471), on when genericPassword is set:
	// CONNECT must carry genericUser and genericPassword (a wrong login is
	// answered with CONNACK return code 4 and counted), and commands are
	// delivered on genericTopic with {device_id} substituted instead of IoT
	// Hub's cloud-to-device topic. The password can be changed through the
	// control surface so a scenario can make the agent's next login fail.
	genericUser     string
	genericPassword string
	genericTopic    string
	// genericDesiredTopic is where that mode keeps a device's desired
	// properties, as one retained document (sc-143995).
	genericDesiredTopic string
	// extraPostbackPath is a second prefix the engine takes postbacks on,
	// beside Rewst's, for an agent installed with a postback_url template
	// (sc-139472); empty serves Rewst's alone.
	extraPostbackPath string
	postbacks         map[string]*postback
	waiters           map[string]chan *postback
	// postbackBase is what the engine puts in $post_url for PowerShell
	// commands, e.g. https://127.0.0.1:8443.
	postbackBase  string
	engineTimeout time.Duration
	// responseScripts holds, per post_id, the HTTP statuses the engine answers
	// the next postbacks with before behaving normally; attempts counts every
	// postback the engine saw for a post_id, accepted or not (sc-126322).
	responseScripts map[string][]int
	attempts        map[string]int
	// retryAfter is the Retry-After (seconds) every scripted non-200 answer
	// for a post_id carries, and attemptsAt is when each of its postbacks
	// arrived, so a scenario can assert no attempt landed inside the window
	// the engine named (sc-132997).
	retryAfter map[string]int
	attemptsAt map[string][]time.Time
	// published is every message a device published outside IoT Hub's
	// $iothub/ topics, in arrival order: the results an agent installed with
	// mqtt_results_topic publishes instead of posting them (sc-143991).
	published []devicePublish
	// retained is the last retained message per topic, a last will's
	// included (sc-143992); an empty payload clears the topic.
	retained map[string]devicePublish
}

// devicePublish is one message a device published to the broker.
type devicePublish struct {
	ClientID string `json:"client_id"`
	Topic    string `json:"topic"`
	QoS      byte   `json:"qos"`
	Retain   bool   `json:"retain"`
	// Payload is the message as published when it is JSON (a result's
	// envelope), and as a JSON string otherwise.
	Payload    json.RawMessage `json:"payload"`
	ReceivedAt time.Time       `json:"received_at"`
	// Will marks a last will the broker published for a client whose
	// connection ended without a DISCONNECT (sc-143992).
	Will bool `json:"will"`
}

// rewstPostbackPath is the postback path the agent uses by default.
const rewstPostbackPath = "/webhooks/custom/action/"

func newHub(postbackBase string, engineTimeout time.Duration) *hub {
	return &hub{
		extraPostbackPath: "/results/",
		devices:           map[string]*deviceState{},
		postbacks:         map[string]*postback{},
		waiters:           map[string]chan *postback{},
		postbackBase:      postbackBase,
		engineTimeout:     engineTimeout,
		responseScripts:   map[string][]int{},
		attempts:          map[string]int{},
		retryAfter:        map[string]int{},
		attemptsAt:        map[string][]time.Time{},
		retained:          map[string]devicePublish{},

		genericDesiredTopic: "agents/{device_id}/desired",
	}
}

func (h *hub) device(id string) *deviceState {
	d, ok := h.devices[id]
	if !ok {
		d = &deviceState{inflight: map[uint16]*pendingMessage{}, conns: map[*clientConn]struct{}{}}
		h.devices[id] = d
	}
	return d
}

// enqueue owes device a message and delivers it at once if a subscriber is live.
func (h *hub) enqueue(deviceID string, payload json.RawMessage) *pendingMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	m := &pendingMessage{ID: newID(), Payload: payload}
	d.queue = append(d.queue, m)
	h.flushLocked(deviceID, d)
	return m
}

// packetID is the next packet id for a message to the device, never 0. The
// caller holds the hub's lock.
func (d *deviceState) packetID() uint16 {
	d.nextPacket++
	if d.nextPacket == 0 {
		d.nextPacket = 1
	}
	return d.nextPacket
}

// flushLocked publishes everything queued to the live subscriber, if any.
func (h *hub) flushLocked(deviceID string, d *deviceState) {
	if d.subscriber == nil {
		return
	}
	for len(d.queue) > 0 {
		m := d.queue[0]
		d.queue = d.queue[1:]
		pid := d.packetID()
		flags := byte(0x02) // QoS 1
		if m.Attempts > 0 {
			flags |= 0x08 // DUP
		}
		m.Attempts++
		d.inflight[pid] = m
		topic := h.commandTopic(deviceID)
		body := make([]byte, 0, 2+len(topic)+2+len(m.Payload))
		body = append(body, byte(len(topic)>>8), byte(len(topic)))
		body = append(body, topic...)
		body = append(body, byte(pid>>8), byte(pid))
		body = append(body, m.Payload...)
		if err := d.subscriber.write(pktPublish, flags, body); err != nil {
			log.Printf(
				"[%s] PUBLISH to %s failed: %v; requeued",
				d.subscriber.conn.RemoteAddr(), deviceID, err,
			)
			delete(d.inflight, pid)
			d.queue = append([]*pendingMessage{m}, d.queue...)
			return
		}
		log.Printf(
			"[%s] PUBLISH qos1 pid=%d dup=%t to %s (%s)",
			d.subscriber.conn.RemoteAddr(),
			pid,
			m.Attempts > 1,
			deviceID,
			m.ID,
		)
	}
}

// connected records a CONNECT from c for deviceID and reports whether the
// broker accepts it. A device taken offline through the control surface is
// refused until the offline window lapses or it is put back online.
func (h *hub) connected(deviceID string, c *clientConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	if time.Now().Before(d.offlineUntil) {
		return false
	}
	d.conns[c] = struct{}{}
	d.connects++
	return true
}

// setOffline drops every connection deviceID holds and refuses its CONNECTs
// for the next d. Unacknowledged in-flight messages are requeued by the
// connections' own disconnect handling, exactly as on a real network cut.
func (h *hub) setOffline(deviceID string, dur time.Duration) int {
	return h.refuseConnects(deviceID, dur, false)
}

// refuseConnects refuses deviceID's CONNECTs for the next d, and drops the
// connections it holds unless keep is set. keep is a path that fails only
// for new connections: the agent's settings still arrive over the one it
// has, and the connection they make it open is refused (sc-151162).
func (h *hub) refuseConnects(deviceID string, dur time.Duration, keep bool) int {
	h.mu.Lock()
	d := h.device(deviceID)
	d.offlineUntil = time.Now().Add(dur)
	conns := make([]*clientConn, 0, len(d.conns))
	if !keep {
		for c := range d.conns {
			conns = append(conns, c)
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.conn.Close()
	}
	log.Printf("%s: offline for %s; dropped %d connection(s), kept=%t",
		deviceID, dur, len(conns), keep)
	return len(conns)
}

// setOnline lets deviceID connect again.
func (h *hub) setOnline(deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.device(deviceID).offlineUntil = time.Time{}
	log.Printf("%s: online", deviceID)
}

// setRefuseCommands makes the broker refuse deviceID's command subscription,
// or grant it again. Refusing drops the device's connections, so the agent
// has to subscribe anew; granting leaves it to the agent's own retry.
func (h *hub) setRefuseCommands(deviceID string, refuse bool) int {
	h.mu.Lock()
	d := h.device(deviceID)
	d.refuseCommands = refuse
	var conns []*clientConn
	if refuse {
		for c := range d.conns {
			conns = append(conns, c)
		}
	}
	h.mu.Unlock()
	for _, c := range conns {
		_ = c.conn.Close()
	}
	log.Printf("%s: command subscription refused: %t; dropped %d connection(s)",
		deviceID, refuse, len(conns))
	return len(conns)
}

// refusesCommands reports whether deviceID's command subscription is to be
// refused now, and counts it when it is.
func (h *hub) refusesCommands(deviceID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	if d.refuseCommands {
		d.subscribeRefusals++
	}
	return d.refuseCommands
}

// subscribed registers c as deviceID's live subscriber and flushes to it.
func (h *hub) subscribed(deviceID string, c *clientConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	d.subscriber = c
	h.flushLocked(deviceID, d)
}

// puback retires an in-flight message.
func (h *hub) puback(deviceID string, pid uint16) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	d.pubacks++
	m, ok := d.inflight[pid]
	if !ok {
		return
	}
	if d.loseNextPuback {
		d.loseNextPuback = false
		log.Printf(
			"PUBACK pid=%d from %s (%s) -> lost on purpose; message stays in flight",
			pid, deviceID, m.ID,
		)
		return
	}
	delete(d.inflight, pid)
	d.delivered++
	log.Printf("PUBACK pid=%d from %s (%s) -> delivered", pid, deviceID, m.ID)
}

// recordTwin merges a reported-properties PATCH into the device's twin and
// returns the reported version after it. A payload that is not a JSON object
// is ignored, as IoT Hub would reject it.
func (h *hub) recordTwin(deviceID string, payload []byte) int64 {
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(payload, &patch); err != nil {
		log.Printf("%s: twin PATCH is not a JSON object: %v", deviceID, err)
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	if d.twin == nil {
		d.twin = map[string]json.RawMessage{}
	}
	mergePatch(d.twin, patch)
	d.reportedVersion++
	log.Printf("%s: twin reported properties updated (%d key(s))", deviceID, len(patch))
	return d.reportedVersion
}

// mergePatch applies patch to doc as a JSON merge patch (RFC 7386): null
// removes a key, an object merges into an object key by key, anything else
// replaces.
func mergePatch(doc, patch map[string]json.RawMessage) {
	for k, v := range patch {
		if string(v) == "null" {
			delete(doc, k)
			continue
		}
		var sub map[string]json.RawMessage
		var cur map[string]json.RawMessage
		if json.Unmarshal(v, &sub) == nil && sub != nil &&
			json.Unmarshal(doc[k], &cur) == nil && cur != nil {
			mergePatch(cur, sub)
			merged, err := json.Marshal(cur)
			if err == nil {
				doc[k] = merged
				continue
			}
		}
		doc[k] = v
	}
}

// recordPublish keeps a message a device published outside the $iothub/
// topics (sc-143991), and as the topic's retained message when its retain
// flag is set (sc-143992). The body is copied: the connection reuses its
// buffer.
func (h *hub) recordPublish(deviceID, topic string, qos byte, retain bool, body []byte) {
	h.keepPublish(devicePublish{
		ClientID: deviceID, Topic: topic, QoS: qos, Retain: retain,
	}, body)
}

// publishWill publishes the last will of a client whose connection ended
// without a DISCONNECT (sc-143992).
func (h *hub) publishWill(deviceID string, will *lastWill) {
	log.Printf("%s: connection lost; publishing its last will", deviceID)
	h.keepPublish(devicePublish{
		ClientID: deviceID, Topic: will.topic, QoS: will.qos, Retain: will.retain, Will: true,
	}, will.payload)
}

func (h *hub) keepPublish(p devicePublish, body []byte) {
	payload := json.RawMessage(append([]byte(nil), body...))
	if !json.Valid(payload) {
		payload, _ = json.Marshal(string(body))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	p.Payload, p.ReceivedAt = payload, time.Now()
	h.published = append(h.published, p)
	switch {
	case p.Retain && len(body) == 0:
		delete(h.retained, p.Topic)
	case p.Retain:
		h.retained[p.Topic] = p
	}
	log.Printf(
		"%s: PUBLISH qos%d retain=%t to %s (%d bytes) recorded",
		p.ClientID,
		p.QoS,
		p.Retain,
		p.Topic,
		len(body),
	)
}

// handleRetained serves GET /_control/retained?topic=...: the topic's
// retained message, as a new subscriber would receive it (sc-143992), or 404
// when the topic holds none.
func (h *hub) handleRetained(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	p, ok := h.retained[r.URL.Query().Get("topic")]
	h.mu.Unlock()
	if !ok {
		http.Error(w, "no retained message on the topic", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(p)
}

// publishes returns what devices published, oldest first, on topic when it is
// not empty.
func (h *hub) publishes(topic string) []devicePublish {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []devicePublish{}
	for _, p := range h.published {
		if topic == "" || p.Topic == topic {
			out = append(out, p)
		}
	}
	return out
}

// handlePublishes serves GET /_control/publishes[?topic=...]: what devices
// published to the broker outside the $iothub/ topics (sc-143991).
func (h *hub) handlePublishes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.publishes(r.URL.Query().Get("topic")))
}

// twinSubscribed records c as the device's listener for desired-properties
// PATCHes (sc-129688).
func (h *hub) twinSubscribed(deviceID string, c *clientConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.device(deviceID).twinSubscriber = c
}

// desiredDocLocked is the desired properties with their $version, as IoT Hub
// sends them.
func desiredDocLocked(d *deviceState) map[string]json.RawMessage {
	doc := map[string]json.RawMessage{}
	for k, v := range d.desired {
		doc[k] = v
	}
	doc["$version"] = json.RawMessage(strconv.FormatInt(d.desiredVersion, 10))
	return doc
}

// twinGet answers a twin GET with the whole twin: desired (with $version) and
// reported.
func (h *hub) twinGet(deviceID string, c *clientConn, rid string) error {
	h.mu.Lock()
	d := h.device(deviceID)
	reported := map[string]json.RawMessage{}
	for k, v := range d.twin {
		reported[k] = v
	}
	body, err := json.Marshal(map[string]any{
		"desired":  desiredDocLocked(d),
		"reported": reported,
	})
	h.mu.Unlock()
	if err != nil {
		return err
	}
	log.Printf("%s: twin GET rid=%s -> 200", deviceID, rid)
	return c.publish(fmt.Sprintf("$iothub/twin/res/200/?$rid=%s", rid), body)
}

// setDesired merges patch into the device's desired properties, bumps their
// $version, and delivers the PATCH to the device if it is listening. It
// returns the new version and the whole desired document. The PATCH is
// written after the hub's lock is released, so a slow client cannot stall the
// rest of the fixture.
//
// A generic broker has no twin and no PATCH: there the whole document is kept
// as the retained message on the device's desired topic and sent to the
// device if it is subscribed, what mosquitto_pub -r of the document does
// (sc-143995).
func (h *hub) setDesired(
	deviceID string,
	patch map[string]json.RawMessage,
) (int64, map[string]json.RawMessage) {
	h.mu.Lock()
	d := h.device(deviceID)
	if d.desired == nil {
		d.desired = map[string]json.RawMessage{}
	}
	mergePatch(d.desired, patch)
	d.desiredVersion++
	version, doc, listener := d.desiredVersion, desiredDocLocked(d), d.twinSubscriber
	if h.genericPassword != "" {
		topic := h.desiredTopic(deviceID)
		data, err := json.Marshal(doc)
		if err != nil {
			h.mu.Unlock()
			log.Printf("%s: failed to encode the desired document: %v", deviceID, err)
			return version, doc
		}
		h.retained[topic] = devicePublish{
			Topic: topic, QoS: 1, Retain: true, Payload: data, ReceivedAt: time.Now(),
		}
		subscriber, pid := d.desiredSubscriber, d.packetID()
		h.mu.Unlock()
		log.Printf("%s: desired document $version=%d retained on %s", deviceID, version, topic)
		if subscriber != nil {
			if err := subscriber.publishQoS1(topic, pid, false, data); err != nil {
				log.Printf("%s: failed to deliver the desired document: %v", deviceID, err)
			}
		}
		return version, doc
	}
	h.mu.Unlock()

	if listener == nil {
		log.Printf(
			"%s: desired $version=%d set; no listener, the device reads it on its next GET",
			deviceID, version,
		)
		return version, doc
	}
	body := map[string]json.RawMessage{}
	for k, v := range patch {
		body[k] = v
	}
	body["$version"] = json.RawMessage(strconv.FormatInt(version, 10))
	data, err := json.Marshal(body)
	if err != nil {
		log.Printf("%s: failed to encode the desired PATCH: %v", deviceID, err)
		return version, doc
	}
	topic := fmt.Sprintf("$iothub/twin/PATCH/properties/desired/?$version=%d", version)
	if err := listener.publish(topic, data); err != nil {
		log.Printf("%s: failed to deliver the desired PATCH: %v", deviceID, err)
	} else {
		log.Printf("%s: desired PATCH $version=%d delivered", deviceID, version)
	}
	return version, doc
}

// twin returns the device's reported properties as last merged.
func (h *hub) twin(deviceID string) map[string]json.RawMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]json.RawMessage{}
	for k, v := range h.device(deviceID).twin {
		out[k] = v
	}
	return out
}

// loseNextPuback arms the device's next PUBACK to be ignored.
func (h *hub) loseNextPuback(deviceID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.device(deviceID).loseNextPuback = true
	log.Printf("%s: the next PUBACK will be lost", deviceID)
}

// disconnected forgets c as a subscriber and returns its in-flight messages to
// the queue, so the next subscriber gets them again (DUP).
func (h *hub) disconnected(deviceID string, c *clientConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.devices[deviceID]
	if !ok {
		return
	}
	delete(d.conns, c)
	if d.subscriber == c {
		d.subscriber = nil
	}
	if d.twinSubscriber == c {
		d.twinSubscriber = nil
	}
	if d.desiredSubscriber == c {
		d.desiredSubscriber = nil
	}
	for pid, m := range d.inflight {
		delete(d.inflight, pid)
		d.queue = append([]*pendingMessage{m}, d.queue...)
		log.Printf(
			"%s: pid=%d (%s) unacknowledged at disconnect -> requeued for redelivery",
			deviceID,
			pid,
			m.ID,
		)
	}
}

type deviceSnapshot struct {
	Queued    int  `json:"queued"`
	Inflight  int  `json:"inflight"`
	Delivered int  `json:"delivered"`
	Connects  int  `json:"connects"`
	Connected int  `json:"connected"`
	Offline   bool `json:"offline"`
	Pubacks   int  `json:"pubacks"`
	// LoseNextPuback reports whether the next PUBACK is still armed to be lost.
	LoseNextPuback bool `json:"lose_next_puback"`
	// AuthRefusals counts CONNECTs refused for a wrong login (generic mode).
	AuthRefusals int `json:"auth_refusals"`
	// SubscribeRefusals counts command subscriptions refused with 0x80.
	SubscribeRefusals int `json:"subscribe_refusals"`
}

func (h *hub) snapshot(deviceID string) deviceSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	return deviceSnapshot{
		Queued:            len(d.queue),
		Inflight:          len(d.inflight),
		Delivered:         d.delivered,
		Connects:          d.connects,
		Connected:         len(d.conns),
		Offline:           time.Now().Before(d.offlineUntil),
		Pubacks:           d.pubacks,
		LoseNextPuback:    d.loseNextPuback,
		AuthRefusals:      d.authRefusals,
		SubscribeRefusals: d.subscribeRefusals,
	}
}

// generic reports whether the broker plays a generic MQTT broker.
func (h *hub) generic() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.genericPassword != ""
}

// commandTopic is the topic commands for deviceID are delivered on: IoT Hub's
// cloud-to-device topic, or the generic mode's with {device_id} substituted.
// The caller holds h.mu.
func (h *hub) commandTopic(deviceID string) string {
	if h.genericPassword == "" {
		return fmt.Sprintf("devices/%s/messages/devicebound/", deviceID)
	}
	return strings.ReplaceAll(h.genericTopic, "{device_id}", deviceID)
}

// isCommandFilter reports whether a SUBSCRIBE filter is deviceID's command
// subscription.
func (h *hub) isCommandFilter(deviceID, filter string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.genericPassword == "" {
		return strings.HasPrefix(filter, "devices/")
	}
	return filter == h.commandTopic(deviceID)
}

// desiredTopic is the topic generic mode keeps deviceID's settings document on
// (sc-143995). The caller holds h.mu.
func (h *hub) desiredTopic(deviceID string) string {
	return strings.ReplaceAll(h.genericDesiredTopic, "{device_id}", deviceID)
}

// isDesiredFilter reports whether a SUBSCRIBE filter is deviceID's settings
// document, which only generic mode has.
func (h *hub) isDesiredFilter(deviceID, filter string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.genericPassword != "" && filter == h.desiredTopic(deviceID)
}

// desiredSubscribed records c as subscribed to deviceID's settings document
// and sends it the retained one, when there is one, as a broker does for a new
// subscription (sc-143995).
func (h *hub) desiredSubscribed(deviceID string, c *clientConn) {
	h.mu.Lock()
	d := h.device(deviceID)
	d.desiredSubscriber = c
	topic := h.desiredTopic(deviceID)
	doc, ok := h.retained[topic]
	pid := d.packetID()
	h.mu.Unlock()
	if !ok {
		return
	}
	if err := c.publishQoS1(topic, pid, true, doc.Payload); err != nil {
		log.Printf("%s: failed to deliver the retained desired document: %v", deviceID, err)
		return
	}
	log.Printf("%s: retained desired document delivered on subscribe", deviceID)
}

// authorized checks a generic-mode CONNECT's login, counting a refusal
// against the device. IoT Hub mode authorizes everything, as it always has.
func (h *hub) authorized(deviceID, user, password string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.genericPassword == "" {
		return true
	}
	if user == h.genericUser && password == h.genericPassword {
		return true
	}
	h.device(deviceID).authRefusals++
	return false
}

// setGenericPassword changes the password generic mode requires and drops
// every connection, so each device logs in again at once with whatever it
// holds. It returns how many connections were dropped.
func (h *hub) setGenericPassword(password string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.genericPassword = password
	dropped := 0
	for _, d := range h.devices {
		for c := range d.conns {
			_ = c.conn.Close()
			dropped++
		}
	}
	return dropped
}

// handleGenericPassword is POST /_control/generic-password with the new
// password as the body (sc-139471). Generic mode only; the password is never
// logged.
func (h *hub) handleGenericPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !h.generic() {
		http.Error(w, "the broker is not in generic mode", http.StatusConflict)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil || len(strings.TrimSpace(string(body))) == 0 {
		http.Error(w, "the body must be the new password", http.StatusBadRequest)
		return
	}
	dropped := h.setGenericPassword(strings.TrimSpace(string(body)))
	log.Printf("control: generic-mode password changed; %d connection(s) dropped", dropped)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"dropped": dropped})
}

// recordPostback stores the first result for a post_id and reports whether it
// was the first. Waiters blocked in the trigger are released.
func (h *hub) recordPostback(postID string, body json.RawMessage, path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, dup := h.postbacks[postID]; dup {
		return false
	}
	p := &postback{PostID: postID, Body: body, ReceivedAt: time.Now(), Path: path}
	h.postbacks[postID] = p
	if ch, ok := h.waiters[postID]; ok {
		ch <- p
		delete(h.waiters, postID)
	}
	return true
}

func (h *hub) waitFor(postID string) <-chan *postback {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan *postback, 1)
	if p, ok := h.postbacks[postID]; ok {
		ch <- p
		return ch
	}
	h.waiters[postID] = ch
	return ch
}

func (h *hub) allPostbacks() []*postback {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*postback, 0, len(h.postbacks))
	for _, p := range h.postbacks {
		out = append(out, p)
	}
	return out
}

// scriptResponses replaces the statuses the engine answers postID's next
// postbacks with. A 200 in the list, or running out of list, means the normal
// path (record once, 400 "fulfilled" for a duplicate). retryAfter, when
// positive, is the Retry-After (seconds) every scripted non-200 answer
// carries (sc-132997).
func (h *hub) scriptResponses(postID string, statuses []int, retryAfter int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.responseScripts[postID] = append([]int(nil), statuses...)
	h.retryAfter[postID] = retryAfter
	log.Printf(
		"engine: postbacks for %s scripted as %v (Retry-After %d)",
		postID, statuses, retryAfter,
	)
}

// nextScriptedStatus counts a postback attempt for postID and pops the next
// scripted status, or 0 when the normal path applies, with the Retry-After
// (seconds) the answer carries, 0 for none.
func (h *hub) nextScriptedStatus(postID string) (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attempts[postID]++
	h.attemptsAt[postID] = append(h.attemptsAt[postID], time.Now())
	script := h.responseScripts[postID]
	if len(script) == 0 {
		return 0, 0
	}
	status := script[0]
	h.responseScripts[postID] = script[1:]
	if status == http.StatusOK {
		return 0, 0
	}
	return status, h.retryAfter[postID]
}

type postbackResponsesSnapshot struct {
	PostID     string      `json:"post_id"`
	Attempts   int         `json:"attempts"`
	Remaining  []int       `json:"remaining"`
	Recorded   bool        `json:"recorded"`
	RetryAfter int         `json:"retry_after"`
	AttemptsAt []time.Time `json:"attempts_at"`
}

func (h *hub) postbackResponses(postID string) postbackResponsesSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, recorded := h.postbacks[postID]
	return postbackResponsesSnapshot{
		PostID:     postID,
		Attempts:   h.attempts[postID],
		Remaining:  append([]int{}, h.responseScripts[postID]...),
		Recorded:   recorded,
		RetryAfter: h.retryAfter[postID],
		AttemptsAt: append([]time.Time{}, h.attemptsAt[postID]...),
	}
}

// ── engine ───────────────────────────────────────────────────────────────────

// engineMux serves the trigger, the control surface and (read-only) postbacks
// over plain HTTP; the postback receiver is served over TLS by postbackMux.
func (h *hub) engineMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/webhooks/custom/trigger/", h.handleTrigger)
	mux.HandleFunc("/_control/enqueue", h.handleEnqueue)
	mux.HandleFunc("/_control/devices/", h.handleDevice)
	mux.HandleFunc("/_control/postbacks", h.handlePostbacks)
	mux.HandleFunc("/_control/postback-responses", h.handlePostbackResponses)
	mux.HandleFunc("/_control/proxy", handleProxyStats)
	mux.HandleFunc("/_control/direct-mqtt", handleDirectMQTT)
	mux.HandleFunc("/_control/generic-password", h.handleGenericPassword)
	mux.HandleFunc("/_control/publishes", h.handlePublishes)
	mux.HandleFunc("/_control/retained", h.handleRetained)
	return mux
}

func (h *hub) postbackMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(rewstPostbackPath, h.handlePostback)
	if h.extraPostbackPath != "" && h.extraPostbackPath != rewstPostbackPath {
		mux.HandleFunc(h.extraPostbackPath, h.handlePostback)
	}
	return mux
}

// handleTrigger mirrors the Rewst send-command workflow: dispatch, then block
// for the device's postback up to the engine's ceiling.
func (h *hub) handleTrigger(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, `{"error":"bad form"}`, http.StatusBadRequest)
		return
	}
	deviceID := r.FormValue("device_id")
	commands := r.FormValue("commands")
	if deviceID == "" || commands == "" {
		http.Error(w, `{"error":"device_id and commands are required"}`, http.StatusBadRequest)
		return
	}
	// The suite passes the form value JSON-quoted (`"echo \"hello world\""`),
	// as the real engine expects; accept both that and a bare string.
	var decoded string
	if err := json.Unmarshal([]byte(commands), &decoded); err == nil {
		commands = decoded
	}
	postID := newID()
	// The real engine's typed-PowerShell wrapper defines $post_url for scripts
	// that post their own result; a script that references it gets the same.
	if strings.Contains(commands, "$post_url") {
		commands = fmt.Sprintf(
			"$post_url = \"%s/webhooks/custom/action/%s\"\n%s",
			h.postbackBase,
			postID,
			commands,
		)
	}
	ch := h.waitFor(postID)
	h.enqueue(deviceID, commandPayload(postID, commands))
	log.Printf("engine: trigger for %s -> post_id %s", deviceID, postID)

	select {
	case p := <-ch:
		result := p.Body
		if len(result) == 0 || !json.Valid(result) {
			result = json.RawMessage(`{}`)
		}
		env := map[string]any{
			"output": map[string]any{"output": map[string]any{
				"device_execution_results": "",
				"command_results":          result,
			}},
			"errors":  []any{},
			"options": []any{},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(env)
	case <-time.After(h.engineTimeout):
		log.Printf("engine: post_id %s timed out after %s", postID, h.engineTimeout)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestTimeout)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":        "The workflow did not complete in a reasonable amount of time to receive results.",
			"execution_id": postID,
		})
	case <-r.Context().Done():
	}
}

// handlePostback is the agent's /webhooks/custom/action/{post_id}, or the
// extra path's {post_id} (sc-139472).
func (h *hub) handlePostback(w http.ResponseWriter, r *http.Request) {
	postID := strings.TrimPrefix(r.URL.Path, rewstPostbackPath)
	if h.extraPostbackPath != "" && strings.HasPrefix(r.URL.Path, h.extraPostbackPath) {
		postID = strings.TrimPrefix(r.URL.Path, h.extraPostbackPath)
	}
	if r.Method == http.MethodHead {
		// --diagnostic's engine check (sc-132998) proves the path is open
		// with a HEAD; it is answered without recording a postback.
		log.Printf("engine: HEAD for %s -> 405", postID)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if status, retryAfter := h.nextScriptedStatus(postID); status != 0 {
		log.Printf(
			"engine: postback for %s -> %d (scripted, Retry-After %d)",
			postID,
			status,
			retryAfter,
		)
		w.Header().Set("Content-Type", "application/json")
		if retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":"scripted %d"}`, status)
		return
	}
	if !h.recordPostback(postID, body, r.URL.EscapedPath()) {
		log.Printf("engine: duplicate postback for %s -> 400 fulfilled", postID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"Webhook has already been fulfilled"}`))
		return
	}
	log.Printf("engine: postback for %s (%d bytes)", postID, len(body))
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{}`))
}

// commandPayload is the C2D message the real engine sends for a command: the
// script is UTF-16LE encoded and then base64-encoded in the "commands" field
// (the PowerShell -EncodedCommand convention), and the agent reverses both
// before executing. Plain base64 of UTF-8 ran as "捥潨∠敨汬⁯潷汲≤: command not
// found" - the bytes read as UTF-16 - and plain text failed the base64 decode.
func commandPayload(postID, commands string) json.RawMessage {
	msg, _ := json.Marshal(map[string]string{
		"post_id":  postID,
		"commands": encodeCommands(commands),
	})
	return msg
}

func encodeCommands(commands string) string {
	encoder := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewEncoder()
	utf16Bytes, err := encoder.Bytes([]byte(commands))
	if err != nil {
		utf16Bytes = []byte(commands)
	}
	return base64.StdEncoding.EncodeToString(utf16Bytes)
}

// handleEnqueue lets the harness owe a device a message without waiting for a
// result - the way to queue many commands and then kill the agent. Either a
// plain {post_id, commands} pair (encoded here exactly as the trigger would) or
// a raw payload to deliver verbatim.
func (h *hub) handleEnqueue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string          `json:"device_id"`
		PostID   string          `json:"post_id"`
		Commands string          `json:"commands"`
		Payload  json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.DeviceID == "" {
		http.Error(w, `{"error":"device_id is required"}`, http.StatusBadRequest)
		return
	}
	payload := req.Payload
	if len(payload) == 0 {
		if req.PostID == "" || req.Commands == "" {
			http.Error(
				w,
				`{"error":"post_id and commands, or a raw payload, are required"}`,
				http.StatusBadRequest,
			)
			return
		}
		payload = commandPayload(req.PostID, req.Commands)
	}
	m := h.enqueue(req.DeviceID, payload)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"id": m.ID})
}

// handleDevice serves /_control/devices/{id} (snapshot), the offline and
// online controls at /_control/devices/{id}/offline?seconds=N[&keep=true]
// (keep leaves the connections it holds up, sc-151162) and
// /_control/devices/{id}/online, the lose-next-puback arm,
// /_control/devices/{id}/refuse-commands?refuse=true|false (the command
// subscription, sc-149475),
// /_control/devices/{id}/twin (the reported properties as last merged), and
// /_control/devices/{id}/desired (set or read the desired properties).
func (h *hub) handleDevice(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/_control/devices/")
	id, action, _ := strings.Cut(rest, "/")
	w.Header().Set("Content-Type", "application/json")
	switch action {
	case "offline":
		seconds := 30
		if s := r.URL.Query().Get("seconds"); s != "" {
			if n, err := strconv.Atoi(s); err == nil && n > 0 {
				seconds = n
			}
		}
		keep := r.URL.Query().Get("keep") == "true"
		dropped := h.refuseConnects(id, time.Duration(seconds)*time.Second, keep)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_id": id, "offline_seconds": seconds, "dropped": dropped, "kept": keep,
		})
	case "online":
		h.setOnline(id)
		_ = json.NewEncoder(w).Encode(map[string]any{"device_id": id, "online": true})
	case "refuse-commands":
		refuse, err := strconv.ParseBool(r.URL.Query().Get("refuse"))
		if err != nil || r.Method != http.MethodPost {
			http.Error(w, "POST with ?refuse=true or ?refuse=false", http.StatusBadRequest)
			return
		}
		dropped := h.setRefuseCommands(id, refuse)
		_ = json.NewEncoder(w).
			Encode(map[string]any{"device_id": id, "refuse": refuse, "dropped": dropped})
	case "lose-next-puback":
		h.loseNextPuback(id)
		_ = json.NewEncoder(w).Encode(map[string]any{"device_id": id, "lose_next_puback": true})
	case "twin":
		_ = json.NewEncoder(w).Encode(map[string]any{"device_id": id, "reported": h.twin(id)})
	case "desired":
		// POST a JSON object to merge into the desired properties (null removes
		// a key) and deliver it as a PATCH - in generic mode, to keep the whole
		// document retained on the desired topic instead (sc-143995); GET reads
		// them (sc-129688).
		var patch map[string]json.RawMessage
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || patch == nil {
				http.Error(w, "body must be a JSON object", http.StatusBadRequest)
				return
			}
		}
		version, doc := h.setDesiredOrRead(id, patch)
		_ = json.NewEncoder(w).
			Encode(map[string]any{"device_id": id, "version": version, "desired": doc})
	default:
		_ = json.NewEncoder(w).Encode(h.snapshot(id))
	}
}

// handlePostbackResponses scripts the engine's answers to a post_id's
// postbacks (POST {post_id, statuses:[503,503,200], retry_after:20} - the
// optional retry_after is the Retry-After, in seconds, every scripted non-200
// answer carries, sc-132997) and reports what the engine has seen for one
// (GET ?post_id=...): attempts and when each arrived, the statuses still
// scripted, and whether a result was recorded.
func (h *hub) handlePostbackResponses(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodPost:
		var req struct {
			PostID     string `json:"post_id"`
			Statuses   []int  `json:"statuses"`
			RetryAfter int    `json:"retry_after"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PostID == "" {
			http.Error(w, `{"error":"post_id and statuses are required"}`, http.StatusBadRequest)
			return
		}
		h.scriptResponses(req.PostID, req.Statuses, req.RetryAfter)
		_ = json.NewEncoder(w).Encode(h.postbackResponses(req.PostID))
	default:
		postID := r.URL.Query().Get("post_id")
		if postID == "" {
			http.Error(w, `{"error":"post_id is required"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(h.postbackResponses(postID))
	}
}

func (h *hub) handlePostbacks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.allPostbacks())
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ── MQTT CONNECT parsing ─────────────────────────────────────────────────────

// lastWill is the message a CONNECT asks the broker to publish for the client
// when its connection ends without a DISCONNECT (sc-143992).
type lastWill struct {
	topic   string
	payload []byte
	qos     byte
	retain  bool
}

// connectOptions are the parts of a CONNECT's payload after the client id.
type connectOptions struct {
	user, password string
	will           *lastWill
}

// parseConnectOptions extracts what a CONNECT payload carries per its connect
// flags (MQTT 3.1.1 section 3.1): the client id, the will topic and message
// when the will flag is set, then the user name and the password when their
// flags are.
func parseConnectOptions(payload []byte) (connectOptions, error) {
	var opts connectOptions
	if len(payload) < 2 {
		return opts, fmt.Errorf("short CONNECT")
	}
	n := int(payload[0])<<8 | int(payload[1])
	if len(payload) < 2+n+4 {
		return opts, fmt.Errorf("short CONNECT variable header")
	}
	flags := payload[2+n+1]
	pos := 2 + n + 1 + 1 + 2
	field := func() (string, error) {
		if len(payload) < pos+2 {
			return "", fmt.Errorf("short CONNECT payload")
		}
		l := int(payload[pos])<<8 | int(payload[pos+1])
		pos += 2
		if len(payload) < pos+l {
			return "", fmt.Errorf("short CONNECT payload field")
		}
		v := string(payload[pos : pos+l])
		pos += l
		return v, nil
	}
	if _, err := field(); err != nil { // client id
		return opts, err
	}
	if flags&0x04 != 0 { // will topic and message
		topic, err := field()
		if err != nil {
			return opts, err
		}
		message, err := field()
		if err != nil {
			return opts, err
		}
		opts.will = &lastWill{
			topic:   topic,
			payload: []byte(message),
			qos:     flags >> 3 & 0x03,
			retain:  flags&0x20 != 0,
		}
	}
	var err error
	if flags&0x80 != 0 {
		if opts.user, err = field(); err != nil {
			return opts, err
		}
	}
	if flags&0x40 != 0 {
		if opts.password, err = field(); err != nil {
			return opts, err
		}
	}
	return opts, nil
}

// connectClientID extracts the client identifier from a CONNECT payload:
// protocol name (length-prefixed), level, flags, keepalive, then client id.
func connectClientID(payload []byte) (string, error) {
	if len(payload) < 2 {
		return "", fmt.Errorf("short CONNECT")
	}
	n := int(payload[0])<<8 | int(payload[1])
	pos := 2 + n + 1 + 1 + 2 // name, level, flags, keepalive
	if len(payload) < pos+2 {
		return "", fmt.Errorf("short CONNECT variable header")
	}
	idLen := int(payload[pos])<<8 | int(payload[pos+1])
	pos += 2
	if len(payload) < pos+idLen {
		return "", fmt.Errorf("short CONNECT client id")
	}
	return string(payload[pos : pos+idLen]), nil
}

// setDesiredOrRead applies patch when there is one, and otherwise reads the
// desired properties without bumping their version.
func (h *hub) setDesiredOrRead(
	deviceID string,
	patch map[string]json.RawMessage,
) (int64, map[string]json.RawMessage) {
	if patch != nil {
		return h.setDesired(deviceID, patch)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(deviceID)
	return d.desiredVersion, desiredDocLocked(d)
}
