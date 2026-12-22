//go:build integration

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"golang.org/x/text/encoding/unicode"
)

// startFixture runs the broker, engine and postback receiver on loopback ports
// and returns a client TLS config that trusts the fixture's CA.
func startFixture(
	t *testing.T,
) (brokerAddr, engineURL, postbackBase string, clientTLS *tls.Config, h *hub) {
	t.Helper()
	tlsConfig, caPEM, err := newTLSConfig("127.0.0.1", brokerCAName)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	clientTLS = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	brokerAddr = ln.Addr().String()

	engineLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	postbackLn, err := tls.Listen("tcp", "127.0.0.1:0", tlsConfig.Clone())
	if err != nil {
		t.Fatal(err)
	}
	engineURL = "http://" + engineLn.Addr().String()
	postbackBase = "https://" + postbackLn.Addr().String()

	h = newHub(postbackBase, 5*time.Second)
	broker = h
	modeFile := t.TempDir() + "/mode"
	if err := writeFile(modeFile, modeAck); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c, modeFile)
		}
	}()
	go func() { _ = http.Serve(engineLn, h.engineMux()) }()
	go func() { _ = http.Serve(postbackLn, h.postbackMux()) }()
	t.Cleanup(func() { _ = engineLn.Close(); _ = postbackLn.Close() })
	return
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

// connectDevice connects a paho client as deviceID and subscribes to its C2D
// topic. Auto-ack is disabled so a test can decide whether to acknowledge.
func connectDevice(
	t *testing.T,
	brokerAddr, deviceID string,
	clientTLS *tls.Config,
	onMessage mqtt.MessageHandler,
) mqtt.Client {
	t.Helper()
	opts := mqtt.NewClientOptions().
		AddBroker("tls://" + brokerAddr).
		SetClientID(deviceID).
		SetTLSConfig(clientTLS).
		SetAutoReconnect(false).
		SetAutoAckDisabled(true).
		SetConnectTimeout(5 * time.Second)
	c := mqtt.NewClient(opts)
	if tok := c.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("connect: %v", tok.Error())
	}
	sub := c.Subscribe("devices/"+deviceID+"/messages/devicebound/#", 1, onMessage)
	if !sub.WaitTimeout(5*time.Second) || sub.Error() != nil {
		t.Fatalf("subscribe: %v", sub.Error())
	}
	return c
}

func postResult(t *testing.T, clientTLS *tls.Config, postbackBase, postID, body string) int {
	t.Helper()
	hc := &http.Client{
		Transport: &http.Transport{TLSClientConfig: clientTLS},
		Timeout:   5 * time.Second,
	}
	resp, err := hc.Post(
		postbackBase+"/webhooks/custom/action/"+postID,
		"application/json",
		bytes.NewBufferString(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// trigger posts the suite's send-command form to the stand-in engine. It
// returns an error rather than failing the test because callers run it on a
// goroutine while the device side of the round trip is driven on the test's.
func trigger(engineURL, deviceID, commands string) (int, []byte, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("device_id", deviceID)
	_ = mw.WriteField("commands", commands)
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, engineURL+"/webhooks/custom/trigger/a/b", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body, nil
}

// The round trip the suite's send-command performs: trigger -> C2D publish ->
// device posts back -> trigger answers in the engine's envelope.
func TestFixture_TriggerDeliversAndReturnsThePostback(t *testing.T) {
	brokerAddr, engineURL, postbackBase, clientTLS, _ := startFixture(t)
	received := make(chan mqtt.Message, 4)
	c := connectDevice(
		t,
		brokerAddr,
		"dev-1",
		clientTLS,
		func(_ mqtt.Client, m mqtt.Message) { received <- m },
	)
	defer c.Disconnect(100)

	done := make(chan struct{})
	var status int
	var body []byte
	var trigErr error
	go func() {
		status, body, trigErr = trigger(engineURL, "dev-1", `"echo \"hello world\""`)
		close(done)
	}()

	var m mqtt.Message
	select {
	case m = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("device never received the C2D message")
	}
	var msg struct {
		PostID   string `json:"post_id"`
		Commands string `json:"commands"`
	}
	if err := json.Unmarshal(m.Payload(), &msg); err != nil || msg.PostID == "" {
		t.Fatalf("bad C2D payload %s: %v", m.Payload(), err)
	}
	decoded, err := decodeCommands(msg.Commands)
	if err != nil || decoded != `echo "hello world"` {
		t.Errorf(
			"commands = %q (decoded %q, %v); want the suite's quoting unwrapped, base64-encoded",
			msg.Commands,
			decoded,
			err,
		)
	}
	m.Ack()
	result := `{"error":"","output":"hello world\n"}`
	if code := postResult(t, clientTLS, postbackBase, msg.PostID, result); code != 200 {
		t.Fatalf("first postback: %d", code)
	}
	<-done
	if trigErr != nil {
		t.Fatal(trigErr)
	}
	if status != 200 {
		t.Fatalf("trigger status %d: %s", status, body)
	}
	var env struct {
		Output struct {
			Output struct {
				CommandResults struct {
					Output string `json:"output"`
				} `json:"command_results"`
			} `json:"output"`
		} `json:"output"`
	}
	if err := json.Unmarshal(body, &env); err != nil ||
		env.Output.Output.CommandResults.Output != "hello world\n" {
		t.Fatalf("trigger envelope not engine-shaped: %s", body)
	}
	if code := postResult(t, clientTLS, postbackBase, msg.PostID, `{}`); code != 400 {
		t.Errorf("duplicate postback = %d, want 400 fulfilled", code)
	}
}

// A message published to a device that disconnects without acknowledging is
// delivered again, flagged DUP, to the next subscriber - the broker behaviour
// the agent's journal (sc-115628) is built against.
func TestFixture_UnacknowledgedMessageIsRedeliveredWithDup(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	first := make(chan mqtt.Message, 1)
	c1 := connectDevice(
		t,
		brokerAddr,
		"dev-2",
		clientTLS,
		func(_ mqtt.Client, m mqtt.Message) { first <- m },
	)

	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Post(
		engineURL+"/_control/enqueue",
		"application/json",
		bytes.NewBufferString(
			`{"device_id":"dev-2","post_id":"p1","commands":"sleep 1"}`,
		),
	)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enqueue: %v %v", err, resp)
	}
	select {
	case m := <-first:
		if m.Duplicate() {
			t.Error("first delivery flagged DUP")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first delivery never arrived")
	}
	c1.Disconnect(0) // without acking
	snap := func() deviceSnapshot {
		deadline := time.Now().Add(5 * time.Second)
		for {
			s := h.snapshot("dev-2")
			if s.Inflight == 0 || time.Now().After(deadline) {
				return s
			}
			time.Sleep(10 * time.Millisecond) // sleep-ok: poll interval
		}
	}()
	if snap.Queued != 1 || snap.Inflight != 0 || snap.Delivered != 0 {
		t.Fatalf("after disconnect: %+v, want the message requeued", snap)
	}

	second := make(chan mqtt.Message, 1)
	c2 := connectDevice(
		t,
		brokerAddr,
		"dev-2",
		clientTLS,
		func(_ mqtt.Client, m mqtt.Message) { second <- m },
	)
	defer c2.Disconnect(100)
	select {
	case m := <-second:
		if !m.Duplicate() {
			t.Error("redelivery not flagged DUP")
		}
		m.Ack()
	case <-time.After(5 * time.Second):
		t.Fatal("message was not redelivered to the new subscriber")
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.snapshot("dev-2").Delivered != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) // sleep-ok: poll interval
	}
	if s := h.snapshot("dev-2"); s.Delivered != 1 || s.Queued != 0 || s.Inflight != 0 {
		t.Errorf("after ack: %+v, want delivered=1 and nothing pending", s)
	}
}

// A trigger whose device never answers gets the real engine's 408 shape, which
// send-command classifies as engine-timeout.
func TestFixture_TriggerTimesOutLikeTheEngine(t *testing.T) {
	_, engineURL, _, _, h := startFixture(t)
	h.engineTimeout = 300 * time.Millisecond
	status, body, err := trigger(engineURL, "dev-nobody", `"echo hi"`)
	if err != nil {
		t.Fatal(err)
	}
	if status != 408 ||
		!bytes.Contains(body, []byte("did not complete in a reasonable amount of time")) {
		t.Fatalf("got %d %s", status, body)
	}
}

// PowerShell commands that post their own result get $post_url defined for
// them, as the real engine's wrapper does.
func TestFixture_PostURLIsDefinedForSelfPostingScripts(t *testing.T) {
	brokerAddr, engineURL, postbackBase, clientTLS, _ := startFixture(t)
	received := make(chan mqtt.Message, 1)
	c := connectDevice(
		t,
		brokerAddr,
		"dev-3",
		clientTLS,
		func(_ mqtt.Client, m mqtt.Message) { received <- m },
	)
	defer c.Disconnect(100)
	go func() { _, _, _ = trigger(engineURL, "dev-3", `"Invoke-RestMethod -Uri $post_url -Method Post"`) }()
	select {
	case m := <-received:
		m.Ack()
		var msg struct{ Commands string }
		_ = json.Unmarshal(m.Payload(), &msg)
		decoded, _ := decodeCommands(msg.Commands)
		if !strings.HasPrefix(decoded, `$post_url = "`+postbackBase+`/webhooks/custom/action/`) {
			t.Fatalf("commands did not get $post_url defined: %q", decoded)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no delivery")
	}
}

// decodeCommands reverses encodeCommands the way the agent does: base64, then
// UTF-16LE.
func decodeCommands(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	decoder := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewDecoder()
	out, err := decoder.Bytes(raw)
	return string(out), err
}

// The hermetic stand-in for cutting the device's network path (sc-126319):
// taking a device offline drops its live connection, refuses its CONNECT
// while offline, and lets it back once online - the agent then exercises the
// same connection-lost, backoff and resubscribe path as on a real cut.
func TestFixture_OfflineDropsRefusesThenReadmits(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	const device = "offline-device"
	client := connectDevice(t, brokerAddr, device, clientTLS, func(mqtt.Client, mqtt.Message) {})

	resp, err := http.Post(engineURL+"/_control/devices/"+device+"/offline?seconds=60", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for client.IsConnectionOpen() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}
	if client.IsConnectionOpen() {
		t.Fatal("the live connection survived the offline control")
	}
	if snap := h.snapshot(device); !snap.Offline || snap.Connected != 0 {
		t.Fatalf("snapshot after offline = %+v", snap)
	}

	// A fresh CONNECT is refused while offline.
	opts := mqtt.NewClientOptions().AddBroker("tls://" + brokerAddr).SetClientID(device).
		SetTLSConfig(clientTLS).SetAutoReconnect(false).SetConnectTimeout(3 * time.Second)
	retry := mqtt.NewClient(opts)
	if tok := retry.Connect(); tok.WaitTimeout(5*time.Second) && tok.Error() == nil {
		t.Fatal("CONNECT was accepted while the device was offline")
	}

	resp, err = http.Post(engineURL+"/_control/devices/"+device+"/online", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	again := connectDevice(t, brokerAddr, device, clientTLS, func(mqtt.Client, mqtt.Message) {})
	defer again.Disconnect(100)
	if snap := h.snapshot(device); snap.Offline || snap.Connected != 1 || snap.Connects < 2 {
		t.Fatalf("snapshot after online = %+v", snap)
	}
}

// keep=true refuses the device's new CONNECTs and leaves the connection it
// holds up (sc-151162): the agent's settings still arrive, and the
// connection they make it open is refused.
func TestFixture_OfflineKeepRefusesOnlyNewConnections(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	const device = "keep-device"
	client := connectDevice(t, brokerAddr, device, clientTLS, func(mqtt.Client, mqtt.Message) {})
	defer client.Disconnect(100)

	resp, err := http.Post(
		engineURL+"/_control/devices/"+device+"/offline?seconds=60&keep=true", "", nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	time.Sleep(200 * time.Millisecond) // sleep-ok: give a wrongful drop time to land
	if !client.IsConnectionOpen() {
		t.Fatal("keep=true dropped the live connection")
	}
	if snap := h.snapshot(device); !snap.Offline || snap.Connected != 1 {
		t.Fatalf("snapshot after offline with keep = %+v", snap)
	}

	opts := mqtt.NewClientOptions().AddBroker("tls://" + brokerAddr).SetClientID(device).
		SetTLSConfig(clientTLS).SetAutoReconnect(false).SetConnectTimeout(3 * time.Second)
	retry := mqtt.NewClient(opts)
	if tok := retry.Connect(); tok.WaitTimeout(5*time.Second) && tok.Error() == nil {
		t.Fatal("a new CONNECT was accepted while the device was offline with keep")
	}
}

// A refused command subscription (sc-149475) drops the device and answers its
// next SUBSCRIBE with 0x80. paho completes that token without an error, which
// is what the agent has to see through, and nothing is delivered until the
// subscription is granted again.
func TestFixture_RefusedCommandSubscription(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	const device = "refused-device"
	const topic = "devices/" + device + "/messages/devicebound/#"
	client := connectDevice(t, brokerAddr, device, clientTLS, func(mqtt.Client, mqtt.Message) {})

	control := func(query string) int {
		t.Helper()
		resp, err := http.Post(
			engineURL+"/_control/devices/"+device+"/refuse-commands"+query, "", nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := control("?refuse=perhaps"); code != http.StatusBadRequest {
		t.Errorf("a malformed control answered %d", code)
	}
	if code := control("?refuse=true"); code != http.StatusOK {
		t.Fatalf("refusing answered %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for client.IsConnectionOpen() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}
	if client.IsConnectionOpen() {
		t.Fatal("the live connection survived the refusal")
	}

	h.enqueue(device, json.RawMessage(`{"post_id":"p1"}`))
	received := make(chan mqtt.Message, 1)
	retry := mqtt.NewClient(mqtt.NewClientOptions().AddBroker("tls://" + brokerAddr).
		SetClientID(device).SetTLSConfig(clientTLS).SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second))
	if tok := retry.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("connect: %v", tok.Error())
	}
	defer retry.Disconnect(100)
	subscribe := func() byte {
		t.Helper()
		tok := retry.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) { received <- m })
		if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("subscribe: %v", tok.Error())
		}
		return tok.(*mqtt.SubscribeToken).Result()[topic]
	}
	if code := subscribe(); code != 0x80 {
		t.Errorf("the refused subscription returned %#x, want 0x80", code)
	}
	if snap := h.snapshot(device); snap.SubscribeRefusals != 1 || snap.Queued != 1 {
		t.Errorf("snapshot after the refusal = %+v", snap)
	}

	if code := control("?refuse=false"); code != http.StatusOK || !retry.IsConnectionOpen() {
		t.Errorf("granting answered %d, connected %t", code, retry.IsConnectionOpen())
	}
	if code := subscribe(); code != 1 {
		t.Errorf("the granted subscription returned %#x, want QoS 1", code)
	}
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Error("the queued command never arrived once the subscription was granted")
	}
}

// A PUBACK the broker is told to lose leaves the message in flight, so the
// disconnect requeues it and the next subscriber receives it again with DUP -
// the lost-acknowledgement redelivery the command journal de-duplicates by
// tombstone (sc-126322). The snapshot counts both PUBACKs.
func TestFixture_LostPubackRedeliversWithDup(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Post(
		engineURL+"/_control/devices/dev-5/lose-next-puback",
		"application/json",
		nil,
	)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("lose-next-puback: %v %v", err, resp)
	}
	if s := h.snapshot("dev-5"); !s.LoseNextPuback {
		t.Fatalf("snapshot does not show the armed loss: %+v", s)
	}

	first := make(chan mqtt.Message, 1)
	c1 := connectDevice(
		t,
		brokerAddr,
		"dev-5",
		clientTLS,
		func(_ mqtt.Client, m mqtt.Message) { first <- m },
	)
	resp, err = hc.Post(
		engineURL+"/_control/enqueue",
		"application/json",
		bytes.NewBufferString(`{"device_id":"dev-5","post_id":"p5","commands":"echo hi"}`),
	)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("enqueue: %v %v", err, resp)
	}
	select {
	case m := <-first:
		m.Ack() // the PUBACK the broker loses
	case <-time.After(5 * time.Second):
		t.Fatal("first delivery never arrived")
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.snapshot("dev-5").Pubacks < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) // sleep-ok: poll interval
	}
	if s := h.snapshot("dev-5"); s.Pubacks != 1 || s.Inflight != 1 || s.Delivered != 0 ||
		s.LoseNextPuback {
		t.Fatalf(
			"after the lost PUBACK: %+v, want it counted, the message still in flight, the arm cleared",
			s,
		)
	}
	c1.Disconnect(0)

	second := make(chan mqtt.Message, 1)
	c2 := connectDevice(
		t,
		brokerAddr,
		"dev-5",
		clientTLS,
		func(_ mqtt.Client, m mqtt.Message) { second <- m },
	)
	defer c2.Disconnect(100)
	select {
	case m := <-second:
		if !m.Duplicate() {
			t.Error("redelivery after the lost PUBACK not flagged DUP")
		}
		m.Ack()
	case <-time.After(5 * time.Second):
		t.Fatal("message was not redelivered after the lost PUBACK")
	}
	deadline = time.Now().Add(5 * time.Second)
	for h.snapshot("dev-5").Delivered != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) // sleep-ok: poll interval
	}
	if s := h.snapshot("dev-5"); s.Delivered != 1 || s.Pubacks != 2 || s.Inflight != 0 ||
		s.Queued != 0 {
		t.Errorf(
			"after the honoured PUBACK: %+v, want delivered=1 pubacks=2 and nothing pending",
			s,
		)
	}
}

// Scripted postback responses: the engine answers the scripted statuses in
// order without recording, then records the first accepted result and refuses
// the duplicate; every attempt is counted (sc-126322).
func TestFixture_ScriptedPostbackResponses(t *testing.T) {
	_, engineURL, postbackBase, clientTLS, h := startFixture(t)
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Post(
		engineURL+"/_control/postback-responses",
		"application/json",
		bytes.NewBufferString(`{"post_id":"p6","statuses":[503,500,200]}`),
	)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("script: %v %v", err, resp)
	}
	want := []int{503, 500, 200, 400}
	for i, status := range want {
		if got := postResult(t, clientTLS, postbackBase, "p6", `{"output":"x"}`); got != status {
			t.Errorf("postback %d: status %d, want %d", i+1, got, status)
		}
	}
	snap := h.postbackResponses("p6")
	if snap.Attempts != 4 || len(snap.Remaining) != 0 || !snap.Recorded {
		t.Errorf("snapshot %+v, want attempts=4, nothing remaining, recorded", snap)
	}
	if n := len(h.allPostbacks()); n != 1 {
		t.Errorf("engine holds %d postbacks, want exactly the one accepted result", n)
	}
	// The GET form answers the same snapshot over HTTP, including for a post_id
	// that was never scripted.
	r, err := hc.Get(engineURL + "/_control/postback-responses?post_id=p6")
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("GET: %v %v", err, r)
	}
	var got postbackResponsesSnapshot
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Attempts != 4 || !got.Recorded {
		t.Errorf("GET snapshot %+v", got)
	}
	if u := h.postbackResponses("never"); u.Attempts != 0 || u.Recorded {
		t.Errorf("unscripted post_id snapshot %+v", u)
	}
}

// A scripted answer carries the Retry-After the scenario asked for, and the
// snapshot stamps every attempt so the scenario can assert the agent waited
// (sc-132997).
func TestFixture_ScriptedRetryAfter(t *testing.T) {
	_, engineURL, postbackBase, clientTLS, h := startFixture(t)
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Post(
		engineURL+"/_control/postback-responses",
		"application/json",
		bytes.NewBufferString(`{"post_id":"p7","statuses":[429,503,200],"retry_after":20}`),
	)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("script: %v %v", err, resp)
	}
	for i, want := range []struct {
		status     int
		retryAfter string
	}{{429, "20"}, {503, "20"}, {200, ""}} {
		tlsClient := &http.Client{
			Transport: &http.Transport{TLSClientConfig: clientTLS},
			Timeout:   5 * time.Second,
		}
		r, err := tlsClient.Post(
			postbackBase+"/webhooks/custom/action/p7",
			"application/json",
			bytes.NewBufferString(`{"output":"x"}`),
		)
		if err != nil {
			t.Fatalf("postback %d: %v", i+1, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != want.status || r.Header.Get("Retry-After") != want.retryAfter {
			t.Errorf(
				"postback %d: %d Retry-After %q, want %d %q",
				i+1, r.StatusCode, r.Header.Get("Retry-After"), want.status, want.retryAfter,
			)
		}
	}
	snap := h.postbackResponses("p7")
	if snap.Attempts != 3 || len(snap.AttemptsAt) != 3 || snap.RetryAfter != 20 || !snap.Recorded {
		t.Errorf("snapshot %+v, want 3 stamped attempts, retry_after 20, recorded", snap)
	}
	for i := 1; i < len(snap.AttemptsAt); i++ {
		if snap.AttemptsAt[i].Before(snap.AttemptsAt[i-1]) {
			t.Errorf("attempts_at out of order: %v", snap.AttemptsAt)
		}
	}
}

// A reported-properties PATCH is kept per device and served back merged, so
// the harness can read what the agent reports about itself (sc-129687).
func TestFixture_TwinReportedPropertiesAreStoredAndMerged(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	c := connectDevice(t, brokerAddr, "dev-8", clientTLS, func(mqtt.Client, mqtt.Message) {})
	defer c.Disconnect(100)
	topic := "$iothub/twin/PATCH/properties/reported/?$rid=1"
	for _, payload := range []string{
		`{"agent_version":"v1.6.1","health":{"journal":{"pending":1}}}`,
		`{"health":{"journal":{"pending":0,"degraded":false}}}`,
	} {
		tok := c.Publish(topic, 0, false, payload)
		if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("publish: %v", tok.Error())
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(h.twin("dev-8")) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) // sleep-ok: poll interval
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Get(engineURL + "/_control/devices/dev-8/twin")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("twin: %v %v", err, resp)
	}
	var got struct {
		Reported map[string]json.RawMessage `json:"reported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if string(got.Reported["agent_version"]) != `"v1.6.1"` {
		t.Errorf("agent_version lost by the merge: %s", got.Reported["agent_version"])
	}
	if !strings.Contains(string(got.Reported["health"]), `"degraded":false`) {
		t.Errorf("the later PATCH did not replace health: %s", got.Reported["health"])
	}
	enqueue := bytes.NewBufferString(`{"device_id":"dev-8","post_id":"p8","commands":"echo"}`)
	if _, err := hc.Post(engineURL+"/_control/enqueue", "application/json", enqueue); err != nil {
		t.Fatal(err)
	}
	if s := h.snapshot("dev-8"); s.Queued+s.Inflight+s.Delivered != 1 {
		t.Errorf("the twin store disturbed message delivery: %+v", s)
	}
}

// The fixture plays IoT Hub's twin for runtime settings (sc-129688): a GET is
// answered with desired and reported, a desired change set through the
// control surface is delivered as a PATCH with its $version, a reported PATCH
// is answered with 204, and reported properties merge key by key.
func TestFixture_TwinDesiredPropertiesGetPatchAndMerge(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	c := connectDevice(t, brokerAddr, "dev-9", clientTLS, func(mqtt.Client, mqtt.Message) {})
	defer c.Disconnect(100)
	got := make(chan mqtt.Message, 16)
	sub := c.SubscribeMultiple(map[string]byte{
		"$iothub/twin/PATCH/properties/desired/#": 0,
		"$iothub/twin/res/#":                      0,
	}, func(_ mqtt.Client, m mqtt.Message) { got <- m })
	if !sub.WaitTimeout(5*time.Second) || sub.Error() != nil {
		t.Fatalf("twin subscribe: %v", sub.Error())
	}
	next := func() mqtt.Message {
		t.Helper()
		select {
		case m := <-got:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("no twin message")
			return nil
		}
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	setDesired := func(body string) {
		t.Helper()
		resp, err := hc.Post(
			engineURL+"/_control/devices/dev-9/desired",
			"application/json",
			strings.NewReader(body),
		)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("desired: %v %v", err, resp)
		}
	}

	// Set before the GET: the GET carries it.
	setDesired(`{"command_timeout_seconds": 5}`)
	if m := next(); !strings.HasPrefix(
		m.Topic(),
		"$iothub/twin/PATCH/properties/desired/?$version=1",
	) ||
		!strings.Contains(string(m.Payload()), `"command_timeout_seconds":5`) ||
		!strings.Contains(string(m.Payload()), `"$version":1`) {
		t.Fatalf("desired PATCH %s %s", m.Topic(), m.Payload())
	}
	if tok := c.Publish("$iothub/twin/GET/?$rid=1001", 0, false, []byte{}); !tok.WaitTimeout(
		5 * time.Second,
	) {
		t.Fatal("GET publish")
	}
	m := next()
	if m.Topic() != "$iothub/twin/res/200/?$rid=1001" {
		t.Fatalf("GET answer topic %s", m.Topic())
	}
	var doc struct {
		Desired map[string]json.RawMessage `json:"desired"`
	}
	if err := json.Unmarshal(m.Payload(), &doc); err != nil ||
		string(
			doc.Desired["$version"],
		) != "1" || string(doc.Desired["command_timeout_seconds"]) != "5" {
		t.Fatalf("GET answer %s: %v", m.Payload(), err)
	}

	// A reported PATCH is answered with 204, and per-key objects accumulate.
	for _, payload := range []string{
		`{"settings_ack":{"command_timeout_seconds":{"status":"applied"}}}`,
		`{"settings_ack":{"worker_count":{"status":"rejected"}}}`,
	} {
		tok := c.Publish("$iothub/twin/PATCH/properties/reported/?$rid=1", 0, false, payload)
		if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("reported publish: %v", tok.Error())
		}
		if m := next(); !strings.HasPrefix(m.Topic(), "$iothub/twin/res/204/?$rid=1") {
			t.Fatalf("reported PATCH answer %s", m.Topic())
		}
	}
	ack := string(h.twin("dev-9")["settings_ack"])
	if !strings.Contains(ack, "command_timeout_seconds") || !strings.Contains(ack, "worker_count") {
		t.Errorf("reported properties did not merge key by key: %s", ack)
	}

	// null removes a desired key.
	setDesired(`{"command_timeout_seconds": null, "logging_level": "debug"}`)
	_ = next()
	resp, err := hc.Get(engineURL + "/_control/devices/dev-9/desired")
	if err != nil {
		t.Fatal(err)
	}
	var read struct {
		Version int64                      `json:"version"`
		Desired map[string]json.RawMessage `json:"desired"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&read); err != nil {
		t.Fatal(err)
	}
	if read.Version != 2 || read.Desired["command_timeout_seconds"] != nil ||
		string(read.Desired["logging_level"]) != `"debug"` {
		t.Errorf("desired after removal: %+v", read)
	}
}

// Generic MQTT broker mode (sc-139471): the configured login is required -
// a wrong one is refused with return code 4 and counted - commands arrive on
// the configured topic, and a password changed through the control surface
// drops the connection and refuses the old login.
func TestFixture_GenericModeChecksTheLoginAndUsesItsTopic(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	h.genericUser, h.genericPassword, h.genericTopic = "agent", "right-pass", "fleet/{device_id}/cmd"
	const device = "generic-device"

	login := func(password string) (mqtt.Client, error) {
		opts := mqtt.NewClientOptions().
			AddBroker("tls://" + brokerAddr).
			SetClientID(device).
			SetUsername("agent").
			SetPassword(password).
			SetTLSConfig(clientTLS).
			SetAutoReconnect(false).
			SetAutoAckDisabled(true).
			SetConnectTimeout(5 * time.Second)
		c := mqtt.NewClient(opts)
		tok := c.Connect()
		if !tok.WaitTimeout(5 * time.Second) {
			return nil, io.ErrNoProgress
		}
		return c, tok.Error()
	}

	if _, err := login("wrong-pass"); err == nil ||
		!strings.Contains(err.Error(), "bad user name or password") {
		t.Fatalf("a wrong password: %v, want bad user name or password", err)
	}
	// paho, not pinned to a protocol version, retries a refused CONNECT as
	// MQTT 3.1, so one login is one or two refusals.
	if snap := h.snapshot(device); snap.AuthRefusals < 1 || snap.Connects != 0 {
		t.Fatalf("snapshot after the refusal = %+v", snap)
	}

	client, err := login("right-pass")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	sub := client.Subscribe("fleet/"+device+"/cmd", 1, func(_ mqtt.Client, m mqtt.Message) {
		m.Ack()
		got <- m.Topic()
	})
	if !sub.WaitTimeout(5*time.Second) || sub.Error() != nil {
		t.Fatalf("subscribe: %v", sub.Error())
	}
	h.enqueue(device, json.RawMessage(`{"post_id":"g1"}`))
	select {
	case topic := <-got:
		if topic != "fleet/"+device+"/cmd" {
			t.Errorf("delivered on %s", topic)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command never arrived on the generic topic")
	}

	resp, err := http.Post(engineURL+"/_control/generic-password", "text/plain",
		strings.NewReader("rotated-pass"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("password control answered %d", resp.StatusCode)
	}
	deadline := time.Now().Add(5 * time.Second)
	for client.IsConnectionOpen() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}
	if client.IsConnectionOpen() {
		t.Fatal("the connection survived the password change")
	}
	if _, err := login("right-pass"); err == nil {
		t.Fatal("the old password still logs in")
	}
	again, err := login("rotated-pass")
	if err != nil {
		t.Fatal(err)
	}
	again.Disconnect(100)
}

// The engine takes postbacks on its extra path too (sc-139472) and records
// the path each arrived on, so a scenario can tell a postback_url template
// was followed.
func TestFixture_PostbackOnTheExtraPathRecordsItsPath(t *testing.T) {
	_, engineURL, postbackBase, clientTLS, _ := startFixture(t)
	hc := &http.Client{
		Transport: &http.Transport{TLSClientConfig: clientTLS},
		Timeout:   5 * time.Second,
	}
	for _, path := range []string{"/results/custom-1", "/webhooks/custom/action/rewst-1"} {
		resp, err := hc.Post(
			postbackBase+path,
			"application/json",
			strings.NewReader(`{"result":{}}`),
		)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s answered %d", path, resp.StatusCode)
		}
	}
	resp, err := http.Get(engineURL + "/_control/postbacks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var all []postback
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, p := range all {
		paths[p.PostID] = p.Path
	}
	if paths["custom-1"] != "/results/custom-1" ||
		paths["rewst-1"] != "/webhooks/custom/action/rewst-1" {
		t.Errorf("recorded %v", paths)
	}
}

// The second postback receiver (sc-143993) is reached with its own CA and not
// with the broker's, which is the one the host trusts; a result it takes is
// the same engine's.
func TestFixture_PrivatePostbackCAIsNotTheBrokersCA(t *testing.T) {
	_, engineURL, postbackBase, brokerTLS, h := startFixture(t)
	privateTLS, privateCAPEM, err := newTLSConfig("127.0.0.1", privateCAName)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", privateTLS)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h.postbackMux(), ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	privateBase := "https://" + ln.Addr().String()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(privateCAPEM)

	post := func(trust *tls.Config, url string) error {
		hc := &http.Client{
			Transport: &http.Transport{TLSClientConfig: trust},
			Timeout:   30 * time.Second,
		}
		defer hc.CloseIdleConnections()
		resp, err := hc.Post(url, "application/json", strings.NewReader(`{"result":{}}`))
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	private := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	var refused *tls.CertificateVerificationError
	if err := post(brokerTLS, privateBase+"/results/refused-1"); !errors.As(err, &refused) {
		t.Errorf("the broker's CA vouched for the private receiver: %v", err)
	}
	if err := post(private, postbackBase+"/results/refused-2"); !errors.As(err, &refused) {
		t.Errorf("the private CA vouched for the public receiver: %v", err)
	}
	if err := post(private, privateBase+"/results/trusted-1"); err != nil {
		t.Errorf("the private CA did not vouch for its own receiver: %v", err)
	}

	resp, err := http.Get(engineURL + "/_control/postbacks")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var all []postback
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].PostID != "trusted-1" || all[0].Path != "/results/trusted-1" {
		t.Errorf("recorded %+v, want trusted-1 alone", all)
	}
}

// What a device publishes outside the $iothub/ topics - an agent's results on
// mqtt_results_topic (sc-143991) - is acknowledged and served by the control
// surface with its topic, QoS and retain flag, JSON kept as JSON.
func TestFixture_DevicePublishesAreRecorded(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, _ := startFixture(t)
	const device = "results-device"
	c := connectDevice(t, brokerAddr, device, clientTLS, func(mqtt.Client, mqtt.Message) {})
	defer c.Disconnect(100)

	envelope := `{"post_id":"r1","result":{"output":"ok\n","error":""}}`
	for _, p := range []struct {
		topic   string
		qos     byte
		payload string
	}{
		{"agents/" + device + "/results", 1, envelope},
		{"agents/" + device + "/other", 0, "plain text"},
		{"$iothub/twin/PATCH/properties/reported/?$rid=1", 0, `{"agent_version":"v1"}`},
	} {
		tok := c.Publish(p.topic, p.qos, false, []byte(p.payload))
		if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("publish to %s: %v", p.topic, tok.Error())
		}
	}

	read := func(query string) []devicePublish {
		t.Helper()
		resp, err := http.Get(engineURL + "/_control/publishes" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var got []devicePublish
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// The QoS 0 publish has no PUBACK to wait on; give the broker a moment.
	deadline := time.Now().Add(5 * time.Second)
	for len(read("")) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}

	all := read("")
	if len(all) != 2 {
		t.Fatalf("recorded %+v, want the two non-$iothub publishes", all)
	}
	results := read("?topic=agents/" + device + "/results")
	if len(results) != 1 || results[0].ClientID != device || results[0].QoS != 1 ||
		results[0].Retain || string(results[0].Payload) != envelope {
		t.Errorf("results topic: %+v", results)
	}
	if string(all[1].Payload) != `"plain text"` || all[1].QoS != 0 {
		t.Errorf("a non-JSON publish: %+v", all[1])
	}
}

// A retained message stays on its topic for the control surface to read and
// is replaced by the next one; a client's last will is published, retained,
// when its connection drops and not when it disconnects (sc-143992).
func TestFixture_RetainedMessagesAndTheLastWill(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	h.genericUser, h.genericPassword, h.genericTopic = "agent", "pass", "agents/{device_id}/commands"
	const device, status = "state-device", "agents/state-device/status"

	connect := func() mqtt.Client {
		t.Helper()
		c := mqtt.NewClient(mqtt.NewClientOptions().
			AddBroker("tls://"+brokerAddr).
			SetClientID(device).
			SetUsername("agent").
			SetPassword("pass").
			SetTLSConfig(clientTLS).
			SetAutoReconnect(false).
			SetConnectTimeout(5*time.Second).
			SetWill(status, `{"online":false}`, 1, true))
		if tok := c.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("connect: %v", tok.Error())
		}
		return c
	}
	publish := func(c mqtt.Client, topic string, retained bool, payload string) {
		t.Helper()
		tok := c.Publish(topic, 1, retained, payload)
		if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("publish to %s: %v", topic, tok.Error())
		}
	}
	read := func(topic string) (int, devicePublish) {
		t.Helper()
		resp, err := http.Get(engineURL + "/_control/retained?topic=" + topic)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var got devicePublish
		if resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
		}
		return resp.StatusCode, got
	}

	c := connect()
	if code, _ := read(status); code != http.StatusNotFound {
		t.Errorf("nothing was retained yet, got %d", code)
	}
	publish(c, "agents/state-device/results", false, `{"post_id":"r"}`)
	if code, _ := read("agents/state-device/results"); code != http.StatusNotFound {
		t.Errorf("a message without the retain flag was retained (%d)", code)
	}
	publish(c, status, true, `{"online":true,"since":"a"}`)
	publish(c, status, true, `{"online":true,"since":"b"}`)
	if code, got := read(status); code != http.StatusOK || got.Will ||
		string(got.Payload) != `{"online":true,"since":"b"}` {
		t.Errorf("retained %d %+v, want the last message", code, got)
	}

	// A DISCONNECT discards the will: the retained message stays.
	c.Disconnect(250)
	deadline := time.Now().Add(5 * time.Second)
	for h.snapshot(device).Connected != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}
	if _, got := read(status); string(got.Payload) != `{"online":true,"since":"b"}` {
		t.Errorf("a clean disconnect replaced the retained message: %+v", got)
	}

	// A dropped connection publishes it.
	_ = connect()
	h.setOffline(device, time.Minute)
	for deadline = time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if _, got := read(status); got.Will {
			break
		}
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}
	if _, got := read(status); !got.Will || !got.Retain || got.QoS != 1 ||
		got.ClientID != device || string(got.Payload) != `{"online":false}` {
		t.Errorf("after a dropped connection: %+v, want the last will", got)
	}
}

// In generic mode the desired properties are one retained document
// (sc-143995): a new subscription gets it with the retain flag set, a live one
// gets each replacement whole, and the same control sets both.
func TestFixture_GenericDesiredDocumentIsRetained(t *testing.T) {
	brokerAddr, engineURL, _, clientTLS, h := startFixture(t)
	h.genericUser, h.genericPassword, h.genericTopic = "agent", "pass", "agents/{device_id}/commands"
	const device, desired = "settings-device", "agents/settings-device/desired"

	set := func(patch string) {
		t.Helper()
		resp, err := http.Post(
			engineURL+"/_control/devices/"+device+"/desired",
			"application/json", strings.NewReader(patch),
		)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("set desired: %v %v", err, resp)
		}
		_ = resp.Body.Close()
	}
	set(`{"logging_level":"debug","worker_count":2}`)

	c := mqtt.NewClient(mqtt.NewClientOptions().
		AddBroker("tls://" + brokerAddr).
		SetClientID(device).
		SetUsername("agent").
		SetPassword("pass").
		SetTLSConfig(clientTLS).
		SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second))
	if tok := c.Connect(); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("connect: %v", tok.Error())
	}
	defer c.Disconnect(250)
	got := make(chan mqtt.Message, 4)
	tok := c.Subscribe(desired, 1, func(_ mqtt.Client, m mqtt.Message) { got <- m })
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("subscribe: %v", tok.Error())
	}
	if qos := tok.(*mqtt.SubscribeToken).Result()[desired]; qos != 1 {
		t.Errorf("granted QoS %d, want 1", qos)
	}
	receive := func(retained bool, want string) {
		t.Helper()
		select {
		case m := <-got:
			if m.Topic() != desired || m.Qos() != 1 || m.Retained() != retained ||
				string(m.Payload()) != want {
				t.Errorf("received %s qos%d retained=%t %s, want retained=%t %s",
					m.Topic(), m.Qos(), m.Retained(), m.Payload(), retained, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never arrived", want)
		}
	}
	receive(true, `{"$version":1,"logging_level":"debug","worker_count":2}`)
	set(`{"worker_count":null}`)
	receive(false, `{"$version":2,"logging_level":"debug"}`)
}
