package agent

import (
	"crypto"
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

// Certificate expiry (sc-143994): the certificates a generic broker's
// connection and the postback are made with, their dates read at a fixed
// clock.

// expiryNow is the clock every expiry test reads; certificates are minted
// relative to it, never to the real clock.
var expiryNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// minted is a certificate made for a test, with its PEM, its key and the
// parsed form.
type minted struct {
	pem  string
	key  crypto.Signer
	cert *x509.Certificate
}

func (m minted) keyPEM(t *testing.T) string {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(m.key.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

var serials int64

// mint makes a certificate named cn valid from notBefore to notAfter, a CA
// when ca is set, signed by parent (self-signed when parent is nil) with key
// as its own key (a new one when nil).
func mint(
	t *testing.T,
	cn string,
	notBefore, notAfter time.Time,
	ca bool,
	parent *minted,
	key crypto.Signer,
) minted {
	t.Helper()
	if key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key = k
	}
	serials++
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serials),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  ca,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if ca {
		tmpl.KeyUsage |= x509.KeyUsageCertSign
		tmpl.ExtKeyUsage = nil
	}
	if cn == "" {
		tmpl.DNSNames = []string{"san-only.example"}
	}
	issuer, signer := tmpl, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, key.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return minted{
		pem:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		key:  key,
		cert: cert,
	}
}

const day = 24 * time.Hour

// More than 30 days left is valid; 30 days or fewer, down to the expiry
// itself, is expiring; a moment past it is expired; a NotBefore ahead of the
// clock is not yet valid. Each reads as the log and --diagnostic word it.
func TestAssessCertificates_TheThreshold(t *testing.T) {
	at := func(notBefore, notAfter time.Time) Certificate {
		return Certificate{
			Role:      CertificateRoleClient,
			Subject:   "CN=web-01",
			NotBefore: notBefore,
			NotAfter:  notAfter,
		}
	}
	past := expiryNow.Add(-365 * day)
	for _, tc := range []struct {
		name   string
		cert   Certificate
		status CertificateStatus
		says   string
	}{
		{
			"31 days left", at(past, expiryNow.Add(31*day)), CertificateValid,
			"client certificate CN=web-01 expires 2027-01-17T12:00:00Z (in 31 days)",
		},
		{
			"30 days and a second left", at(past, expiryNow.Add(30*day+time.Second)),
			CertificateValid,
			"client certificate CN=web-01 expires 2027-01-16T12:00:01Z (in 30 days)",
		},
		{
			"exactly 30 days left", at(past, expiryNow.Add(30*day)), CertificateExpiring,
			"client certificate CN=web-01 expires 2027-01-16T12:00:00Z (in 30 days)",
		},
		{
			"29 days and change", at(past, expiryNow.Add(29*day+23*time.Hour)),
			CertificateExpiring,
			"client certificate CN=web-01 expires 2027-01-16T11:00:00Z (in 29 days)",
		},
		{
			"one day", at(past, expiryNow.Add(day+time.Hour)), CertificateExpiring,
			"client certificate CN=web-01 expires 2026-12-18T13:00:00Z (in 1 day)",
		},
		{
			"the last moment", at(past, expiryNow), CertificateExpiring,
			"client certificate CN=web-01 expires 2026-12-17T12:00:00Z (in less than a day)",
		},
		{
			"a second past", at(past, expiryNow.Add(-time.Second)), CertificateExpired,
			"client certificate CN=web-01 expired 2026-12-17T11:59:59Z (less than a day ago)",
		},
		{
			"ten days past", at(past, expiryNow.Add(-10*day)), CertificateExpired,
			"client certificate CN=web-01 expired 2026-12-07T12:00:00Z (10 days ago)",
		},
		{
			"not yet valid", at(expiryNow.Add(time.Hour), expiryNow.Add(400*day)),
			CertificateNotYetValid,
			"client certificate CN=web-01 is not valid until 2026-12-17T13:00:00Z; check the system clock",
		},
	} {
		got := AssessCertificates([]Certificate{tc.cert}, expiryNow)
		if len(got) != 1 || got[0].Status != tc.status || got[0].String() != tc.says {
			t.Errorf(
				"%s: %+v %q, want status %d %q",
				tc.name,
				got,
				got[0].String(),
				tc.status,
				tc.says,
			)
		}
		if got[0].Failing() != (tc.status == CertificateExpired) ||
			got[0].NeedsAttention() != (tc.status != CertificateValid) {
			t.Errorf(
				"%s: failing %v, attention %v",
				tc.name,
				got[0].Failing(),
				got[0].NeedsAttention(),
			)
		}
	}
}

// A CA that has expired beside another in its field that is valid is what a
// rotation leaves behind: superseded, a Warn, not a failure. A CA field with
// nothing valid left fails, and so does any expired client certificate, leaf
// or intermediate: those are presented as they are.
func TestAssessCertificates_AnExpiredCABesideAValidOneIsSuperseded(t *testing.T) {
	cert := func(role, cn string, notAfter time.Time) Certificate {
		return Certificate{
			Role: role, Subject: "CN=" + cn,
			NotBefore: expiryNow.Add(-400 * day), NotAfter: notAfter,
		}
	}
	expired, valid := expiryNow.Add(-3*day), expiryNow.Add(300*day)
	notYet := Certificate{
		Role: CertificateRoleBrokerCA, Subject: "CN=next",
		NotBefore: expiryNow.Add(day), NotAfter: expiryNow.Add(800 * day),
	}
	statuses := func(certs ...Certificate) []CertificateStatus {
		var out []CertificateStatus
		for _, f := range AssessCertificates(certs, expiryNow) {
			out = append(out, f.Status)
		}
		return out
	}
	same := func(name string, got []CertificateStatus, want ...CertificateStatus) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: %v, want %v", name, got, want)
				return
			}
		}
	}

	same(
		"old broker CA beside a new one",
		statuses(
			cert(CertificateRoleBrokerCA, "old", expired),
			cert(CertificateRoleBrokerCA, "new", valid),
		),
		CertificateSuperseded,
		CertificateValid,
	)
	same(
		"every broker CA expired",
		statuses(
			cert(CertificateRoleBrokerCA, "a", expired),
			cert(CertificateRoleBrokerCA, "b", expired),
		),
		CertificateExpired,
		CertificateExpired,
	)
	same("the other broker CA not valid yet",
		statuses(cert(CertificateRoleBrokerCA, "old", expired), notYet),
		CertificateExpired, CertificateNotYetValid)
	same(
		"a valid CA in another field does not stand in",
		statuses(
			cert(CertificateRolePostbackCA, "pb", expired),
			cert(CertificateRoleBrokerCA, "b", valid),
		),
		CertificateExpired,
		CertificateValid,
	)
	same("an expired intermediate behind a valid leaf",
		statuses(
			cert(CertificateRoleClient, "leaf", valid),
			cert(CertificateRoleClientIntermediate, "int", expired),
		),
		CertificateValid, CertificateExpired)

	got := AssessCertificates([]Certificate{
		cert(
			CertificateRolePostbackCA,
			"old",
			expired,
		),
		cert(CertificateRolePostbackCA, "new", valid),
	}, expiryNow)
	want := "postback CA certificate CN=old expired 2026-12-14T12:00:00Z (3 days ago); " +
		"postback_ca_pem holds another that is still valid"
	if got[0].String() != want || got[0].Failing() || !got[0].NeedsAttention() {
		t.Errorf("superseded: %q failing %v, want %q", got[0].String(), got[0].Failing(), want)
	}
}

// The reason a superseded CA is not a failure, proven on the pool the agent
// dials the broker with: crypto/x509 passes over a root whose dates fail and
// builds the chain through the next, whether the new CA re-issues the old
// key or brings its own, and whichever comes first in the field. Once the CA
// the chain needs has expired with nothing to replace it, verification fails.
func TestMqttTLSConfig_AnExpiredCABesideAValidOneStillVerifies(t *testing.T) {
	window := func(ago, ahead time.Duration) (time.Time, time.Time) {
		return expiryNow.Add(-ago), expiryNow.Add(ahead)
	}
	nb, na := window(800*day, 2*day)
	oldCA := mint(t, "Rotating CA", nb, na.Add(-4*day), true, nil, nil) // expired 2 days ago
	nb, na = window(10*day, 800*day)
	reissued := mint(t, "Rotating CA", nb, na, true, nil, oldCA.key) // same name, same key
	otherKey := mint(t, "Rotating CA", nb, na, true, nil, nil)       // same name, new key
	nb, na = window(day, 60*day)
	leafOfKey := mint(t, "broker.example", nb, na, false, &reissued, nil)
	leafOfOther := mint(t, "broker.example", nb, na, false, &otherKey, nil)

	verify := func(caPEM string, leaf minted) error {
		t.Helper()
		d := genericDevice()
		d.MqttCAPEM = caPEM
		cfg, err := d.MqttTLSConfig()
		if err != nil {
			t.Fatal(err)
		}
		_, err = leaf.cert.Verify(x509.VerifyOptions{
			Roots:       cfg.RootCAs,
			CurrentTime: expiryNow,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		})
		return err
	}
	for _, tc := range []struct {
		name string
		ca   string
		leaf minted
	}{
		{"old first, the key re-issued", oldCA.pem + reissued.pem, leafOfKey},
		{"new first, the key re-issued", reissued.pem + oldCA.pem, leafOfKey},
		{"old first, a new key", oldCA.pem + otherKey.pem, leafOfOther},
		{"new first, a new key", otherKey.pem + oldCA.pem, leafOfOther},
	} {
		if err := verify(tc.ca, tc.leaf); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		d := genericDevice()
		d.MqttCAPEM = tc.ca
		certs, err := d.BrokerCertificates()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range AssessCertificates(certs, expiryNow) {
			if f.Failing() {
				t.Errorf("%s: %s is reported as failing the connection", tc.name, f)
			}
		}
	}
	if err := verify(oldCA.pem, leafOfKey); err == nil {
		t.Error("a chain whose only CA has expired verified")
	}
}

// The broker's list is what MqttTLSConfig is built from, client first: the
// leaf, the intermediates sent after it, then every certificate in
// mqtt_ca_pem by AppendCertsFromPEM's rule (a block that is not a
// certificate is skipped). IoT Hub has none, and material MqttTLSConfig
// refuses is its error.
func TestBrokerCertificates_ListsTheLeafIntermediatesAndCAs(t *testing.T) {
	nb := expiryNow.Add(-day)
	root := mint(t, "Fleet Root", nb, expiryNow.Add(3000*day), true, nil, nil)
	intermediate := mint(t, "Fleet Issuing CA", nb, expiryNow.Add(700*day), true, &root, nil)
	leaf := mint(t, "web-01", nb, expiryNow.Add(20*day), false, &intermediate, nil)
	second := mint(t, "Second Root", nb, expiryNow.Add(90*day), true, nil, nil)

	d := genericDevice()
	d.MqttClientCertPEM = leaf.pem + intermediate.pem
	d.MqttClientKeyPEM = leaf.keyPEM(t)
	d.MqttCAPEM = root.pem + "-----BEGIN NOTE-----\nbm90IGEgY2VydA==\n-----END NOTE-----\n" + second.pem
	certs, err := d.BrokerCertificates()
	if err != nil {
		t.Fatal(err)
	}
	want := []Certificate{
		{CertificateRoleClient, "CN=web-01", leaf.cert.NotBefore, leaf.cert.NotAfter},
		{
			CertificateRoleClientIntermediate, "CN=Fleet Issuing CA", intermediate.cert.NotBefore,
			intermediate.cert.NotAfter,
		},
		{CertificateRoleBrokerCA, "CN=Fleet Root", root.cert.NotBefore, root.cert.NotAfter},
		{CertificateRoleBrokerCA, "CN=Second Root", second.cert.NotBefore, second.cert.NotAfter},
	}
	if len(certs) != len(want) {
		t.Fatalf("certificates %+v, want %+v", certs, want)
	}
	for i := range want {
		if certs[i] != want[i] {
			t.Errorf("certificate %d: %+v, want %+v", i, certs[i], want[i])
		}
	}
	fields := []string{"mqtt_client_cert_pem", "mqtt_client_cert_pem", "mqtt_ca_pem", "mqtt_ca_pem"}
	for i, f := range fields {
		if certs[i].Field() != f {
			t.Errorf("certificate %d comes from %s, want %s", i, certs[i].Field(), f)
		}
	}
	// The pool is the same parse: the leaf chains through the intermediate
	// to the root it lists.
	cfg, err := d.MqttTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(intermediate.cert)
	if _, err := leaf.cert.Verify(x509.VerifyOptions{
		Roots: cfg.RootCAs, Intermediates: pool, CurrentTime: expiryNow,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		t.Errorf("the listed root does not verify the client chain: %v", err)
	}

	iotHub := d
	iotHub.Broker = ""
	if certs, err := iotHub.BrokerCertificates(); certs != nil || err != nil {
		t.Errorf("IoT Hub: %+v, %v; want none", certs, err)
	}
	bad := d
	bad.MqttCAPEM = "-----BEGIN CERTIFICATE-----\nbm90IGRlcg==\n-----END CERTIFICATE-----\n"
	if _, err := bad.BrokerCertificates(); err == nil ||
		err.Error() != "mqtt_ca_pem holds no PEM certificate" {
		t.Errorf("an unreadable mqtt_ca_pem: %v", err)
	}
	bad = d
	bad.MqttClientKeyPEM = second.keyPEM(t)
	if _, err := bad.BrokerCertificates(); err == nil ||
		!strings.HasPrefix(err.Error(), "mqtt_client_cert_pem and mqtt_client_key_pem:") {
		t.Errorf("a key that does not match: %v", err)
	}
}

// postback_ca_pem's list comes from the parse PostbackRootCAs trusts, on
// either broker; an empty field has none and a refused one is its error.
func TestPostbackCertificates(t *testing.T) {
	ca := mint(t, "Results CA", expiryNow.Add(-day), expiryNow.Add(45*day), true, nil, nil)
	if certs, err := (Device{}).PostbackCertificates(); len(certs) != 0 || err != nil {
		t.Errorf("empty: %+v, %v", certs, err)
	}
	certs, err := Device{PostbackCAPEM: utf8BOM + ca.pem}.PostbackCertificates()
	if err != nil || len(certs) != 1 || certs[0] != (Certificate{
		CertificateRolePostbackCA, "CN=Results CA", ca.cert.NotBefore, ca.cert.NotAfter,
	}) || certs[0].Field() != "postback_ca_pem" {
		t.Errorf("one CA: %+v, %v", certs, err)
	}
	if _, err := (Device{PostbackCAPEM: ca.pem + ca.keyPEM(t)}).PostbackCertificates(); err == nil {
		t.Error("a value holding a private key was listed")
	}
}

// A certificate with an empty subject is named by its SAN, or else its
// serial.
func TestSubjectOf_FallsBackToTheSANAndTheSerial(t *testing.T) {
	sanOnly := mint(t, "", expiryNow.Add(-day), expiryNow.Add(day), false, nil, nil)
	if got := subjectOf(sanOnly.cert); got != "DNS:san-only.example" {
		t.Errorf("SAN only: %q", got)
	}
	bare := &x509.Certificate{SerialNumber: big.NewInt(0xbeef)}
	if got := subjectOf(bare); got != "serial beef" {
		t.Errorf("nothing but a serial: %q", got)
	}
}
