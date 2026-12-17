package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	inmqtt "github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	pahomqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/hashicorp/go-hclog"
)

const (
	testBOM           = "\xef\xbb\xbf"
	brokenCertificate = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
)

// privateCA mints a CA no system trusts and returns its certificate, its key
// and the TLS configuration of a server on 127.0.0.1 it issued a certificate
// to, all throwaway.
func privateCA(t *testing.T) (caPEM, keyPEM string, server *tls.Config) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	from, until := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Agent Smith test private CA"},
		NotBefore:             from,
		NotAfter:              until,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             from,
		NotAfter:              until,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		&tls.Config{
			MinVersion: tls.VersionTLS12,
			Certificates: []tls.Certificate{
				{Certificate: [][]byte{leafDER}, PrivateKey: leafKey},
			},
		}
}

// privateResultsServer is a results server only the returned CA vouches for.
// It answers 200, and arrived reports whether a postback came in on a path.
func privateResultsServer(t *testing.T) (caPEM, hostPort string, arrived func(string) bool) {
	t.Helper()
	caPEM, _, cfg := privateCA(t)
	var posts sync.Map
	srv := httptest.NewUnstartedServer(http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts.Store(r.URL.Path, true)
			}
		},
	))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return caPEM, srv.Listener.Addr().String(), func(path string) bool {
		_, ok := posts.Load(path)
		return ok
	}
}

// startedService runs the service with device as its config.json until it
// reports running, stops it, and returns the postback client it built at
// start and its log.
func startedService(t *testing.T, device agent.Device) (client *http.Client, logged string) {
	t.Helper()
	dir := t.TempDir()
	configPath, logPath := filepath.Join(dir, "config.json"), filepath.Join(dir, "test.log")
	config, err := json.Marshal(device)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, config, utils.SecureFileMode); err != nil {
		t.Fatal(err)
	}
	newClient := inmqtt.NewClient
	inmqtt.NewClient = func(*pahomqtt.ClientOptions) pahomqtt.Client {
		return &recordingMQTTClient{}
	}
	defer func() { inmqtt.NewClient = newClient }()

	svc := &serviceContext{
		ConfigFile:          configPath,
		LogFile:             logPath,
		OrgId:               "test-org",
		Executor:            &mockExecutor{},
		HTTPClient:          &http.Client{Timeout: postbackHTTPTimeout},
		PostbackMaxAttempts: 1,
		updatesDir:          filepath.Join(dir, "updates"),
		healthFileDir:       dir,
	}
	stop, running := make(chan struct{}), make(chan struct{}, 1)
	done := make(chan service.ServiceExitCode, 1)
	go func() { done <- svc.Execute(stop, running) }()
	select {
	case <-running:
	case code := <-done:
		t.Fatalf("the service exited with %d before it was running", code)
	case <-time.After(30 * time.Second):
		t.Fatal("the service did not start")
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the service did not stop")
	}
	content, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	return svc.HTTPClient, string(content)
}

// The client the service builds at start reaches a results server behind a
// private CA with postback_ca_pem and refuses it without, for the in-line
// postback and for the spool's flush; an invalid saved value is ignored with
// one Error (sc-143993).
func TestExecute_ThePostbackTrustsTheConfiguredCA(t *testing.T) {
	clearProxyEnv(t)
	ca, host, arrived := privateResultsServer(t)
	otherCA, _, _ := privateCA(t)

	for i, tc := range []struct {
		name, saved string
		delivered   bool
		ignored     int
	}{
		{"with the server's CA", ca, true, 0},
		{"with the CA as an editor saved it", testBOM + strings.ReplaceAll(ca, "\n", "\r\n"), true, 0},
		{"without the field", "", false, 0},
		{"with another CA", otherCA, false, 0},
		{"with an invalid value", "not a certificate", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := agent.Device{
				DeviceId:           "test-device",
				PostbackURL:        "https://" + host + "/results/{post_id}",
				PostbackCAPEM:      tc.saved,
				Broker:             agent.BrokerMQTT,
				MqttBrokerURL:      "tls://broker.example:8883",
				MqttUsername:       "agent",
				MqttPassword:       "s3cret",
				DisableAutoUpdates: true,
				LoggingLevel:       "info",
			}
			client, logged := startedService(t, device)
			if n := strings.Count(
				logged,
				"[ERROR] agent_smith: Ignoring the configured postback_ca_pem",
			); n != tc.ignored {
				t.Errorf(
					"the value was reported ignored %d times, want %d:\n%s",
					n,
					tc.ignored,
					logged,
				)
			}
			const trusts = "The postback trusts postback_ca_pem on top of the system trust store"
			if got, want := strings.Contains(logged, trusts),
				tc.saved != "" && tc.ignored == 0; got != want {
				t.Errorf("the start names the CA: %v, want %v:\n%s", got, want, logged)
			}

			// A service context of its own around that client: the stopped
			// one's spool flush may still be returning.
			svc := newProcessMessageSvc(&mockExecutor{}, client)
			svc.spool = newPostbackSpool(
				t.TempDir(), 10, time.Hour, defaultSpoolMaxAttempts, hclog.NewNullLogger(),
			)
			inline, spooled := fmt.Sprintf("inline-%d", i), fmt.Sprintf("spooled-%d", i)
			outcome, err := svc.attemptPostback(
				context.Background(), &interpreter.Message{PostId: inline}, device,
				[]byte(`{}`), hclog.NewNullLogger(), 1,
			)
			if err := svc.spool.enqueue(spoolEntry{
				PostId: spooled, Result: []byte(`{}`), CreatedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			svc.flushPostbackSpool(context.Background(), device, hclog.NewNullLogger(), nil)
			inlineArrived := arrived("/results/" + inline)
			spooledArrived := arrived("/results/" + spooled)
			waiting := countSpoolFiles(t, svc.spool.dir)

			if tc.delivered {
				if outcome != deliveryDone || err != nil || !inlineArrived || !spooledArrived ||
					waiting != 0 {
					t.Errorf(
						"in-line %v, %v, arrived %v; spooled arrived %v, %d waiting; want both delivered",
						outcome,
						err,
						inlineArrived,
						spooledArrived,
						waiting,
					)
				}
				return
			}
			var refused *tls.CertificateVerificationError
			if outcome != deliveryUnreachable || !errors.As(err, &refused) || inlineArrived ||
				spooledArrived || waiting != 1 {
				t.Errorf(
					"in-line %v, %v, arrived %v; spooled arrived %v, %d waiting; want both refused and kept",
					outcome,
					err,
					inlineArrived,
					spooledArrived,
					waiting,
				)
			}
		})
	}
}

// writeCA writes content to a file and returns its path.
func writeCA(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// --postback-ca-file is read and checked with the command line, in both
// modes, so a file the agent refuses changes nothing.
func TestPostbackCAFileFlag(t *testing.T) {
	ca, key, _ := privateCA(t)
	const org = "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	modes := map[string]func(args ...string) (postbackCAFlag, error){
		"install": func(args ...string) (postbackCAFlag, error) {
			params, err := newConfigContext(append([]string{
				"--org-id", org, "--config-url", "https://c", "--config-secret", "s",
			}, args...), nil, nil, nil, nil)
			if err != nil {
				return postbackCAFlag{}, err
			}
			return params.PostbackCA, nil
		},
		"--update": func(args ...string) (postbackCAFlag, error) {
			params, err := newUpdateContext(
				append([]string{"--update", "--org-id", org}, args...), nil, nil, nil, nil,
			)
			if err != nil {
				return postbackCAFlag{}, err
			}
			return params.PostbackCA, nil
		},
	}
	padded := func(size int64) string {
		return ca + strings.Repeat("#", int(size)-len(ca))
	}
	missing := filepath.Join(t.TempDir(), "missing.pem")

	for mode, parse := range modes {
		if got, err := parse(); err != nil || got.Provided || got.PEM != "" {
			t.Errorf("%s without the flag: %+v, %v", mode, got, err)
		}
		for _, tc := range []struct {
			name, content, want string
			leftOut             int
		}{
			{"a CA", ca, ca, 0},
			{"a CA as a Windows editor saves it", testBOM + strings.ReplaceAll(ca, "\n", "\r\n"), ca, 0},
			{"an empty file", "", "", 0},
			{"an empty file an editor saved", testBOM, "", 0},
			{"a file with a broken block too", brokenCertificate + ca, ca, 1},
			{"the largest file", padded(maxPostbackCAFileSize), ca, 0},
		} {
			got, err := parse("--postback-ca-file", writeCA(t, tc.content))
			if err != nil || !got.Provided || got.PEM != tc.want || got.LeftOut != tc.leftOut {
				t.Errorf("%s, %s: provided %v, %q, %d left out, %v; want %q, %d",
					mode, tc.name, got.Provided, got.PEM, got.LeftOut, err, tc.want, tc.leftOut)
			}
		}
		for _, tc := range []struct{ name, path, want string }{
			{"no certificate", writeCA(t, "not PEM"), "postback_ca_pem holds no PEM certificate"},
			{"a private key", writeCA(t, ca+key), "postback_ca_pem holds a private key"},
			{"no path", " ", "names no file"},
			{"a missing file", missing, missing},
			{"a directory", t.TempDir(), "postback-ca-file: "},
			{"a file over the limit", writeCA(t, padded(maxPostbackCAFileSize+1)), "is larger than 1048576 bytes"},
		} {
			_, err := parse("--postback-ca-file", tc.path)
			if err == nil || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "postback-ca-file") {
				t.Errorf("%s, %s: %v; want the flag and %q named", mode, tc.name, err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), strings.Split(key, "\n")[1]) {
				t.Errorf("%s, %s: the error carries the key", mode, tc.name)
			}
		}
	}
}

// At install the document's postback_ca_pem is kept unless the flag is given,
// which wins, an empty file included; a value the agent refuses fails the
// install with nothing saved.
func TestRunConfig_PostbackCAFromTheDocumentOrTheFlag(t *testing.T) {
	fromDocument, key, _ := privateCA(t)
	fromFlag, _, _ := privateCA(t)
	install := func(
		t *testing.T, document string, flag postbackCAFlag,
	) (saved *agent.Device, logged string, err error) {
		t.Helper()
		body, _ := json.Marshal(fetchConfigurationResponse{Configuration: agent.Device{
			DeviceId:        "device-123",
			RewstEngineHost: "engine.example.com",
			SharedAccessKey: "key123",
			AzureIotHubHost: "hub.example.com",
			PostbackCAPEM:   document,
		}})
		srv := newConfigServer(t, http.StatusOK, string(body))
		defer srv.Close()
		params := newBaseConfigParams(srv.URL)
		params.PostbackCA = flag
		params.FS.(*mockFileSystem).writeFileFunc = func(path string, data []byte, _ os.FileMode) error {
			if strings.Contains(filepath.Base(path), "config.json") {
				saved = &agent.Device{}
				return json.Unmarshal(data, saved)
			}
			return nil
		}
		logged = captureStdout(t, func() { err = runConfig(params) })
		return saved, logged, err
	}

	for _, tc := range []struct {
		name, document string
		flag           postbackCAFlag
		want           string
		warned         bool
	}{
		{"the document's", fromDocument, postbackCAFlag{}, fromDocument, false},
		{
			"the document's with a byte-order mark and CRLF",
			testBOM + strings.ReplaceAll(fromDocument, "\n", "\r\n"),
			postbackCAFlag{},
			fromDocument, false,
		},
		{
			"the document's with a broken block",
			fromDocument + brokenCertificate,
			postbackCAFlag{},
			fromDocument, true,
		},
		{
			"the flag's",
			fromDocument,
			postbackCAFlag{Provided: true, PEM: fromFlag},
			fromFlag, false,
		},
		{
			"the flag's, which had a broken block",
			"",
			postbackCAFlag{Provided: true, PEM: fromFlag, LeftOut: 1},
			fromFlag, true,
		},
		{
			"the flag's over an invalid one",
			"x",
			postbackCAFlag{Provided: true, PEM: fromFlag},
			fromFlag, false,
		},
		{"none, with an empty file", fromDocument, postbackCAFlag{Provided: true}, "", false},
		{"none", "", postbackCAFlag{}, "", false},
	} {
		saved, logged, err := install(t, tc.document, tc.flag)
		if err != nil || saved == nil || saved.PostbackCAPEM != tc.want {
			t.Errorf("%s: saved %+v, %v; want %q", tc.name, saved, err, tc.want)
		}
		if strings.Contains(logged, "blocks_left_out=1") != tc.warned {
			t.Errorf("%s: want the left-out block reported %v:\n%s", tc.name, tc.warned, logged)
		}
	}
	for document, want := range map[string]string{
		"not a certificate": "invalid configuration: postback_ca_pem holds no PEM certificate",
		fromDocument + key:  "invalid configuration: postback_ca_pem holds a private key",
	} {
		saved, logged, err := install(t, document, postbackCAFlag{})
		if err == nil || !strings.Contains(err.Error(), want) || saved != nil {
			t.Errorf("saved %+v, %v; want %q and nothing saved", saved, err, want)
		}
		if strings.Contains(logged, "PRIVATE KEY") {
			t.Error("the refused private key was logged")
		}
	}
}

// On --update the saved value changes only when the flag is given, and an
// empty file clears it.
func TestRunUpdate_PostbackCAOnlyWhenTheFlagIsGiven(t *testing.T) {
	saved, _, _ := privateCA(t)
	replacement, _, _ := privateCA(t)
	before, _ := json.Marshal(agent.Device{
		DeviceId: "device-123", RewstEngineHost: "engine.example.com", PostbackCAPEM: saved,
	})
	for name, tc := range map[string]struct {
		flag   postbackCAFlag
		want   string
		warned bool
	}{
		"without the flag": {postbackCAFlag{}, saved, false},
		"with another CA":  {postbackCAFlag{Provided: true, PEM: replacement}, replacement, false},
		"with a file that had a broken block": {
			postbackCAFlag{Provided: true, PEM: replacement, LeftOut: 1}, replacement, true,
		},
		"with an empty file": {postbackCAFlag{Provided: true}, "", false},
	} {
		var written agent.Device
		params := newBaseUpdateParams()
		params.FS = captureUpdateFS(before, &written)
		params.PostbackCA = tc.flag
		logged := captureStdout(t, func() {
			if result := runUpdate(params); result != updateInstalled {
				t.Errorf("%s: the update ended %v", name, result)
			}
		})
		if strings.Contains(logged, "blocks_left_out=1") != tc.warned {
			t.Errorf("%s: want the left-out block reported %v:\n%s", name, tc.warned, logged)
		}
		if written.DeviceId == "" || written.PostbackCAPEM != tc.want {
			t.Errorf("%s: saved %q, want %q", name, written.PostbackCAPEM, tc.want)
		}
	}
}

// Blocks that were not saved are reported once, and only when there are any.
func TestWarnPostbackCALeftOut(t *testing.T) {
	var out strings.Builder
	logger := hclog.New(&hclog.LoggerOptions{Output: &out})
	warnPostbackCALeftOut(logger, 0)
	if out.Len() != 0 {
		t.Errorf("nothing was left out: %s", out.String())
	}
	warnPostbackCALeftOut(logger, 2)
	if got := out.String(); strings.Count(got, "[WARN]") != 1 ||
		!strings.Contains(got, "postback_ca_pem") || !strings.Contains(got, "blocks_left_out=2") {
		t.Errorf("logged %q", got)
	}
}

// The bundle shows the certificates, and withholds a value with a private key
// in it, which only an edit by hand can have put there.
func TestRedactConfig_ShowsThePostbackCAButNotAKey(t *testing.T) {
	ca, key, _ := privateCA(t)
	for name, tc := range map[string]struct{ saved, want string }{
		"certificates":           {ca, ca},
		"a key beside the CA":    {ca + key, bundleRedacted},
		"nothing in the setting": {"", ""},
	} {
		raw, _ := json.Marshal(agent.Device{DeviceId: "d", PostbackCAPEM: tc.saved})
		out, _, err := redactConfig(raw)
		if err != nil {
			t.Fatal(err)
		}
		var shown agent.Device
		if err := json.Unmarshal(out, &shown); err != nil {
			t.Fatal(err)
		}
		if shown.PostbackCAPEM != tc.want {
			t.Errorf("%s: shown as %q, want %q", name, shown.PostbackCAPEM, tc.want)
		}
	}
}

// connectProxy is an HTTP proxy that carries CONNECT tunnels.
func connectProxy(t *testing.T) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = up.Close() }()
		down, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = down.Close() }()
		_, _ = fmt.Fprint(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, buffered); _ = up.Close() }()
		_, _ = io.Copy(down, up)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// --diagnostic's engine check, with its real dialer, trusts what the postback
// trusts, directly and through a proxy (sc-143993).
func TestRunEngineTest_TrustsThePostbackCA(t *testing.T) {
	clearProxyEnv(t)
	ca, host, _ := privateResultsServer(t)
	proxy := connectProxy(t)

	for _, tc := range []struct {
		name, saved, proxy string
		ok                 bool
	}{
		{"with the field", ca, "", true},
		{"without it", "", "", false},
		{"with the field, through a proxy", ca, proxy.String(), true},
		{"without it, through a proxy", "", proxy.String(), false},
		{"with an invalid value", "not a certificate", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sections, _ := captureDiagnostic(t)
			target := agentInfo{DataDir: t.TempDir(), Device: &agent.Device{
				PostbackURL:   "https://" + host + "/results/{post_id}",
				PostbackCAPEM: tc.saved,
				ProxyURL:      tc.proxy,
			}}
			got := map[string]checkResult{}
			for _, c := range recordChecks(func() {
				runEngineTestWith(target, &defaultTLSDialer{}, time.Now())
			}) {
				got[c.Name] = c
			}
			names := []string{checkEngineDirect, checkEngineReachable}
			if tc.proxy != "" {
				names = append(names, checkEngineProxy)
			}
			for _, name := range names {
				if c, ran := got[name]; !ran || c.OK != tc.ok {
					t.Errorf("%s: %+v (ran %v), want ok %v", name, c, ran, tc.ok)
				}
			}
			out := sections.String()
			trust := "Trust: the system trust store and postback_ca_pem"
			if named := strings.Contains(out, trust); named != (tc.saved == ca) {
				t.Errorf("the CA is named: %v\n%s", named, out)
			}
			if !tc.ok && !strings.Contains(out, "(--postback-ca-file on --update)") {
				t.Errorf("no tip for a certificate error:\n%s", out)
			}
			c, reported := got[checkEnginePostbackCA]
			if invalid := tc.saved != "" && tc.saved != ca; reported != invalid ||
				reported && (c.OK || c.Advisory ||
					!strings.Contains(c.Detail, "postback_ca_pem is invalid and is ignored")) {
				t.Errorf("%s: %+v (reported %v)", checkEnginePostbackCA, c, reported)
			}
		})
	}
}

// Only the engine's checks trust postback_ca_pem; IoT Hub's keep the system
// store alone.
func TestDiagnostic_TheHubChecksDoNotTrustThePostbackCA(t *testing.T) {
	captureDiagnostic(t)
	clearProxyEnv(t)
	ca, _, _ := privateCA(t)
	device := agent.Device{
		AzureIotHubHost: "hub.example",
		RewstEngineHost: "engine.example",
		PostbackCAPEM:   ca,
		ProxyURL:        "http://proxy.example:3128",
	}
	hub := &mockTLSDialer{result: true}
	checkConnectivity(device, hub)
	engine := &mockTLSDialer{result: true}
	checkEngine(device, engine)
	if len(hub.roots) != 3 || len(engine.roots) != 3 {
		t.Fatalf("calls %v and %v, want three each", hub.calls, engine.calls)
	}
	for i := range 3 {
		if hub.roots[i] != nil {
			t.Errorf("the hub check %q trusts postback_ca_pem", hub.calls[i])
		}
		if engine.roots[i] == nil {
			t.Errorf("the engine check %q does not trust postback_ca_pem", engine.calls[i])
		}
	}
}

// With results on the broker nothing is posted, so the field is accepted
// beside mqtt_results_topic and the engine is not checked against it.
func TestPostbackCAWithAResultsTopicIsUnused(t *testing.T) {
	captureDiagnostic(t)
	ca, _, _ := privateCA(t)
	device := resultsTopicDevice()
	device.PostbackCAPEM = ca
	if err := validateConfiguration(device); err != nil {
		t.Errorf("refused beside mqtt_results_topic: %v", err)
	}
	dialer := &mockTLSDialer{}
	runEngineTestWith(agentInfo{DataDir: t.TempDir(), Device: &device}, dialer, time.Now())
	if len(dialer.calls) != 0 {
		t.Errorf("the engine was checked: %v", dialer.calls)
	}
}
