package main

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

// Certificate expiry warnings (sc-143994): the service reads the dates of the
// certificates in its configuration once, at start, and says when one is
// within agent.CertificateExpiryWarning of expiring or has expired - in the
// log at start and once a day, in the health object, and in --diagnostic.

// certificateReminderInterval is how often the expiry lines are repeated
// while a certificate needs attention.
const certificateReminderInterval = 24 * time.Hour

// certificateRecheckInterval is how often the reminder reads the clock: a
// certificate that reaches the threshold or expires while the agent runs is
// logged within the hour rather than at the next daily line, and the day is
// measured on the wall clock, so a host that sleeps is still reminded daily.
const certificateRecheckInterval = time.Hour

// configuredCertificates is what the service checks: a generic broker's
// client certificate and mqtt_ca_pem, and postback_ca_pem while results are
// posted over HTTPS (with mqtt_results_topic in effect nothing is posted, so
// the postback's CA is not used). IoT Hub's SAS login holds no certificate.
// A value the service cannot use contributes nothing: the connection cycle
// reports an invalid broker setting, and postbackRoots an invalid
// postback_ca_pem, each once. Only an install or --update changes these
// fields, and both restart the service, so they are read once.
func configuredCertificates(device agent.Device) []agent.Certificate {
	var certs []agent.Certificate
	if broker, err := device.BrokerCertificates(); err == nil {
		certs = append(certs, broker...)
	}
	if device.ResultsTopic() == "" {
		if postback, err := device.PostbackCertificates(); err == nil {
			certs = append(certs, postback...)
		}
	}
	return certs
}

// certificateHealth is the health object's certificates list at now; never
// nil, so the twin's copy is cleared when there are none.
func certificateHealth(certs []agent.Certificate, now time.Time) []mqtt.CertificateHealth {
	out := make([]mqtt.CertificateHealth, 0, len(certs))
	for _, c := range certs {
		out = append(out, mqtt.CertificateHealth{
			Subject:     c.Subject,
			Role:        c.Role,
			NotAfter:    c.NotAfter.UTC().Format(time.RFC3339),
			Expired:     c.Expired(now),
			NotYetValid: c.NotYetValid(now),
		})
	}
	return out
}

// timeNow is the clock the certificate checks read.
func (svc *serviceContext) timeNow() time.Time {
	if svc.clock != nil {
		return svc.clock()
	}
	return time.Now()
}

// certificateWatch logs the certificates that need attention: a Warn for one
// within the threshold, superseded or not yet valid, an Error for one that
// has expired with nothing to take its place. It is service-scoped, not
// cycle-scoped, so a reconnect never repeats a line.
type certificateWatch struct {
	certs  []agent.Certificate
	logger hclog.Logger
	now    func() time.Time
	// wait sleeps for d or until ctx ends, reporting whether it slept the
	// whole time.
	wait func(ctx context.Context, d time.Duration) bool

	// loggedAt and logged are when the lines were last written and which
	// certificates in which status they named.
	loggedAt time.Time
	logged   string
}

// check writes the lines when they are due: at the first check, a day of
// wall clock after the last ones, or as soon as what needs attention changes
// (a certificate reaching the threshold, or expiring). It reports whether it
// wrote any.
func (w *certificateWatch) check() bool {
	// Without its monotonic reading, so the day is measured on the wall
	// clock, which a sleeping host does not stop and a step moves.
	now := w.now().Round(0)
	findings := agent.AssessCertificates(w.certs, now)
	key := attentionKey(findings)
	if key == "" {
		w.logged, w.loggedAt = "", time.Time{}
		return false
	}
	if now.Before(w.loggedAt) {
		// The clock stepped back: count the day from the new clock rather
		// than wait for the old one to come round again.
		w.loggedAt = now
	}
	if key == w.logged && now.Sub(w.loggedAt) < certificateReminderInterval {
		return false
	}
	for _, f := range findings {
		if !f.NeedsAttention() {
			continue
		}
		args := []any{"field", f.Field(), "not_after", f.NotAfter.UTC().Format(time.RFC3339)}
		if f.Status == agent.CertificateExpiring || f.Status == agent.CertificateExpired {
			args = append(args, "rotate", agent.CertificateRotation(f.Role))
		}
		if f.Failing() {
			w.logger.Error(f.String(), args...)
		} else {
			w.logger.Warn(f.String(), args...)
		}
	}
	w.logged, w.loggedAt = key, now
	return true
}

// run re-checks every certificateRecheckInterval until ctx ends.
func (w *certificateWatch) run(ctx context.Context) {
	for w.wait(ctx, certificateRecheckInterval) {
		w.check()
	}
}

// attentionKey names the findings that need a line, by position and status;
// empty when none does.
func attentionKey(findings []agent.CertificateFinding) string {
	var b strings.Builder
	for i, f := range findings {
		if !f.NeedsAttention() {
			continue
		}
		b.WriteString(strconv.Itoa(i))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(int(f.Status)))
		b.WriteByte(' ')
	}
	return b.String()
}

// sleepOrDone is certificateWatch.wait on the real clock.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// watchCertificates writes the expiry lines due now, before the first
// connection, and starts the reminder for the life of the service. The
// returned stop ends the reminder and waits for it, so nothing is logged once
// the service's log is closing. Without certificates nothing is started.
func (svc *serviceContext) watchCertificates(
	ctx context.Context,
	logger hclog.Logger,
) (stop func()) {
	if len(svc.certificates) == 0 {
		return func() {}
	}
	wait := svc.certificateWait
	if wait == nil {
		wait = sleepOrDone
	}
	w := &certificateWatch{
		certs:  svc.certificates,
		logger: logger,
		now:    svc.timeNow,
		wait:   wait,
	}
	w.check()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	utils.SafeGo(logger, func() {
		defer close(done)
		w.run(ctx)
	}, "scope", "certificate_expiry")
	return func() {
		cancel()
		<-done
	}
}

// ── --diagnostic ──

// reportCertificateExpiry reports certs as the check name (sc-143994):
// passing with each certificate's expiry date; passing with a "Warning:"
// detail and the warning field while one is within the threshold, has
// expired beside a valid CA in its field, or is not valid yet; and failing,
// not advisory, once one has expired with nothing to take its place, since
// what it is for then fails. broken says what fails. Nothing is reported for
// an empty list.
func reportCertificateExpiry(
	name string,
	certs []agent.Certificate,
	now time.Time,
	broken string,
) {
	if len(certs) == 0 {
		return
	}
	findings := agent.AssessCertificates(certs, now)
	lines := make([]string, 0, len(findings))
	list := make([]map[string]any, 0, len(findings))
	var warning, failing, replace bool
	for _, f := range findings {
		lines = append(lines, f.String())
		warning = warning || f.NeedsAttention()
		failing = failing || f.Failing()
		replace = replace ||
			f.Status == agent.CertificateExpiring || f.Status == agent.CertificateExpired
		list = append(list, map[string]any{
			"subject":   f.Subject,
			"role":      f.Role,
			"field":     f.Field(),
			"not_after": f.NotAfter.UTC().Format(time.RFC3339),
			"expired":   f.Expired(now),
			"status":    certificateStatusName(f.Status),
			"days_left": int64(f.Left / (24 * time.Hour)),
		})
	}
	detail := strings.Join(lines, "; ")
	rotate := agent.CertificateRotation(certs[0].Role)
	switch {
	case failing:
		detail = "Expired: " + detail + " - " + broken + " until it is replaced: " + rotate
	case warning && replace:
		detail = "Warning: " + detail + " - to replace it, " + rotate
	case warning:
		detail = "Warning: " + detail
	}
	report(checkResult{
		Name:   name,
		OK:     !failing,
		Detail: detail,
		Fields: map[string]any{"certificates": list, "warning": warning},
	})
}

// certificateStatusName is a status as --diagnostic --json names it.
func certificateStatusName(s agent.CertificateStatus) string {
	switch s {
	case agent.CertificateExpiring:
		return "expiring"
	case agent.CertificateNotYetValid:
		return "not_yet_valid"
	case agent.CertificateSuperseded:
		return "superseded"
	case agent.CertificateExpired:
		return "expired"
	}
	return "valid"
}

// printCertificateHealth prints the Fleet Health section's certificates line:
// how many the last report listed and the one that expires first, its days
// counted at now.
func printCertificateHealth(list []mqtt.CertificateHealth, now time.Time) {
	if list == nil {
		dprintln(
			"    certificates: not in this report (written by an agent that does not check them)",
		)
		return
	}
	if len(list) == 0 {
		dprintln("    certificates: none in the configuration")
		return
	}
	certs := make([]agent.Certificate, 0, len(list))
	for _, c := range list {
		notAfter, err := time.Parse(time.RFC3339, c.NotAfter)
		if err != nil {
			dprintf("    certificates: %d, unreadable expiry %q\n", len(list), c.NotAfter)
			return
		}
		certs = append(
			certs,
			agent.Certificate{Role: c.Role, Subject: c.Subject, NotAfter: notAfter},
		)
	}
	findings := agent.AssessCertificates(certs, now)
	sort.SliceStable(findings, func(i, j int) bool {
		return findings[i].NotAfter.Before(findings[j].NotAfter)
	})
	dprintf("    certificates: %d, the earliest: %s\n", len(list), findings[0])
}
