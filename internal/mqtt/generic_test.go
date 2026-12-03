package mqtt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

func selfSigned(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agent-smith-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func noProxy(*http.Request) (*url.URL, error) { return nil, nil }

// A generic broker (sc-139471) is the one broker its URL names, the device id
// is the client id, and the login is the configured one - nothing of IoT
// Hub's SAS username survives.
func TestNewClientOptions_GenericBroker(t *testing.T) {
	cert, key := selfSigned(t)
	device := agent.Device{
		DeviceId:          "web-01",
		Broker:            agent.BrokerMQTT,
		MqttBrokerURL:     "tls://broker.example",
		MqttUsername:      "agent",
		MqttPassword:      "s3cret",
		MqttCAPEM:         cert,
		MqttClientCertPEM: cert,
		MqttClientKeyPEM:  key,
	}

	opts, err := NewClientOptions(device, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.Servers) != 1 || opts.Servers[0].String() != "tls://broker.example:8883" {
		t.Errorf("brokers %v, want only tls://broker.example:8883", opts.Servers)
	}
	if opts.ClientID != "web-01" || opts.Username != "agent" || opts.Password != "s3cret" {
		t.Errorf("client id %q, login %q/%q", opts.ClientID, opts.Username, opts.Password)
	}
	if opts.TLSConfig == nil || opts.TLSConfig.RootCAs == nil ||
		len(opts.TLSConfig.Certificates) != 1 {
		t.Errorf("TLS config %+v, want the CA and the client certificate", opts.TLSConfig)
	}
	if opts.CustomOpenConnectionFn == nil {
		t.Error("expected the agent's own transport, so wss:// goes through the proxy")
	}
	if opts.ConnectTimeout != device.MqttConnectTimeout() {
		t.Errorf("connect timeout %s, want the device's", opts.ConnectTimeout)
	}

	// A certificate login sends no username.
	device.MqttUsername, device.MqttPassword = "", ""
	opts, err = NewClientOptions(device, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	if opts.Username != "" || opts.Password != "" {
		t.Errorf("a certificate login sent %q/%q", opts.Username, opts.Password)
	}
}

func TestNewClientOptions_GenericBrokerRefusesWhatValidationRefuses(t *testing.T) {
	device := agent.Device{
		DeviceId:      "web-01",
		Broker:        agent.BrokerMQTT,
		MqttBrokerURL: "tcp://broker.example:1883",
		MqttUsername:  "agent",
		MqttPassword:  "s3cret",
	}
	if _, err := NewClientOptions(device, noProxy); err == nil ||
		!strings.Contains(err.Error(), "is not encrypted") {
		t.Fatalf("an unencrypted broker without the opt-in: %v", err)
	}
}

// Unset and "azure_iot_hub" are IoT Hub, and so is a value an older install
// may have saved: only config mode refuses an unknown broker.
func TestNewClientOptions_IoTHubForEveryOtherBroker(t *testing.T) {
	for _, broker := range []string{"", agent.BrokerAzureIotHub, "legacy"} {
		opts, err := NewClientOptions(agent.Device{
			DeviceId:        "web-01",
			Broker:          broker,
			SharedAccessKey: "a2V5",
			AzureIotHubHost: "hub.azure-devices.net",
		}, noProxy)
		if err != nil {
			t.Fatalf("broker %q: %v", broker, err)
		}
		if len(opts.Servers) != 2 ||
			opts.Servers[0].String() != "tls://hub.azure-devices.net:8883" ||
			!strings.HasPrefix(opts.Username, "hub.azure-devices.net/web-01/") {
			t.Errorf("broker %q: servers %v, username %q", broker, opts.Servers, opts.Username)
		}
	}
}

func TestTransport_NamesTheProtocolAndPort(t *testing.T) {
	cases := map[string]string{
		"tls://hub.azure-devices.net:8883":                  "MQTT over TLS (8883)",
		"wss://hub.azure-devices.net:443/$iothub/websocket": "MQTT over WebSocket (443)",
		"tls://broker.example:18883":                        "MQTT over TLS (18883)",
		"mqtts://broker.example":                            "MQTT over TLS (8883)",
		"wss://broker.example:8443/mqtt":                    "MQTT over WebSocket (8443)",
		"ws://broker.example/mqtt":                          "MQTT over WebSocket, unencrypted (80)",
		"tcp://broker.example:1883":                         "MQTT over TCP, unencrypted (1883)",
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := Transport(u); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}

// The plain transport a generic broker may opt into dials straight through.
func TestOpenConnection_DialsAPlainTCPBroker(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan struct{})
	go func() {
		if c, err := ln.Accept(); err == nil {
			_ = c.Close()
			close(accepted)
		}
	}()

	broker, _ := url.Parse("tcp://" + ln.Addr().String())
	conn, err := openConnection(noProxy)(broker, pahomqtt.ClientOptions{
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener saw no connection")
	}
}
