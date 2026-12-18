package mqtt

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
)

func TestNewClientOptions_DefaultAzureIotHub(t *testing.T) {
	device := agent.Device{
		DeviceId:        "test-device",
		AzureIotHubHost: "myhub.azure-devices.net",
		SharedAccessKey: "c2VjcmV0a2V5", // "secretkey" base64
		Broker:          "",             // triggers default case
	}

	opts, err := NewClientOptions(device, nil)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if opts.ClientID != device.DeviceId {
		t.Errorf("expected ClientID to be %s, got %s", device.DeviceId, opts.ClientID)
	}

	expectedUsername := device.AzureIotHubHost + "/" + device.DeviceId + "/?api-version=2021-04-12"

	if opts.Username != expectedUsername {
		t.Errorf("expected Username to be %s, got %s", expectedUsername, opts.Username)
	}

	if opts.Password == "" {
		t.Error("expected non-empty Password (SAS token)")
	}

	if len(opts.Servers) == 0 {
		t.Error("expected at least one mqtt broker to be configured")
	}

	// ConnectTimeout must be explicitly owned by us, not paho's implicit 30s
	// default, and default to the documented value.
	if opts.ConnectTimeout != utils.DefaultMqttConnectTimeout {
		t.Errorf(
			"expected ConnectTimeout to default to %v, got %v",
			utils.DefaultMqttConnectTimeout,
			opts.ConnectTimeout,
		)
	}

	// Keepalive/ping must be configured explicitly (not paho's implicit default)
	// so a marginal connection is detected in a bounded, predictable time.
	if opts.KeepAlive != int64(utils.DefaultMqttKeepAlive.Seconds()) {
		t.Errorf(
			"expected KeepAlive to default to %v seconds, got %v",
			int64(utils.DefaultMqttKeepAlive.Seconds()),
			opts.KeepAlive,
		)
	}

	if opts.PingTimeout != utils.DefaultMqttPingTimeout {
		t.Errorf(
			"expected PingTimeout to default to %v, got %v",
			utils.DefaultMqttPingTimeout,
			opts.PingTimeout,
		)
	}
}

func TestNewClientOptions_ConnectTimeoutOverride(t *testing.T) {
	override := 12
	device := agent.Device{
		DeviceId:                  "test-device",
		AzureIotHubHost:           "myhub.azure-devices.net",
		SharedAccessKey:           "c2VjcmV0a2V5",
		Broker:                    "",
		MqttConnectTimeoutSeconds: &override,
	}

	opts, err := NewClientOptions(device, nil)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if opts.ConnectTimeout != 12*time.Second {
		t.Errorf(
			"expected ConnectTimeout to honor per-device override (12s), got %v",
			opts.ConnectTimeout,
		)
	}
}

// The certificates list (sc-143994) is a change only when an entry changes:
// a certificate expiring flips its entry once, the days passing change
// nothing, and an empty list and an absent one (a health file an older agent
// wrote) are alike. An empty list is still sent, so the twin, which merges
// what it is sent, drops a list an earlier configuration left there.
func TestHealthSame_CertificatesChangeOnlyWithTheList(t *testing.T) {
	entry := CertificateHealth{
		Subject:  "CN=Fleet Root",
		Role:     "broker_ca",
		NotAfter: "2027-01-16T10:00:00Z",
	}
	a := &Health{Certificates: []CertificateHealth{entry}}
	b := &Health{ReportedAt: "later", Certificates: []CertificateHealth{entry}}
	if !a.Same(b) {
		t.Error("the same list read as a change")
	}
	expired := entry
	expired.Expired = true
	if a.Same(&Health{Certificates: []CertificateHealth{expired}}) {
		t.Error("a certificate that expired did not read as a change")
	}
	notYet := entry
	notYet.NotYetValid = true
	if a.Same(&Health{Certificates: []CertificateHealth{notYet}}) {
		t.Error("a certificate not yet valid did not read as a change")
	}
	if a.Same(&Health{Certificates: []CertificateHealth{entry, entry}}) ||
		a.Same(&Health{}) {
		t.Error("a longer or an empty list did not read as a change")
	}
	if !(&Health{}).Same(&Health{Certificates: []CertificateHealth{}}) {
		t.Error("an empty list and an absent one read as different")
	}

	raw, err := json.Marshal(&Health{Certificates: []CertificateHealth{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"certificates":[]`) {
		t.Errorf("an empty list is not sent: %s", raw)
	}
	raw, _ = json.Marshal(a)
	if !strings.Contains(
		string(raw),
		`"certificates":[{"subject":"CN=Fleet Root","role":"broker_ca","not_after":"2027-01-16T10:00:00Z","expired":false}]`,
	) {
		t.Errorf("the entry's shape: %s", raw)
	}
}
