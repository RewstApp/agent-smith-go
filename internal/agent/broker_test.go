package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

// testPEM returns a self-signed certificate and its key, PEM-encoded.
func testPEM(t *testing.T) (certPEM, keyPEM string) {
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
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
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

func genericDevice() Device {
	return Device{
		DeviceId:      "web-01",
		Broker:        BrokerMQTT,
		MqttBrokerURL: "tls://broker.example:8883",
		MqttUsername:  "agent",
		MqttPassword:  "s3cret",
	}
}

func TestCommandTopic(t *testing.T) {
	hub := Device{DeviceId: "web-01"}
	if got := hub.CommandTopic(); got != "devices/web-01/messages/devicebound/#" {
		t.Errorf("IoT Hub topic %q", got)
	}
	hub.Broker = BrokerAzureIotHub
	if got := hub.CommandTopic(); got != "devices/web-01/messages/devicebound/#" {
		t.Errorf("explicit IoT Hub topic %q", got)
	}

	generic := genericDevice()
	if got := generic.CommandTopic(); got != "agents/web-01/commands" {
		t.Errorf("default generic topic %q, want agents/web-01/commands", got)
	}
	generic.MqttCommandTopic = "fleet/{device_id}/in/{device_id}"
	if got := generic.CommandTopic(); got != "fleet/web-01/in/web-01" {
		t.Errorf("configured topic %q, want every {device_id} substituted", got)
	}
	generic.MqttCommandTopic = "fleet/all"
	if got := generic.CommandTopic(); got != "fleet/all" {
		t.Errorf("a topic without the placeholder %q", got)
	}
}

func TestValidateBroker(t *testing.T) {
	cert, key := testPEM(t)
	otherCert, _ := testPEM(t)
	cases := []struct {
		name   string
		edit   func(*Device)
		hub    bool
		errHas string
	}{
		{name: "IoT Hub complete", hub: true},
		{
			name: "IoT Hub without a key", hub: true,
			edit:   func(d *Device) { d.SharedAccessKey = "" },
			errHas: "missing required field: shared_access_key",
		},
		{
			name: "IoT Hub without a host", hub: true,
			edit:   func(d *Device) { d.AzureIotHubHost = "" },
			errHas: "missing required field: azure_iot_hub_host",
		},
		{
			name:   "an unknown broker",
			edit:   func(d *Device) { d.Broker = "mosquitto" },
			errHas: `unknown broker "mosquitto"`,
		},
		{name: "generic with a password"},
		{
			name: "generic with a client certificate only",
			edit: func(d *Device) {
				d.MqttUsername, d.MqttPassword = "", ""
				d.MqttClientCertPEM, d.MqttClientKeyPEM = cert, key
			},
		},
		{
			name: "generic with a private CA",
			edit: func(d *Device) { d.MqttCAPEM = cert },
		},
		{
			name:   "generic without a URL",
			edit:   func(d *Device) { d.MqttBrokerURL = "" },
			errHas: "missing required field: mqtt_broker_url",
		},
		{
			name:   "generic without a credential",
			edit:   func(d *Device) { d.MqttUsername, d.MqttPassword = "", "" },
			errHas: "missing credential",
		},
		{
			name:   "a username without a password",
			edit:   func(d *Device) { d.MqttPassword = "" },
			errHas: "mqtt_username and mqtt_password go together",
		},
		{
			name:   "a certificate without its key",
			edit:   func(d *Device) { d.MqttClientCertPEM = cert },
			errHas: "mqtt_client_cert_pem and mqtt_client_key_pem go together",
		},
		{
			name: "a key that is not the certificate's",
			edit: func(d *Device) {
				d.MqttClientCertPEM, d.MqttClientKeyPEM = otherCert, key
			},
			errHas: "mqtt_client_cert_pem and mqtt_client_key_pem:",
		},
		{
			name:   "a CA that is not PEM",
			edit:   func(d *Device) { d.MqttCAPEM = "not a certificate" },
			errHas: "mqtt_ca_pem holds no PEM certificate",
		},
		{
			name:   "an unencrypted URL",
			edit:   func(d *Device) { d.MqttBrokerURL = "tcp://broker.example:1883" },
			errHas: "is not encrypted",
		},
		{
			name: "an unencrypted URL allowed",
			edit: func(d *Device) {
				d.MqttBrokerURL = "tcp://broker.example:1883"
				d.MqttAllowInsecure = true
			},
		},
		{
			name:   "an unsupported scheme",
			edit:   func(d *Device) { d.MqttBrokerURL = "https://broker.example" },
			errHas: `unsupported scheme "https"`,
		},
		{
			name:   "a URL without a host",
			edit:   func(d *Device) { d.MqttBrokerURL = "tls://:8883" },
			errHas: "names no host",
		},
		{
			name:   "a topic that is only the placeholder of an empty id",
			edit:   func(d *Device) { d.DeviceId, d.MqttCommandTopic = "", "{device_id}" },
			errHas: "mqtt_command_topic is empty",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := genericDevice()
			if tc.hub {
				d = Device{
					DeviceId:        "web-01",
					SharedAccessKey: "a2V5",
					AzureIotHubHost: "hub.azure-devices.net",
				}
			}
			if tc.edit != nil {
				tc.edit(&d)
			}
			err := d.ValidateBroker()
			switch {
			case tc.errHas == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.errHas != "" && (err == nil || !strings.Contains(err.Error(), tc.errHas)):
				t.Fatalf("error %v, want one containing %q", err, tc.errHas)
			}
		})
	}
}

func TestGenericBrokerURL_FillsTheSchemesDefaultPort(t *testing.T) {
	cases := map[string]string{
		"tls://broker.example":           "tls://broker.example:8883",
		"mqtts://broker.example":         "mqtts://broker.example:8883",
		"wss://broker.example/mqtt":      "wss://broker.example:443/mqtt",
		"wss://broker.example:8443/mqtt": "wss://broker.example:8443/mqtt",
		"tcp://broker.example":           "tcp://broker.example:1883",
		"ws://broker.example/mqtt":       "ws://broker.example:80/mqtt",
		"tls://[::1]":                    "tls://[::1]:8883",
	}
	for raw, want := range cases {
		d := genericDevice()
		d.MqttBrokerURL = raw
		d.MqttAllowInsecure = true
		u, err := d.GenericBrokerURL()
		if err != nil || u.String() != want {
			t.Errorf("%s: %v, %v; want %s", raw, u, err, want)
		}
	}
}

func TestMqttTLSConfig_TrustsTheCAAndPresentsTheCertificate(t *testing.T) {
	cert, key := testPEM(t)
	d := genericDevice()

	plain, err := d.MqttTLSConfig()
	if err != nil || plain.RootCAs != nil || len(plain.Certificates) != 0 {
		t.Fatalf("without TLS material: %+v, %v; want the system store and no certificate",
			plain, err)
	}

	d.MqttCAPEM = cert
	d.MqttClientCertPEM, d.MqttClientKeyPEM = cert, key
	cfg, err := d.MqttTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RootCAs == nil || len(cfg.Certificates) != 1 || cfg.MinVersion < 0x0303 {
		t.Errorf("config %+v, want the CA pool, the certificate and TLS 1.2+", cfg)
	}
	block, _ := pem.Decode([]byte(cert))
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parsed.Verify(x509.VerifyOptions{
		Roots:     cfg.RootCAs,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		t.Errorf("the configured CA is not trusted: %v", err)
	}
}

func TestRedacted_MasksTheGenericBrokersCredentials(t *testing.T) {
	cert, key := testPEM(t)
	d := genericDevice()
	d.MqttBrokerURL = "tls://agent:urlpass@broker.example:8883"
	d.MqttClientCertPEM, d.MqttClientKeyPEM = cert, key

	r := d.Redacted()
	if r.MqttPassword != RedactedValue || r.MqttClientKeyPEM != RedactedValue {
		t.Errorf("password %q, key %q; want both %q", r.MqttPassword, r.MqttClientKeyPEM,
			RedactedValue)
	}
	if strings.Contains(r.MqttBrokerURL, "urlpass") {
		t.Errorf("the broker URL kept its password: %s", r.MqttBrokerURL)
	}
	if r.MqttClientCertPEM != cert || r.MqttUsername != "agent" {
		t.Error("the certificate and user name are not secrets and must be kept")
	}
	if d.MqttPassword != "s3cret" {
		t.Error("Redacted modified the receiver")
	}
}
