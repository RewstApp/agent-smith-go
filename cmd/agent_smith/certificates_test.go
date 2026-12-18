package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

// Certificate expiry warnings (sc-143994): the dates of the configured
// certificates, read against a fixed clock, in the log, the health object
// and --diagnostic.

// certNow is the fixed clock the expiry tests read.
var certNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

const certDay = 24 * time.Hour

// selfSignedCert is a self-signed certificate named cn valid from notBefore
// to notAfter, and its key, PEM-encoded.
func selfSignedCert(
	t *testing.T,
	cn string,
	notBefore, notAfter time.Time,
) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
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

// certExpiring is one client certificate that expires at notAfter.
func certExpiring(notAfter time.Time) []agent.Certificate {
	return []agent.Certificate{{
		Role:      agent.CertificateRoleClient,
		Subject:   "CN=web-01",
		NotBefore: notAfter.Add(-90 * certDay),
		NotAfter:  notAfter,
	}}
}

// certClock is a clock a test moves.
type certClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *certClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *certClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func newWatch(certs []agent.Certificate, clock *certClock, out *lockedBuffer) *certificateWatch {
	return &certificateWatch{certs: certs, logger: bufferLogger(out), now: clock.Now}
}

func countLines(log, substr string) int {
	n := 0
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

// One Warn at the first check, none for the rest of the day however often it
// checks (the hourly re-check, a reconnect), and the next a day later; the
// line names the certificate, its expiry and the days left, the field it is
// in and how to replace it.
func TestCertificateWatch_OneWarnPerDayNotPerCheck(t *testing.T) {
	clock := &certClock{now: certNow}
	out := &lockedBuffer{}
	w := newWatch(certExpiring(certNow.Add(10*certDay)), clock, out)

	if !w.check() {
		t.Fatal("the first check logged nothing for a certificate 10 days from expiry")
	}
	want := "[WARN]  client certificate CN=web-01 expires 2026-12-27T12:00:00Z (in 10 days): " +
		"field=mqtt_client_cert_pem not_after=2026-12-27T12:00:00Z " +
		`rotate="run the install again with the new certificate"`
	if !strings.Contains(out.String(), want) {
		t.Fatalf("log %q, want %q", out.String(), want)
	}
	for h := 1; h < 24; h++ {
		clock.Set(certNow.Add(time.Duration(h) * time.Hour))
		if w.check() {
			t.Fatalf("logged again %d hours later", h)
		}
	}
	clock.Set(certNow.Add(certDay))
	if !w.check() {
		t.Fatal("no reminder a day later")
	}
	if n := countLines(out.String(), "client certificate CN=web-01"); n != 2 {
		t.Errorf("%d lines, want 2:\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), "(in 9 days)") {
		t.Errorf("the reminder does not count the days down:\n%s", out.String())
	}
	if strings.Contains(out.String(), "[ERROR]") {
		t.Errorf("a certificate that has not expired was logged as an Error:\n%s", out.String())
	}
}

// A certificate more than 30 days from expiry logs nothing; one that reaches
// the threshold or expires while the agent runs is logged at that check, not
// at the next daily one, and an expired one is an Error, repeated daily.
func TestCertificateWatch_AChangeIsLoggedAtOnce(t *testing.T) {
	notAfter := certNow.Add(31 * certDay)
	clock := &certClock{now: certNow}
	out := &lockedBuffer{}
	w := newWatch(certExpiring(notAfter), clock, out)

	if w.check() || out.String() != "" {
		t.Fatalf("a certificate 31 days from expiry was logged: %q", out.String())
	}
	clock.Set(notAfter.Add(-agent.CertificateExpiryWarning))
	if !w.check() || !strings.Contains(out.String(), "(in 30 days)") {
		t.Fatalf("reaching the threshold was not logged at once: %q", out.String())
	}
	// The daily line an hour before it expires, then the expiry an hour and
	// a second after that: logged then, not a day after the last line.
	clock.Set(notAfter.Add(-time.Hour))
	if !w.check() || !strings.Contains(out.String(), "(in less than a day)") {
		t.Fatalf("no daily line on the last day: %q", out.String())
	}
	clock.Set(notAfter.Add(time.Second))
	if !w.check() {
		t.Fatal("expiring was not logged at once")
	}
	if !strings.Contains(out.String(),
		"[ERROR] client certificate CN=web-01 expired 2027-01-17T12:00:00Z (less than a day ago)") {
		t.Fatalf("want the Error, got:\n%s", out.String())
	}
	clock.Set(notAfter.Add(time.Hour))
	if w.check() {
		t.Error("the Error was repeated within the day")
	}
	clock.Set(notAfter.Add(certDay + time.Second))
	if !w.check() || countLines(out.String(), "[ERROR]") != 2 {
		t.Errorf("the Error is not repeated daily:\n%s", out.String())
	}
}

// A clock stepped back does not hold the reminder until the old time comes
// round again: the day restarts from the new clock.
func TestCertificateWatch_AClockSteppedBackRestartsTheDay(t *testing.T) {
	clock := &certClock{now: certNow}
	out := &lockedBuffer{}
	w := newWatch(certExpiring(certNow.Add(20*certDay)), clock, out)
	w.check()
	clock.Set(certNow.Add(-3 * certDay))
	if w.check() {
		t.Error("a clock stepped back logged a reminder")
	}
	clock.Set(certNow.Add(-2*certDay - time.Minute))
	if w.check() {
		t.Error("logged before a day passed on the new clock")
	}
	clock.Set(certNow.Add(-2 * certDay))
	if !w.check() {
		t.Error("no reminder a day after the step")
	}
}

// The reminder is service-scoped: the first lines are written before the
// service goes on, later ones by a goroutine that re-checks on its interval,
// and the stop the service defers ends that goroutine and waits for it.
func TestWatchCertificates_RemindsUntilStoppedAndJoins(t *testing.T) {
	clock := &certClock{now: certNow}
	out := &lockedBuffer{}
	waiting := make(chan time.Duration)
	tick := make(chan struct{})
	var exited atomic.Bool
	svc := &serviceContext{
		certificates: certExpiring(certNow.Add(5 * certDay)),
		clock:        clock.Now,
		certificateWait: func(ctx context.Context, d time.Duration) bool {
			select {
			case waiting <- d:
			case <-ctx.Done():
				exited.Store(true)
				return false
			}
			select {
			case <-tick:
				return true
			case <-ctx.Done():
				exited.Store(true)
				return false
			}
		},
	}
	stop := svc.watchCertificates(context.Background(), bufferLogger(out))
	if countLines(out.String(), "client certificate") != 1 {
		t.Fatalf(
			"the first line was not written before watchCertificates returned:\n%s",
			out.String(),
		)
	}
	if d := <-waiting; d != certificateRecheckInterval {
		t.Errorf("the reminder waits %v, want %v", d, certificateRecheckInterval)
	}
	clock.Set(certNow.Add(certDay))
	tick <- struct{}{}
	<-waiting // the check after that tick has run
	if countLines(out.String(), "client certificate") != 2 {
		t.Fatalf("no reminder after a day:\n%s", out.String())
	}
	stop()
	if !exited.Load() {
		t.Error("stop returned before the reminder saw the service end")
	}
	// Without certificates nothing is started, and its stop is harmless.
	(&serviceContext{}).watchCertificates(context.Background(), bufferLogger(out))()
}

// countingConnectClient fails every connect and counts them, so the service
// goes round its reconnect loop.
type countingConnectClient struct {
	mockMQTTClient
	connects *atomic.Int32
}

func (c *countingConnectClient) Connect() pahomqtt.Token {
	c.connects.Add(1)
	return &mockMQTTToken{err: errors.New("connection refused")}
}

// End to end through Execute on a generic broker whose private CA expires in
// 10 days: one Warn at start, before the first connection, and none from the
// connection cycles that follow; the service stops cleanly with the
// reminder's goroutine joined.
func TestExecute_ACertificateWarningIsNotRepeatedByAReconnect(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.json")
	logPath := filepath.Join(tmpDir, "test.log")
	now := time.Now()
	caPEM, _ := selfSignedCert(
		t,
		"Fleet Broker CA",
		now.Add(-certDay),
		now.Add(10*certDay+time.Hour),
	)
	device := agent.Device{
		DeviceId:             "test-device",
		RewstEngineHost:      "engine.example",
		Broker:               agent.BrokerMQTT,
		MqttBrokerURL:        "tls://broker.example:8883",
		MqttUsername:         "agent",
		MqttPassword:         "generic-broker-password",
		MqttCAPEM:            caPEM,
		LoggingLevel:         "info",
		DisableAutoUpdates:   true,
		DisableAgentPostback: true,
	}
	configBytes, _ := json.Marshal(device)
	if err := os.WriteFile(configPath, configBytes, utils.DefaultFileMod); err != nil {
		t.Fatal(err)
	}
	var connects atomic.Int32
	origNewClient := inmqtt.NewClient
	inmqtt.NewClient = func(*pahomqtt.ClientOptions) pahomqtt.Client {
		return &countingConnectClient{connects: &connects}
	}
	defer func() { inmqtt.NewClient = origNewClient }()

	svc := &serviceContext{
		ConfigFile:    configPath,
		LogFile:       logPath,
		OrgId:         "test-org",
		Executor:      &mockExecutor{},
		updatesDir:    filepath.Join(tmpDir, "updates"),
		healthFileDir: tmpDir,
	}
	stop := make(chan struct{})
	running := make(chan struct{}, 1)
	done := make(chan service.ServiceExitCode, 1)
	go func() { done <- svc.Execute(stop, running) }()

	// Two connection cycles: the second starts after the reconnect backoff.
	waitForLog(t, logPath, 20*time.Second, func(string) bool { return connects.Load() >= 2 })
	close(stop)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Execute did not exit")
	}
	if connects.Load() < 2 {
		t.Fatalf("the service connected %d times, want a reconnect", connects.Load())
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := countLines(string(log), "broker CA certificate CN=Fleet Broker CA expires"); n != 1 {
		t.Errorf(
			"%d expiry lines across %d connection cycles, want 1:\n%s",
			n,
			connects.Load(),
			log,
		)
	}
	if !strings.Contains(string(log), "(in 10 days): field=mqtt_ca_pem") {
		t.Errorf("the line does not name the days and the field:\n%s", log)
	}
	warnAt := strings.Index(string(log), "broker CA certificate CN=Fleet Broker CA")
	if connectAt := strings.Index(string(log), "Failed to connect"); connectAt >= 0 &&
		connectAt < warnAt {
		t.Errorf("the warning came after the first connection attempt:\n%s", log)
	}
}

// What the service checks: the broker's certificates on a generic broker,
// postback_ca_pem while results are posted (on either broker), nothing from
// a value the service ignores, and nothing on IoT Hub without a postback CA.
func TestConfiguredCertificates(t *testing.T) {
	ca, _ := selfSignedCert(t, "Broker CA", certNow.Add(-certDay), certNow.Add(90*certDay))
	client, key := selfSignedCert(t, "web-01", certNow.Add(-certDay), certNow.Add(60*certDay))
	results, _ := selfSignedCert(t, "Results CA", certNow.Add(-certDay), certNow.Add(400*certDay))
	generic := agent.Device{
		DeviceId:          "d",
		Broker:            agent.BrokerMQTT,
		MqttBrokerURL:     "tls://broker.example",
		MqttClientCertPEM: client,
		MqttClientKeyPEM:  key,
		MqttCAPEM:         ca,
		PostbackCAPEM:     results,
	}
	roles := func(d agent.Device) string {
		var out []string
		for _, c := range configuredCertificates(d) {
			out = append(out, c.Role+" "+c.Subject)
		}
		return strings.Join(out, ", ")
	}
	for _, tc := range []struct {
		name string
		edit func(*agent.Device)
		want string
	}{
		{
			"generic broker posting over HTTPS", func(*agent.Device) {},
			"client CN=web-01, broker_ca CN=Broker CA, postback_ca CN=Results CA",
		},
		{"results published to the broker", func(d *agent.Device) {
			d.MqttResultsTopic = "agents/{device_id}/results"
		}, "client CN=web-01, broker_ca CN=Broker CA"},
		{"IoT Hub with a postback CA", func(d *agent.Device) {
			d.Broker = ""
		}, "postback_ca CN=Results CA"},
		{"an unreadable mqtt_ca_pem, which the cycle reports", func(d *agent.Device) {
			d.MqttCAPEM = "not a certificate"
		}, "postback_ca CN=Results CA"},
		{"a postback_ca_pem holding a key, which postbackRoots reports", func(d *agent.Device) {
			d.PostbackCAPEM = results + key
		}, "client CN=web-01, broker_ca CN=Broker CA"},
		{"IoT Hub and nothing else", func(d *agent.Device) {
			*d = agent.Device{DeviceId: "d"}
		}, ""},
	} {
		d := generic
		tc.edit(&d)
		if got := roles(d); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The health object lists the certificates with their expiry and whether
// each has expired; empty, not absent, without any.
func TestHealthSnapshot_CarriesTheCertificates(t *testing.T) {
	svc := &serviceContext{
		Executor: &funcExecutor{},
		clock:    func() time.Time { return certNow },
		certificates: []agent.Certificate{
			{
				Role: agent.CertificateRoleClient, Subject: "CN=web-01",
				NotBefore: certNow.Add(-certDay), NotAfter: certNow.Add(10 * certDay),
			},
			{
				Role: agent.CertificateRoleBrokerCA, Subject: "CN=Old CA",
				NotBefore: certNow.Add(-900 * certDay), NotAfter: certNow.Add(-certDay),
			},
			{
				Role: agent.CertificateRolePostbackCA, Subject: "CN=Next CA",
				NotBefore: certNow.Add(certDay), NotAfter: certNow.Add(900 * certDay),
			},
		},
	}
	h := svc.healthSnapshot(context.Background(), &mockNotifierWrapper{}, hclog.NewNullLogger())
	want := []inmqtt.CertificateHealth{
		{Subject: "CN=web-01", Role: "client", NotAfter: "2026-12-27T12:00:00Z"},
		{Subject: "CN=Old CA", Role: "broker_ca", NotAfter: "2026-12-16T12:00:00Z", Expired: true},
		{
			Subject:     "CN=Next CA",
			Role:        "postback_ca",
			NotAfter:    "2029-06-04T12:00:00Z",
			NotYetValid: true,
		},
	}
	if len(h.Certificates) != len(want) {
		t.Fatalf("certificates %+v, want %+v", h.Certificates, want)
	}
	for i := range want {
		if h.Certificates[i] != want[i] {
			t.Errorf("entry %d: %+v, want %+v", i, h.Certificates[i], want[i])
		}
	}
	none := (&serviceContext{Executor: &funcExecutor{}}).healthSnapshot(
		context.Background(), &mockNotifierWrapper{}, hclog.NewNullLogger(),
	)
	if none.Certificates == nil || len(none.Certificates) != 0 {
		t.Errorf("without certificates: %#v, want an empty list", none.Certificates)
	}
}

// The days passing publish nothing and leave health.json alone; the
// certificate expiring is one publish and one rewrite, and the ticks after
// it publish nothing again.
func TestReportHealth_ACertificateExpiringPublishesOnceTheDaysDoNot(t *testing.T) {
	svc, pub := newHealthTestService(t)
	clock := &certClock{now: certNow}
	svc.clock = clock.Now
	notAfter := certNow.Add(3 * certDay)
	svc.certificates = certExpiring(notAfter)
	ctx := context.Background()
	notifier := &mockNotifierWrapper{}
	logger := hclog.NewNullLogger()
	path := filepath.Join(svc.healthDir(), healthFileName)

	if !svc.reportHealth(ctx, nil, notifier, logger, reportConnected) {
		t.Fatal("the connected report was not published")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Duration{time.Hour, certDay, 2 * certDay, 3 * certDay} {
		clock.Set(certNow.Add(at))
		if svc.reportHealth(ctx, nil, notifier, logger, reportHealthTick) {
			t.Fatalf("a tick %v later published with nothing but the days changed", at)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("the days passing rewrote health.json")
	}
	clock.Set(notAfter.Add(time.Second))
	if !svc.reportHealth(ctx, nil, notifier, logger, reportHealthTick) {
		t.Fatal("the certificate expiring was not published")
	}
	if got := pub.last().Health.Certificates; len(got) != 1 || !got[0].Expired {
		t.Errorf("published %+v, want the certificate expired", got)
	}
	if file, err := readHealthFileFrom(svc.healthDir()); err != nil ||
		len(file.Health.Certificates) != 1 || !file.Health.Certificates[0].Expired {
		t.Errorf("health.json after the expiry: %+v %v", file, err)
	}
	clock.Set(notAfter.Add(certDay))
	if svc.reportHealth(ctx, nil, notifier, logger, reportHealthTick) {
		t.Error("a tick after the expiry published again")
	}
	if pub.count() != 2 {
		t.Errorf("published %d times, want 2", pub.count())
	}
}

// genericTargetWithCA is genericTarget with a private CA, and a client
// certificate when client is set, that expire at the given times.
func genericTargetWithCA(t *testing.T, caExpires time.Time, clientExpires *time.Time) agentInfo {
	t.Helper()
	target := genericTarget()
	target.Device.MqttCAPEM, _ = selfSignedCert(
		t, "Fleet Broker CA", caExpires.Add(-400*certDay), caExpires,
	)
	if clientExpires != nil {
		target.Device.MqttClientCertPEM, target.Device.MqttClientKeyPEM = selfSignedCert(
			t, "web-01", clientExpires.Add(-400*certDay), *clientExpires,
		)
	}
	return target
}

func brokerCertificatesCheck(t *testing.T, target agentInfo) checkResult {
	t.Helper()
	captureDiagnostic(t)
	var found []checkResult
	for _, c := range recordChecks(func() {
		runConnectivityTestWith(target, &mockTLSDialer{}, certNow)
	}) {
		if c.Name == checkHubBrokerCertificates {
			found = append(found, c)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s reported %d times", checkHubBrokerCertificates, len(found))
	}
	return found[0]
}

// hub.broker_certificates passes with each certificate's expiry date,
// passes with a warning within 30 days, and fails - not advisory - once one
// has expired; its JSON entry carries the list and the warning.
func TestHubBrokerCertificates_PassWarningAndFail(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	clientFar := certNow.Add(200 * certDay)
	healthy := brokerCertificatesCheck(
		t,
		genericTargetWithCA(t, certNow.Add(400*certDay), &clientFar),
	)
	if !healthy.OK || healthy.Advisory || healthy.Fields["warning"] != false ||
		healthy.Detail != "client certificate CN=web-01 expires 2027-07-05T12:00:00Z (in 200 days); "+
			"broker CA certificate CN=Fleet Broker CA expires 2028-01-21T12:00:00Z (in 400 days)" {
		t.Errorf("healthy: %+v", healthy)
	}
	raw, err := json.Marshal(healthy)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"name":"hub.broker_certificates"`, `"ok":true`, `"advisory":false`,
		`"certificates":[{"days_left":200,"expired":false,"field":"mqtt_client_cert_pem",` +
			`"not_after":"2027-07-05T12:00:00Z","role":"client","status":"valid","subject":"CN=web-01"}`,
		`"warning":false`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the JSON entry lacks %s:\n%s", want, raw)
		}
	}

	soon := brokerCertificatesCheck(t, genericTargetWithCA(t, certNow.Add(30*certDay), nil))
	if !soon.OK || soon.Fields["warning"] != true ||
		soon.Detail != "Warning: broker CA certificate CN=Fleet Broker CA expires "+
			"2027-01-16T12:00:00Z (in 30 days) - to replace it, run the install again with the new certificate" {
		t.Errorf("within 30 days: %+v", soon)
	}

	clientGone := certNow.Add(-2 * certDay)
	expired := brokerCertificatesCheck(
		t,
		genericTargetWithCA(t, certNow.Add(400*certDay), &clientGone),
	)
	if expired.OK || expired.Advisory || !strings.HasPrefix(expired.Detail,
		"Expired: client certificate CN=web-01 expired 2026-12-15T12:00:00Z (2 days ago); ") ||
		!strings.HasSuffix(expired.Detail,
			" - the agent cannot connect to the broker until it is replaced: "+
				"run the install again with the new certificate") {
		t.Errorf("expired: %+v", expired)
	}

	// A CA bundle mid-rotation: the old CA expired, the new one valid. A
	// warning that names the old one, not a failure.
	rotating := genericTargetWithCA(t, certNow.Add(-5*certDay), nil)
	newCA, _ := selfSignedCert(
		t,
		"Fleet Broker CA 2",
		certNow.Add(-10*certDay),
		certNow.Add(700*certDay),
	)
	rotating.Device.MqttCAPEM += newCA
	superseded := brokerCertificatesCheck(t, rotating)
	if !superseded.OK || superseded.Fields["warning"] != true ||
		!strings.Contains(superseded.Detail, "mqtt_ca_pem holds another that is still valid") ||
		strings.Contains(superseded.Detail, "to replace it") {
		t.Errorf("superseded: %+v", superseded)
	}
}

// Without a client certificate or mqtt_ca_pem there is nothing to check and
// no check; IoT Hub has none either, and an invalid broker setting is
// reported once, by hub.configured.
func TestHubBrokerCertificates_OnlyWhenThereIsACertificate(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	captureDiagnostic(t)
	bad := genericTargetWithCA(t, certNow.Add(-certDay), nil)
	bad.Device.MqttBrokerURL = "tcp://broker.example"
	iotHub := agentInfo{OrgId: "org", Device: &agent.Device{
		AzureIotHubHost: "hub.example",
		MqttCAPEM:       genericTargetWithCA(t, certNow.Add(-certDay), nil).Device.MqttCAPEM,
	}}
	for name, target := range map[string]agentInfo{
		"a password login and the system store": genericTarget(),
		"an invalid broker setting":             bad,
		"IoT Hub":                               iotHub,
	} {
		for _, c := range recordChecks(func() {
			runConnectivityTestWith(target, &mockTLSDialer{}, certNow)
		}) {
			if c.Name == checkHubBrokerCertificates {
				t.Errorf("%s: reported %+v", name, c)
			}
		}
	}
}

// engine.postback_ca_expiry checks postback_ca_pem on either broker while
// results are posted, and fails once its only CA has expired.
func TestEnginePostbackCAExpiry(t *testing.T) {
	clearProxyEnv(t)
	captureDiagnostic(t)
	run := func(device agent.Device) []checkResult {
		var out []checkResult
		for _, c := range recordChecks(func() {
			runEngineTestWith(
				agentInfo{OrgId: "org", Device: &device, DataDir: t.TempDir()},
				&mockTLSDialer{headStatus: 404},
				certNow,
			)
		}) {
			if c.Name == checkEnginePostbackCAExpiry {
				out = append(out, c)
			}
		}
		return out
	}
	ca, _ := selfSignedCert(t, "Results CA", certNow.Add(-400*certDay), certNow.Add(12*certDay))
	got := run(agent.Device{RewstEngineHost: "engine.example", PostbackCAPEM: ca})
	if len(got) != 1 || !got[0].OK || got[0].Advisory ||
		got[0].Detail != "Warning: postback CA certificate CN=Results CA expires 2026-12-29T12:00:00Z "+
			"(in 12 days) - to replace it, run --update --postback-ca-file with the new CA" {
		t.Errorf("within 30 days: %+v", got)
	}
	gone, _ := selfSignedCert(t, "Results CA", certNow.Add(-400*certDay), certNow.Add(-certDay))
	got = run(agent.Device{RewstEngineHost: "engine.example", PostbackCAPEM: gone})
	if len(got) != 1 || got[0].OK ||
		!strings.Contains(got[0].Detail, "results cannot be posted until it is replaced") {
		t.Errorf("expired: %+v", got)
	}
	if got := run(agent.Device{RewstEngineHost: "engine.example"}); len(got) != 0 {
		t.Errorf("without postback_ca_pem: %+v", got)
	}
	if got := run(agent.Device{
		RewstEngineHost: "engine.example",
		PostbackCAPEM:   "-----BEGIN CERTIFICATE-----\nx\n-----END CERTIFICATE-----\n",
	}); len(got) != 0 {
		t.Errorf("an invalid postback_ca_pem, which engine.postback_ca reports: %+v", got)
	}
}

// --diagnostic --json with a client certificate that has expired exits 2 and
// names hub.broker_certificates among the failures.
func TestRunDiagnosticJSON_AnExpiredClientCertificateFailsTheReport(t *testing.T) {
	reportNow := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	client, key := selfSignedCert(t, "web-01", reportNow.Add(-90*certDay), reportNow.Add(-certDay))
	root, _ := newReportRoot(t, map[string]any{
		"device_id":            "dev-1",
		"rewst_org_id":         reportOrg,
		"rewst_engine_host":    "engine.example",
		"broker":               "mqtt",
		"mqtt_broker_url":      "tls://broker.example:8883",
		"mqtt_client_cert_pem": client,
		"mqtt_client_key_pem":  key,
	})
	captureDiagnostic(t)
	code, out, err := runReport(t, root, reportParams(true), &mockTLSDialer{headStatus: 405})
	if err != nil || code != diagnosticExitFailed {
		t.Fatalf("code %d err %v\n%s", code, err, out)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if failed, _ := doc["failed"].([]any); len(failed) != 1 ||
		failed[0] != checkHubBrokerCertificates {
		t.Errorf("failed %v, want only %s", doc["failed"], checkHubBrokerCertificates)
	}
	checks, _ := checksByName(t, doc)
	c := checks[checkHubBrokerCertificates]
	if c["section"] != "MQTT/WebSocket Connectivity" || c["ok"] != false || c["warning"] != true {
		t.Errorf("hub.broker_certificates %v", c)
	}
	if strings.Contains(string(out), "PRIVATE KEY") {
		t.Error("the document carries the client key")
	}
}

// The Fleet Health section shows how many certificates the last report
// listed and the one that expires first, its days counted at now.
func TestPrintFleetHealth_ShowsTheEarliestCertificate(t *testing.T) {
	show := func(list []inmqtt.CertificateHealth) string {
		sections, _ := captureDiagnostic(t)
		printFleetHealth(&inmqtt.ReportedProperties{Health: &inmqtt.Health{Certificates: list}},
			nil, false, certNow)
		return sections.String()
	}
	got := show([]inmqtt.CertificateHealth{
		{Subject: "CN=Fleet Root", Role: "broker_ca", NotAfter: "2028-01-01T00:00:00Z"},
		{Subject: "CN=web-01", Role: "client", NotAfter: "2027-01-05T12:00:00Z"},
	})
	if !strings.Contains(got, "    certificates: 2, the earliest: client certificate CN=web-01 "+
		"expires 2027-01-05T12:00:00Z (in 19 days)\n") {
		t.Errorf("Fleet Health:\n%s", got)
	}
	if got := show([]inmqtt.CertificateHealth{
		{Subject: "CN=web-01", Role: "client", NotAfter: "2026-12-10T12:00:00Z", Expired: true},
	}); !strings.Contains(got, "the earliest: client certificate CN=web-01 expired 2026-12-10T12:00:00Z (7 days ago)") {
		t.Errorf("an expired one:\n%s", got)
	}
	if got := show(
		[]inmqtt.CertificateHealth{},
	); !strings.Contains(
		got,
		"certificates: none in the configuration",
	) {
		t.Errorf("none:\n%s", got)
	}
	if got := show(nil); !strings.Contains(got, "certificates: not in this report") {
		t.Errorf("an older report:\n%s", got)
	}
}

// The bundle carries the list in health.json and the check and the earliest
// expiry in diagnostic.txt.
func TestRunDiagnosticBundle_CarriesTheCertificates(t *testing.T) {
	quiet(t)
	root, dataDir := newBundleRoot(t)
	bundleNow := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	ca, _ := selfSignedCert(
		t,
		"Fleet Broker CA",
		bundleNow.Add(-certDay),
		bundleNow.Add(20*certDay),
	)
	writeJSON(t, filepath.Join(dataDir, "config.json"), map[string]any{
		"device_id":         "dev-1",
		"rewst_org_id":      bundleOrg,
		"rewst_engine_host": "engine.example",
		"broker":            "mqtt",
		"mqtt_broker_url":   "tls://broker.example:8883",
		"mqtt_username":     "agent",
		"mqtt_password":     bundleSharedKey,
		"mqtt_ca_pem":       ca,
	})
	entry := inmqtt.CertificateHealth{
		Subject:  "CN=Fleet Broker CA",
		Role:     "broker_ca",
		NotAfter: bundleNow.Add(20 * certDay).Format(time.RFC3339),
	}
	writeJSON(t, filepath.Join(dataDir, healthFileName), inmqtt.ReportedProperties{
		AgentVersion: "v1.7.0-test",
		Health: &inmqtt.Health{
			ReportedAt:   "2026-11-03T11:59:00Z",
			Certificates: []inmqtt.CertificateHealth{entry},
		},
	})
	path := filepath.Join(t.TempDir(), "bundle.zip")
	if _, err := runDiagnosticBundle(
		context.Background(), bundleTestParams(path), bundleTestEnv(root),
	); err != nil {
		t.Fatal(err)
	}
	entries := readBundle(t, path)
	var health inmqtt.ReportedProperties
	if err := json.Unmarshal(entries[healthFileName], &health); err != nil {
		t.Fatal(err)
	}
	if len(health.Health.Certificates) != 1 || health.Health.Certificates[0] != entry {
		t.Errorf("health.json certificates %+v, want %+v", health.Health.Certificates, entry)
	}
	diag := string(entries["diagnostic.txt"])
	for _, want := range []string{
		"[PASS] Warning: broker CA certificate CN=Fleet Broker CA expires 2026-11-23T12:00:00Z (in 20 days)",
		"certificates: 1, the earliest: broker CA certificate CN=Fleet Broker CA expires " +
			"2026-11-23T12:00:00Z (in 20 days)",
	} {
		if !strings.Contains(diag, want) {
			t.Errorf("diagnostic.txt lacks %q:\n%s", want, diag)
		}
	}
	if strings.Contains(diag, bundleSharedKey) {
		t.Error("diagnostic.txt carries the broker password")
	}
}
