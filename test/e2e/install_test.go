//go:build e2e

package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

// TestInstall covers the install-time refusals that need a config endpoint
// answering wrongly on purpose.
func TestInstall(t *testing.T) {
	// A 200 whose configuration carries no device_id is what the Rewst config
	// endpoint answers when its integration token has expired or the IoT Hub
	// daily quota is exhausted; it failed every live install for weeks before
	// it was recognised (sc-126322). The install must refuse it at once with
	// the documented message - not retry it as transient - and leave no
	// service registered and no files behind.
	t.Run("FailsFastWhenTheConfigLacksADeviceID", func(t *testing.T) {
		h := New(t)
		h.Config.SetOmitDeviceID(true)
		args := []string{
			"--config-url", h.Config.URL(),
			"--config-secret", h.Config.Secret,
			"--org-id", h.OrgID,
			"--no-auto-updates",
		}
		out, elapsed, err := h.Run(h.Binary, args...)
		h.MarkUninstalled()
		t.Logf("---- installer output after %s ----\n%s", elapsed.Round(100*time.Millisecond), out)
		if err == nil {
			t.Error("the install reported success against a configuration with no device_id")
		}
		if !strings.Contains(out, "missing required field: device_id") {
			t.Error("the output does not name the missing field")
		}
		if n := h.Config.Requests(); n != 1 {
			t.Errorf(
				"the config endpoint was asked %d times; a refusal must not be retried as transient",
				n,
			)
		}
		if elapsed > 30*time.Second {
			t.Errorf(
				"the refusal took %s; it should not have waited on a retry backoff",
				elapsed.Round(time.Second),
			)
		}
		if h.ServiceExists() {
			t.Error("a service was registered despite the refused configuration")
		}
		for _, dir := range []string{h.ProgramDir(), h.ConfigPath()} {
			if _, statErr := os.Stat(dir); statErr == nil {
				t.Errorf("the refused install left %s behind", dir)
			}
		}
	})

	// A private key in mqtt_ca_pem or mqtt_client_cert_pem (sc-151164): the
	// broker's TLS would skip it and connect, but neither field is a
	// credential, so the install would have logged it and saved it beside the
	// settings. The install must refuse it at once, name the field and where
	// the key belongs, print no part of the key, and leave nothing behind.
	t.Run("RefusesAPrivateKeyInABrokerCertificateField", func(t *testing.T) {
		certPEM, keyPEM := selfSignedPEM(t)
		material := strings.Split(keyPEM, "\n")[1]
		for _, tc := range []struct {
			name, field, want string
		}{
			{
				"InTheCA", "mqtt_ca_pem",
				"mqtt_ca_pem holds a private key: give only the CA's certificate",
			},
			{
				"InTheClientCertificate", "mqtt_client_cert_pem",
				"mqtt_client_cert_pem holds a private key: give only the certificate here, " +
					"and the key in mqtt_client_key_pem",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := New(t)
				extra := map[string]any{
					"broker":               "mqtt",
					"mqtt_broker_url":      "tls://127.0.0.1:8883",
					"mqtt_client_cert_pem": certPEM,
					"mqtt_client_key_pem":  keyPEM,
					"mqtt_ca_pem":          certPEM,
				}
				extra[tc.field] = certPEM + keyPEM
				h.Config.SetExtra(extra)
				out, elapsed, err := h.Run(h.Binary,
					"--config-url", h.Config.URL(),
					"--config-secret", h.Config.Secret,
					"--org-id", h.OrgID,
					"--no-auto-updates",
				)
				h.MarkUninstalled()
				t.Logf("---- installer output after %s ----\n%s",
					elapsed.Round(100*time.Millisecond), out)
				if err == nil {
					t.Errorf("the install reported success with a private key in %s", tc.field)
				}
				if !strings.Contains(out, tc.want) {
					t.Errorf("the output does not say %q", tc.want)
				}
				if strings.Contains(out, material) || strings.Contains(out, "PRIVATE KEY") {
					t.Error("the installer printed the private key")
				}
				if n := h.Config.Requests(); n != 1 {
					t.Errorf("the config endpoint was asked %d times; a refusal is not retried", n)
				}
				if h.ServiceExists() {
					t.Error("a service was registered despite the refused configuration")
				}
				for _, path := range []string{h.ProgramDir(), h.ConfigPath()} {
					if _, statErr := os.Stat(path); statErr == nil {
						t.Errorf("the refused install left %s behind", path)
					}
				}
			})
		}
	})
}

// selfSignedPEM returns a throwaway self-signed certificate and its key,
// PEM-encoded: a client certificate pair, and a CA for the broker.
func selfSignedPEM(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agent-smith-e2e"},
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
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}
