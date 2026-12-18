package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

// diagOut is where every diagnostic section prints: the console, or the
// console and a buffer while --diagnostic --bundle captures the sections into
// the archive (sc-129690).
var diagOut io.Writer = os.Stdout

// dprintf, dprintln and dprint write to diagOut. A console write that fails
// has nowhere better to be reported, so the result is discarded here, once.
func dprintf(format string, a ...any) { _, _ = fmt.Fprintf(diagOut, format, a...) }
func dprintln(a ...any)               { _, _ = fmt.Fprintln(diagOut, a...) }
func dprint(a ...any)                 { _, _ = fmt.Fprint(diagOut, a...) }

// tlsDialer abstracts TLS connectivity checks so tests can inject fakes.
//
// Dial, DialViaProxy and Head verify the server against roots, nil for the
// system trust store alone: the postback's, with postback_ca_pem in it, for
// the engine checks, and nil for IoT Hub's (sc-143993).
type tlsDialer interface {
	Dial(host, port string, roots *x509.CertPool) bool
	// DialViaProxy opens a TLS connection to host:port through an HTTP proxy
	// with CONNECT, the way the agent's WebSocket transport does (sc-129691).
	DialViaProxy(proxy *url.URL, host, port string, roots *x509.CertPool) bool
	// Head sends an HTTPS HEAD to rawURL, through proxy when it is not nil,
	// the way the postback client would, and returns the status the server
	// answered with. An error is a transport failure: any answer, a 4xx
	// included, proves the path is open (sc-132998).
	Head(proxy *url.URL, rawURL string, roots *x509.CertPool) (int, error)
	// DialBroker opens the connection a generic MQTT broker's URL names, the
	// way the agent does (sc-139471), and says why it failed.
	DialBroker(broker *url.URL, cfg *tls.Config, proxy *url.URL) error
}

type defaultTLSDialer struct{}

func (d *defaultTLSDialer) Dial(host, port string, roots *x509.CertPool) bool {
	return testTLSConnection(host, port, roots)
}

func (d *defaultTLSDialer) DialViaProxy(
	proxy *url.URL,
	host, port string,
	roots *x509.CertPool,
) bool {
	return testTLSConnectionViaProxy(proxy, host, port, roots)
}

func (d *defaultTLSDialer) Head(
	proxy *url.URL,
	rawURL string,
	roots *x509.CertPool,
) (int, error) {
	return headRequest(proxy, rawURL, roots)
}

func (d *defaultTLSDialer) DialBroker(broker *url.URL, cfg *tls.Config, proxy *url.URL) error {
	return dialBroker(broker, cfg, proxy)
}

// logFileOpener abstracts os.Open so tests can inject an in-memory reader.
type logFileOpener interface {
	Open(name string) (io.ReadCloser, error)
}

// osLogFileOpener opens the real log file. Its Open lives in per-platform files:
// on Windows it must ask for FILE_SHARE_DELETE, which Go's os.Open does not, so
// that the agent can rename the log underneath a running viewer instead of the
// viewer's handle blocking every rotation for as long as it stays open.
type osLogFileOpener struct{}

// liveLogOutput is where the live log viewer writes the log's content and its
// own markers. A package variable rather than os.Stdout inline so a test can
// capture what the viewer printed and assert every line appears exactly once
// across a rotation.
var liveLogOutput io.Writer = os.Stdout

// diagnosticQueryTimeout bounds each query the diagnostic makes to the
// service manager - the installed-agent scan, the Windows SCM fallback scan,
// the Service Status check and the bundle's service.txt. Since sc-132999 they
// all go through the service package's Status and Describe, which bound
// their own shell-outs at the install paths' five minutes; that is longer
// than an interactive check or a bundle should wait, so the diagnostic passes
// this deadline in the context and a wedged SCM or a D-Bus stall fails one
// query instead of hanging the run (sc-129690).
const diagnosticQueryTimeout = 30 * time.Second

// queryService opens the agent's service and asks the service manager for its
// state, under diagnosticQueryTimeout. An error means the service is not
// registered or the manager did not answer.
func queryService(
	ctx context.Context,
	mgr service.ServiceManager,
	name string,
) (service.Status, error) {
	svc, err := mgr.Open(name)
	if err != nil {
		return service.Status{}, err
	}
	defer func() { _ = svc.Close() }()
	ctx, cancel := context.WithTimeout(ctx, diagnosticQueryTimeout)
	defer cancel()
	return svc.Status(ctx)
}

// serviceRunning is whether the service manager reports the agent's service
// running; a service it cannot find or answer for is not.
func serviceRunning(ctx context.Context, mgr service.ServiceManager, name string) bool {
	status, err := queryService(ctx, mgr, name)
	return err == nil && status.State == service.StateRunning
}

// describeService is the service manager's own account of the agent's
// service for the bundle's service.txt (sc-129690): what Describe renders, or
// why there is none.
func describeService(ctx context.Context, mgr service.ServiceManager, name string) string {
	svc, err := mgr.Open(name)
	if err != nil {
		return fmt.Sprintf("service %s is not registered: %v\n", name, err)
	}
	defer func() { _ = svc.Close() }()
	ctx, cancel := context.WithTimeout(ctx, diagnosticQueryTimeout)
	defer cancel()
	text, err := svc.Describe(ctx)
	if err != nil {
		return fmt.Sprintf("%s(error: %v)\n", text, err)
	}
	return text
}

// agentFallbackScan is how a platform finds installed agents when the data
// root lists none: the Windows SCM scan (fallbackScanAgents), nothing
// elsewhere.
type agentFallbackScan func(context.Context, string, service.ServiceManager) []agentInfo

type agentInfo struct {
	OrgId string
	// DataDir is the org's data directory under the root the agent was
	// scanned from, and ConfigFile and LogFile are inside it. Every check
	// that reads the agent's files (the directory check, the live log
	// viewer, Fleet Health, the bundle) resolves through these rather than
	// through agent.GetDataDirectory, so the agent the menu listed is the
	// one they read (sc-133000).
	DataDir     string
	ConfigFile  string
	LogFile     string
	ServiceName string
	IsRunning   bool
	Device      *agent.Device
}

// agentInfoIn describes the org's agent under root, whether or not it is
// installed there: the paths are where its files are if it is.
func agentInfoIn(root, orgId string) agentInfo {
	dataDir := filepath.Join(root, orgId)
	return agentInfo{
		OrgId:       orgId,
		DataDir:     dataDir,
		ConfigFile:  filepath.Join(dataDir, agent.ConfigFileName),
		LogFile:     filepath.Join(dataDir, agent.LogFileName),
		ServiceName: formatServiceName(orgId),
	}
}

// getAgentDataRoot is the directory the installed agents are scanned from:
// the same root the service and the installer derive each org's data
// directory from, so the scan cannot list an agent the checks then read from
// somewhere else (sc-133000).
func getAgentDataRoot() string {
	return agent.GetDataRoot()
}

func runDiagnostic(params *diagnosticContext) {
	env := diagnosticEnv{
		root:     getAgentDataRoot(),
		fallback: fallbackScanAgents,
		dialer:   &defaultTLSDialer{},
		stdout:   os.Stdout,
	}
	if params.JSON {
		code, err := runDiagnosticJSON(context.Background(), params, env)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Diagnostic report failed:", err)
		}
		os.Exit(code)
	}
	if params.Bundle {
		if params.BundlePath == bundleStdoutPath {
			// The zip owns stdout: every section and the closing line go
			// to stderr (sc-132995).
			diagOut = os.Stderr
		}
		written, err := runDiagnosticBundle(context.Background(), params, env)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Diagnostic bundle failed:", err)
			os.Exit(1)
		}
		dprintln()
		dprintf("Diagnostic bundle written: %s\n", written)
		return
	}
	runDiagnosticFull(
		context.Background(),
		params,
		os.Stdin,
		&defaultTLSDialer{},
		&osLogFileOpener{},
		getAgentDataRoot(),
		fallbackScanAgents,
	)
}

func runDiagnosticFull(
	ctx context.Context,
	params *diagnosticContext,
	input io.Reader,
	dialer tlsDialer,
	opener logFileOpener,
	agentRoot string,
	fallback agentFallbackScan,
) {
	reader := bufio.NewReader(input)

	printHeader()

	// Scan for installed agents; fall back to platform-specific discovery
	// (e.g. Windows SCM) if the data-directory scan returns nothing.
	agents := scanAgentsFrom(ctx, agentRoot, params.ServiceManager)
	if len(agents) == 0 && fallback != nil {
		agents = fallback(ctx, agentRoot, params.ServiceManager)
	}

	if len(agents) == 0 && params.OrgId == "" {
		dprintln("\n  No installed agents found.")
		dprintln("  Use --org-id <ORG_ID> --diagnostic to diagnose a specific organization.")
		return
	}

	// If org-id was provided, filter or create a single-agent list
	if params.OrgId != "" {
		found := false
		for _, a := range agents {
			if a.OrgId == params.OrgId {
				found = true
				break
			}
		}
		if !found {
			agents = append(agents, agentInfoIn(agentRoot, params.OrgId))
		}
	}

	hasMultiple := len(agents) > 1

selectLoop:
	for {
		// Select agent to diagnose
		var target agentInfo
		if !hasMultiple {
			target = agents[0]
		} else {
			selected, ok := selectAgent(reader, agents)
			if !ok {
				dprintln("\n  Exiting diagnostic mode.")
				return
			}
			target = selected
		}

		for {
			printMenu(target, hasMultiple)
			choice := prompt(reader, "  Select an option: ")

			switch strings.TrimSpace(choice) {
			case "1":
				runCheckServiceStatus(ctx, params, target)
			case "2":
				runCommandTest()
			case "3":
				now := time.Now()
				runConnectivityTestWith(target, dialer, now)
				runEngineTestWith(target, dialer, now)
			case "4":
				runTempDirTest(target)
			case "5":
				runLiveLogsWith(ctx, target, opener)
			case "6":
				runAllChecksWith(ctx, params, target, dialer)
			case "7":
				runHostInfo(ctx, params, target)
			case "8":
				runFleetHealth(target, time.Now())
			case "0", "q", "quit", "exit":
				if hasMultiple {
					continue selectLoop
				}
				dprintln("\n  Exiting diagnostic mode.")
				return
			default:
				dprintln("\n  Invalid option. Please try again.")
			}
		}
	}
}

func printHeader() {
	dprintln()
	dprintln("  ╔══════════════════════════════════════════════════╗")
	dprintln("  ║         Agent Smith Diagnostic Mode              ║")
	dprintf("  ║         Version: %-31s ║\n", version.Version)
	dprintf("  ║         Platform: %-30s ║\n", runtime.GOOS+"/"+runtime.GOARCH)
	dprintln("  ╚══════════════════════════════════════════════════╝")
}

func printMenu(target agentInfo, hasMultiple bool) {
	lastOption := "  │  [0] Exit                                        │"
	if hasMultiple {
		lastOption = "  │  [0] Back                                        │"
	}
	dprintln()
	dprintln("  ┌──────────────────────────────────────────────────┐")
	dprintln("  │  Diagnostic Options                              │")
	dprintln("  ├──────────────────────────────────────────────────┤")
	dprintln("  │  [1] Check service status                        │")
	dprintln("  │  [2] Test command execution                      │")
	dprintln("  │  [3] Test hub and engine connectivity            │")
	dprintln("  │  [4] Test temp directory write access            │")
	dprintln("  │  [5] View live log data                          │")
	dprintln("  │  [6] Run all checks                              │")
	dprintln("  │  [7] Show host information                       │")
	dprintln("  │  [8] Show fleet health (as reported to the twin) │")
	dprintln(lastOption)
	dprintln("  └──────────────────────────────────────────────────┘")
	dprintf("  Current agent: %s\n", target.OrgId)
}

// prompt reads one choice. When the input has ended (choices piped in have run
// out, or the terminal closed) it answers "0", which exits at every level of
// the menu, rather than returning an empty string forever: an empty choice is
// "Invalid option", and the menu would print itself in a loop until killed
// (sc-131253: the e2e suite pipes the menu choices in).
func prompt(reader *bufio.Reader, message string) string {
	dprint(message)
	input, err := reader.ReadString('\n')
	if err != nil && strings.TrimSpace(input) == "" {
		dprintln()
		return "0"
	}
	return strings.TrimSpace(input)
}

func selectAgent(reader *bufio.Reader, agents []agentInfo) (agentInfo, bool) {
	dprintln("\n  Multiple agents found. Select one to diagnose:")
	dprintln()
	for i, a := range agents {
		dprintf("  [%d] %s\n", i+1, a.OrgId)
	}
	dprintf("  [0] Exit\n")
	dprintln()

	for {
		choice := prompt(reader, "  Select agent number: ")
		if strings.TrimSpace(choice) == "0" {
			return agentInfo{}, false
		}
		var idx int
		if _, err := fmt.Sscanf(choice, "%d", &idx); err == nil && idx >= 1 && idx <= len(agents) {
			return agents[idx-1], true
		}
		dprintln("  Invalid selection. Please try again.")
	}
}

var uuidRE = regexp.MustCompile(
	`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`,
)

func isValidOrgId(s string) bool {
	return uuidRE.MatchString(s)
}

// scanAgentsFrom lists the agents installed under root: every directory
// named by an org id that holds a config.json, with whether the service
// manager reports its service running (sc-132999: the same answer the
// Service Status check gives, from the same query).
func scanAgentsFrom(ctx context.Context, root string, mgr service.ServiceManager) []agentInfo {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}

	var agents []agentInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		orgId := entry.Name()
		if !isValidOrgId(orgId) {
			continue
		}

		info := agentInfoIn(root, orgId)

		// Verify this is an agent directory by checking for config.json
		if _, err := os.Stat(info.ConfigFile); err != nil {
			continue
		}

		// Try to load config
		configBytes, err := os.ReadFile(info.ConfigFile)
		if err == nil {
			var device agent.Device
			if json.Unmarshal(configBytes, &device) == nil {
				info.Device = &device
			}
		}

		info.IsRunning = serviceRunning(ctx, mgr, info.ServiceName)

		agents = append(agents, info)
	}

	return agents
}

// ── Check 1: Service status for the selected agent ──

func runCheckServiceStatus(ctx context.Context, params *diagnosticContext, target agentInfo) {
	printSection("Service Status")

	status, err := queryService(ctx, params.ServiceManager, target.ServiceName)
	if err != nil {
		report(checkResult{
			Name:   checkServiceStatus,
			Detail: fmt.Sprintf("Service not found (%s): %v", target.ServiceName, err),
			Fields: map[string]any{"service": target.ServiceName},
		})
		return
	}

	state := strings.ToUpper(status.State.String())
	if status.Raw != "" && !strings.EqualFold(status.Raw, status.State.String()) {
		// The manager's own words when they say more than the
		// classification: systemd's "active (running)", the SCM's
		// "StopPending".
		state += ": " + status.Raw
	}
	report(checkResult{
		Name:   checkServiceStatus,
		OK:     status.State == service.StateRunning,
		Detail: fmt.Sprintf("%s - %s (%s)", target.OrgId, state, target.ServiceName),
		Fields: map[string]any{
			"service": target.ServiceName,
			"state":   status.State.String(),
			"raw":     status.Raw,
		},
	})
}

// ── Check 2: Command execution test ──

func runCommandTest() {
	printSection("Command Execution Test")

	shell, args := getTestCommand()
	dprintf("    Shell: %s\n", shell)
	dprintf("    Command: %s %s\n", shell, strings.Join(args, " "))

	start := time.Now()
	cmd := exec.Command(shell, args...) // #nosec G204 - diagnostic tool uses known shell commands
	output, err := cmd.CombinedOutput()
	elapsed := time.Since(start)

	fields := map[string]any{
		"shell":      shell,
		"elapsed_ms": elapsed.Milliseconds(),
		"output":     strings.TrimSpace(string(output)),
	}
	if err != nil {
		report(checkResult{
			Name:   checkCommandExecution,
			Detail: fmt.Sprintf("Command execution failed: %v", err),
			Fields: fields,
		})
		if len(output) > 0 {
			dprintf("    Output: %s\n", strings.TrimSpace(string(output)))
		}
		return
	}

	report(checkResult{
		Name:   checkCommandExecution,
		OK:     true,
		Detail: fmt.Sprintf("Command executed successfully (%s)", elapsed),
		Fields: fields,
	})
	dprintf("    Output: %s\n", strings.TrimSpace(string(output)))
}

// ── Check 3: MQTT/WebSocket connectivity ──

func runConnectivityTestWith(target agentInfo, dialer tlsDialer, now time.Time) {
	printSection("MQTT/WebSocket Connectivity")

	if target.Device == nil {
		printResult(checkHubConfigured, false, "No config loaded - cannot determine MQTT host")
		dprintln("    Ensure the agent has been configured and config.json exists.")
		return
	}

	if target.Device.GenericBroker() {
		runBrokerConnectivity(*target.Device, dialer, now)
		return
	}

	host := target.Device.AzureIotHubHost
	if host == "" {
		printResult(checkHubConfigured, false, "Azure IoT Hub host not configured")
		return
	}

	dprintf("    Host: %s\n", host)
	r := checkConnectivity(*target.Device, dialer)
	dprintf("    Proxy: %s\n", r.proxyLine())
	if r.proxyErr != nil {
		printResult(
			checkHubProxyURL,
			false,
			fmt.Sprintf("proxy_url is invalid and is ignored: %v", r.proxyErr),
		)
	}
	// Each path is evidence for the transport verdict below, which is what
	// decides whether the agent reaches the hub: a path the agent does not
	// need failing (8883 behind a proxy-only egress) is advisory.
	report(checkResult{
		Name:     checkHubDirect8883,
		OK:       r.direct8883,
		Advisory: true,
		Detail:   fmt.Sprintf("MQTT TLS connection to %s:8883 (direct)", host),
		Fields:   map[string]any{"host": host},
	})
	report(checkResult{
		Name:     checkHubDirect443,
		OK:       r.direct443,
		Advisory: true,
		Detail:   fmt.Sprintf("WebSocket connection to %s:443 (direct)", host),
		Fields:   map[string]any{"host": host},
	})
	if r.proxy != nil {
		report(checkResult{
			Name:     checkHubProxy443,
			OK:       r.proxied443,
			Advisory: true,
			Detail:   fmt.Sprintf("WebSocket connection to %s:443 through the proxy", host),
			Fields: map[string]any{
				"host":         host,
				"proxy":        utils.DescribeProxy(r.proxy),
				"proxy_source": r.proxySource,
			},
		})
	}
	if r.chosen == "" {
		printResult(checkHubTransport, false, "No transport reaches the hub")
		dprintln()
		dprintln("    Troubleshooting tips:")
		dprintln("    - Check firewall rules for outbound ports 8883 and 443")
		dprintln("    - Verify DNS resolution for", host)
		dprintln("    - Set proxy_url (--proxy-url on --update) if egress needs a proxy")
		return
	}
	report(checkResult{
		Name:   checkHubTransport,
		OK:     true,
		Detail: "The agent connects with " + r.chosen,
		Fields: map[string]any{"transport": r.chosen},
	})
}

// connectivityResult is what the connectivity check found: the proxy in
// effect and where it came from, each path's outcome, and the transport the
// agent would use - the first that works in the order the agent tries them.
type connectivityResult struct {
	proxy       *url.URL
	proxySource string
	proxyErr    error
	direct8883  bool
	direct443   bool
	proxied443  bool
	chosen      string
}

func (r connectivityResult) proxyLine() string {
	if r.proxy == nil {
		return "none"
	}
	return fmt.Sprintf("%s (from %s)", utils.DescribeProxy(r.proxy), r.proxySource)
}

// checkConnectivity tests direct 8883, direct 443 and, when a proxy applies,
// 443 through it (sc-129691), with the agent's own tunnel. The environment
// proxy is the one of the shell running --diagnostic, which may differ from
// the service's.
func checkConnectivity(device agent.Device, dialer tlsDialer) connectivityResult {
	var r connectivityResult
	host := device.AzureIotHubHost
	explicit := strings.TrimSpace(device.ProxyURL)
	proxy, err := utils.ResolveProxy(explicit)
	if err != nil {
		r.proxyErr = err
		explicit = ""
		proxy, _ = utils.ResolveProxy("")
	}
	wsBroker, _ := url.Parse(mqtt.WebSocketBrokerURL(host))
	r.proxy = mqtt.BrokerProxy(proxy, wsBroker)
	if r.proxy != nil {
		r.proxySource = "the environment of this shell"
		if explicit != "" {
			r.proxySource = "proxy_url"
		}
	}

	dprintf("    Testing MQTT (TLS port 8883, direct)... ")
	r.direct8883 = dialer.Dial(host, "8883", nil)
	dprintln(okOrFailed(r.direct8883))
	dprintf("    Testing WebSocket (port 443, direct)... ")
	r.direct443 = dialer.Dial(host, "443", nil)
	dprintln(okOrFailed(r.direct443))
	if r.proxy != nil {
		dprintf("    Testing WebSocket (port 443) through %s... ",
			utils.DescribeProxy(r.proxy),
		)
		r.proxied443 = dialer.DialViaProxy(r.proxy, host, "443", nil)
		dprintln(okOrFailed(r.proxied443))
	}

	// The transport the agent would use: the first broker, in the agent's own
	// order (mqtt.Brokers), whose path worked.
	for _, raw := range mqtt.Brokers(host, proxy) {
		broker, err := url.Parse(raw)
		if err != nil {
			continue
		}
		via := mqtt.BrokerProxy(proxy, broker)
		ok := r.direct8883
		if broker.Scheme == "wss" {
			ok = r.direct443
			if via != nil {
				ok = r.proxied443
			}
		}
		if !ok {
			continue
		}
		r.chosen = mqtt.Transport(broker)
		if via != nil {
			r.chosen += " through " + utils.DescribeProxy(via)
		}
		break
	}
	return r
}

func okOrFailed(ok bool) string {
	if ok {
		return "OK"
	}
	return "FAILED"
}

// ── Check 3b: Engine connectivity ──

// enginePingID is the post id the engine check sends a HEAD for: one no
// workflow issues, so the engine answers (a 4xx is expected) and records
// nothing. Its URL is the postback URL the agent would build for it - Rewst's
// /webhooks/custom/action/diagnostic on rewst_engine_host, or the
// postback_url template's (sc-139472).
const enginePingID = "diagnostic"

// runEngineTestWith checks the agent can reach rewst_engine_host, where every
// command result is posted back (sc-132998): a hub-only firewall rule lets the
// commands in and every result spool, the exact case a technician runs the
// diagnostic for, and the hub check alone passed it. The spool's size is
// printed beside the result so "unreachable" and "results piling up" appear
// together.
func runEngineTestWith(target agentInfo, dialer tlsDialer, now time.Time) {
	printSection("Engine Connectivity")

	if target.Device == nil {
		printResult(
			checkEngineConfigured,
			false,
			"No config loaded - cannot determine the engine host",
		)
		dprintln("    Ensure the agent has been configured and config.json exists.")
		return
	}
	// Results published to the broker (sc-143991) never reach the engine
	// host: the broker check covers their path, and the diagnostic never
	// publishes. A results topic the service would ignore is named, and the
	// HTTPS path it falls back to is checked as usual.
	if target.Device.MqttResultsTopic != "" {
		if err := target.Device.ValidateResultsTopic(); err != nil {
			report(checkResult{
				Name:     checkEngineResultsTopic,
				OK:       false,
				Advisory: true,
				Detail: fmt.Sprintf(
					"mqtt_results_topic is invalid and is ignored; results are posted over HTTPS: %v",
					err,
				),
			})
		} else {
			topic := target.Device.ResultsTopic()
			report(checkResult{
				Name:     checkEngineResultsTopic,
				OK:       true,
				Advisory: true,
				Detail:   "Results go to the broker topic " + topic,
				Fields:   map[string]any{"topic": topic},
			})
			reportSpool(target, now)
			return
		}
	}
	if strings.TrimSpace(target.Device.RewstEngineHost) == "" &&
		strings.TrimSpace(target.Device.PostbackURL) == "" {
		printResult(
			checkEngineConfigured,
			false,
			"Neither rewst_engine_host nor postback_url is configured",
		)
		return
	}
	if _, err := target.Device.ResultURL(enginePingID); err != nil {
		printResult(checkEngineConfigured, false, fmt.Sprintf(
			"The postback URL cannot be built (the service ignores it and posts to rewst_engine_host): %v",
			err,
		))
		return
	}

	r := checkEngine(*target.Device, dialer)
	dprintf("    Host: %s\n", r.hostPort)
	dprintf("    Proxy: %s\n", r.proxyLine())
	if r.proxyErr != nil {
		printResult(
			checkEngineProxyURL,
			false,
			fmt.Sprintf("proxy_url is invalid and is ignored: %v", r.proxyErr),
		)
	}
	if r.roots != nil {
		dprintln("    Trust: the system trust store and postback_ca_pem")
	}
	if r.caErr != nil {
		printResult(checkEnginePostbackCA, false, fmt.Sprintf(
			"postback_ca_pem is invalid and is ignored; the system trust store alone is used: %v",
			r.caErr,
		))
	} else {
		certs, _ := target.Device.PostbackCertificates()
		reportCertificateExpiry(
			checkEnginePostbackCAExpiry, certs, now, "results cannot be posted",
		)
	}
	// The handshakes are evidence for the HEAD below, which takes the path the
	// postback client would and decides whether results get through.
	report(checkResult{
		Name:     checkEngineDirect,
		OK:       r.direct,
		Advisory: true,
		Detail:   fmt.Sprintf("TLS connection to %s (direct)", r.hostPort),
		Fields:   map[string]any{"host": r.hostPort},
	})
	if r.proxy != nil {
		report(checkResult{
			Name:     checkEngineProxy,
			OK:       r.proxied,
			Advisory: true,
			Detail:   fmt.Sprintf("TLS connection to %s through the proxy", r.hostPort),
			Fields: map[string]any{
				"host":         r.hostPort,
				"proxy":        utils.DescribeProxy(r.proxy),
				"proxy_source": r.source,
			},
		})
	}
	reachable := checkResult{
		Name:   checkEngineReachable,
		OK:     r.headErr == nil,
		Fields: map[string]any{"url": r.pingURL, "via": r.via},
	}
	if r.headErr != nil {
		reachable.Detail = fmt.Sprintf(
			"Engine unreachable at %s %s: %v", r.pingURL, r.via, r.headErr,
		)
	} else {
		reachable.Detail = fmt.Sprintf(
			"Engine answers HTTP %d at %s %s", r.status, r.pingURL, r.via,
		)
		reachable.Fields["status"] = r.status
	}
	report(reachable)
	reportSpool(target, now)
	if r.headErr == nil {
		return
	}
	dprintln()
	dprintln("    Troubleshooting tips:")
	dprintln("    - Every command result is posted to this host; until it is reachable they spool")
	dprintln("    - Check firewall and proxy rules for outbound HTTPS to", r.hostPort)
	dprintln("    - Verify DNS resolution for", r.host)
	dprintln(
		"    - A certificate error means neither the system trust store nor postback_ca_pem " +
			"(--postback-ca-file on --update) holds the CA that issued the server's certificate; " +
			"an https:// proxy is checked against the system trust store alone",
	)
	dprintln("    - Set proxy_url (--proxy-url on --update) if egress needs a proxy")
}

// reportSpool reports the postback spool's size and oldest entry beside the
// results path, so "unreachable" and "results piling up" appear together.
func reportSpool(target agentInfo, now time.Time) {
	spool := filepath.Join(target.DataDir, "postback_spool")
	state := readSpoolState(spool)
	spoolFields := map[string]any{"waiting": state.count}
	if state.count > 0 {
		spoolFields["oldest_created_at"] = stamp(state.oldest)
	}
	report(checkResult{
		Name:   checkEngineSpool,
		OK:     state.count == 0,
		Detail: "Postback spool: " + state.summary(spool, now),
		Fields: spoolFields,
	})
}

// engineResult is what the engine check found: the proxy in effect, each
// path's handshake, and the HEAD's answer over the path the agent would use.
type engineResult struct {
	host     string
	hostPort string
	pingURL  string
	proxy    *url.URL
	proxyErr error
	source   string
	// roots is what the server is verified against: the system trust store
	// with postback_ca_pem, or nil for the system store alone. caErr is why a
	// saved postback_ca_pem is not in it.
	roots   *x509.CertPool
	caErr   error
	direct  bool
	proxied bool
	// via names the path the HEAD took: "(direct)" or "through <proxy>".
	via     string
	status  int
	headErr error
}

func (r engineResult) proxyLine() string {
	if r.proxy == nil {
		return "none"
	}
	return fmt.Sprintf("%s (from %s)", utils.DescribeProxy(r.proxy), r.source)
}

// checkEngine resolves the proxy the way the postback client does (the
// explicit proxy_url, else this shell's environment), tests a TLS handshake
// to the engine directly and through the proxy, then sends a HEAD along the
// path the agent would use, each trusting postback_ca_pem as the postback
// does (sc-143993). rewst_engine_host may carry a port (the e2e fixture
// serves on 8443); the agent's own postback URL is https on it.
func checkEngine(device agent.Device, dialer tlsDialer) engineResult {
	// The URL the agent would post a result for enginePingID to; the caller
	// has checked it builds. Its host and port are what the handshakes test,
	// and it is shown with any credentials masked.
	pingURL, _ := device.ResultURL(enginePingID)
	r := engineResult{pingURL: agent.RedactPostbackURL(pingURL)}
	port := "443"
	if u, err := url.Parse(pingURL); err == nil {
		r.host = u.Hostname()
		if u.Port() != "" {
			port = u.Port()
		}
	}
	r.hostPort = net.JoinHostPort(r.host, port)
	r.roots, r.caErr = device.PostbackRootCAs()

	explicit := strings.TrimSpace(device.ProxyURL)
	proxy, err := utils.ResolveProxy(explicit)
	if err != nil {
		r.proxyErr = err
		explicit = ""
		proxy, _ = utils.ResolveProxy("")
	}
	if target, err := url.Parse(pingURL); err == nil {
		r.proxy = utils.ProxyFor(proxy, target)
	}
	if r.proxy != nil {
		r.source = "the environment of this shell"
		if explicit != "" {
			r.source = "proxy_url"
		}
	}

	dprintf("    Testing HTTPS (port %s, direct)... ", port)
	r.direct = dialer.Dial(r.host, port, r.roots)
	dprintln(okOrFailed(r.direct))
	r.via = "(direct)"
	if r.proxy != nil {
		dprintf("    Testing HTTPS (port %s) through %s... ", port, utils.DescribeProxy(r.proxy))
		r.proxied = dialer.DialViaProxy(r.proxy, r.host, port, r.roots)
		dprintln(okOrFailed(r.proxied))
		r.via = "through " + utils.DescribeProxy(r.proxy)
	}
	dprintf("    Testing HEAD %s %s... ", r.pingURL, r.via)
	r.status, r.headErr = dialer.Head(r.proxy, pingURL, r.roots)
	if r.headErr != nil {
		dprintln("FAILED")
	} else {
		dprintf("HTTP %d\n", r.status)
	}
	return r
}

// spoolSummary describes the postback spool at dir: how many results are
// waiting and how old the oldest is. waiting is true when any result is.
func spoolSummary(dir string, now time.Time) (waiting bool, summary string) {
	state := readSpoolState(dir)
	return state.count > 0, state.summary(dir, now)
}

// spoolState is what the postback spool holds: how many results wait and when
// the oldest was spooled, or why the directory could not be listed.
type spoolState struct {
	count  int
	oldest time.Time
	err    error
}

func (s spoolState) summary(dir string, now time.Time) string {
	switch {
	case errors.Is(s.err, os.ErrNotExist):
		return "empty (nothing has ever spooled)"
	case s.err != nil:
		return fmt.Sprintf("%s cannot be read: %v", dir, s.err)
	case s.count == 0:
		return "empty"
	}
	return fmt.Sprintf(
		"%d result(s) waiting to be posted back, the oldest for %s (%s)",
		s.count, age(now, s.oldest), dir,
	)
}

// readSpoolState counts the spool's entries through a projection that leaves
// the result undecoded.
func readSpoolState(dir string) spoolState {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return spoolState{err: err}
	}
	count := 0
	var oldest time.Time
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		//nolint:gosec // G304: an entry of the agent's own owner-only spool directory
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var e struct {
			PostId    string    `json:"post_id"`
			CreatedAt time.Time `json:"created_at"`
		}
		if json.Unmarshal(raw, &e) != nil || e.PostId == "" {
			continue
		}
		count++
		if oldest.IsZero() || e.CreatedAt.Before(oldest) {
			oldest = e.CreatedAt
		}
	}
	return spoolState{count: count, oldest: oldest}
}

// headRequest sends one HEAD to rawURL through proxy (nil for direct) with
// the postback client's own transport, without following a redirect, and
// returns the status answered. Any answer proves the path is open; only a
// transport failure is an error.
func headRequest(proxy *url.URL, rawURL string, roots *x509.CertPool) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := &http.Client{
		Transport: utils.ProxyTransportWithRoots(
			func(*http.Request) (*url.URL, error) { return proxy, nil }, roots,
		),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// testTLSConnectionViaProxy opens the agent's CONNECT tunnel through proxy to
// host:port (utils.DialTunnel) and completes a TLS handshake inside it. The
// tunnel verifies an https:// proxy against the system trust store; roots are
// for the server behind it, as in the postback client.
func testTLSConnectionViaProxy(proxy *url.URL, host, port string, roots *x509.CertPool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := utils.DialTunnel(ctx, proxy, net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	tunneled := tls.Client(conn, &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
	})
	return tunneled.HandshakeContext(ctx) == nil
}

// runBrokerConnectivity checks a generic MQTT broker (sc-139471): IoT Hub's
// 8883 and 443 probes mean nothing for it, so the one probe is the
// connection mqtt_broker_url names, made the way the agent makes it, and the
// verdict names the transport. The certificates the connection is made with
// are checked for expiry at now first (sc-143994), so an expired one is named
// beside the handshake it fails.
func runBrokerConnectivity(device agent.Device, dialer tlsDialer, now time.Time) {
	if err := device.ValidateBroker(); err != nil {
		printResult(checkHubConfigured, false, "The MQTT broker settings are invalid: "+err.Error())
		return
	}
	broker, _ := device.GenericBrokerURL()
	cfg, _ := device.MqttTLSConfig()
	shown := utils.RedactURL(broker.String())

	explicit := strings.TrimSpace(device.ProxyURL)
	proxyFn, err := utils.ResolveProxy(explicit)
	if err != nil {
		printResult(
			checkHubProxyURL,
			false,
			fmt.Sprintf("proxy_url is invalid and is ignored: %v", err),
		)
		explicit = ""
		proxyFn, _ = utils.ResolveProxy("")
	}
	via := mqtt.BrokerProxy(proxyFn, broker)
	transport := mqtt.Transport(broker)
	if via != nil {
		transport += " through " + utils.DescribeProxy(via)
	}
	trust := "the system trust store"
	if device.MqttCAPEM != "" {
		trust += " and mqtt_ca_pem"
	}

	dprintf("    Broker: %s (generic MQTT)\n", shown)
	dprintf("    Command topic: %s\n", device.CommandTopic())
	if via != nil {
		source := "the environment of this shell"
		if explicit != "" {
			source = "proxy_url"
		}
		dprintf("    Proxy: %s (from %s)\n", utils.DescribeProxy(via), source)
	} else {
		dprintf("    Proxy: none\n")
	}
	certs, _ := device.BrokerCertificates()
	reportCertificateExpiry(
		checkHubBrokerCertificates, certs, now, "the agent cannot connect to the broker",
	)
	dprintf("    Testing %s... ", transport)
	err = dialer.DialBroker(broker, cfg, via)
	dprintln(okOrFailed(err == nil))

	fields := map[string]any{"broker": shown, "transport": transport}
	detail := fmt.Sprintf("%s to %s, verified against %s", transport, broker.Host, trust)
	if err != nil {
		fields["error"] = err.Error()
		detail += ": " + err.Error()
	}
	report(checkResult{
		Name:     checkHubBroker,
		OK:       err == nil,
		Advisory: true,
		Detail:   detail,
		Fields:   fields,
	})
	if err != nil {
		printResult(checkHubTransport, false, "No transport reaches the MQTT broker")
		dprintln()
		dprintln("    Troubleshooting tips:")
		dprintln("    - Check firewall rules for outbound port", broker.Port())
		dprintln("    - Verify DNS resolution for", broker.Hostname())
		dprintln(
			"    - A certificate error means mqtt_ca_pem does not hold the CA that issued the broker's certificate",
		)
		return
	}
	report(checkResult{
		Name:   checkHubTransport,
		OK:     true,
		Detail: "The agent connects with " + transport,
		Fields: map[string]any{"transport": transport},
	})
}

// dialBroker opens the connection broker names the way the agent's transport
// does: through proxy for a WebSocket when one applies, then TLS verified
// against cfg (the system store plus mqtt_ca_pem, with the client
// certificate) for the encrypted schemes. The plain schemes only connect.
func dialBroker(broker *url.URL, cfg *tls.Config, proxy *url.URL) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if broker.Scheme != "ws" && broker.Scheme != "wss" {
		proxy = nil
	}
	conn, err := utils.DialTunnel(ctx, proxy, broker.Host)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	switch broker.Scheme {
	case "tcp", "mqtt", "ws":
		return nil
	}
	c := cfg.Clone()
	c.ServerName = broker.Hostname()
	return tls.Client(conn, c).HandshakeContext(ctx)
}

func testTLSConnection(host, port string, roots *x509.CertPool) bool {
	conn, err := tls.DialWithDialer(
		&net.Dialer{Timeout: 10 * time.Second},
		"tcp",
		net.JoinHostPort(host, port),
		&tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
		},
	)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// ── Check 4: Temp directory write test ──

// runTempDirTest checks the scripts directory is writable and the agent's
// data directory (target.DataDir: the one it was scanned from, which the
// bundle reads from) exists.
func runTempDirTest(target agentInfo) {
	printSection("Temp Directory Write Test")
	dataDir := target.DataDir

	scriptsDir := agent.GetScriptsDirectory(target.OrgId)

	// Test creating the scripts directory
	dprintf("    Scripts directory: %s\n", scriptsDir)

	err := utils.EnsureSecureDir(scriptsDir)
	if err != nil {
		printResult(
			checkScriptsDirSecure,
			false,
			fmt.Sprintf("Cannot create scripts directory: %v", err),
		)
		return
	}
	printResult(
		checkScriptsDirSecure,
		true,
		"Scripts directory created/exists with hardened permissions",
	)

	// Test writing a temp file
	testFile := filepath.Join(scriptsDir, "diagnostic-test.tmp")
	testContent := []byte("agent_smith diagnostic test")
	err = os.WriteFile(testFile, testContent, 0o600)
	if err != nil {
		printResult(
			checkScriptsDirWrite,
			false,
			fmt.Sprintf("Cannot write to scripts directory: %v", err),
		)
		return
	}
	printResult(checkScriptsDirWrite, true, "File write successful")

	// Test reading it back
	//nolint:gosec // G304: reads back the test file this check just wrote in the scripts directory
	readBack, err := os.ReadFile(testFile)
	if err != nil {
		printResult(
			checkScriptsDirReadBack,
			false,
			fmt.Sprintf("Cannot read back test file: %v", err),
		)
	} else if string(readBack) != string(testContent) {
		printResult(checkScriptsDirReadBack, false, "File content mismatch after read-back")
	} else {
		printResult(checkScriptsDirReadBack, true, "File read-back verified")
	}

	// Clean up
	_ = os.Remove(testFile)

	// Also check the data directory
	dprintf("    Data directory: %s\n", dataDir)
	if info, err := os.Stat(dataDir); err != nil {
		printResult(
			checkDataDirExists,
			false,
			fmt.Sprintf("Data directory does not exist: %v", err),
		)
	} else if !info.IsDir() {
		printResult(checkDataDirExists, false, "Data path exists but is not a directory")
	} else {
		printResult(checkDataDirExists, true, "Data directory exists")
	}
}

// ── Check 5: Live log viewer ──

func runLiveLogsWith(ctx context.Context, target agentInfo, opener logFileOpener) {
	printSection("Live Log Viewer")

	logFile := target.LogFile
	dprintf("    Log file: %s\n", logFile)
	dprintln("    Press Ctrl+C to stop watching.")
	dprintln()

	rc, err := opener.Open(logFile)
	if err != nil {
		printResult(checkLogOpen, false, fmt.Sprintf("Cannot open log file: %v", err))
		dprintln("    The agent may not have been started yet, or the log file path is incorrect.")
		return
	}
	defer func() { _ = rc.Close() }()

	// Read all buffered content line by line
	reader := bufio.NewReader(rc)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			_, _ = fmt.Fprint(liveLogOutput, "    ", line)
		}
		if err != nil {
			break
		}
	}

	// Tail for new entries until context is cancelled
	buf := make([]byte, 4096)
	for {
		select {
		case <-ctx.Done():
			return
		default:
			n, err := rc.Read(buf)
			if n > 0 {
				_, _ = fmt.Fprint(liveLogOutput, "    ", string(buf[:n]))
			}
			if err != nil {
				// At EOF, check whether the agent has rotated the log underneath
				// us: our handle would otherwise keep following the renamed
				// rewst_agent.log.1 forever while new lines land in a fresh file
				// at the original path. The switch drains the old file first, so
				// a line the agent wrote to it between this EOF and the rename is
				// printed rather than skipped.
				if logRotated(rc, logFile) {
					if next, ok := followRotatedLog(rc, logFile, opener, liveLogOutput); ok {
						rc = next
						continue
					}
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
}

// followRotatedLog moves the viewer from the rotated file it holds open to the
// new active file at path. It first reads the old handle to EOF and prints
// whatever is there - the agent may have written lines to the old file after
// the viewer's last read and before the rename, and swapping without draining
// would silently skip them - then opens the new file. If the new file cannot be
// opened yet (the rename has happened but the reopen has not), the old handle
// is kept and false is returned so the caller retries on its next poll; nothing
// is closed until its replacement is in hand.
func followRotatedLog(
	old io.ReadCloser,
	path string,
	opener logFileOpener,
	out io.Writer,
) (io.ReadCloser, bool) {
	buf := make([]byte, 4096)
	for {
		n, err := old.Read(buf)
		if n > 0 {
			_, _ = fmt.Fprint(out, "    ", string(buf[:n]))
		}
		if err != nil {
			break
		}
	}

	next, err := opener.Open(path)
	if err != nil {
		return old, false
	}
	_ = old.Close()
	// Best effort: the viewer is a display, and a console write error is not
	// something it can act on.
	_, _ = fmt.Fprintln(out, "    --- log rotated; now following the new file ---")
	return next, true
}

// logRotated reports whether the file open behind rc is no longer the file at
// path - i.e. the agent rotated the log by renaming it and reopened a new one.
// Identity is compared with os.SameFile, which is inode-based on Unix and
// file-index-based on Windows, so it is not fooled by a new file that has
// already grown past the old one's size. A reader that is not an *os.File (the
// tests' in-memory opener) can never be rotated underneath and reports false;
// so does a transient stat failure, which the next poll retries.
func logRotated(rc io.ReadCloser, path string) bool {
	f, ok := rc.(*os.File)
	if !ok {
		return false
	}
	open, err := f.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !os.SameFile(open, current)
}

// ── Check 6: Run all checks ──

func runAllChecksWith(
	ctx context.Context,
	params *diagnosticContext,
	target agentInfo,
	dialer tlsDialer,
) {
	runCheckServiceStatus(ctx, params, target)
	runCommandTest()
	now := time.Now()
	runConnectivityTestWith(target, dialer, now)
	runEngineTestWith(target, dialer, now)
	runTempDirTest(target)
	runHostInfo(ctx, params, target)
	runFleetHealth(target, now)
}

// ── Check 8: Fleet health ──

// runFleetHealth prints the fleet-health object the service last published to
// the device twin (sc-129687), read from the file it leaves beside the
// journal in the directory the agent was scanned from, so what the machine
// says can be compared with what Rewst sees.
func runFleetHealth(target agentInfo, now time.Time) {
	props, err := readHealthFileFrom(target.DataDir)
	printFleetHealth(props, err, true, now)
}

// printFleetHealth prints the Fleet Health section from a health file read
// (props, err). withOutput false withholds each running command's last output
// line: the diagnostic bundle carries no command output (sc-129690). now is
// what the certificates' days left are counted from.
func printFleetHealth(
	props *mqtt.ReportedProperties,
	err error,
	withOutput bool,
	now time.Time,
) {
	printSection("Fleet Health")
	if err != nil {
		printResult(
			checkFleetHealth,
			false,
			fmt.Sprintf(
				"No fleet-health report yet (%v); the service writes one after it subscribes",
				err,
			),
		)
		return
	}
	health := props.Health
	printResult(
		checkFleetHealth,
		true,
		fmt.Sprintf(
			"Reported at %s, up %ds, connected at %q, last connection error %q",
			health.ReportedAt,
			health.UptimeSeconds,
			health.ConnectedAt,
			health.LastConnectionError,
		),
	)
	dprintf("    journal: pending=%d degraded=%t expired_total=%d interrupted_total=%d\n",
		health.Journal.Pending,
		health.Journal.Degraded,
		health.Journal.ExpiredTotal,
		health.Journal.InterruptedTotal,
	)
	dprintf("    spool: entries=%d dropped expired=%d capacity=%d attempts=%d corrupt=%d\n",
		health.Spool.Entries,
		health.Spool.DroppedExpired,
		health.Spool.DroppedCapacity,
		health.Spool.DroppedAttempts,
		health.Spool.DroppedCorrupt,
	)
	dprintf(
		"    commands: executing=%d completed_total=%d timed_out_total=%d failed_total=%d "+
			"cancelled_total=%d\n",
		health.Commands.Executing,
		health.Commands.CompletedTotal,
		health.Commands.TimedOutTotal,
		health.Commands.FailedTotal,
		health.Commands.CancelledTotal,
	)
	if p := health.Process; p != nil {
		// What the agent process costs the endpoint (sc-132992), as of the
		// last report: open_files on Linux and macOS, handles on Windows.
		descriptors := fmt.Sprintf("open_files=%d", p.OpenFiles)
		if p.Handles != 0 {
			descriptors = fmt.Sprintf("handles=%d", p.Handles)
		}
		dprintf(
			"    process: rss_bytes=%d (%.1f MiB) cpu_seconds=%.2f goroutines=%d threads=%d %s\n",
			p.RSSBytes, float64(p.RSSBytes)/(1<<20), p.CPUSeconds, p.Goroutines, p.Threads,
			descriptors,
		)
	} else {
		dprintln("    process: not in this report (written by an agent that does not sample it)")
	}
	printUpdateHealth(health.Update)
	printLastUpdate(health.LastUpdate)
	printCertificateHealth(health.Certificates, now)
	if len(health.Plugins) == 0 {
		dprintln("    plugins: none")
	}
	for _, p := range health.Plugins {
		dprintf("    plugin %s: restarts=%d notify_failures=%d notify_timeouts=%d\n",
			p.Name, p.Restarts, p.NotifyFailures, p.NotifyTimeouts)
	}
	if props.Commands == nil || len(props.Commands.InFlight) == 0 {
		dprintln("    in flight: none at the last report")
	}
	for _, c := range inFlightOrNone(props.Commands) {
		last := c.LastOutputLine
		if !withOutput && last != "" {
			last = bundleWithheld
		}
		dprintf(
			"    in flight %s: started %s, elapsed %ds, stdout %d B, stderr %d B, last line %q\n",
			c.PostID,
			c.StartedAt,
			c.ElapsedSeconds,
			c.StdoutBytes,
			c.StderrBytes,
			last,
		)
	}
}

// printUpdateHealth prints the auto-updater's last finding (sc-132993): a
// newer release, the window it waits for and when that opens.
func printUpdateHealth(u *mqtt.UpdateHealth) {
	if u == nil {
		dprintln("    update: not checked yet, no update window")
		return
	}
	line := fmt.Sprintf("    update: available=%t", u.Available)
	if u.Version != "" {
		line += " version=" + u.Version
	}
	window := u.Window
	if window == "" {
		window = "any time"
	}
	line += fmt.Sprintf(" window=%q", window)
	if u.WindowOpensAt != "" {
		line += " waiting until " + u.WindowOpensAt
	}
	if u.CheckedAt != "" {
		line += " checked_at=" + u.CheckedAt
	} else {
		line += " (not checked yet)"
	}
	if u.Skipped {
		line += " skipped (an update to it was rolled back)"
	}
	dprintln(line)
}

// printLastUpdate prints how the last auto-update ended (sc-132989).
func printLastUpdate(u *mqtt.LastUpdateHealth) {
	if u == nil {
		dprintln("    last update: none recorded")
		return
	}
	line := fmt.Sprintf("    last update: %s -> %s outcome=%s", u.From, u.To, u.Outcome)
	if u.Trigger != "" {
		line += " trigger=" + u.Trigger
	}
	if u.At != "" {
		line += " at=" + u.At
	}
	if u.Reason != "" {
		line += fmt.Sprintf(" reason=%q", u.Reason)
	}
	dprintln(line)
}

// ── Check 7: Host information ──

// runHostInfo prints the host information the agent reports at install and
// returns it, or nil when it could not be gathered (--diagnostic --json
// carries it as the document's host object).
func runHostInfo(
	ctx context.Context,
	params *diagnosticContext,
	target agentInfo,
) *agent.HostInfo {
	printSection("Host Information")

	if params.Sys == nil || params.Domain == nil {
		printResult(checkHostInfo, false, "System or domain provider not available")
		return nil
	}

	info, err := agent.NewHostInfo(
		ctx,
		target.OrgId,
		hclog.NewNullLogger(),
		params.Sys,
		params.Domain,
	)
	if err != nil {
		printResult(
			checkHostInfo,
			false,
			fmt.Sprintf("Failed to gather host information: %v", err),
		)
		return nil
	}

	printResult(checkHostInfo, true, "Host information collected")
	dprintf("      Hostname:                 %s\n", strOrNA(info.HostName))
	dprintf("      MAC Address:              %s\n", ptrOrNA(info.MacAddress))
	dprintf("      Operating System:         %s\n", strOrNA(info.OperatingSystem))
	dprintf("      CPU Model:                %s\n", strOrNA(info.CpuModel))
	dprintf("      RAM (GB):                 %s\n", strOrNA(info.RamGb))
	dprintf("      Agent Version:            %s\n", strOrNA(info.AgentVersion))
	dprintf("      Agent Executable Path:    %s\n", strOrNA(info.AgentExecutablePath))
	dprintf("      Service Executable Path:  %s\n",
		strOrNA(info.ServiceExecutablePath),
	)
	dprintf("      AD Domain:                %s\n", ptrOrNA(info.AdDomain))
	dprintf("      AD Domain Controller:     %v\n", info.IsAdDomainController)
	dprintf("      Entra Connect Server:     %v\n", info.IsEntraConnectServer)
	dprintf("      Entra Domain:             %s\n", ptrOrNA(info.EntraDomain))
	dprintf("      Org ID:                   %s\n", strOrNA(info.OrgId))
	return info
}

func strOrNA(s string) string {
	if s == "" {
		return "N/A"
	}
	return s
}

func ptrOrNA(s *string) string {
	if s == nil || *s == "" {
		return "N/A"
	}
	return *s
}

// ── Formatting helpers ──

func printSection(title string) {
	diagSection = title
	dprintln()
	dprintf("  ── %s ──\n", title)
	dprintln()
}

// printResult prints one check's [PASS]/[FAIL] line and records it under name
// (see report).
func printResult(name string, pass bool, message string) {
	report(checkResult{Name: name, OK: pass, Detail: message})
}
