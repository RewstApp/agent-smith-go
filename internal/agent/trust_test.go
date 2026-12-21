package agent

import (
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"
)

// certificateIn parses the first certificate of a PEM value.
func certificateIn(t *testing.T, value string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(value))
	if block == nil {
		t.Fatalf("no PEM block in %q", value)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// What is saved is the certificates in the value and nothing else: a
// byte-order mark, CRLF, text around the blocks and blocks the agent cannot
// read are dropped, the last of them counted (sc-143993).
func TestNormalizePostbackCA(t *testing.T) {
	one, key := testPEM(t)
	two, _ := testPEM(t)
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
	broken := "-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydGlmaWNhdGU=\n-----END CERTIFICATE-----\n"
	cut := strings.TrimSuffix(one, "-----END CERTIFICATE-----\n")

	for _, tc := range []struct {
		name, value, want string
		leftOut           int
	}{
		{"empty", "", "", 0},
		{"blank", " \r\n\t", "", 0},
		{"only a byte-order mark", utf8BOM + "\r\n", "", 0},
		{"one certificate", one, one, 0},
		{"two certificates", one + two, one + two, 0},
		{"a byte-order mark and CRLF", utf8BOM + crlf(one), one, 0},
		{"two files with a byte-order mark each, joined", utf8BOM + one + utf8BOM + two, one + two, 0},
		{"text around the blocks", "Issuer: CN=x\n" + one + "# second\n" + two + "end", one + two, 0},
		{"a block that is not a certificate", broken + one, one, 1},
		{"a truncated block after a good one", one + cut, one, 1},
		{
			"another kind of block",
			one + "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n",
			one, 1,
		},
	} {
		got, leftOut, err := NormalizePostbackCA(tc.value)
		if err != nil || got != tc.want || leftOut != tc.leftOut {
			t.Errorf("%s: %q, %d left out, %v; want %q, %d",
				tc.name, got, leftOut, err, tc.want, tc.leftOut)
		}
		if again, left, err := NormalizePostbackCA(got); again != got || left != 0 || err != nil {
			t.Errorf("%s: the saved value normalizes to %q, %d, %v", tc.name, again, left, err)
		}
	}

	const none, private = "postback_ca_pem holds no PEM certificate",
		"postback_ca_pem holds a private key: give only the CA's certificate"
	for name, tc := range map[string][2]string{
		"not PEM":                       {"not a certificate", none},
		"only a broken block":           {broken, none},
		"UTF-16, as a redirect writes":  {"\xff\xfe-\x00-\x00-\x00-\x00-\x00B\x00", none},
		"a key":                         {key, private},
		"a certificate and its key":     {one + key, private},
		"a key with CRLF":               {crlf(key + one), private},
		"a key block cut short":         {one + "-----BEGIN RSA PRIVATE KEY-----\nMIIE", private},
		"a PKCS #8 key":                 {one + "-----BEGIN PRIVATE KEY-----\n", private},
		"an encrypted key":              {"-----BEGIN ENCRYPTED PRIVATE KEY-----\n" + one, private},
		"an OpenSSH key after the cert": {one + "-----BEGIN OPENSSH PRIVATE KEY-----\n", private},
	} {
		got, _, err := NormalizePostbackCA(tc[0])
		if got != "" || err == nil || err.Error() != tc[1] {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc[1])
		}
	}
}

// The postback trusts the system store plus the field; nothing in the field
// is the system store alone (a nil pool, as net/http reads it).
func TestPostbackRootCAs_AreTheSystemStorePlusTheField(t *testing.T) {
	ca, _ := testPEM(t)

	if pool, err := (Device{}).PostbackRootCAs(); pool != nil || err != nil {
		t.Errorf("without the field: %v, %v; want nil", pool, err)
	}
	pool, err := Device{PostbackCAPEM: utf8BOM + ca}.PostbackRootCAs()
	if err != nil {
		t.Fatal(err)
	}
	want, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	if pool.Equal(want) {
		t.Error("the pool is the system store: the field's certificate is not in it")
	}
	want.AddCert(certificateIn(t, ca))
	if !pool.Equal(want) {
		t.Error("the pool is not the system store plus the field's certificate")
	}
	if pool, err := (Device{PostbackCAPEM: "x"}).PostbackRootCAs(); pool != nil || err == nil {
		t.Errorf("an invalid field: %v, %v; want an error and no pool", pool, err)
	}
}

// The two private CAs are separate: each field is trusted for its own
// connection, and is named in its own error.
func TestPostbackCAAndMqttCAAreSeparate(t *testing.T) {
	ca, _ := testPEM(t)

	d := genericDevice()
	d.PostbackCAPEM = ca
	if cfg, err := d.MqttTLSConfig(); err != nil || cfg.RootCAs != nil {
		t.Errorf("the broker trusts postback_ca_pem: %+v, %v", cfg, err)
	}
	d = genericDevice()
	d.MqttCAPEM = ca
	if pool, err := d.PostbackRootCAs(); err != nil || pool != nil {
		t.Errorf("the postback trusts mqtt_ca_pem: %v, %v", pool, err)
	}
	d.MqttCAPEM = "not a certificate"
	if _, err := d.MqttTLSConfig(); err == nil ||
		err.Error() != "mqtt_ca_pem holds no PEM certificate" {
		t.Errorf("the broker's message: %v", err)
	}
}

// postback_ca_pem is certificates, not a credential: the configuration line
// and the bundle show it (sc-143993).
func TestPostbackCAIsNotASecret(t *testing.T) {
	ca, _ := testPEM(t)
	if got := (Device{PostbackCAPEM: ca}).Redacted().PostbackCAPEM; got != ca {
		t.Errorf("Redacted changed it to %q", got)
	}
	for _, key := range SecretConfigKeys {
		if key == postbackCAPEMKey {
			t.Errorf("%s is listed as a secret", key)
		}
	}
}

// The keys in a value are returned exactly as written, each block whole, so
// the bundle can scrub them; a block with no END line runs to the end
// (sc-151164).
func TestPrivateKeyBlocks(t *testing.T) {
	cert, ecKey := testPEM(t)
	pkcs8 := "-----BEGIN PRIVATE KEY-----\r\nAAAA\r\nBBBB\r\n-----END PRIVATE KEY-----\r\n"
	encrypted := "-----BEGIN ENCRYPTED PRIVATE KEY-----\nCCCC\n-----END ENCRYPTED PRIVATE KEY-----"
	cut := "-----BEGIN RSA PRIVATE KEY-----\nDDDD\nEEEE"
	for _, tc := range []struct {
		name, value string
		want        []string
	}{
		{"certificates only", cert + cert, nil},
		{"nothing", "", nil},
		{"an EC key after a certificate", cert + ecKey, []string{strings.TrimSuffix(ecKey, "\n")}},
		{
			"three keys around a certificate",
			"text " + pkcs8 + cert + encrypted + "\n" + cut,
			[]string{strings.TrimSuffix(pkcs8, "\r\n"), encrypted, cut},
		},
	} {
		got := PrivateKeyBlocks(tc.value)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") || len(got) != len(tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if HoldsPrivateKey(tc.value) != (len(tc.want) > 0) {
			t.Errorf("%s: HoldsPrivateKey disagrees with the blocks found", tc.name)
		}
	}
}
