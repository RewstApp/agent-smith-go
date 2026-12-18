package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
)

// ── test doubles ─────────────────────────────────────────────────────────────

type mockTLSDialer struct {
	result bool
	calls  []string // records "host:port" for each Dial call
	// roots records what each Dial, DialViaProxy and Head was told to trust.
	roots []*x509.CertPool
	// direct and viaProxy, when set, answer per port and for the proxy.
	direct   map[string]bool
	viaProxy *bool
	// headStatus and headErr answer Head; a zero status with no error
	// answers 404, the engine's answer to a post id it does not know.
	headStatus int
	headErr    error
	// brokerErr answers DialBroker.
	brokerErr error
}

func (m *mockTLSDialer) Dial(host, port string, roots *x509.CertPool) bool {
	m.roots = append(m.roots, roots)
	m.calls = append(m.calls, host+":"+port)
	if m.direct != nil {
		return m.direct[port]
	}
	return m.result
}

func (m *mockTLSDialer) DialViaProxy(
	proxy *url.URL,
	host, port string,
	roots *x509.CertPool,
) bool {
	m.roots = append(m.roots, roots)
	m.calls = append(m.calls, "via "+proxy.Redacted()+" "+host+":"+port)
	if m.viaProxy != nil {
		return *m.viaProxy
	}
	return m.result
}

func (m *mockTLSDialer) DialBroker(broker *url.URL, _ *tls.Config, proxy *url.URL) error {
	call := "broker " + broker.String()
	if proxy != nil {
		call = "broker via " + proxy.Redacted() + " " + broker.String()
	}
	m.calls = append(m.calls, call)
	return m.brokerErr
}

func (m *mockTLSDialer) Head(
	proxy *url.URL,
	rawURL string,
	roots *x509.CertPool,
) (int, error) {
	m.roots = append(m.roots, roots)
	call := "HEAD " + rawURL
	if proxy != nil {
		call = "HEAD via " + proxy.Redacted() + " " + rawURL
	}
	m.calls = append(m.calls, call)
	if m.headErr != nil {
		return 0, m.headErr
	}
	if m.headStatus == 0 {
		return 404, nil
	}
	return m.headStatus, nil
}

type mockLogFileOpener struct {
	content string
	err     error
}

func (m *mockLogFileOpener) Open(_ string) (io.ReadCloser, error) {
	if m.err != nil {
		return nil, m.err
	}
	return io.NopCloser(strings.NewReader(m.content)), nil
}

// ── isValidOrgId ─────────────────────────────────────────────────────────────

func TestIsValidOrgId(t *testing.T) {
	valid := []string{
		"43fb08b0-92cf-462a-924d-0b6be7a43a48",
		"53f5b9c3-a168-4fa4-b155-e2dca1d1d40a",
		"00000000-0000-0000-0000-000000000000",
	}
	for _, id := range valid {
		if !isValidOrgId(id) {
			t.Errorf("expected %q to be a valid org ID", id)
		}
	}

	invalid := []string{
		"43fb08b0-92cf-462a-924d-0b6be7a43a48--syslog",
		"43fb08b0-92cf-462a-924d-0b6be7a43a48-syslog",
		"not-a-uuid",
		"",
		"43fb08b0-92cf-462a-924d-0b6be7a43a48 ",
	}
	for _, id := range invalid {
		if isValidOrgId(id) {
			t.Errorf("expected %q to be an invalid org ID", id)
		}
	}
}

// ── scanAgentsFrom ────────────────────────────────────────────────────────────

// scanTestManager is a service manager that knows no service, so a scan's
// entries are found by their directories alone and none is running.
func scanTestManager() *mockServiceManager {
	return &mockServiceManager{openErr: errors.New("no such service")}
}

func TestScanAgentsFrom_NonExistentRoot(t *testing.T) {
	agents := scanAgentsFrom(context.Background(), "/does/not/exist/ever", scanTestManager())
	if agents != nil {
		t.Errorf("expected nil for missing root, got %v", agents)
	}
}

func TestScanAgentsFrom_EmptyRoot(t *testing.T) {
	root := t.TempDir()
	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 0 {
		t.Errorf("expected 0 agents, got %d", len(agents))
	}
}

func TestScanAgentsFrom_SkipsSyslogSuffixedEntries(t *testing.T) {
	root := t.TempDir()
	realOrgId := "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	syslogOrgId := realOrgId + "--syslog"

	for _, dir := range []string{realOrgId, syslogOrgId} {
		orgDir := filepath.Join(root, dir)
		_ = os.MkdirAll(orgDir, 0o755)
		data, _ := json.Marshal(agent.Device{DeviceId: dir})
		_ = os.WriteFile(filepath.Join(orgDir, "config.json"), data, 0o644)
	}

	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent (syslog entry filtered), got %d", len(agents))
	}
	if agents[0].OrgId != realOrgId {
		t.Errorf("expected OrgId %q, got %q", realOrgId, agents[0].OrgId)
	}
}

func TestScanAgentsFrom_SkipsEntriesWithoutConfig(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "org-no-config"), 0o755)

	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 0 {
		t.Errorf("expected 0 agents (no config.json), got %d", len(agents))
	}
}

func TestScanAgentsFrom_SkipsFiles(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "somefile.json"), []byte("{}"), 0o644)

	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 0 {
		t.Errorf("expected 0 agents (root-level files ignored), got %d", len(agents))
	}
}

func TestScanAgentsFrom_ValidConfig(t *testing.T) {
	root := t.TempDir()
	orgId := "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	orgDir := filepath.Join(root, orgId)
	_ = os.MkdirAll(orgDir, 0o755)

	device := agent.Device{
		DeviceId:        "device-abc",
		RewstOrgId:      orgId,
		AzureIotHubHost: "hub.example.com",
	}
	data, _ := json.Marshal(device)
	_ = os.WriteFile(filepath.Join(orgDir, "config.json"), data, 0o644)

	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(agents))
	}

	a := agents[0]
	if a.OrgId != orgId {
		t.Errorf("expected OrgId %q, got %q", orgId, a.OrgId)
	}
	if a.Device == nil {
		t.Fatal("expected Device to be populated")
	}
	if a.Device.DeviceId != "device-abc" {
		t.Errorf("expected DeviceId 'device-abc', got %q", a.Device.DeviceId)
	}
	// The paths are under the root it was scanned from, not under
	// agent.GetDataDirectory (sc-133000).
	if a.DataDir != orgDir {
		t.Errorf("DataDir = %q, want %q", a.DataDir, orgDir)
	}
	if want := filepath.Join(orgDir, "config.json"); a.ConfigFile != want {
		t.Errorf("ConfigFile = %q, want %q", a.ConfigFile, want)
	}
	if want := filepath.Join(orgDir, "rewst_agent.log"); a.LogFile != want {
		t.Errorf("LogFile = %q, want %q", a.LogFile, want)
	}
}

// The scan reads the root the agent package derives every org's data
// directory from, so what the menu lists and what the service writes are one
// directory. On Windows that holds with PROGRAMDATA missing from the
// environment too: both fall back to C:\ProgramData instead of the scan
// listing the agent there and the checks reading a relative path (sc-133000).
func TestGetAgentDataRoot_IsWhereTheAgentPackagePutsTheDataDirectory(t *testing.T) {
	const orgId = "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	if got, want := getAgentDataRoot(), filepath.Dir(agent.GetDataDirectory(orgId)); got != want {
		t.Errorf("getAgentDataRoot() = %q, want %q", got, want)
	}
	if runtime.GOOS != "windows" {
		return
	}
	t.Setenv("PROGRAMDATA", "")
	if got, want := getAgentDataRoot(), `C:\ProgramData\RewstRemoteAgent`; got != want {
		t.Errorf("getAgentDataRoot() without PROGRAMDATA = %q, want %q", got, want)
	}
	got, want := agent.GetDataDirectory(orgId), filepath.Join(getAgentDataRoot(), orgId)
	if got != want {
		t.Errorf("agent.GetDataDirectory without PROGRAMDATA = %q, want %q", got, want)
	}
}

func TestScanAgentsFrom_InvalidConfigJSON(t *testing.T) {
	root := t.TempDir()
	orgId := "53f5b9c3-a168-4fa4-b155-e2dca1d1d40a"
	orgDir := filepath.Join(root, orgId)
	_ = os.MkdirAll(orgDir, 0o755)
	_ = os.WriteFile(filepath.Join(orgDir, "config.json"), []byte("not-json"), 0o644)

	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 1 {
		t.Fatalf("expected 1 agent entry (even with bad JSON), got %d", len(agents))
	}
	if agents[0].Device != nil {
		t.Error("expected Device to be nil for invalid JSON")
	}
}

func TestScanAgentsFrom_MultipleOrgs(t *testing.T) {
	root := t.TempDir()
	for _, orgId := range []string{
		"43fb08b0-92cf-462a-924d-0b6be7a43a48",
		"53f5b9c3-a168-4fa4-b155-e2dca1d1d40a",
		"60a1c2d3-e4f5-6789-abcd-ef0123456789",
	} {
		orgDir := filepath.Join(root, orgId)
		_ = os.MkdirAll(orgDir, 0o755)
		data, _ := json.Marshal(agent.Device{DeviceId: orgId})
		_ = os.WriteFile(filepath.Join(orgDir, "config.json"), data, 0o644)
	}
	_ = os.MkdirAll(filepath.Join(root, "org-no-config"), 0o755)

	agents := scanAgentsFrom(context.Background(), root, scanTestManager())
	if len(agents) != 3 {
		t.Errorf("expected 3 agents, got %d", len(agents))
	}
}

// The scan asks the service manager whether each agent's service is running,
// the same query the Service Status check makes (sc-132999): before that it
// parsed its own `systemctl show`, `launchctl print` or `sc query`, and the
// menu's RUNNING/STOPPED marker could disagree with the check beneath it.
func TestScanAgentsFrom_MarksRunningFromTheServiceManager(t *testing.T) {
	root := t.TempDir()
	orgId := "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	installAgentUnder(t, root, orgId)

	running := scanAgentsFrom(context.Background(), root,
		&mockServiceManager{openService: &mockService{isActive: true}})
	if len(running) != 1 || !running[0].IsRunning {
		t.Errorf("a service the manager reports running: got %+v", running)
	}
	stopped := scanAgentsFrom(context.Background(), root,
		&mockServiceManager{openService: &mockService{isActive: false}})
	if len(stopped) != 1 || stopped[0].IsRunning {
		t.Errorf("a service the manager reports stopped: got %+v", stopped)
	}
	unanswered := scanAgentsFrom(context.Background(), root,
		&mockServiceManager{openService: &mockService{statusErr: errors.New("SCM wedged")}})
	if len(unanswered) != 1 || unanswered[0].IsRunning {
		t.Errorf("a service the manager cannot answer for is listed and not running: got %+v",
			unanswered)
	}
}

// ── runCheckServiceStatus ─────────────────────────────────────────────────────

// The Service Status line carries the service manager's own state beside the
// classification when it says more (sc-132999), and a service the manager
// cannot answer for is a failed check naming why.
func TestRunCheckServiceStatus_PrintsTheManagersState(t *testing.T) {
	cases := []struct {
		name string
		svc  *mockService
		want string
		pass bool
	}{
		{
			"running",
			&mockService{status: &service.Status{State: service.StateRunning, Raw: "Running"}},
			"[PASS] org-1 - RUNNING (svc-1)",
			true,
		},
		{
			"systemd's words",
			&mockService{status: &service.Status{
				State: service.StateRunning, Raw: "active (running)",
			}},
			"[PASS] org-1 - RUNNING: active (running) (svc-1)",
			true,
		},
		{
			"pending",
			&mockService{status: &service.Status{State: service.StatePending, Raw: "StopPending"}},
			"[FAIL] org-1 - PENDING: StopPending (svc-1)",
			false,
		},
		{
			"stopped",
			&mockService{status: &service.Status{
				State: service.StateStopped, Raw: "inactive (dead)",
			}},
			"[FAIL] org-1 - STOPPED: inactive (dead) (svc-1)",
			false,
		},
		{
			"unanswered",
			&mockService{statusErr: errors.New("service manager did not query svc-1")},
			"[FAIL] Service not found (svc-1): service manager did not query svc-1",
			false,
		},
	}
	for _, tc := range cases {
		sections, _ := captureDiagnostic(t)
		params := &diagnosticContext{ServiceManager: &mockServiceManager{openService: tc.svc}}
		runCheckServiceStatus(
			context.Background(), params, agentInfo{OrgId: "org-1", ServiceName: "svc-1"},
		)
		if !strings.Contains(sections.String(), tc.want) {
			t.Errorf("%s: want %q in:\n%s", tc.name, tc.want, sections.String())
		}
	}
}

func TestRunCheckServiceStatus_BoundsTheQuery(t *testing.T) {
	sections, _ := captureDiagnostic(t)
	var deadline time.Duration
	svc := &mockService{statusFunc: func(ctx context.Context) (service.Status, error) {
		if d, ok := ctx.Deadline(); ok {
			deadline = time.Until(d)
		}
		return service.Status{State: service.StateRunning}, nil
	}}
	params := &diagnosticContext{ServiceManager: &mockServiceManager{openService: svc}}
	runCheckServiceStatus(
		context.Background(), params, agentInfo{OrgId: "org-1", ServiceName: "svc-1"},
	)
	if deadline <= 0 || deadline > diagnosticQueryTimeout {
		t.Errorf(
			"the query ran under a %v deadline, want at most %v", deadline, diagnosticQueryTimeout,
		)
	}
	if !strings.Contains(sections.String(), "[PASS] org-1 - RUNNING (svc-1)") {
		t.Errorf("got:\n%s", sections.String())
	}
}

func TestRunCheckServiceStatus_ServiceOpenFails(t *testing.T) {
	params := &diagnosticContext{
		ServiceManager: &mockServiceManager{openErr: errors.New("not found")},
	}
	runCheckServiceStatus(
		context.Background(), params, agentInfo{OrgId: "org-1", ServiceName: "svc-1"},
	)
}

func TestRunCheckServiceStatus_RunningService(t *testing.T) {
	params := &diagnosticContext{
		ServiceManager: &mockServiceManager{openService: &mockService{isActive: true}},
	}
	runCheckServiceStatus(
		context.Background(), params, agentInfo{OrgId: "org-1", ServiceName: "svc-1"},
	)
}

func TestRunCheckServiceStatus_StoppedService(t *testing.T) {
	params := &diagnosticContext{
		ServiceManager: &mockServiceManager{openService: &mockService{isActive: false}},
	}
	runCheckServiceStatus(
		context.Background(), params, agentInfo{OrgId: "org-1", ServiceName: "svc-1"},
	)
}

// ── runConnectivityTestWith ───────────────────────────────────────────────────

func TestRunConnectivityTest_NoConfig(t *testing.T) {
	runConnectivityTestWith(agentInfo{OrgId: "org-1"}, &mockTLSDialer{}, time.Now())
}

func TestRunConnectivityTest_EmptyHost(t *testing.T) {
	target := agentInfo{OrgId: "org-1", Device: &agent.Device{AzureIotHubHost: ""}}
	runConnectivityTestWith(target, &mockTLSDialer{}, time.Now())
}

func TestRunConnectivityTest_BothFail(t *testing.T) {
	clearProxyEnv(t)
	dialer := &mockTLSDialer{result: false}
	target := agentInfo{
		OrgId:  "org-1",
		Device: &agent.Device{AzureIotHubHost: "hub.example.com"},
	}
	runConnectivityTestWith(target, dialer, time.Now())
	if len(dialer.calls) != 2 {
		t.Errorf("expected 2 dial attempts, got %d", len(dialer.calls))
	}
}

func TestRunConnectivityTest_BothSucceed(t *testing.T) {
	clearProxyEnv(t)
	dialer := &mockTLSDialer{result: true}
	target := agentInfo{
		OrgId:  "org-1",
		Device: &agent.Device{AzureIotHubHost: "hub.example.com"},
	}
	runConnectivityTestWith(target, dialer, time.Now())
	if len(dialer.calls) != 2 {
		t.Errorf("expected 2 dial attempts, got %d", len(dialer.calls))
	}
}

// The connectivity check names the proxy in effect, tests direct 8883, direct
// 443 and 443 through the proxy separately, and names the transport the agent
// would use, in the agent's own order (sc-129691).
func TestCheckConnectivity_ProxyFromTheConfig(t *testing.T) {
	clearProxyEnv(t)
	yes := true
	dialer := &mockTLSDialer{direct: map[string]bool{"8883": false, "443": false}, viaProxy: &yes}
	r := checkConnectivity(agent.Device{
		AzureIotHubHost: "hub.example.com",
		ProxyURL:        "http://agent:s3cret@proxy.corp:3128",
	}, dialer)
	if r.proxyLine() != "http://agent:xxxxx@proxy.corp:3128 (from proxy_url)" {
		t.Errorf("proxy line %q", r.proxyLine())
	}
	if r.direct8883 || r.direct443 || !r.proxied443 {
		t.Errorf("results %+v", r)
	}
	if r.chosen != "MQTT over WebSocket (443) through http://agent:xxxxx@proxy.corp:3128" {
		t.Errorf("chosen %q", r.chosen)
	}
	want := []string{
		"hub.example.com:8883",
		"hub.example.com:443",
		"via http://agent:xxxxx@proxy.corp:3128 hub.example.com:443",
	}
	if strings.Join(dialer.calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls %v", dialer.calls)
	}
}

func TestCheckConnectivity_ProxyFailsButDirectTLSWorks(t *testing.T) {
	clearProxyEnv(t)
	no := false
	dialer := &mockTLSDialer{direct: map[string]bool{"8883": true, "443": true}, viaProxy: &no}
	r := checkConnectivity(agent.Device{
		AzureIotHubHost: "hub.example.com",
		ProxyURL:        "http://proxy.corp:3128",
	}, dialer)
	if r.chosen != "MQTT over TLS (8883)" {
		t.Errorf("chosen %q, want the agent's fallback", r.chosen)
	}
}

func TestCheckConnectivity_NoProxy(t *testing.T) {
	clearProxyEnv(t)
	dialer := &mockTLSDialer{direct: map[string]bool{"8883": false, "443": true}}
	r := checkConnectivity(agent.Device{AzureIotHubHost: "127.0.0.1"}, dialer)
	if r.proxy != nil || r.proxyLine() != "none" {
		t.Errorf("proxy %v", r.proxy)
	}
	if r.chosen != "MQTT over WebSocket (443)" || len(dialer.calls) != 2 {
		t.Errorf("chosen %q calls %v", r.chosen, dialer.calls)
	}
}

func TestCheckConnectivity_InvalidProxyURLIsReportedAndIgnored(t *testing.T) {
	clearProxyEnv(t)
	r := checkConnectivity(
		agent.Device{AzureIotHubHost: "127.0.0.1", ProxyURL: "socks5://p:1080"},
		&mockTLSDialer{result: true},
	)
	if r.proxyErr == nil {
		t.Error("an invalid proxy_url was not reported")
	}
}

// A proxy from the environment is used, and named as coming from it - and a
// blank proxy_url is not mistaken for a configured one.
func TestCheckConnectivity_ProxyFromTheEnvironment(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("HTTPS_PROXY", "http://envproxy:9")
	yes := true
	dialer := &mockTLSDialer{direct: map[string]bool{}, viaProxy: &yes}
	r := checkConnectivity(agent.Device{AzureIotHubHost: "hub.example.com", ProxyURL: "  "}, dialer)
	if r.proxyLine() != "http://envproxy:9 (from the environment of this shell)" {
		t.Errorf("proxy line %q", r.proxyLine())
	}
	if r.chosen != "MQTT over WebSocket (443) through http://envproxy:9" {
		t.Errorf("chosen %q", r.chosen)
	}
}

// ── runEngineTestWith / checkEngine (sc-132998) ──────────────────────────────

func TestRunEngineTest_NoConfigAndEmptyHost(t *testing.T) {
	sections, _ := captureDiagnostic(t)
	runEngineTestWith(agentInfo{OrgId: "org-1"}, &mockTLSDialer{}, time.Now())
	runEngineTestWith(
		agentInfo{OrgId: "org-1", Device: &agent.Device{RewstEngineHost: " "}},
		&mockTLSDialer{},
		time.Now(),
	)
	out := sections.String()
	for _, want := range []string{
		"[FAIL] No config loaded - cannot determine the engine host",
		"[FAIL] Neither rewst_engine_host nor postback_url is configured",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// The engine host is reached directly: one handshake, then a HEAD along the
// same path, and a 4xx from the engine is an answer, not a failure.
func TestCheckEngine_ReachableDirectly(t *testing.T) {
	clearProxyEnv(t)
	dialer := &mockTLSDialer{result: true, headStatus: 404}
	r := checkEngine(agent.Device{RewstEngineHost: "engine.rewst.io"}, dialer)
	if r.proxy != nil || r.proxyLine() != "none" {
		t.Errorf("proxy %v", r.proxy)
	}
	if !r.direct || r.headErr != nil || r.status != 404 || r.via != "(direct)" {
		t.Errorf("result %+v", r)
	}
	if r.hostPort != "engine.rewst.io:443" {
		t.Errorf("hostPort %q", r.hostPort)
	}
	want := []string{
		"engine.rewst.io:443",
		"HEAD https://engine.rewst.io/webhooks/custom/action/diagnostic",
	}
	if strings.Join(dialer.calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls %v", dialer.calls)
	}
}

// Direct egress is blocked and the proxy is the way out: the HEAD goes
// through the proxy, named with its password masked.
func TestCheckEngine_BlockedDirectOpenThroughTheProxy(t *testing.T) {
	clearProxyEnv(t)
	yes := true
	dialer := &mockTLSDialer{direct: map[string]bool{}, viaProxy: &yes, headStatus: 405}
	r := checkEngine(agent.Device{
		RewstEngineHost: "127.0.0.1:8443",
		ProxyURL:        "http://agent:s3cret@proxy.corp:3128",
	}, dialer)
	if r.proxyLine() != "http://agent:xxxxx@proxy.corp:3128 (from proxy_url)" {
		t.Errorf("proxy line %q", r.proxyLine())
	}
	if r.direct || !r.proxied || r.headErr != nil || r.status != 405 {
		t.Errorf("result %+v", r)
	}
	if r.via != "through http://agent:xxxxx@proxy.corp:3128" {
		t.Errorf("via %q", r.via)
	}
	want := []string{
		"127.0.0.1:8443",
		"via http://agent:xxxxx@proxy.corp:3128 127.0.0.1:8443",
		"HEAD via http://agent:xxxxx@proxy.corp:3128 https://127.0.0.1:8443/webhooks/custom/action/diagnostic",
	}
	if strings.Join(dialer.calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls %v", dialer.calls)
	}
}

// Neither path reaches the engine: the section fails with the transport
// error and names the spool, so "unreachable" and "results piling up" are
// read together.
func TestRunEngineTest_BlockedBothWithResultsSpooled(t *testing.T) {
	clearProxyEnv(t)
	no := false
	dialer := &mockTLSDialer{
		direct:   map[string]bool{},
		viaProxy: &no,
		headErr:  errors.New("dial tcp: connection refused"),
	}
	dataDir := t.TempDir()
	spool := filepath.Join(dataDir, "postback_spool")
	if err := os.MkdirAll(spool, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for name, created := range map[string]time.Time{
		"a.json": now.Add(-90 * time.Minute),
		"b.json": now.Add(-5 * time.Minute),
	} {
		entry, _ := json.Marshal(spoolEntry{PostId: name, Result: []byte("{}"), CreatedAt: created})
		if err := os.WriteFile(filepath.Join(spool, name), entry, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sections, _ := captureDiagnostic(t)
	runEngineTestWith(agentInfo{
		OrgId:   "org-1",
		DataDir: dataDir,
		Device: &agent.Device{
			RewstEngineHost: "engine.rewst.io",
			ProxyURL:        "http://proxy.corp:3128",
		},
	}, dialer, now)
	out := sections.String()
	for _, want := range []string{
		"Proxy: http://proxy.corp:3128 (from proxy_url)",
		"[FAIL] TLS connection to engine.rewst.io:443 (direct)",
		"[FAIL] TLS connection to engine.rewst.io:443 through the proxy",
		"[FAIL] Engine unreachable at https://engine.rewst.io/webhooks/custom/action/diagnostic " +
			"through http://proxy.corp:3128: dial tcp: connection refused",
		"[FAIL] Postback spool: 2 result(s) waiting to be posted back, the oldest for 1h30m0s (" + spool + ")",
		"Troubleshooting tips:",
		"outbound HTTPS to engine.rewst.io:443",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// A reachable engine with nothing spooled is the healthy picture.
func TestRunEngineTest_ReachableWithAnEmptySpool(t *testing.T) {
	clearProxyEnv(t)
	sections, _ := captureDiagnostic(t)
	runEngineTestWith(agentInfo{
		OrgId:   "org-1",
		DataDir: t.TempDir(),
		Device:  &agent.Device{RewstEngineHost: "engine.rewst.io"},
	}, &mockTLSDialer{result: true}, time.Now())
	out := sections.String()
	for _, want := range []string{
		"Testing HEAD https://engine.rewst.io/webhooks/custom/action/diagnostic (direct)... HTTP 404",
		"[PASS] Engine answers HTTP 404 at https://engine.rewst.io/webhooks/custom/action/diagnostic (direct)",
		"[PASS] Postback spool: empty (nothing has ever spooled)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Troubleshooting") {
		t.Errorf("tips printed for a reachable engine:\n%s", out)
	}
}

// An invalid proxy_url is reported and the check runs without it, as the
// service would.
func TestCheckEngine_InvalidProxyURLIsReportedAndIgnored(t *testing.T) {
	clearProxyEnv(t)
	r := checkEngine(
		agent.Device{RewstEngineHost: "engine.rewst.io", ProxyURL: "socks5://p:1080"},
		&mockTLSDialer{result: true},
	)
	if r.proxyErr == nil || r.proxy != nil || r.headErr != nil {
		t.Errorf("result %+v", r)
	}
}

func TestSpoolSummary(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	if waiting, s := spoolSummary(filepath.Join(t.TempDir(), "none"), now); waiting ||
		s != "empty (nothing has ever spooled)" {
		t.Errorf("missing dir: %v %q", waiting, s)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "junk"), []byte("not an entry"), 0o644); err != nil {
		t.Fatal(err)
	}
	if waiting, s := spoolSummary(dir, now); waiting || s != "empty" {
		t.Errorf("no entries: %v %q", waiting, s)
	}
	entry, _ := json.Marshal(spoolEntry{PostId: "p", CreatedAt: now.Add(-42 * time.Second)})
	if err := os.WriteFile(filepath.Join(dir, "p.json"), entry, 0o644); err != nil {
		t.Fatal(err)
	}
	waiting, s := spoolSummary(dir, now)
	if !waiting || s != "1 result(s) waiting to be posted back, the oldest for 42s ("+dir+")" {
		t.Errorf("one entry: %v %q", waiting, s)
	}
}

// headRequest returns whatever the server answers, a redirect included,
// without following it, and a transport failure as an error; through a
// proxy the request goes to the proxy.
func TestHeadRequest(t *testing.T) {
	var method string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	status, err := headRequest(nil, server.URL+"/webhooks/custom/action/diagnostic", nil)
	if err != nil || status != 405 || method != http.MethodHead {
		t.Errorf("direct: %d %v (method %q)", status, err, method)
	}
	if status, err := headRequest(nil, server.URL+"/redirect", nil); err != nil || status != 302 {
		t.Errorf("redirect: %d %v", status, err)
	}

	proxyHits := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	if status, err := headRequest(proxyURL, server.URL+"/x", nil); err != nil || status != 407 ||
		proxyHits != 1 {
		t.Errorf("via proxy: %d %v (proxy hits %d)", status, err, proxyHits)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if _, err := headRequest(nil, closed.URL, nil); err == nil {
		t.Error("a closed server did not fail the HEAD")
	}
}

// clearProxyEnv removes every proxy variable for the test, so a developer's or
// runner's own proxy settings cannot change what the diagnostic resolves.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	} {
		t.Setenv(name, "")
	}
}

func TestTestTLSConnection_InvalidHost(t *testing.T) {
	if testTLSConnection("127.0.0.1", "19999", nil) {
		t.Error("expected false for unreachable host, got true")
	}
}

// ── runTempDirTest ────────────────────────────────────────────────────────────

func TestRunTempDirTest_MissingDataDir(t *testing.T) {
	target := agentInfo{
		OrgId:   "diag-test-" + t.Name(),
		DataDir: filepath.Join(t.TempDir(), "missing"),
	}
	runTempDirTest(target)
	_ = os.RemoveAll(agent.GetScriptsDirectory(target.OrgId))
}

// ── runLiveLogsWith ───────────────────────────────────────────────────────────

func TestRunLiveLogs_OpenError(t *testing.T) {
	opener := &mockLogFileOpener{err: errors.New("file not found")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled — tail loop exits immediately
	runLiveLogsWith(ctx, agentInfo{OrgId: "org-1", LogFile: "/missing.log"}, opener)
}

func TestRunLiveLogs_SmallFile(t *testing.T) {
	content := "line1\nline2\nline3\n"
	opener := &mockLogFileOpener{content: content}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runLiveLogsWith(ctx, agentInfo{OrgId: "org-1", LogFile: "fake.log"}, opener)
}

// ── logRotated ───────────────────────────────────────────────────────────────

func TestLogRotated_SameFileIsFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// Growing the file at the path does not change its identity.
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if logRotated(f, path) {
		t.Error("logRotated = true for the same, merely larger, file")
	}
}

func TestLogRotated_RenamedAndRecreatedIsTrue(t *testing.T) {
	// Opened through the real opener, not os.Open: on Windows that is what
	// requests FILE_SHARE_DELETE, and this test is the proof that the agent can
	// rename the log underneath a running viewer there. It is not skipped.
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := (&osLogFileOpener{}).Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// What RotatingFile does: rename the active file aside, start a new one.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	// Make the new file larger than the old one to prove the check is
	// identity-based, not size-based.
	if err := os.WriteFile(path, []byte("new file, bigger than before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !logRotated(f, path) {
		t.Error("logRotated = false after the file was renamed and recreated")
	}
}

func TestLogRotated_MissingPathIsFalse(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	if err := os.WriteFile(path, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// The branch under test is "stat of the path fails -> false", which is what
	// the viewer hits in the mid-rotation window (renamed, not yet recreated):
	// it must keep its current handle rather than reopen nothing. A path that
	// never existed exercises that same branch on every platform; deleting the
	// open file would only work on Unix, since Windows refuses to remove a file
	// another handle has open.
	if logRotated(f, filepath.Join(dir, "not-yet-recreated.log")) {
		t.Error("logRotated = true while the path is absent")
	}
}

func TestLogRotated_NonFileReaderIsFalse(t *testing.T) {
	rc := io.NopCloser(strings.NewReader("in-memory"))
	if logRotated(rc, filepath.Join(t.TempDir(), "whatever.log")) {
		t.Error("logRotated = true for a reader that is not an *os.File")
	}
}

// ── followRotatedLog / runLiveLogsWith across a rotation ─────────────────────

// syncBuffer is a goroutine-safe io.Writer the viewer tests capture output into.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func appendToFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// rotateLog does what utils.RotatingFile does: rename the active file aside and
// start a fresh one at the same path with new content.
func rotateLog(t *testing.T, path, newContent string) {
	t.Helper()
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatalf("rename while the viewer holds the file open: %v", err)
	}
	if err := os.WriteFile(path, []byte(newContent), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitForOutput(t *testing.T, out *syncBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond) // sleep-ok: poll interval
	}
	t.Fatalf("viewer never printed %q; output so far:\n%s", substr, out.String())
}

// The deterministic pin for the drain: a line written to the old file after the
// viewer's last read and before the rotation must be printed, not skipped.
func TestFollowRotatedLog_DrainsOldFileBeforeSwitching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opener := &osLogFileOpener{}
	rc, err := opener.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()

	// The viewer has read to EOF...
	if _, err := io.ReadAll(rc); err != nil {
		t.Fatal(err)
	}
	// ...then the agent writes one more line to the old file and rotates.
	appendToFile(t, path, "late\n")
	rotateLog(t, path, "new\n")

	var out syncBuffer
	next, ok := followRotatedLog(rc, path, opener, &out)
	if !ok {
		t.Fatal("followRotatedLog did not switch to the new file")
	}
	defer func() { _ = next.Close() }()

	if !strings.Contains(out.String(), "late") {
		t.Errorf(
			"line written to the old file before the rotation was skipped; out = %q",
			out.String(),
		)
	}
	if strings.Count(out.String(), "log rotated") != 1 {
		t.Errorf(
			"rotation marker printed %d times, want 1",
			strings.Count(out.String(), "log rotated"),
		)
	}
	got, err := io.ReadAll(next)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new\n" {
		t.Errorf("new handle is not on the new file; read %q", got)
	}
}

func TestFollowRotatedLog_KeepsOldHandleWhenNewFileNotYetOpenable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.log")
	if err := os.WriteFile(path, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opener := &osLogFileOpener{}
	rc, err := opener.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()

	// Mid-rotation: renamed, not yet recreated. Nothing to open at the path.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatalf("rename while the viewer holds the file open: %v", err)
	}

	var out syncBuffer
	next, ok := followRotatedLog(rc, path, opener, &out)
	if ok {
		t.Fatal("followRotatedLog reported a switch with nothing at the path")
	}
	if next != rc {
		t.Error("the old handle was not kept for the retry")
	}
	if strings.Contains(out.String(), "log rotated") {
		t.Error("rotation marker printed although no switch happened")
	}
	// The kept handle is still usable (not closed).
	if _, err := rc.Read(make([]byte, 1)); err != nil && err != io.EOF {
		t.Errorf("old handle unusable after a failed switch: %v", err)
	}
}

// End to end: a real viewer tailing a real file that is rotated underneath it
// prints every line exactly once and follows the new file. Runs on Windows too,
// which is what proves the FILE_SHARE_DELETE opener lets the rename succeed.
func TestRunLiveLogs_FollowsRotationPrintingEveryLineOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.log")
	if err := os.WriteFile(path, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out syncBuffer
	prev := liveLogOutput
	liveLogOutput = &out
	t.Cleanup(func() { liveLogOutput = prev })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runLiveLogsWith(ctx, agentInfo{OrgId: "org-1", LogFile: path}, &osLogFileOpener{})
	}()

	waitForOutput(t, &out, "one")
	appendToFile(t, path, "two\n") // lands in the old file after the viewer's EOF
	rotateLog(t, path, "three\n")  // the agent rotates and starts a new file
	waitForOutput(t, &out, "three")
	appendToFile(t, path, "four\n") // keeps following the new file
	waitForOutput(t, &out, "four")

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("viewer did not stop after cancel")
	}

	got := out.String()
	for _, line := range []string{"one", "two", "three", "four"} {
		if n := strings.Count(got, line); n != 1 {
			t.Errorf("line %q printed %d times, want exactly once; output:\n%s", line, n, got)
		}
	}
	if n := strings.Count(got, "log rotated"); n != 1 {
		t.Errorf("rotation marker printed %d times, want 1; output:\n%s", n, got)
	}
}

// ── selectAgent ──────────────────────────────────────────────────────────────

func TestSelectAgent_ValidChoice(t *testing.T) {
	agents := []agentInfo{{OrgId: "org-a", IsRunning: true}, {OrgId: "org-b"}}
	result, ok := selectAgent(bufio.NewReader(strings.NewReader("2\n")), agents)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if result.OrgId != "org-b" {
		t.Errorf("expected 'org-b', got %q", result.OrgId)
	}
}

func TestSelectAgent_InvalidThenValid(t *testing.T) {
	agents := []agentInfo{{OrgId: "org-a"}, {OrgId: "org-b"}}
	result, ok := selectAgent(bufio.NewReader(strings.NewReader("abc\n1\n")), agents)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if result.OrgId != "org-a" {
		t.Errorf("expected 'org-a', got %q", result.OrgId)
	}
}

func TestSelectAgent_OutOfRangeThenValid(t *testing.T) {
	agents := []agentInfo{{OrgId: "org-a"}}
	result, ok := selectAgent(bufio.NewReader(strings.NewReader("99\n1\n")), agents)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if result.OrgId != "org-a" {
		t.Errorf("expected 'org-a', got %q", result.OrgId)
	}
}

func TestSelectAgent_ExitChoice(t *testing.T) {
	agents := []agentInfo{{OrgId: "org-a"}, {OrgId: "org-b"}}
	_, ok := selectAgent(bufio.NewReader(strings.NewReader("0\n")), agents)
	if ok {
		t.Error("expected ok=false when user selects exit")
	}
}

// ── runCommandTest ────────────────────────────────────────────────────────────

func TestRunCommandTest_Success(t *testing.T) {
	runCommandTest()
}

// ── runDiagnosticWith (menu dispatch) ─────────────────────────────────────────

func newDiagnosticParams(orgId string) *diagnosticContext {
	return &diagnosticContext{
		OrgId:          orgId,
		ServiceManager: &mockServiceManager{openService: &mockService{isActive: true}},
	}
}

// runDiag is a helper that uses runDiagnosticFull with an empty temp root so
// tests are fully isolated from any real installed agents on the machine.
// It uses a short-lived context (2s) so live-log tail loops exit promptly.
func runDiag(
	t *testing.T,
	params *diagnosticContext,
	input string,
	dialer tlsDialer,
	opener logFileOpener,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	runDiagnosticFull(ctx, params, strings.NewReader(input), dialer, opener, t.TempDir(), nil)
}

func TestRunDiagnosticWith_ExitImmediately(t *testing.T) {
	// No installed agents, no org-id → prints "no agents" and returns without reading input
	runDiag(t,
		&diagnosticContext{ServiceManager: &mockServiceManager{}},
		"",
		&mockTLSDialer{},
		&mockLogFileOpener{},
	)
}

func TestRunDiagnosticWith_MenuExit(t *testing.T) {
	runDiag(t, newDiagnosticParams("org-1"), "0\n", &mockTLSDialer{}, &mockLogFileOpener{})
}

// Input that ends without an exit choice exits rather than looping on the menu
// forever (sc-131253): a piped "8" with no trailing "0", and nothing at all.
func TestRunDiagnosticWith_EndOfInputExits(t *testing.T) {
	for _, input := range []string{"8\n", "8", ""} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			runDiag(t, newDiagnosticParams("org-1"), input, &mockTLSDialer{}, &mockLogFileOpener{})
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("input %q: the menu did not exit at end of input", input)
		}
	}
}

// With several agents, end of input backs out of the menu and then exits the
// agent selection too.
func TestRunDiagnosticFull_EndOfInputExitsWithSeveralAgents(t *testing.T) {
	root := t.TempDir()
	for _, orgId := range []string{
		"43fb08b0-92cf-462a-924d-0b6be7a43a48",
		"53f5b9c3-a168-4fa4-b155-e2dca1d1d40a",
	} {
		orgDir := filepath.Join(root, orgId)
		_ = os.MkdirAll(orgDir, 0o755)
		data, _ := json.Marshal(agent.Device{DeviceId: orgId, RewstOrgId: orgId})
		_ = os.WriteFile(filepath.Join(orgDir, "config.json"), data, 0o644)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		runDiagnosticFull(
			ctx,
			&diagnosticContext{
				ServiceManager: &mockServiceManager{openService: &mockService{isActive: true}},
			},
			strings.NewReader("1\n8\n"),
			&mockTLSDialer{},
			&mockLogFileOpener{},
			root,
			nil,
		)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the diagnostic did not exit at end of input with several agents")
	}
}

func TestRunDiagnosticWith_MenuQuit(t *testing.T) {
	runDiag(t, newDiagnosticParams("org-1"), "q\n", &mockTLSDialer{}, &mockLogFileOpener{})
}

func TestRunDiagnosticWith_Option1_ScanAgents(t *testing.T) {
	runDiag(t, newDiagnosticParams("org-1"), "1\n0\n", &mockTLSDialer{}, &mockLogFileOpener{})
}

func TestRunDiagnosticWith_Option2_CommandTest(t *testing.T) {
	runDiag(t, newDiagnosticParams("org-1"), "2\n0\n", &mockTLSDialer{}, &mockLogFileOpener{})
}

func TestRunDiagnosticWith_Option3_Connectivity(t *testing.T) {
	runDiag(
		t,
		newDiagnosticParams("org-1"),
		"3\n0\n",
		&mockTLSDialer{result: true},
		&mockLogFileOpener{},
	)
}

func TestRunDiagnosticWith_Option4_TempDir(t *testing.T) {
	params := newDiagnosticParams("org-diag-opt4")
	runDiag(t, params, "4\n0\n", &mockTLSDialer{}, &mockLogFileOpener{})
	_ = os.RemoveAll(agent.GetScriptsDirectory(params.OrgId))
}

func TestRunDiagnosticWith_Option5_LiveLogs(t *testing.T) {
	runDiag(
		t,
		newDiagnosticParams("org-1"),
		"5\n0\n",
		&mockTLSDialer{},
		&mockLogFileOpener{content: "log line\n"},
	)
}

func TestRunDiagnosticWith_Option6_AllChecks(t *testing.T) {
	params := newDiagnosticParams("org-diag-opt6")
	params.Sys = &mockSystemInfoProvider{hostname: "host", hostPlatform: "linux"}
	params.Domain = &mockDomainInfoProvider{}
	runDiag(t, params, "6\n0\n", &mockTLSDialer{result: true}, &mockLogFileOpener{content: "log\n"})
	_ = os.RemoveAll(agent.GetScriptsDirectory(params.OrgId))
}

func TestRunDiagnosticWith_InvalidOption(t *testing.T) {
	runDiag(t, newDiagnosticParams("org-1"), "99\n0\n", &mockTLSDialer{}, &mockLogFileOpener{})
}

func TestRunDiagnosticWith_AgentSelectionFromScan(t *testing.T) {
	// Two agents in the temp root → selectAgent is called; "1" picks first,
	// "0" goes Back to selection, then "0" exits the selection.
	root := t.TempDir()
	for _, orgId := range []string{
		"43fb08b0-92cf-462a-924d-0b6be7a43a48",
		"53f5b9c3-a168-4fa4-b155-e2dca1d1d40a",
	} {
		orgDir := filepath.Join(root, orgId)
		_ = os.MkdirAll(orgDir, 0o755)
		data, _ := json.Marshal(agent.Device{DeviceId: orgId, RewstOrgId: orgId})
		_ = os.WriteFile(filepath.Join(orgDir, "config.json"), data, 0o644)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	runDiagnosticFull(
		ctx,
		&diagnosticContext{
			ServiceManager: &mockServiceManager{openService: &mockService{isActive: true}},
		},
		strings.NewReader("1\n0\n0\n"),
		&mockTLSDialer{},
		&mockLogFileOpener{},
		root,
		nil,
	)
}

// installAgentUnder writes an installed agent's files for orgId under root:
// its config.json, a fleet-health file and a log, and returns its directory.
func installAgentUnder(t *testing.T, root, orgId string) string {
	t.Helper()
	orgDir := filepath.Join(root, orgId)
	if err := os.MkdirAll(orgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(agent.Device{DeviceId: orgId, RewstOrgId: orgId})
	health, _ := json.Marshal(mqtt.ReportedProperties{
		Health: &mqtt.Health{ReportedAt: "2026-11-13T09:00:00Z", UptimeSeconds: 42},
	})
	for name, data := range map[string][]byte{
		"config.json":     config,
		healthFileName:    health,
		"rewst_agent.log": []byte("the scanned agent's log line\n"),
	} {
		if err := os.WriteFile(filepath.Join(orgDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return orgDir
}

// captureDiagnostic sends the diagnostic's sections and the live log viewer
// to buffers for the test's lifetime.
func captureDiagnostic(t *testing.T) (sections, liveLog *strings.Builder) {
	t.Helper()
	sections, liveLog = &strings.Builder{}, &strings.Builder{}
	prevOut, prevLog := diagOut, liveLogOutput
	diagOut, liveLogOutput = sections, liveLog
	t.Cleanup(func() { diagOut, liveLogOutput = prevOut, prevLog })
	return sections, liveLog
}

// The directory check, the live log viewer and Fleet Health read the agent
// the menu scanned, from the directory it was found in: before sc-133000
// they resolved agent.GetDataDirectory(orgId), which can be a different
// directory (on Windows a relative path when PROGRAMDATA is unset), so the
// menu listed an agent and then reported "No fleet-health report yet" for
// it.
func TestRunDiagnosticFull_ChecksReadTheAgentTheMenuScanned(t *testing.T) {
	const orgId = "43fb08b0-92cf-462a-924d-0b6be7a43a48"
	root := t.TempDir()
	orgDir := installAgentUnder(t, root, orgId)
	scripts := t.TempDir()
	agent.SetScriptsDirectoryOverrideForTesting(func(string) string { return scripts })
	t.Cleanup(func() { agent.SetScriptsDirectoryOverrideForTesting(nil) })
	sections, liveLog := captureDiagnostic(t)

	// A context that is already done: the live log viewer prints what the
	// file holds and returns instead of tailing it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runDiagnosticFull(
		ctx,
		&diagnosticContext{
			ServiceManager: &mockServiceManager{openService: &mockService{isActive: true}},
		},
		strings.NewReader("4\n5\n8\n0\n"),
		&mockTLSDialer{},
		&osLogFileOpener{},
		root,
		nil,
	)

	out := sections.String()
	for _, want := range []string{
		"Data directory: " + orgDir + "\n",
		"Data directory exists",
		"Log file: " + filepath.Join(orgDir, "rewst_agent.log") + "\n",
		"Reported at 2026-11-13T09:00:00Z, up 42s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the diagnostic did not print %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "No fleet-health report yet") {
		t.Errorf("Fleet Health did not read the scanned agent's health file:\n%s", out)
	}
	if !strings.Contains(liveLog.String(), "the scanned agent's log line") {
		t.Errorf("the live log viewer did not read the scanned agent's log:\n%s", liveLog.String())
	}
}

// An org named with --org-id that the scan did not find is still resolved
// under the scanned root, so the checks say which directory is missing
// rather than probing a different one.
func TestRunDiagnosticFull_OrgIdNotFoundResolvesUnderTheRoot(t *testing.T) {
	const orgId = "53f5b9c3-a168-4fa4-b155-e2dca1d1d40a"
	root := t.TempDir()
	scripts := t.TempDir()
	agent.SetScriptsDirectoryOverrideForTesting(func(string) string { return scripts })
	t.Cleanup(func() { agent.SetScriptsDirectoryOverrideForTesting(nil) })
	sections, _ := captureDiagnostic(t)

	runDiagnosticFull(
		context.Background(),
		newDiagnosticParams(orgId),
		strings.NewReader("4\n8\n0\n"),
		&mockTLSDialer{},
		&mockLogFileOpener{},
		root,
		nil,
	)

	out := sections.String()
	for _, want := range []string{
		"Data directory: " + filepath.Join(root, orgId) + "\n",
		"Data directory does not exist",
		"No fleet-health report yet",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the diagnostic did not print %q:\n%s", want, out)
		}
	}
}

// ── runAllChecksWith ──────────────────────────────────────────────────────────

func TestRunAllChecksWith(t *testing.T) {
	params := &diagnosticContext{
		ServiceManager: &mockServiceManager{openService: &mockService{isActive: false}},
		Sys:            &mockSystemInfoProvider{hostname: "host", hostPlatform: "linux"},
		Domain:         &mockDomainInfoProvider{},
	}
	target := agentInfo{
		OrgId:       "org-all",
		ServiceName: "svc-all",
		LogFile:     "fake.log",
		Device:      &agent.Device{AzureIotHubHost: "hub.example.com"},
	}
	runAllChecksWith(context.Background(), params, target, &mockTLSDialer{result: true})
	_ = os.RemoveAll(agent.GetScriptsDirectory(target.OrgId))
}

// ── runHostInfo ───────────────────────────────────────────────────────────────

func TestRunHostInfo_Success(t *testing.T) {
	mac := "aa:bb:cc:dd:ee:ff"
	adDomain := "example.local"
	entraDomain := "example.onmicrosoft.com"
	params := &diagnosticContext{
		Sys: &mockSystemInfoProvider{
			hostname:         "test-host",
			hostPlatform:     "linux",
			cpuModelName:     "Test CPU",
			totalMemoryBytes: 8 * 1024 * 1024 * 1024,
			macAddress:       &mac,
		},
		Domain: &mockDomainInfoProvider{
			adDomain:             &adDomain,
			isAdDomainController: true,
			isEntraConnectServer: false,
			entraDomain:          &entraDomain,
		},
	}
	runHostInfo(context.Background(), params, agentInfo{OrgId: "org-1"})
}

func TestRunHostInfo_NilDomainPointers(t *testing.T) {
	// Linux/macOS scenario: AD/Entra fields return nil → should display N/A
	params := &diagnosticContext{
		Sys: &mockSystemInfoProvider{
			hostname:         "linux-host",
			hostPlatform:     "linux",
			cpuModelName:     "Test CPU",
			totalMemoryBytes: 4 * 1024 * 1024 * 1024,
		},
		Domain: &mockDomainInfoProvider{},
	}
	runHostInfo(context.Background(), params, agentInfo{OrgId: "org-1"})
}

func TestRunHostInfo_DomainProviderErrors(t *testing.T) {
	// Domain provider errors should be logged (and swallowed) by NewHostInfo,
	// not aborting the diagnostic output.
	params := &diagnosticContext{
		Sys: &mockSystemInfoProvider{
			hostname:         "host",
			hostPlatform:     "windows",
			cpuModelName:     "CPU",
			totalMemoryBytes: 1024 * 1024 * 1024,
		},
		Domain: &mockDomainInfoProvider{
			adDomainErr:             errors.New("ad lookup failed"),
			isAdDomainControllerErr: errors.New("dc lookup failed"),
			isEntraConnectServerErr: errors.New("entra connect failed"),
			entraDomainErr:          errors.New("entra domain failed"),
		},
	}
	runHostInfo(context.Background(), params, agentInfo{OrgId: "org-1"})
}

func TestRunHostInfo_SystemProviderError(t *testing.T) {
	// A system info error (e.g. HostPlatform) should surface as a single
	// failure line rather than panicking.
	params := &diagnosticContext{
		Sys:    &mockSystemInfoProvider{hostPlatformErr: errors.New("platform error")},
		Domain: &mockDomainInfoProvider{},
	}
	runHostInfo(context.Background(), params, agentInfo{OrgId: "org-1"})
}

func TestRunHostInfo_NilProviders(t *testing.T) {
	runHostInfo(context.Background(), &diagnosticContext{}, agentInfo{OrgId: "org-1"})
}

func TestRunDiagnosticWith_Option7_HostInfo(t *testing.T) {
	params := newDiagnosticParams("org-1")
	params.Sys = &mockSystemInfoProvider{hostname: "host", hostPlatform: "linux"}
	params.Domain = &mockDomainInfoProvider{}
	runDiag(t, params, "7\n0\n", &mockTLSDialer{}, &mockLogFileOpener{})
}

// Fleet Health shows what the agent process cost at the last report
// (sc-132992): the descriptor count under its platform's name, and a plain
// line for a report written by an agent that did not sample it.
func TestPrintFleetHealth_ShowsTheProcessUsage(t *testing.T) {
	cases := []struct {
		name    string
		process *mqtt.ProcessHealth
		want    string
	}{
		{
			"unix",
			&mqtt.ProcessHealth{
				RSSBytes: 52428800, CPUSeconds: 3.5, Goroutines: 41, Threads: 12, OpenFiles: 17,
			},
			"process: rss_bytes=52428800 (50.0 MiB) cpu_seconds=3.50 goroutines=41 threads=12 " +
				"open_files=17",
		},
		{
			"windows",
			&mqtt.ProcessHealth{RSSBytes: 1 << 20, Goroutines: 9, Threads: 8, Handles: 230},
			"process: rss_bytes=1048576 (1.0 MiB) cpu_seconds=0.00 goroutines=9 threads=8 " +
				"handles=230",
		},
		{
			"older agent",
			nil,
			"process: not in this report (written by an agent that does not sample it)",
		},
	}
	for _, tc := range cases {
		sections, _ := captureDiagnostic(t)
		props := &mqtt.ReportedProperties{Health: &mqtt.Health{
			ReportedAt: "2026-11-19T12:00:00Z", Process: tc.process,
		}}
		printFleetHealth(props, nil, false, time.Now())
		if !strings.Contains(sections.String(), tc.want) {
			t.Errorf("%s: want %q in:\n%s", tc.name, tc.want, sections.String())
		}
	}
}

// Fleet Health shows the auto-updater's last finding (sc-132993).
func TestPrintUpdateHealth(t *testing.T) {
	cases := []struct {
		update *mqtt.UpdateHealth
		want   string
	}{
		{nil, "update: not checked yet, no update window"},
		{
			&mqtt.UpdateHealth{Window: "02:00-04:00"},
			`update: available=false window="02:00-04:00" (not checked yet)`,
		},
		{
			&mqtt.UpdateHealth{CheckedAt: "2026-11-20T10:00:00Z"},
			`update: available=false window="any time" checked_at=2026-11-20T10:00:00Z`,
		},
		{
			&mqtt.UpdateHealth{
				Available: true, Version: "v1.11.0", Window: "02:00-04:00",
				WindowOpensAt: "2026-11-21T02:00:00+08:00", CheckedAt: "2026-11-20T10:00:00Z",
			},
			`update: available=true version=v1.11.0 window="02:00-04:00" ` +
				"waiting until 2026-11-21T02:00:00+08:00 checked_at=2026-11-20T10:00:00Z",
		},
		{
			&mqtt.UpdateHealth{
				Available: true, Version: "v1.12.0", CheckedAt: "2026-11-30T10:00:00Z",
				Skipped: true,
			},
			`update: available=true version=v1.12.0 window="any time" ` +
				"checked_at=2026-11-30T10:00:00Z skipped (an update to it was rolled back)",
		},
	}
	for _, tc := range cases {
		sections, _ := captureDiagnostic(t)
		printUpdateHealth(tc.update)
		if !strings.Contains(sections.String(), tc.want) {
			t.Errorf("want %q in:\n%s", tc.want, sections.String())
		}
	}
}

// Fleet Health shows how the last auto-update ended (sc-132989).
func TestPrintLastUpdate(t *testing.T) {
	cases := []struct {
		last *mqtt.LastUpdateHealth
		want string
	}{
		{nil, "last update: none recorded"},
		{
			&mqtt.LastUpdateHealth{
				From: "v1.11.0", To: "v1.12.0", At: "2026-11-30T10:05:00Z", Outcome: "updated",
			},
			"last update: v1.11.0 -> v1.12.0 outcome=updated at=2026-11-30T10:05:00Z",
		},
		{
			&mqtt.LastUpdateHealth{
				From: "v1.11.0", To: "v1.12.0", At: "2026-11-30T10:05:00Z",
				Outcome: "rolled_back", Reason: "it did not subscribe within 5m0s",
			},
			"last update: v1.11.0 -> v1.12.0 outcome=rolled_back at=2026-11-30T10:05:00Z " +
				`reason="it did not subscribe within 5m0s"`,
		},
		{
			&mqtt.LastUpdateHealth{
				From: "v1.12.0", To: "v1.13.0", At: "2026-12-09T10:05:00Z",
				Outcome: "rolled_back", Reason: "it did not subscribe within 20s",
				Trigger: "manual",
			},
			"last update: v1.12.0 -> v1.13.0 outcome=rolled_back trigger=manual " +
				`at=2026-12-09T10:05:00Z reason="it did not subscribe within 20s"`,
		},
	}
	for _, tc := range cases {
		sections, _ := captureDiagnostic(t)
		printLastUpdate(tc.last)
		if !strings.Contains(sections.String(), tc.want) {
			t.Errorf("want %q in:\n%s", tc.want, sections.String())
		}
	}
	// The Fleet Health section prints it.
	sections, _ := captureDiagnostic(t)
	printFleetHealth(&mqtt.ReportedProperties{Health: &mqtt.Health{
		LastUpdate: &mqtt.LastUpdateHealth{From: "v1", To: "v2", Outcome: "rolled_back"},
	}}, nil, false, time.Now())
	if !strings.Contains(sections.String(), "last update: v1 -> v2 outcome=rolled_back") {
		t.Errorf("Fleet Health lacks the last update:\n%s", sections.String())
	}
}
