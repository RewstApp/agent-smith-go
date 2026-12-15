package mqtt

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

func TestResultEnvelope_CarriesTheBodyByteForByte(t *testing.T) {
	// Indented and with a key order json.Marshal would not keep: the body
	// must come out exactly as it went in.
	body := []byte("{\n  \"output\": \"hello world\\n\",\n  \"error\": \"\"\n}")
	got := ResultEnvelope("a1:b2/c3+d#", body)
	want := `{"post_id":"a1:b2/c3+d#","result":` + string(body) + `}`
	if string(got) != want {
		t.Fatalf("envelope\n got %s\nwant %s", got, want)
	}
	var env struct {
		PostID string          `json:"post_id"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(got, &env); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if env.PostID != "a1:b2/c3+d#" || string(env.Result) != string(body) {
		t.Errorf("decoded %+v", env)
	}
}

func TestResultEnvelope_EscapesThePostID(t *testing.T) {
	got := ResultEnvelope(`quote"and\back`, []byte(`{}`))
	if string(got) != `{"post_id":"quote\"and\\back","result":{}}` {
		t.Errorf("envelope %s", got)
	}
}

func TestResultEnvelope_ABodyThatIsNotJSONIsCarriedAsAString(t *testing.T) {
	got := ResultEnvelope("p", []byte("not json"))
	if string(got) != `{"post_id":"p","result":"not json"}` {
		t.Errorf("envelope %s", got)
	}
	if !json.Valid(ResultEnvelope("p", nil)) {
		t.Error("an empty body made an envelope that is not JSON")
	}
}

// resultClient is a paho Client whose Publish records what it was given and
// returns the token the test set.
type resultClient struct {
	pahomqtt.Client
	token    pahomqtt.Token
	topic    string
	qos      byte
	retained bool
	payload  []byte
}

func (c *resultClient) Publish(
	topic string,
	qos byte,
	retained bool,
	payload interface{},
) pahomqtt.Token {
	c.topic, c.qos, c.retained = topic, qos, retained
	c.payload, _ = payload.([]byte)
	return c.token
}

func TestPublishResult_QoS1NotRetainedAndAcknowledged(t *testing.T) {
	tok := newFakeToken()
	close(tok.done)
	c := &resultClient{token: tok}
	if err := PublishResult(c, "agents/d/results", []byte(`{}`), time.Second, nil); err != nil {
		t.Fatalf("an acknowledged publish failed: %v", err)
	}
	if c.topic != "agents/d/results" || c.qos != 1 || c.retained || string(c.payload) != `{}` {
		t.Errorf("published %q qos=%d retained=%t %q", c.topic, c.qos, c.retained, c.payload)
	}
}

func TestPublishResult_Failures(t *testing.T) {
	failed := newFakeToken()
	failed.err = errors.New("not Connected")
	close(failed.done)
	if err := PublishResult(&resultClient{token: failed}, "t", nil, time.Second, nil); err == nil ||
		!strings.Contains(err.Error(), "not Connected") {
		t.Errorf("a publish error: %v", err)
	}

	start := time.Now()
	err := PublishResult(&resultClient{token: newFakeToken()}, "t", nil, 50*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), "no PUBACK from the broker within 50ms") {
		t.Errorf("no PUBACK: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("the wait was not bounded: %s", time.Since(start))
	}

	stop := make(chan struct{})
	close(stop)
	err = PublishResult(&resultClient{token: newFakeToken()}, "t", nil, time.Hour, stop)
	if err == nil || !strings.Contains(err.Error(), "the service is stopping") {
		t.Errorf("interrupted: %v", err)
	}
}
