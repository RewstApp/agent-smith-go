package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/hashicorp/go-hclog"
)

// pathRecorder is an engine that records the escaped path of every request.
func pathRecorder(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.EscapedPath())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// A result spooled before the template changed is delivered to the template
// in effect when it is retried (sc-139472): the entry keeps the post id, not
// the URL.
func TestFlushPostbackSpool_DeliversToThePostbackURLInEffect(t *testing.T) {
	srv, paths := pathRecorder(t)
	svc := newProcessMessageSvc(&mockExecutor{result: []byte(`{}`)}, &http.Client{
		Transport: &schemeRewriteTransport{scheme: "http"},
	})
	svc.spool = newPostbackSpool(
		t.TempDir(), 10, time.Hour, defaultSpoolMaxAttempts, hclog.NewNullLogger(),
	)
	if err := svc.spool.enqueue(spoolEntry{
		PostId:    "run:42",
		Result:    []byte(`{}`),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	device := agent.Device{
		RewstEngineHost: "engine.invalid",
		PostbackURL:     "https://" + srv.Listener.Addr().String() + "/results/{post_id}",
	}
	svc.flushPostbackSpool(context.Background(), device, hclog.NewNullLogger(), nil)

	if got := paths(); len(got) != 1 || got[0] != "/results/run:42" {
		t.Errorf("delivered to %v, want /results/run:42", got)
	}
	if n := countSpoolFiles(t, svc.spool.dir); n != 0 {
		t.Errorf("expected the spool emptied, %d remain", n)
	}
}

// The in-line postback goes to the template, the post id path-escaped; with
// no template it keeps Rewst's path, ':' turned into '/'.
func TestAttemptPostback_PostsToTheConfiguredURL(t *testing.T) {
	srv, paths := pathRecorder(t)
	svc := newProcessMessageSvc(&mockExecutor{result: []byte(`{}`)}, &http.Client{
		Transport: &schemeRewriteTransport{scheme: "http"},
	})
	host := srv.Listener.Addr().String()

	custom := agent.Device{PostbackURL: "https://" + host + "/agent-smith/{post_id}"}
	msg := &interpreter.Message{PostId: "a/b:c"}
	if outcome, err := svc.attemptPostback(
		context.Background(), msg, custom, []byte(`{}`), hclog.NewNullLogger(), 1,
	); outcome != deliveryDone || err != nil {
		t.Fatalf("custom postback: %v, %v", outcome, err)
	}

	rewst := agent.Device{RewstEngineHost: host}
	if outcome, err := svc.attemptPostback(
		context.Background(), msg, rewst, []byte(`{}`), hclog.NewNullLogger(), 1,
	); outcome != deliveryDone || err != nil {
		t.Fatalf("default postback: %v, %v", outcome, err)
	}

	want := []string{"/agent-smith/a%2Fb:c", "/webhooks/custom/action/a/b/c"}
	if got := paths(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("posted to %v, want %v", got, want)
	}
}

// --diagnostic's engine check names and pings the custom URL: its host and
// port, and a HEAD for the diagnostic post id.
func TestCheckEngine_UsesThePostbackURL(t *testing.T) {
	captureDiagnostic(t)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	dialer := &mockTLSDialer{result: true}
	device := agent.Device{
		RewstEngineHost: "engine.rewst.io",
		PostbackURL:     "https://results.example.com:9443/agent-smith/{post_id}",
	}
	r := checkEngine(device, dialer)

	want := []string{
		"results.example.com:9443",
		"HEAD https://results.example.com:9443/agent-smith/diagnostic",
	}
	if strings.Join(dialer.calls, " | ") != strings.Join(want, " | ") {
		t.Errorf("calls %v, want %v", dialer.calls, want)
	}
	if r.hostPort != "results.example.com:9443" ||
		r.pingURL != "https://results.example.com:9443/agent-smith/diagnostic" {
		t.Errorf("result %+v", r)
	}
}

func TestRunEngineTest_AnInvalidPostbackURLIsNamed(t *testing.T) {
	sections, _ := captureDiagnostic(t)
	dialer := &mockTLSDialer{}
	runEngineTestWith(agentInfo{OrgId: "org-1", Device: &agent.Device{
		RewstEngineHost: "engine.rewst.io",
		PostbackURL:     "http://results.example.com/{post_id}",
	}}, dialer, time.Now())
	if len(dialer.calls) != 0 ||
		!strings.Contains(sections.String(), "The postback URL cannot be built") {
		t.Errorf("calls %v, output:\n%s", dialer.calls, sections.String())
	}
}

func TestValidateConfiguration_PostbackURLMakesTheEngineHostOptional(t *testing.T) {
	device := agent.Device{
		DeviceId:        "d",
		SharedAccessKey: "a2V5",
		AzureIotHubHost: "hub.example",
		PostbackURL:     "https://results.example.com/{post_id}",
	}
	if err := validateConfiguration(device); err != nil {
		t.Errorf("a postback_url with no engine host was refused: %v", err)
	}
	device.PostbackURL = "https://results.example.com/no-placeholder"
	if err := validateConfiguration(device); err == nil ||
		!strings.Contains(err.Error(), "exactly once") {
		t.Errorf("an invalid template was accepted: %v", err)
	}
	device.PostbackURL = ""
	if err := validateConfiguration(device); err == nil ||
		err.Error() != "missing required field: rewst_engine_host" {
		t.Errorf("neither set: %v", err)
	}
}

func TestValidPostbackURL_AnInvalidSavedValueIsIgnoredOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf})
	if got := validPostbackURL(" https://results.example.com/{post_id} ", logger); got !=
		"https://results.example.com/{post_id}" ||
		!strings.Contains(buf.String(), "Command results are posted to postback_url") {
		t.Errorf("a valid template: %q\n%s", got, buf.String())
	}
	buf.Reset()
	if got := validPostbackURL("https://results.example.com/x", logger); got != "" ||
		strings.Count(buf.String(), "Ignoring the configured postback_url") != 1 {
		t.Errorf("an invalid template: %q\n%s", got, buf.String())
	}
}

// --postback-url is checked when given; on --update it replaces the saved
// value only when given, and empty restores the default.
func TestPostbackURLFlag(t *testing.T) {
	const org = "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	base := []string{"--org-id", org, "--config-url", "https://c", "--config-secret", "s"}
	if _, err := newConfigContext(
		append(base, "--postback-url", "http://results.example.com/{post_id}"),
		nil, nil, nil, nil,
	); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("an invalid --postback-url at install: %v", err)
	}
	params, err := newConfigContext(
		append(base, "--postback-url", "https://results.example.com/{post_id}"),
		nil, nil, nil, nil,
	)
	if err != nil || !params.PostbackURLProvided ||
		params.PostbackURL != "https://results.example.com/{post_id}" {
		t.Fatalf("install flag: %+v, %v", params, err)
	}

	upd, err := newUpdateContext([]string{"--update", "--org-id", org}, nil, nil, nil, nil)
	if err != nil || upd.PostbackURLProvided {
		t.Fatalf("--update without the flag: %+v, %v", upd, err)
	}
	upd, err = newUpdateContext(
		[]string{"--update", "--org-id", org, "--postback-url", ""}, nil, nil, nil, nil,
	)
	if err != nil || !upd.PostbackURLProvided || upd.PostbackURL != "" {
		t.Fatalf("--update --postback-url \"\": %+v, %v", upd, err)
	}
}

// At install the endpoint's postback_url is kept unless --postback-url is
// given, which wins - and makes a configuration without rewst_engine_host
// valid (sc-139472).
func TestRunConfig_PostbackURLFromTheEndpointOrTheFlag(t *testing.T) {
	body := func(engineHost, postbackURL string) string {
		b, _ := json.Marshal(fetchConfigurationResponse{Configuration: agent.Device{
			DeviceId:        "device-123",
			RewstOrgId:      "test-org",
			RewstEngineHost: engineHost,
			SharedAccessKey: "key123",
			AzureIotHubHost: "hub.example.com",
			PostbackURL:     postbackURL,
		}})
		return string(b)
	}
	install := func(t *testing.T, response string, flag string, provided bool) (agent.Device, error) {
		t.Helper()
		srv := newConfigServer(t, http.StatusOK, response)
		defer srv.Close()
		params := newBaseConfigParams(srv.URL)
		var saved []byte
		params.FS.(*mockFileSystem).writeFileFunc = func(path string, data []byte, _ os.FileMode) error {
			if strings.Contains(filepath.Base(path), "config.json") {
				saved = data
			}
			return nil
		}
		params.PostbackURL, params.PostbackURLProvided = flag, provided
		err := runConfig(params)
		var device agent.Device
		if saved != nil {
			_ = json.Unmarshal(saved, &device)
		}
		return device, err
	}

	fromEndpoint := "https://endpoint.example.com/r/{post_id}"
	fromFlag := "https://flag.example.com/r/{post_id}"

	if d, err := install(t, body("engine.example.com", fromEndpoint), "", false); err != nil ||
		d.PostbackURL != fromEndpoint {
		t.Errorf("without the flag: %q, %v; want the endpoint's", d.PostbackURL, err)
	}
	if d, err := install(t, body("engine.example.com", fromEndpoint), fromFlag, true); err != nil ||
		d.PostbackURL != fromFlag {
		t.Errorf("with the flag: %q, %v; want the flag's", d.PostbackURL, err)
	}
	if d, err := install(t, body("", ""), fromFlag, true); err != nil || d.PostbackURL != fromFlag {
		t.Errorf("no engine host, the flag set: %q, %v", d.PostbackURL, err)
	}
	if _, err := install(t, body("", ""), "", false); err == nil ||
		!strings.Contains(err.Error(), "rewst_engine_host") {
		t.Errorf("neither: %v", err)
	}
}

// The bundle's config.json keeps the template's {post_id} and masks its
// credentials, which are scrubbed from every other entry too.
func TestRedactConfig_MasksThePostbackURLsCredentials(t *testing.T) {
	raw, _ := json.Marshal(agent.Device{
		DeviceId:    "d",
		PostbackURL: "https://agent:results-pass-123@results.example.com/r/{post_id}",
	})
	out, secrets, err := redactConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "results-pass-123") ||
		!strings.Contains(string(out), "{post_id}") {
		t.Errorf("config.json in the bundle:\n%s", out)
	}
	if got := string(
		scrub([]byte("log: results-pass-123"), secrets),
	); strings.Contains(
		got,
		"results-pass-123",
	) {
		t.Errorf("not scrubbed: %s", got)
	}
}
