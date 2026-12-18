package agent

import (
	"crypto/x509"
	"fmt"
	"time"
)

// Certificate expiry (sc-143994). A generic broker's client certificate and
// private CA, and the postback's private CA, expire; when one does, every
// handshake that needs it fails, and an agent that can no longer reach its
// broker cannot receive the command that would replace it. The agent checks
// their dates so the operator hears about it while there is still time to run
// the install again.

// The roles a checked certificate plays, as the health object and
// --diagnostic name them.
const (
	// CertificateRoleClient is the leaf of mqtt_client_cert_pem, the
	// certificate the agent logs in to a generic broker with.
	CertificateRoleClient = "client"
	// CertificateRoleClientIntermediate is a certificate mqtt_client_cert_pem
	// carries after the leaf: it is sent with the leaf on every handshake,
	// and a broker that builds the chain through it refuses the login once it
	// has expired.
	CertificateRoleClientIntermediate = "client_intermediate"
	// CertificateRoleBrokerCA is a certificate in mqtt_ca_pem.
	CertificateRoleBrokerCA = "broker_ca"
	// CertificateRolePostbackCA is a certificate in postback_ca_pem.
	CertificateRolePostbackCA = "postback_ca"
)

// CertificateExpiryWarning is how long before a certificate expires the agent
// starts warning about it. Fixed rather than configurable, and documented in
// the README: mTLS client certificates are often issued for 90 days or less,
// and a month is the time a reinstall across a fleet takes to schedule.
const CertificateExpiryWarning = 30 * 24 * time.Hour

const (
	mqttCAPEMKey         = "mqtt_ca_pem"
	mqttClientCertPEMKey = "mqtt_client_cert_pem"
)

// Certificate is what the expiry check keeps of one certificate in the
// configuration: its role, its subject and its validity period.
type Certificate struct {
	Role      string
	Subject   string
	NotBefore time.Time
	NotAfter  time.Time
}

func certificateOf(role string, cert *x509.Certificate) Certificate {
	return Certificate{
		Role:      role,
		Subject:   subjectOf(cert),
		NotBefore: cert.NotBefore,
		NotAfter:  cert.NotAfter,
	}
}

// subjectOf names a certificate: its subject, or for one issued with an empty
// subject (a leaf that names itself only in its SAN), the first name in its
// SAN, or else its serial number.
func subjectOf(cert *x509.Certificate) string {
	if s := cert.Subject.String(); s != "" {
		return s
	}
	switch {
	case len(cert.DNSNames) > 0:
		return "DNS:" + cert.DNSNames[0]
	case len(cert.EmailAddresses) > 0:
		return "email:" + cert.EmailAddresses[0]
	case len(cert.URIs) > 0:
		return "URI:" + cert.URIs[0].String()
	case len(cert.IPAddresses) > 0:
		return "IP:" + cert.IPAddresses[0].String()
	}
	return "serial " + cert.SerialNumber.Text(16)
}

// Field is the configuration field a certificate in the role comes from.
func (c Certificate) Field() string {
	switch c.Role {
	case CertificateRoleBrokerCA:
		return mqttCAPEMKey
	case CertificateRolePostbackCA:
		return postbackCAPEMKey
	}
	return mqttClientCertPEMKey
}

// Expired reports whether the certificate has expired at now, by the rule a
// TLS verifier applies (crypto/x509: valid through NotAfter itself).
func (c Certificate) Expired(now time.Time) bool { return now.After(c.NotAfter) }

// NotYetValid reports whether now is before the certificate's NotBefore,
// which a verifier refuses just as it refuses an expired one.
func (c Certificate) NotYetValid(now time.Time) bool { return now.Before(c.NotBefore) }

// valid reports whether a verifier accepts the certificate's dates at now.
func (c Certificate) valid(now time.Time) bool { return !c.Expired(now) && !c.NotYetValid(now) }

// CertificateStatus is what a certificate's dates mean at a moment.
type CertificateStatus int

const (
	// CertificateValid is valid for more than CertificateExpiryWarning.
	CertificateValid CertificateStatus = iota
	// CertificateExpiring is valid, and expires within
	// CertificateExpiryWarning.
	CertificateExpiring
	// CertificateNotYetValid has a NotBefore in the future: issued ahead of
	// use, or the host's clock is behind. Refused by a verifier until then,
	// but nothing to rotate.
	CertificateNotYetValid
	// CertificateSuperseded is a CA that has expired beside another in the
	// same field that is valid now - what a CA rotation leaves in a bundle.
	// The verifier passes over it and builds the chain through the others
	// (crypto/x509's buildChains skips a candidate root whose dates fail and
	// tries the next), so it breaks nothing.
	CertificateSuperseded
	// CertificateExpired has expired and nothing takes its place: a client
	// certificate (leaf or intermediate) is presented as it is, and a CA
	// field with no valid certificate left can verify nothing it was added
	// for.
	CertificateExpired
)

// CertificateFinding is one certificate's status at a moment, with the time
// left until it expires (negative once it has).
type CertificateFinding struct {
	Certificate
	Status CertificateStatus
	Left   time.Duration
}

// NeedsAttention reports whether the finding is worth a line in the log: all
// but CertificateValid.
func (f CertificateFinding) NeedsAttention() bool { return f.Status != CertificateValid }

// Failing reports whether the finding means the connection the certificate is
// for fails now.
func (f CertificateFinding) Failing() bool { return f.Status == CertificateExpired }

// AssessCertificates reads each certificate's dates at now, in the order
// given. A CA that has expired is CertificateSuperseded rather than
// CertificateExpired while another certificate in its field is valid: the
// rotation of a CA bundle commonly holds the old CA beside the new one, and
// failing a healthy agent over the old one would be wrong. Client
// certificates are presented as they are, so they are never superseded.
func AssessCertificates(certs []Certificate, now time.Time) []CertificateFinding {
	validCA := map[string]bool{}
	for _, c := range certs {
		if isCARole(c.Role) && c.valid(now) {
			validCA[c.Role] = true
		}
	}
	out := make([]CertificateFinding, 0, len(certs))
	for _, c := range certs {
		f := CertificateFinding{Certificate: c, Left: c.NotAfter.Sub(now)}
		switch {
		case c.Expired(now) && isCARole(c.Role) && validCA[c.Role]:
			f.Status = CertificateSuperseded
		case c.Expired(now):
			f.Status = CertificateExpired
		case c.NotYetValid(now):
			f.Status = CertificateNotYetValid
		case f.Left <= CertificateExpiryWarning:
			f.Status = CertificateExpiring
		default:
			f.Status = CertificateValid
		}
		out = append(out, f)
	}
	return out
}

func isCARole(role string) bool {
	return role == CertificateRoleBrokerCA || role == CertificateRolePostbackCA
}

// CertificateRoleName is how a role reads in a sentence: "client certificate",
// "broker CA certificate".
func CertificateRoleName(role string) string {
	switch role {
	case CertificateRoleClient:
		return "client certificate"
	case CertificateRoleClientIntermediate:
		return "client intermediate certificate"
	case CertificateRoleBrokerCA:
		return "broker CA certificate"
	case CertificateRolePostbackCA:
		return "postback CA certificate"
	}
	return role + " certificate"
}

// String is the finding as the log and --diagnostic word it:
//
//	client certificate CN=web-01 expires 2027-01-16T10:00:00Z (in 12 days)
//	broker CA certificate CN=Old CA expired 2026-12-01T00:00:00Z (16 days ago); mqtt_ca_pem holds another that is still valid
//
// The date is NotAfter in UTC, RFC 3339; the count of days is whole days,
// rounded down.
func (f CertificateFinding) String() string {
	what := CertificateRoleName(f.Role) + " " + f.Subject
	notAfter := f.NotAfter.UTC().Format(time.RFC3339)
	switch f.Status {
	case CertificateExpired:
		return fmt.Sprintf("%s expired %s (%s ago)", what, notAfter, wholeDays(-f.Left))
	case CertificateSuperseded:
		return fmt.Sprintf(
			"%s expired %s (%s ago); %s holds another that is still valid",
			what, notAfter, wholeDays(-f.Left), f.Field(),
		)
	case CertificateNotYetValid:
		return fmt.Sprintf(
			"%s is not valid until %s; check the system clock",
			what, f.NotBefore.UTC().Format(time.RFC3339),
		)
	}
	return fmt.Sprintf("%s expires %s (in %s)", what, notAfter, wholeDays(f.Left))
}

// wholeDays words a duration in whole days, rounded down.
func wholeDays(d time.Duration) string {
	switch n := int64(d / (24 * time.Hour)); n {
	case 0:
		return "less than a day"
	case 1:
		return "1 day"
	default:
		return fmt.Sprintf("%d days", n)
	}
}

// CertificateRotation says how a certificate in role is replaced: the broker's
// come only from the config endpoint, at install, while postback_ca_pem can
// be replaced by --update.
func CertificateRotation(role string) string {
	if role == CertificateRolePostbackCA {
		return "run --update --postback-ca-file with the new CA"
	}
	return "run the install again with the new certificate"
}
