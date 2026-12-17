package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
)

const configHTTPTimeout = 5 * time.Minute

// maxConfigResponseSize bounds how many bytes runConfig will read from the
// config endpoint's response before giving up. A legitimate configuration
// payload is a single small JSON object — a device id, two hostnames, a key and
// a handful of tuning fields, on the order of a kilobyte — so this ceiling is
// four orders of magnitude of headroom above anything real, while still being
// far below a size that could put memory pressure on the machine being
// installed. configHTTPTimeout bounds how long the request may run but not how
// many bytes a slow-but-still-connected sender can push in that window, so a
// compromised, misconfigured or DNS-hijacked config endpoint (or a middlebox on
// the path to it) could otherwise stream an effectively unbounded body straight
// into io.ReadAll. This mirrors maxInstallerDownloadSize in
// internal/agent/updater.go, which closes the same gap on the auto-update
// download path.
const maxConfigResponseSize int64 = 10 * 1024 * 1024

// tuningFlagUnset is the sentinel default for the optional integer tuning flags
// (e.g. --worker-count). It mirrors the --mqtt-qos sentinel pattern: the value
// is only applied to the configuration when the operator explicitly provides a
// flag, otherwise the agent falls back to its documented default.
const tuningFlagUnset = -1

// tuningFlags groups the optional integer tuning parameters shared by config and
// update modes. Each field defaults to tuningFlagUnset so an omitted flag leaves
// the corresponding configuration field alone.
type tuningFlags struct {
	MqttConnectTimeoutSeconds       int
	MqttSubscribeTimeoutSeconds     int
	WorkerCount                     int
	MessageQueueSize                int
	PostbackMaxAttempts             int
	PostbackBaseRetryBackoffSeconds int
	CommandTimeoutSeconds           int
	SasTokenLifetimeHours           int
	MaxOutputBytes                  int
	LogMaxBytes                     int
	LogMaxFiles                     int
	HealthReportIntervalSeconds     int
	CommandHeartbeatSeconds         int
	UpdateVerifySeconds             int
	// provided records which tuning flag names the operator explicitly set. It is
	// populated from flag.FlagSet.Visit after parsing so validation can flag an
	// explicitly-provided non-positive value (e.g. --worker-count -1) even when it
	// collides with the unset sentinel.
	provided map[string]bool
}

// tuningFlagNames lists the flag names bound by bindTuningFlags, in the order
// they appear in usage output.
var tuningFlagNames = []string{
	"mqtt-connect-timeout-seconds",
	"mqtt-subscribe-timeout-seconds",
	"worker-count",
	"message-queue-size",
	"postback-max-attempts",
	"postback-base-retry-backoff-seconds",
	"command-timeout-seconds",
	"sas-token-lifetime-hours",
	"max-output-bytes",
	"log-max-bytes",
	"log-max-files",
	"health-report-interval-seconds",
	"command-heartbeat-seconds",
	"update-verify-seconds",
}

// captureProvided records which tuning flags were explicitly set on fs so that
// validation can distinguish an omitted flag from one that was given a value
// (including an invalid negative value that matches the unset sentinel).
func (t *tuningFlags) captureProvided(fs *flag.FlagSet) {
	names := map[string]bool{}
	for _, name := range tuningFlagNames {
		names[name] = true
	}
	t.provided = map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		if names[f.Name] {
			t.provided[f.Name] = true
		}
	})
}

// bindTuningFlags registers the shared tuning flags on fs so config and update
// modes expose an identical set of options with identical descriptions.
func bindTuningFlags(fs *flag.FlagSet, t *tuningFlags) {
	fs.IntVar(
		&t.MqttConnectTimeoutSeconds,
		"mqtt-connect-timeout-seconds",
		tuningFlagUnset,
		"MQTT connect timeout in seconds (positive integer)",
	)
	fs.IntVar(
		&t.MqttSubscribeTimeoutSeconds,
		"mqtt-subscribe-timeout-seconds",
		tuningFlagUnset,
		"MQTT subscribe acknowledgement timeout in seconds (positive integer)",
	)
	fs.IntVar(
		&t.WorkerCount,
		"worker-count",
		tuningFlagUnset,
		"Number of concurrent command-execution workers (positive integer)",
	)
	fs.IntVar(
		&t.MessageQueueSize,
		"message-queue-size",
		tuningFlagUnset,
		"Capacity of the inbound message queue (positive integer)",
	)
	fs.IntVar(
		&t.PostbackMaxAttempts,
		"postback-max-attempts",
		tuningFlagUnset,
		"Total postback attempts before spooling to disk (positive integer)",
	)
	fs.IntVar(
		&t.PostbackBaseRetryBackoffSeconds,
		"postback-base-retry-backoff-seconds",
		tuningFlagUnset,
		"Base exponential-backoff delay between postback attempts in seconds (positive integer)",
	)
	fs.IntVar(
		&t.CommandTimeoutSeconds,
		"command-timeout-seconds",
		tuningFlagUnset,
		"Per-command execution timeout in seconds; unset falls back to the default (30 minutes) (positive integer)",
	)
	fs.IntVar(
		&t.SasTokenLifetimeHours,
		"sas-token-lifetime-hours",
		tuningFlagUnset,
		"Azure IoT Hub SAS token lifetime in hours (positive integer)",
	)
	fs.IntVar(
		&t.MaxOutputBytes,
		"max-output-bytes",
		tuningFlagUnset,
		"Maximum bytes of command output kept per stream before truncation (positive integer)",
	)
	fs.IntVar(
		&t.LogMaxBytes,
		"log-max-bytes",
		tuningFlagUnset,
		"Size in bytes at which the agent log file is rotated (positive integer)",
	)
	fs.IntVar(
		&t.LogMaxFiles,
		"log-max-files",
		tuningFlagUnset,
		"Number of rotated agent log files to keep (positive integer)",
	)
	fs.IntVar(
		&t.HealthReportIntervalSeconds,
		"health-report-interval-seconds",
		tuningFlagUnset,
		"Seconds between device-twin fleet-health updates when the health changed; unset falls back to the default (60) (positive integer)",
	)
	fs.IntVar(
		&t.CommandHeartbeatSeconds,
		"command-heartbeat-seconds",
		tuningFlagUnset,
		"Seconds between device-twin progress heartbeats for a running command; unset falls back to the default (30) (positive integer)",
	)
	fs.IntVar(
		&t.UpdateVerifySeconds,
		"update-verify-seconds",
		tuningFlagUnset,
		"Seconds an auto-update waits for the new release to subscribe before it reinstalls the previous one; unset falls back to the default (300) (positive integer)",
	)
}

// validate rejects any tuning flag that was explicitly provided with a
// non-positive value. Flags left unset are ignored so the agent falls back to
// its documented default.
func (t tuningFlags) validate() error {
	checks := []struct {
		name  string
		value int
	}{
		{"mqtt-connect-timeout-seconds", t.MqttConnectTimeoutSeconds},
		{"mqtt-subscribe-timeout-seconds", t.MqttSubscribeTimeoutSeconds},
		{"worker-count", t.WorkerCount},
		{"message-queue-size", t.MessageQueueSize},
		{"postback-max-attempts", t.PostbackMaxAttempts},
		{"postback-base-retry-backoff-seconds", t.PostbackBaseRetryBackoffSeconds},
		{"command-timeout-seconds", t.CommandTimeoutSeconds},
		{"sas-token-lifetime-hours", t.SasTokenLifetimeHours},
		{"max-output-bytes", t.MaxOutputBytes},
		{"log-max-bytes", t.LogMaxBytes},
		{"log-max-files", t.LogMaxFiles},
		{"health-report-interval-seconds", t.HealthReportIntervalSeconds},
		{"command-heartbeat-seconds", t.CommandHeartbeatSeconds},
		{"update-verify-seconds", t.UpdateVerifySeconds},
	}
	for _, c := range checks {
		if !t.provided[c.name] {
			continue
		}
		if err := validatePositiveSetting(c.name, c.value); err != nil {
			return err
		}
	}
	if t.provided["worker-count"] {
		if err := validateWorkerCount(t.WorkerCount); err != nil {
			return err
		}
	}
	return nil
}

// validateWorkerCount bounds the worker count from above as well, whether it
// arrives as --worker-count or as a device-twin desired property: every
// worker is a goroutine started before the agent connects (agent.MaxWorkerCount).
func validateWorkerCount(value int) error {
	if value > agent.MaxWorkerCount {
		return fmt.Errorf("invalid worker-count: must be at most %d", agent.MaxWorkerCount)
	}
	return nil
}

// validatePositiveSetting is the rule every integer tuning setting follows,
// whether it arrives as a CLI flag or as a device-twin desired property
// (sc-129688): it must be a positive integer.
func validatePositiveSetting(name string, value int) error {
	if value <= 0 {
		return fmt.Errorf("invalid %s: must be a positive integer", name)
	}
	return nil
}

// tuningPtr returns a pointer to value when the flag was explicitly provided, or
// nil when it was left at the unset sentinel (fall back to default).
func tuningPtr(value int) *int {
	if value == tuningFlagUnset {
		return nil
	}
	v := value
	return &v
}

type configContext struct {
	OrgId        string
	ConfigUrl    string
	ConfigSecret string
	// ConfigJSON installs from a configuration document - the config
	// endpoint's response, {"configuration": {...}} - in this file, or on
	// stdin for "-", instead of fetching one (sc-139473).
	ConfigJSON string
	// stdin replaces os.Stdin for --config-json -. Tests only.
	stdin                io.Reader
	LoggingLevel         string
	UseSyslog            bool
	DisableAgentPostback bool
	NoAutoUpdates        bool
	GithubToken          string
	MqttQos              int
	ServiceUsername      string
	ServicePassword      string
	Tuning               tuningFlags
	// ProxyURL routes the config fetch and, once saved to the config file,
	// every connection the agent makes through an HTTP proxy (sc-129691).
	ProxyURL string
	// ReleaseChannel is the auto-update channel saved into the config file
	// (sc-129692): stable (the default) or beta.
	ReleaseChannel string
	// UpdateWindow is the auto-update window saved into the config file
	// (sc-132993), canonical "HH:MM-HH:MM"; empty is any time.
	UpdateWindow string
	// LogCompress gzips rotated log copies (sc-132996), saved as log_compress.
	LogCompress bool
	// PostbackURL is the results URL template saved as postback_url
	// (sc-139472) when PostbackURLProvided; otherwise the config endpoint's
	// value, if any, is kept.
	PostbackURL         string
	PostbackURLProvided bool
	// PostbackCA is --postback-ca-file (sc-143993), saved as postback_ca_pem
	// when given; otherwise the config endpoint's value, if any, is kept.
	PostbackCA postbackCAFlag

	// ConfigMaxAttempts and ConfigBaseRetryBackoffSeconds bound the retry of the
	// install-time config fetch on a transient endpoint answer (sc-118306).
	// Non-positive values fall back to defaultConfigMaxAttempts /
	// defaultConfigBaseRetryBackoff. Install-time only, so not part of
	// tuningFlags (which are persisted into the device configuration).
	ConfigMaxAttempts             int
	ConfigBaseRetryBackoffSeconds int

	// retrySleep waits between config-fetch attempts; tests replace it.
	retrySleep func(time.Duration)

	Sys    agent.SystemInfoProvider
	Domain agent.DomainInfoProvider

	FS             utils.FileSystem
	ServiceManager service.ServiceManager
	HTTPClient     *http.Client

	// exitWait holds the test seams for the bounded wait for the old agent
	// process to exit. Zero values select the documented defaults, so nothing
	// outside tests ever sets it.
	exitWait exitWaitOptions
}

// newConfigFlagSet builds the flag set for config mode, binding flags to the
// provided params. It is shared between argument parsing and usage rendering so
// that the per-flag descriptions stay in a single place.
func newConfigFlagSet(params *configContext) *flag.FlagSet {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.StringVar(&params.OrgId, "org-id", "", "Organization ID")
	fs.StringVar(&params.ConfigUrl, "config-url", "", "Configuration URL")
	fs.StringVar(&params.ConfigSecret, "config-secret", "", "Configuration Secret")
	fs.StringVar(
		&params.ConfigJSON,
		"config-json",
		"",
		"Install from this configuration document ({\"configuration\": {...}}, what a config "+
			"endpoint answers) instead of --config-url and --config-secret; - reads stdin",
	)
	fs.StringVar(
		&params.LoggingLevel,
		"logging-level",
		string(utils.Default),
		fmt.Sprintf("Logging level: %s", getAllowedConfigLevelsString(", ")),
	)
	fs.BoolVar(&params.UseSyslog, "syslog", false, "Write log messages to system log")
	fs.BoolVar(
		&params.DisableAgentPostback,
		"disable-agent-postback",
		false,
		"Disable agent postback",
	)
	fs.IntVar(
		&params.ConfigMaxAttempts,
		"config-max-attempts",
		defaultConfigMaxAttempts,
		"Total attempts at the config endpoint before an install gives up on a transient answer (408, 429, 5xx, or the engine's transient 404); a refusal (other 4xx) is never retried",
	)
	fs.IntVar(
		&params.ConfigBaseRetryBackoffSeconds,
		"config-base-retry-backoff-seconds",
		int(defaultConfigBaseRetryBackoff/time.Second),
		"First delay between config-fetch attempts in seconds; doubles with jitter, capped at 30s",
	)
	fs.BoolVar(&params.NoAutoUpdates, "no-auto-updates", false, "No auto updates")
	fs.StringVar(&params.GithubToken, "github-token", "", "GitHub token for update checks")
	fs.IntVar(&params.MqttQos, "mqtt-qos", -1, "MQTT subscription QoS level (0 or 1)")
	bindTuningFlags(fs, &params.Tuning)
	bindProxyFlag(fs, &params.ProxyURL)
	bindPostbackURLFlag(fs, &params.PostbackURL)
	params.PostbackCA.bind(fs)
	bindReleaseChannelFlag(fs, &params.ReleaseChannel, agent.ReleaseChannelStable)
	bindUpdateWindowFlag(fs, &params.UpdateWindow)
	bindLogCompressFlag(fs, &params.LogCompress)
	fs.StringVar(
		&params.ServiceUsername,
		"service-username",
		"",
		"User account the service should run as (e.g. DOMAIN\\svc_rewst on Windows, rewst on Linux/macOS)",
	)
	fs.StringVar(
		&params.ServicePassword,
		"service-password",
		"",
		"Password for --service-username (Windows only; not persisted to disk)",
	)
	fs.SetOutput(io.Discard)
	return fs
}

func newConfigContext(
	args []string,
	sys agent.SystemInfoProvider,
	domain agent.DomainInfoProvider,
	fsys utils.FileSystem,
	svcMgr service.ServiceManager,
) (*configContext, error) {
	var params configContext

	fs := newConfigFlagSet(&params)

	err := fs.Parse(args)
	if err != nil {
		return nil, err
	}

	params.Tuning.captureProvided(fs)
	params.PostbackURLProvided = flagProvided(fs, "postback-url")
	params.PostbackURL = strings.TrimSpace(params.PostbackURL)
	if err := agent.ValidatePostbackURL(params.PostbackURL); err != nil {
		return nil, err
	}
	if err := params.PostbackCA.load(fs); err != nil {
		return nil, err
	}

	if params.OrgId == "" {
		return nil, fmt.Errorf("missing org-id")
	}

	if !isValidOrgId(params.OrgId) {
		return nil, fmt.Errorf("invalid org-id")
	}

	// A local configuration document (sc-139473) replaces the endpoint; the
	// two together would leave which one wins to guesswork.
	if params.ConfigJSON != "" {
		if params.ConfigUrl != "" || params.ConfigSecret != "" {
			return nil, fmt.Errorf(
				"config-json replaces config-url and config-secret: give one or the other",
			)
		}
	} else {
		if params.ConfigUrl == "" {
			return nil, fmt.Errorf("missing config-url")
		}

		if params.ConfigSecret == "" {
			return nil, fmt.Errorf("missing config-secret")
		}
	}

	if !allowedLoggingLevels[params.LoggingLevel] {
		return nil, fmt.Errorf("invalid logging-level")
	}

	if params.MqttQos != -1 && (params.MqttQos < 0 || params.MqttQos > 1) {
		return nil, fmt.Errorf("invalid mqtt-qos: must be 0 or 1")
	}

	if err := params.Tuning.validate(); err != nil {
		return nil, err
	}

	if err := agent.ValidateReleaseChannel(params.ReleaseChannel); err != nil {
		return nil, err
	}

	window, err := agent.ParseUpdateWindow(params.UpdateWindow)
	if err != nil {
		return nil, err
	}
	params.UpdateWindow = window.String()

	if params.ServicePassword != "" && params.ServiceUsername == "" {
		return nil, fmt.Errorf("service-password requires service-username")
	}

	params.Sys = sys
	params.Domain = domain
	params.FS = fsys
	params.ServiceManager = svcMgr
	// A blank --proxy-url is unset, the same as no flag (sc-129691).
	params.ProxyURL = strings.TrimSpace(params.ProxyURL)
	proxy, err := utils.ResolveProxy(params.ProxyURL)
	if err != nil {
		return nil, err
	}
	params.HTTPClient = &http.Client{
		Timeout:   configHTTPTimeout,
		Transport: utils.ProxyTransport(proxy),
	}

	return &params, nil
}

// bindReleaseChannelFlag registers --release-channel, shared by config and
// update modes (sc-129692); the default differs because --update leaves the
// saved channel alone when the flag is absent.
func bindReleaseChannelFlag(fs *flag.FlagSet, target *string, value string) {
	fs.StringVar(
		target,
		"release-channel",
		value,
		fmt.Sprintf(
			"Auto-update release channel: %s (full releases) or %s (pre-releases too)",
			agent.ReleaseChannelStable, agent.ReleaseChannelBeta,
		),
	)
}

// bindUpdateWindowFlag registers --update-window, shared by config and update
// modes (sc-132993).
func bindUpdateWindowFlag(fs *flag.FlagSet, target *string) {
	fs.StringVar(
		target,
		"update-window",
		"",
		"Local time of day auto-updates may restart the agent, HH:MM-HH:MM "+
			"(may cross midnight, e.g. 22:00-04:00); empty means any time",
	)
}

// bindLogCompressFlag registers --log-compress, shared by config and update
// modes (sc-132996).
func bindLogCompressFlag(fs *flag.FlagSet, target *bool) {
	fs.BoolVar(
		target,
		"log-compress",
		false,
		"Gzip each rotated agent log copy (rewst_agent.log.N.gz); "+
			"on --update, --log-compress=false turns it off and leaving it out keeps the saved value",
	)
}

// bindPostbackURLFlag registers --postback-url, shared by config and update
// modes (sc-139472).
func bindPostbackURLFlag(fs *flag.FlagSet, target *string) {
	fs.StringVar(
		target,
		"postback-url",
		"",
		"https:// URL with one {post_id} the command results are posted to, e.g. "+
			"https://results.example.com/agent-smith/{post_id} (default: "+
			"https://{rewst_engine_host}/webhooks/custom/action/{post_id}); "+
			"on --update an empty value restores the default",
	)
}

// bindProxyFlag registers --proxy-url, shared by config and update modes.
func bindProxyFlag(fs *flag.FlagSet, target *string) {
	fs.StringVar(
		target,
		"proxy-url",
		"",
		"HTTP proxy for every outbound connection, e.g. http://user:pass@proxy:3128 "+
			"(default: HTTPS_PROXY/HTTP_PROXY/NO_PROXY from the environment); "+
			"on --update an empty value removes a saved one",
	)
}

// flagProvided reports whether name was set on the command line.
func flagProvided(fs *flag.FlagSet, name string) bool {
	provided := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			provided = true
		}
	})
	return provided
}
