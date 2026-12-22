package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/hashicorp/go-hclog"
)

// keyMaterial is the base64 body of a PEM key: what must never reach a log or
// a bundle entry, whatever wraps it.
func keyMaterial(t *testing.T, keyPEM string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(keyPEM), "\n")
	if len(lines) < 3 {
		t.Fatalf("not a PEM block: %q", keyPEM)
	}
	return lines[1]
}

// genericInstall is a valid generic broker configuration that logs in with a
// client certificate and trusts a private CA.
func genericInstall(t *testing.T) (device agent.Device, certPEM, keyPEM string) {
	t.Helper()
	certPEM, keyPEM, _ = privateCA(t)
	return agent.Device{
		DeviceId:          "device-123",
		RewstOrgId:        configJSONOrg,
		RewstEngineHost:   "engine.example.com",
		Broker:            agent.BrokerMQTT,
		MqttBrokerURL:     "tls://broker.example.com:8883",
		MqttClientCertPEM: certPEM,
		MqttClientKeyPEM:  keyPEM,
		MqttCAPEM:         certPEM,
	}, certPEM, keyPEM
}

// Install refuses a private key in mqtt_ca_pem or mqtt_client_cert_pem
// (sc-151164), names the field and where the key belongs, saves nothing, and
// never prints the key: the configuration line comes after the check.
func TestRunConfig_RefusesAPrivateKeyInABrokerCertificateField(t *testing.T) {
	valid, certPEM, keyPEM := genericInstall(t)
	keyOnly := valid
	keyOnly.MqttCAPEM = keyPEM
	inTheCA := valid
	inTheCA.MqttCAPEM = certPEM + keyPEM
	combined := valid
	combined.MqttClientCertPEM = certPEM + keyPEM
	both := inTheCA
	both.MqttClientCertPEM = combined.MqttClientCertPEM
	onIoTHub := agent.Device{
		DeviceId:        "device-123",
		RewstOrgId:      configJSONOrg,
		RewstEngineHost: "engine.example.com",
		SharedAccessKey: "key123",
		AzureIotHubHost: "hub.example.com",
		MqttCAPEM:       certPEM + keyPEM,
	}

	caRefusal := "invalid configuration: mqtt_ca_pem holds a private key: give only the CA's certificate"
	certRefusal := "invalid configuration: mqtt_client_cert_pem holds a private key: " +
		"give only the certificate here, and the key in mqtt_client_key_pem"
	for _, tc := range []struct {
		name   string
		device agent.Device
		want   []string
	}{
		{"a key beside the CA", inTheCA, []string{caRefusal}},
		{"a key alone where the CA belongs", keyOnly, []string{caRefusal}},
		{"a combined certificate-and-key file", combined, []string{certRefusal}},
		{"a key in each", both, []string{
			caRefusal,
			"mqtt_client_cert_pem holds a private key: give only the certificate here",
		}},
		{"a key in an unused field on IoT Hub", onIoTHub, []string{caRefusal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, _ := json.Marshal(fetchConfigurationResponse{Configuration: tc.device})
			params := jsonParams(writeConfigDoc(t, string(doc)))
			saved := savedConfig(params)
			var err error
			out := captureStdout(t, func() { err = runConfig(params) })

			if err == nil {
				t.Fatal("the install went ahead")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q, want it to contain %q", err, want)
				}
			}
			if *saved != nil {
				t.Errorf("a refused configuration was saved: %s", *saved)
			}
			material := keyMaterial(t, keyPEM)
			for where, text := range map[string]string{"the log": out, "the error": err.Error()} {
				if strings.Contains(text, material) || strings.Contains(text, "PRIVATE KEY") {
					t.Errorf("the key reached %s:\n%s", where, text)
				}
			}
		})
	}

	// The fields as they should be still install.
	doc, _ := json.Marshal(fetchConfigurationResponse{Configuration: valid})
	params := jsonParams(writeConfigDoc(t, string(doc)))
	saved := savedConfig(params)
	out := captureStdout(t, func() {
		if err := runConfig(params); err != nil {
			t.Errorf("a certificate and a key each in its own field: %v", err)
		}
	})
	if !strings.Contains(string(*saved), `"mqtt_ca_pem"`) {
		t.Errorf("saved %s", *saved)
	}
	if strings.Contains(out, keyMaterial(t, keyPEM)) {
		t.Errorf("mqtt_client_key_pem reached the install log:\n%s", out)
	}
}

// A saved value with a key keeps connecting: the service only says where the
// key belongs, once, without the key (sc-151164).
func TestReportMisplacedPrivateKeys(t *testing.T) {
	valid, certPEM, keyPEM := genericInstall(t)
	saved := valid
	saved.MqttClientCertPEM = certPEM + keyPEM

	var out strings.Builder
	logger := hclog.New(&hclog.LoggerOptions{Output: &out})
	reportMisplacedPrivateKeys(valid, logger)
	if out.Len() != 0 {
		t.Errorf("nothing is out of place, but logged:\n%s", out.String())
	}

	reportMisplacedPrivateKeys(saved, logger)
	got := out.String()
	if strings.Count(got, "[ERROR]") != 1 ||
		!strings.Contains(got, "the agent goes on using it as it is") ||
		!strings.Contains(got, "mqtt_client_cert_pem holds a private key") {
		t.Errorf("logged %q", got)
	}
	if strings.Contains(got, keyMaterial(t, keyPEM)) || strings.Contains(got, "PRIVATE KEY") {
		t.Errorf("the key was logged:\n%s", got)
	}
	if err := saved.ValidateBroker(); err != nil {
		t.Errorf("the saved combined file no longer validates for the service: %v", err)
	}
}

// The bundle shows the broker's certificates, and withholds a certificate
// field that holds a key, scrubbing the key from every other entry as it
// does a credential - an install before sc-151164 logged it whole.
func TestRedactConfig_WithholdsABrokerCertificateFieldHoldingAKey(t *testing.T) {
	valid, certPEM, keyPEM := genericInstall(t)
	// The CA's own key beside it - not the login's key, which the bundle
	// already scrubs as mqtt_client_key_pem.
	caPEM, caKeyPEM, _ := privateCA(t)
	withKeys := valid
	withKeys.MqttCAPEM = caPEM + caKeyPEM
	withKeys.MqttClientCertPEM = certPEM + keyPEM

	raw, _ := json.Marshal(valid)
	out, _, err := redactConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	var shown agent.Device
	if err := json.Unmarshal(out, &shown); err != nil {
		t.Fatal(err)
	}
	if shown.MqttCAPEM != certPEM || shown.MqttClientCertPEM != certPEM {
		t.Errorf("certificates are not secrets and are shown: %+v", shown)
	}

	raw, _ = json.Marshal(withKeys)
	out, secrets, err := redactConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	shown = agent.Device{}
	if err := json.Unmarshal(out, &shown); err != nil {
		t.Fatal(err)
	}
	if shown.MqttCAPEM != bundleRedacted || shown.MqttClientCertPEM != bundleRedacted {
		t.Errorf("mqtt_ca_pem %q, mqtt_client_cert_pem %q; want both withheld",
			shown.MqttCAPEM, shown.MqttClientCertPEM)
	}
	material := keyMaterial(t, caKeyPEM)
	if strings.Contains(string(out), material) {
		t.Errorf("config.json in the bundle carries the CA's key:\n%s", out)
	}

	// An older install's configuration line: the document, JSON-escaped.
	logged, _ := json.MarshalIndent(withKeys, "", "  ")
	for name, entry := range map[string]string{
		"as written":   "agent.log: " + caKeyPEM,
		"JSON-escaped": "agent.log: Received configuration: configuration=" + string(logged),
	} {
		if scrubbed := string(scrub([]byte(entry), secrets)); strings.Contains(scrubbed, material) {
			t.Errorf("%s, the key was not scrubbed:\n%s", name, scrubbed)
		}
	}
}
