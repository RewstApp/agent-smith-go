package agent

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"regexp"
	"strings"
)

// systemPoolWith is the system's trust store plus certs, parsed from a
// configuration field by pemCertificates. It is how a private CA is trusted
// for one connection - mqtt_ca_pem for the broker, postback_ca_pem for the
// postback - without installing it machine-wide.
func systemPoolWith(certs []*x509.Certificate) *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool
}

// pemCertificates parses the certificates in a PEM value by the rule
// x509.CertPool.AppendCertsFromPEM reads a pool by: a block of type
// CERTIFICATE, without headers, that parses; any other block is skipped. The
// trust pool and the expiry check (sc-143994) are built from this one parse,
// so the certificates checked are the ones trusted.
func pemCertificates(value string) []*x509.Certificate {
	var certs []*x509.Certificate
	for rest := []byte(value); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return certs
		}
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		certs = append(certs, cert)
	}
}

const (
	pemBegin         = "-----BEGIN"
	utf8BOM          = "\ufeff"
	postbackCAPEMKey = "postback_ca_pem"
)

// privateKeyBlock matches the first line of any PEM private key (PKCS #8,
// encrypted, RSA, EC, OpenSSH). Only the line is looked for, so a key block
// too damaged to decode is still recognised as one.
var privateKeyBlock = regexp.MustCompile(pemBegin + ` [A-Z0-9 ]*PRIVATE KEY`)

// HoldsPrivateKey reports whether a PEM value has a private key in it.
func HoldsPrivateKey(value string) bool {
	return privateKeyBlock.MatchString(value)
}

// privateKeyText matches a private key block as written, from the first line
// privateKeyBlock recognises to the next private key END line, or to the end
// of the value when that line is missing.
var privateKeyText = regexp.MustCompile(
	`(?s)` + privateKeyBlock.String() + `.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`,
)

// PrivateKeyBlocks returns the private keys in a PEM value exactly as they
// are written in it (sc-151164), so the support bundle can scrub them from
// its other entries as it does the credentials.
func PrivateKeyBlocks(value string) []string {
	return privateKeyText.FindAllString(value, -1)
}

// CertificateConfigKeys are the config.json keys that hold certificates:
// postback_ca_pem, mqtt_ca_pem and mqtt_client_cert_pem. Certificates are not
// credentials, so these fields are shown in the install's configuration line
// and in the support bundle - unless one holds a private key, which install
// refuses in each of them (NormalizePostbackCA, Device.MisplacedPrivateKeys)
// but a config.json written before the refusal, or edited by hand, may still
// carry. Device.Redacted and the bundle mask such a field whole (sc-151164).
var CertificateConfigKeys = []string{postbackCAPEMKey, mqttCAPEMKey, mqttClientCertPEMKey}

// maskedIfPrivateKey is a certificate field as it may be shown: as it is, or
// RedactedValue when it holds a private key.
func maskedIfPrivateKey(value string) string {
	if HoldsPrivateKey(value) {
		return RedactedValue
	}
	return value
}

// NormalizePostbackCA checks a postback_ca_pem value (sc-143993) and returns
// it as config.json keeps it: the certificates in it, re-encoded, and nothing
// else. Blank is valid and stays empty: the system trust store alone.
//
// A byte-order mark (Windows editors write one, and the PEM decoder then
// misses the block behind it), CRLF line ends, and text around the blocks are
// accepted and dropped. Blocks that are not certificates the agent can parse
// are dropped too, and leftOut counts them, so the caller can say so: the CA
// the operator meant may be one of them. With no certificate left the value
// is refused, and so is one with a private key in it, whatever else it holds:
// the field is not a credential, so it is logged and bundled as it is.
func NormalizePostbackCA(value string) (normalized string, leftOut int, err error) {
	normalized, _, leftOut, err = normalizePostbackCA(value)
	return normalized, leftOut, err
}

// normalizePostbackCA is NormalizePostbackCA with the certificates it kept,
// parsed.
func normalizePostbackCA(
	value string,
) (normalized string, certs []*x509.Certificate, leftOut int, err error) {
	value = strings.TrimSpace(strings.ReplaceAll(value, utf8BOM, ""))
	if value == "" {
		return "", nil, 0, nil
	}
	if HoldsPrivateKey(value) {
		return "", nil, 0, errors.New(
			postbackCAPEMKey + " holds a private key: give only the CA's certificate",
		)
	}
	certs = pemCertificates(value)
	if len(certs) == 0 {
		return "", nil, 0, errors.New(postbackCAPEMKey + " holds no PEM certificate")
	}
	var kept bytes.Buffer
	for _, cert := range certs {
		kept.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
	}
	return kept.String(), certs, strings.Count(value, pemBegin) - len(certs), nil
}

// PostbackRootCAs is what the postback verifies the server it posts to
// against: the system trust store plus postback_ca_pem, or nil - the system
// store alone - when the field is empty. Install refuses a value that is an
// error here; the service ignores a saved one, and so does --diagnostic.
func (d Device) PostbackRootCAs() (*x509.CertPool, error) {
	pool, _, err := d.postbackTrust()
	return pool, err
}

// PostbackCertificates lists the certificates postback_ca_pem holds, for the
// expiry check (sc-143994), from the parse PostbackRootCAs trusts them by:
// empty when the field is, and PostbackRootCAs's error for a value it
// refuses.
func (d Device) PostbackCertificates() ([]Certificate, error) {
	_, certs, err := d.postbackTrust()
	if err != nil {
		return nil, err
	}
	out := make([]Certificate, 0, len(certs))
	for _, cert := range certs {
		out = append(out, certificateOf(CertificateRolePostbackCA, cert))
	}
	return out, nil
}

// postbackTrust is the postback's trust pool and the certificates of
// postback_ca_pem it adds to the system store; nil and none when the field is
// empty.
func (d Device) postbackTrust() (*x509.CertPool, []*x509.Certificate, error) {
	_, certs, _, err := normalizePostbackCA(d.PostbackCAPEM)
	if err != nil || len(certs) == 0 {
		return nil, nil, err
	}
	return systemPoolWith(certs), certs, nil
}
