package agent

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// systemPoolWith is the system's trust store plus the PEM certificates in
// value, the configuration field called key. It is how a private CA is
// trusted for one connection - mqtt_ca_pem for the broker, postback_ca_pem
// for the postback - without installing it machine-wide.
func systemPoolWith(key, value string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM([]byte(value)) {
		return nil, fmt.Errorf("%s holds no PEM certificate", key)
	}
	return pool, nil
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
	value = strings.TrimSpace(strings.ReplaceAll(value, utf8BOM, ""))
	if value == "" {
		return "", 0, nil
	}
	if HoldsPrivateKey(value) {
		return "", 0, errors.New(
			postbackCAPEMKey + " holds a private key: give only the CA's certificate",
		)
	}
	var kept bytes.Buffer
	certificates := 0
	for rest := []byte(value); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		// The rule AppendCertsFromPEM reads a pool by.
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			continue
		}
		kept.Write(pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes}))
		certificates++
	}
	if certificates == 0 {
		return "", 0, errors.New(postbackCAPEMKey + " holds no PEM certificate")
	}
	return kept.String(), strings.Count(value, pemBegin) - certificates, nil
}

// PostbackRootCAs is what the postback verifies the server it posts to
// against: the system trust store plus postback_ca_pem, or nil - the system
// store alone - when the field is empty. Install refuses a value that is an
// error here; the service ignores a saved one, and so does --diagnostic.
func (d Device) PostbackRootCAs() (*x509.CertPool, error) {
	ca, _, err := NormalizePostbackCA(d.PostbackCAPEM)
	if err != nil || ca == "" {
		return nil, err
	}
	return systemPoolWith(postbackCAPEMKey, ca)
}
