package mqtt

import (
	"errors"
	"testing"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// paho completes a refused subscription's token without an error (sc-149475),
// so the return codes decide, under whatever topic paho filed them.
func TestSubscribeError(t *testing.T) {
	notConnected := errors.New("not Connected")
	failed := newFakeToken()
	failed.err = notConnected
	granted := func(codes map[string]byte) pahomqtt.Token {
		return &grantToken{fakeToken: newFakeToken(), granted: codes}
	}
	for _, tc := range []struct {
		name  string
		token pahomqtt.Token
		want  error
	}{
		{"granted at QoS 1", granted(map[string]byte{"a/commands": 1}), nil},
		{"granted at QoS 0", granted(map[string]byte{"a/commands": 0}), nil},
		{"refused", granted(map[string]byte{"a/commands": 0x80}), ErrSubscriptionRefused},
		{
			"one of two refused",
			granted(map[string]byte{"a/commands": 1, "b/commands": 0x80}),
			ErrSubscriptionRefused,
		},
		{"an error", failed, notConnected},
		{"no return codes to read", newFakeToken(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := SubscribeError(tc.token); !errors.Is(err, tc.want) {
				t.Errorf("%v, want %v", err, tc.want)
			}
		})
	}
}
