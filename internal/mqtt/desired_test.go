package mqtt

import (
	"errors"
	"strings"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// grantToken is a completed SUBSCRIBE token with the QoS the broker granted.
type grantToken struct {
	*fakeToken
	granted map[string]byte
}

func (t *grantToken) Result() map[string]byte { return t.granted }

type desiredClient struct {
	pahomqtt.Client
	token   pahomqtt.Token
	topic   string
	qos     byte
	handler pahomqtt.MessageHandler
}

func (c *desiredClient) Subscribe(
	topic string,
	qos byte,
	handler pahomqtt.MessageHandler,
) pahomqtt.Token {
	c.topic, c.qos, c.handler = topic, qos, handler
	return c.token
}

type ackedMessage struct {
	pahomqtt.Message
	payload string
	order   *[]string
}

func (m *ackedMessage) Payload() []byte { return []byte(m.payload) }
func (m *ackedMessage) Ack()            { *m.order = append(*m.order, "ack") }

func TestSubscribeDesired_DeliversThenAcknowledges(t *testing.T) {
	tok := &grantToken{fakeToken: newFakeToken(), granted: map[string]byte{"a/desired": 1}}
	close(tok.done)
	c := &desiredClient{token: tok}
	var order []string
	err := SubscribeDesired(c, "a/desired", time.Second, nil, func(p []byte) {
		order = append(order, string(p))
	})
	if err != nil || c.topic != "a/desired" || c.qos != 1 {
		t.Fatalf("subscribed to %q at QoS %d: %v", c.topic, c.qos, err)
	}
	c.handler(nil, &ackedMessage{payload: "{}", order: &order})
	if strings.Join(order, " ") != "{} ack" {
		t.Errorf("handled in the order %v, want the document, then its acknowledgement", order)
	}
}

// paho completes the token of a refused subscription without an error; only
// the return code tells.
func TestSubscribeDesired_Failures(t *testing.T) {
	done := func(err error) *fakeToken {
		tok := newFakeToken()
		tok.err = err
		close(tok.done)
		return tok
	}
	stopped := make(chan struct{})
	close(stopped)
	for _, tc := range []struct {
		name      string
		token     pahomqtt.Token
		interrupt <-chan struct{}
		want      string
	}{
		{
			name:  "refused by the broker",
			token: &grantToken{fakeToken: done(nil), granted: map[string]byte{"a/desired": 0x80}},
			want:  "the broker refused the subscription",
		},
		{name: "not connected", token: done(errors.New("not Connected")), want: "not Connected"},
		{name: "no SUBACK", token: newFakeToken(), want: "timed out after"},
		{name: "the cycle ended", token: newFakeToken(), interrupt: stopped, want: "abandoned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timeout := 10 * time.Millisecond
			if tc.interrupt != nil {
				timeout = time.Minute
			}
			err := SubscribeDesired(
				&desiredClient{token: tc.token}, "a/desired", timeout, tc.interrupt,
				func([]byte) {},
			)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v, want an error containing %q", err, tc.want)
			}
		})
	}
}
