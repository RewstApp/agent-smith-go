package main

import (
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/version"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// A broker that refuses the command subscription (sc-149475): paho reports no
// error, only the return code 0x80, and the agent used to go on as online.

// refusingBroker is a stateBroker that refuses every subscription while
// refuse is set, the way paho hands a refusal over.
type refusingBroker struct {
	stateBroker
	refuse  atomic.Bool
	refused atomic.Int32
}

func (b *refusingBroker) Subscribe(
	topic string,
	qos byte,
	_ pahomqtt.MessageHandler,
) pahomqtt.Token {
	b.record(stateOp{what: "subscribe", topic: topic, qos: qos})
	if b.refuse.Load() {
		b.refused.Add(1)
		return &subscribeToken{result: map[string]byte{topic: 0x80}}
	}
	return &subscribeToken{result: map[string]byte{topic: qos}}
}

const (
	refusedPresence = `{"online":false,"reason":"subscription_refused"}`
	refusedLog      = `error="the broker refused the subscription; check its access rules"`
)

var reconnectDelay = regexp.MustCompile(`Reconnecting in: timeout=(\S+)`)

// A refused subscription is a failed connection on either kind of broker:
// logged, nothing that says the agent is reachable, an update left for the
// helper to roll back, and another attempt on the reconnect backoff.
func TestExecute_ARefusedCommandSubscriptionIsAFailedConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		device agent.Device
		topic  string
		status string
	}{
		{"generic broker", stateDevice(), "agents/dev-1/commands", testStatusTopic},
		{"IoT Hub", timeoutTestDevice(), `"devices/test-device/messages/devicebound/#"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &refusingBroker{}
			client.refuse.Store(true)
			updates := t.TempDir()
			writeRecord(t, updates, agent.LastUpdate{
				From: "v1.11.0", To: version.Version, At: time.Now(), Outcome: agent.UpdatePending,
			})
			_, stop, _ := runStateService(t, tc.device, client, func(svc *serviceContext) {
				svc.updatesDir = updates
			})

			// The second attempt shows the first one ended its cycle.
			waitUntil(t, "a second attempt", func() bool { return client.refused.Load() >= 2 })
			if rec, err := agent.ReadLastUpdate(updates); err != nil || rec == nil ||
				rec.Outcome != agent.UpdatePending {
				t.Errorf("the update record is %+v (%v), want it still pending", rec, err)
			}
			for _, op := range client.operations() {
				if op.what == "unsubscribe" {
					t.Errorf("unsubscribed from a topic it never had: %+v", op)
				}
			}
			if tc.status != "" {
				published := client.on(tc.status)
				if len(published) == 0 {
					t.Fatal("no presence was published")
				}
				for _, op := range published {
					if op.payload != refusedPresence || !op.retained || op.qos != 1 {
						t.Errorf("published the presence %+v while refused", op)
					}
				}
			}

			client.refuse.Store(false)
			waitUntil(t, "the update to be confirmed once subscribed", func() bool {
				rec, err := agent.ReadLastUpdate(updates)
				return err == nil && rec != nil && rec.Outcome == agent.UpdateSucceeded
			})
			if tc.status != "" {
				waitUntil(t, "the online presence", func() bool {
					published := client.on(tc.status)
					return strings.Contains(published[len(published)-1].payload, `"online":true`)
				})
			}

			log := stop()
			want := "Failed to subscribe: topic=" + tc.topic + " " + refusedLog
			if !strings.Contains(log, want) {
				t.Errorf("the log has no %q:\n%s", want, log)
			}
			// The delay doubles, give or take a quarter: a second one over the
			// longest first one was not started afresh by the refusal.
			delays := reconnectDelay.FindAllStringSubmatch(log, -1)
			if len(delays) < 2 {
				t.Fatalf("%d reconnects in the log, want at least 2:\n%s", len(delays), log)
			}
			if second, err := time.ParseDuration(delays[1][1]); err != nil ||
				second <= 2500*time.Millisecond {
				t.Errorf("the second retry waited %s (%v), want a growing delay", delays[1][1], err)
			}
			// Only the subscription that was granted is announced.
			if n := strings.Count(log, "Subscribed to messages"); n != 1 {
				t.Errorf("subscribed %d times according to the log, want once:\n%s", n, log)
			}
			if tc.status == "" && strings.Contains(log, "Presence published") {
				t.Errorf("a presence was published to IoT Hub:\n%s", log)
			}
		})
	}
}

// A cycle the agent ends itself, for a new worker count say, disconnects
// cleanly: the broker drops the last will, so the agent says reconfiguring
// first (sc-151163). When the next subscription is refused, the presence
// says why instead.
func TestExecute_ARefusalReplacesAnEarlierOnlinePresence(t *testing.T) {
	client := &refusingBroker{}
	var svc *serviceContext
	_, stop, _ := runStateService(t, stateDevice(), client, func(s *serviceContext) { svc = s })
	waitUntil(t, "the online presence", func() bool { return len(client.on(testStatusTopic)) == 1 })

	client.refuse.Store(true)
	svc.reconfigure <- struct{}{}
	waitUntil(t, "the refusal", func() bool { return client.refused.Load() > 0 })
	waitUntil(t, "the presence after it", func() bool {
		return len(client.on(testStatusTopic)) > 2
	})
	want := []string{`{"online":false,"reason":"reconfiguring"}`, refusedPresence}
	for i, w := range want {
		if got := client.on(testStatusTopic)[i+1].payload; got != w {
			t.Errorf("presence %d is %s, want %s", i+1, got, w)
		}
	}
	_ = stop()
}
