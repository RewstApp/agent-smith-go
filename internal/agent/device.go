package agent

import (
	"fmt"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

// SecretConfigKeys are the config.json keys whose values are credentials.
// They are the one list: config mode masks them in the configuration line it
// logs (Device.Redacted) and the diagnostic bundle replaces them in config.json
// and scrubs their values from every entry (cmd/agent_smith/bundle.go,
// sc-129690). A credential field added to Device belongs here and in
// Redacted; TestSecretConfigKeys_CoverEveryCredentialField refuses a field
// whose JSON name says credential and is listed in neither.
var SecretConfigKeys = []string{
	"shared_access_key",
	"github_token",
	"mqtt_password",
	"mqtt_client_key_pem",
}

// RedactedValue replaces a credential wherever the agent writes a
// configuration for a reader.
const RedactedValue = "***"

type Device struct {
	DeviceId        string `json:"device_id"`
	RewstOrgId      string `json:"rewst_org_id"`
	RewstEngineHost string `json:"rewst_engine_host"`
	// PostbackURL is an https:// template with one {post_id} the results are
	// posted to instead of Rewst's /webhooks/custom/action/ path on
	// RewstEngineHost (sc-139472); empty keeps that default. See ResultURL.
	PostbackURL string `json:"postback_url,omitempty"`
	// PostbackCAPEM is a PEM bundle the postback trusts on top of the system
	// store, for a results server whose certificate a private CA issued
	// (sc-143993). Only the postback uses it. Certificates are not
	// credentials, so it is in no redaction list; NormalizePostbackCA keeps a
	// private key out of it. See PostbackRootCAs.
	PostbackCAPEM   string `json:"postback_ca_pem,omitempty"`
	SharedAccessKey string `json:"shared_access_key"`
	AzureIotHubHost string `json:"azure_iot_hub_host"`
	// Broker selects the command gateway: empty or BrokerAzureIotHub for
	// Azure IoT Hub, BrokerMQTT for any MQTT 3.1.1 broker (sc-139471), which
	// the Mqtt* fields below configure. See ValidateBroker.
	Broker string `json:"broker"`
	// MqttBrokerURL is the generic broker's address: tls://host:8883 or
	// wss://host:443/path; tcp:// and ws:// only with MqttAllowInsecure.
	MqttBrokerURL string `json:"mqtt_broker_url,omitempty"`
	// MqttUsername and MqttPassword are the generic broker's login; with or
	// instead of them, MqttClientCertPEM and MqttClientKeyPEM authenticate
	// with a client certificate. The password and the key are credentials
	// (SecretConfigKeys).
	MqttUsername      string `json:"mqtt_username,omitempty"`
	MqttPassword      string `json:"mqtt_password,omitempty"`
	MqttClientCertPEM string `json:"mqtt_client_cert_pem,omitempty"`
	MqttClientKeyPEM  string `json:"mqtt_client_key_pem,omitempty"`
	// MqttCAPEM is a PEM bundle trusted on top of the system store, for a
	// broker whose certificate a private CA issued. It and MqttClientCertPEM
	// are certificates, not credentials; install refuses a private key in
	// either (MisplacedPrivateKeys).
	MqttCAPEM string `json:"mqtt_ca_pem,omitempty"`
	// MqttCommandTopic is the topic commands arrive on; {device_id} is
	// substituted. Empty selects DefaultMqttCommandTopic.
	MqttCommandTopic string `json:"mqtt_command_topic,omitempty"`
	// MqttResultsTopic, with a generic broker, is the topic every command
	// result is published to at QoS 1 instead of being POSTed (sc-143991);
	// {device_id} is substituted. Empty keeps the HTTPS postback. See
	// ResultsTopic and ValidateResultsTopic.
	MqttResultsTopic string `json:"mqtt_results_topic,omitempty"`
	// MqttReportedTopic and MqttStatusTopic, with a generic broker, are the
	// topics the agent keeps its state and its presence on, retained
	// (sc-143992): what the device twin's reported properties carry on IoT
	// Hub, and whether the agent is online. {device_id} is substituted. The
	// install writes the defaults here (WithTopicDefaults); empty turns
	// the topic off, so an agent installed before the fields existed
	// publishes nothing new after an update. See ReportedTopic and
	// StatusTopic.
	MqttReportedTopic string `json:"mqtt_reported_topic,omitempty"`
	MqttStatusTopic   string `json:"mqtt_status_topic,omitempty"`
	// MqttDesiredTopic, with a generic broker, is the topic the agent reads
	// its runtime settings from (sc-143995): one retained document with what
	// the device twin's desired properties carry on IoT Hub. {device_id} is
	// substituted. Like the two above, the install writes the default and
	// empty is off. See DesiredTopic and ValidateDesiredTopic.
	MqttDesiredTopic string `json:"mqtt_desired_topic,omitempty"`
	// MqttAllowInsecure permits a tcp:// or ws:// MqttBrokerURL.
	MqttAllowInsecure bool `json:"mqtt_allow_insecure,omitempty"`

	LoggingLevel         utils.LoggingLevel `json:"logging_level"`
	UseSyslog            bool               `json:"syslog"`
	Plugins              []Plugin           `json:"plugins"`
	DisableAgentPostback bool               `json:"disable_agent_postback"`
	DisableAutoUpdates   bool               `json:"disable_auto_updates"`
	GithubToken          string             `json:"github_token,omitempty"`
	MqttQos              *byte              `json:"mqtt_qos,omitempty"`
	// MqttConnectTimeoutSeconds optionally overrides the per-attempt MQTT
	// connect timeout. When unset (or non-positive) the agent falls back to
	// utils.DefaultMqttConnectTimeout. Useful for endpoints with slow TLS
	// handshakes that need more than the default.
	MqttConnectTimeoutSeconds *int `json:"mqtt_connect_timeout_seconds,omitempty"`
	// MqttSubscribeTimeoutSeconds optionally overrides how long the agent waits
	// for the broker to acknowledge its SUBSCRIBE before treating the connection
	// attempt as failed. When unset (or non-positive) the agent falls back to
	// utils.DefaultMqttSubscribeTimeout. Raising it suits an endpoint whose
	// broker legitimately acknowledges slowly; lowering it makes a throttling or
	// half-open broker be abandoned (and retried on the reconnect backoff) sooner.
	MqttSubscribeTimeoutSeconds *int `json:"mqtt_subscribe_timeout_seconds,omitempty"`
	// WorkerCount optionally overrides how many concurrent command-execution
	// workers drain the inbound message queue. When unset (or non-positive) the
	// agent falls back to DefaultWorkerCount. Deployments that expect a high
	// volume of concurrent commands can raise this to widen execution
	// parallelism.
	WorkerCount *int `json:"worker_count,omitempty"`
	// MessageQueueSize optionally overrides the capacity of the buffered queue
	// that holds received messages waiting for a worker. When unset (or
	// non-positive) the agent falls back to DefaultMessageQueueSize. A larger
	// queue absorbs bigger bursts before the agent starts applying back-pressure
	// to the broker.
	MessageQueueSize *int `json:"message_queue_size,omitempty"`
	// PostbackMaxAttempts optionally overrides the total number of postback
	// attempts (including the initial try) before a command result is spooled to
	// disk for later delivery. When unset (or non-positive) the agent falls back
	// to DefaultPostbackMaxAttempts. Raising it widens the in-line retry window
	// for transient engine outages.
	PostbackMaxAttempts *int `json:"postback_max_attempts,omitempty"`
	// PostbackBaseRetryBackoffSeconds optionally overrides the base delay used for
	// exponential backoff between postback attempts, in seconds. When unset (or
	// non-positive) the agent falls back to DefaultPostbackBaseRetryBackoff.
	PostbackBaseRetryBackoffSeconds *int `json:"postback_base_retry_backoff_seconds,omitempty"`
	// CommandTimeoutSeconds optionally overrides how long a single received
	// command is allowed to run before it is killed. When unset (or
	// non-positive) the agent falls back to DefaultCommandTimeout rather than
	// running commands unbounded, so a hung or interactive script (infinite
	// loop, blocked on stdin, stuck network call) can no longer permanently
	// consume a worker out of the box: the command is cancelled once the
	// deadline elapses even if the MQTT connection stays up. Raise it for
	// workflows with legitimately long-running commands, or lower it to fail
	// faster.
	CommandTimeoutSeconds *int `json:"command_timeout_seconds,omitempty"`
	// MaxOutputBytes optionally overrides how many bytes of a single command's
	// output the agent keeps, applied independently to stdout and stderr. When
	// unset (or non-positive) the agent falls back to DefaultMaxOutputBytes.
	// Output past the ceiling is discarded instead of buffered, so a script that
	// writes an unbounded volume (a full filesystem listing, a large event-log
	// dump, an error loop printing per iteration) can no longer exhaust memory
	// and get the agent OOM-killed; the result posted back is flagged as
	// truncated and carries both byte counts. Raise it for a device that
	// legitimately returns very large results, lower it to tighten the memory
	// ceiling.
	MaxOutputBytes *int `json:"max_output_bytes,omitempty"`
	// LogMaxBytes optionally overrides the size at which the agent's log file
	// is rotated. When unset (or non-positive) the agent falls back to
	// DefaultLogMaxBytes. Without rotation the log file grew for the life of
	// the installation and could fill the endpoint's system volume; with it the
	// active file is renamed to rewst_agent.log.1 (shifting older copies up)
	// once a write would carry it past this size, so the footprint on disk is
	// bounded at (LogMaxFiles+1) times this value. Raise it to keep more recent
	// history in the active file, lower it to tighten the footprint.
	LogMaxBytes *int `json:"log_max_bytes,omitempty"`
	// LogMaxFiles optionally overrides how many rotated log files are kept
	// (rewst_agent.log.1 through .N). When unset (or non-positive) the agent
	// falls back to DefaultLogMaxFiles. The oldest copy is discarded on each
	// rotation once this many exist; lowering it between runs also removes any
	// copies numbered above the new value.
	LogMaxFiles *int `json:"log_max_files,omitempty"`
	// LogCompress gzips each rotated log copy into rewst_agent.log.N.gz shortly
	// after it is rotated (sc-132996, utils.RotatingFile.SetCompress); agent
	// logs compress about 10:1, so more history fits the same footprint. Off
	// by default, which leaves the files on disk as they were. Set with
	// --log-compress at install or --update, or through the device twin, which
	// applies it at once.
	LogCompress bool `json:"log_compress,omitempty"`
	// SasTokenLifetimeHours optionally overrides the lifetime of the Azure IoT
	// Hub SAS token minted for each MQTT connection, in hours. When unset (or
	// non-positive) the agent falls back to utils.DefaultSasTokenLifetime. Azure
	// IoT Hub disconnects a client when its SAS token expires; the agent
	// proactively reconnects with a fresh token a safety margin ahead of that
	// deadline (see utils.SasTokenRenewMargin), so a longer lifetime means less
	// frequent — but always graceful — reconnects.
	SasTokenLifetimeHours *int `json:"sas_token_lifetime_hours,omitempty"`
	// HealthReportIntervalSeconds optionally overrides how often the agent
	// re-publishes its fleet-health object to the device twin when something in
	// it changed (sc-129687). When unset (or non-positive) the agent falls back
	// to DefaultHealthReportInterval. The health is always published once per
	// connection cycle regardless.
	HealthReportIntervalSeconds *int `json:"health_report_interval_seconds,omitempty"`
	// CommandHeartbeatSeconds optionally overrides how often a running
	// command's progress (elapsed time, output size, last line) is published to
	// the device twin (sc-129689). When unset (or non-positive) the agent falls
	// back to DefaultCommandHeartbeatInterval.
	CommandHeartbeatSeconds *int `json:"command_heartbeat_seconds,omitempty"`
	// UpdateVerifySeconds optionally overrides how long the auto-update
	// helper waits for the release it installed to subscribe before it
	// reinstalls the previous one (sc-132989). When unset (or non-positive)
	// the helper falls back to DefaultUpdateVerifyTimeout.
	UpdateVerifySeconds *int `json:"update_verify_seconds,omitempty"`
	// ProxyURL optionally routes every outbound connection - the MQTT
	// WebSocket transport, postbacks, the config fetch and auto-updates -
	// through an HTTP proxy (sc-129691). When empty the agent honours
	// HTTPS_PROXY / HTTP_PROXY / NO_PROXY from its environment. Credentials in
	// it are never logged. See utils.ResolveProxy.
	ProxyURL string `json:"proxy_url,omitempty"`
	// ReleaseChannel selects which GitHub release the auto-updater follows
	// (sc-129692): ReleaseChannelStable (the default, and what an empty value
	// means) follows the repository's latest full release; ReleaseChannelBeta
	// follows the highest version published, pre-releases included, so a
	// release can soak on a ring before the fleet takes it. Settable at
	// install and --update (--release-channel) and through the device twin.
	ReleaseChannel string `json:"release_channel,omitempty"`
	// UpdateWindow limits when an auto-update may restart the agent
	// (sc-132993): "HH:MM-HH:MM" in the endpoint's local time, crossing
	// midnight allowed; empty means any time. Outside it the updater still
	// checks and reports a newer release, and waits for the window to open
	// before downloading it. Settable at install and --update
	// (--update-window) and through the device twin.
	UpdateWindow string `json:"update_window,omitempty"`
}

// ResolvedUpdateWindow is the window in effect; a value that does not parse
// is any time (the service reports it once at start and clears it).
func (d Device) ResolvedUpdateWindow() UpdateWindow {
	w, err := ParseUpdateWindow(d.UpdateWindow)
	if err != nil {
		return UpdateWindow{}
	}
	return w
}

// The auto-update release channels; see Device.ReleaseChannel.
const (
	ReleaseChannelStable = "stable"
	ReleaseChannelBeta   = "beta"
)

// ResolvedReleaseChannel is the channel in effect: ReleaseChannelStable when
// the field is empty.
func (d Device) ResolvedReleaseChannel() string {
	if d.ReleaseChannel == "" {
		return ReleaseChannelStable
	}
	return d.ReleaseChannel
}

// ValidateReleaseChannel accepts the two channel names and nothing else; the
// CLI flag and the twin setting both go through it.
func ValidateReleaseChannel(channel string) error {
	switch channel {
	case ReleaseChannelStable, ReleaseChannelBeta:
		return nil
	}
	return fmt.Errorf(
		"invalid release-channel %q: must be %s or %s",
		channel, ReleaseChannelStable, ReleaseChannelBeta,
	)
}

// Proxy returns the proxy function every outbound connection uses; see
// utils.ResolveProxy for the precedence. An invalid proxy_url is an error.
func (d Device) Proxy() (utils.ProxyFunc, error) {
	return utils.ResolveProxy(d.ProxyURL)
}

const (
	// DefaultWorkerCount is the number of concurrent command-execution workers
	// used when WorkerCount is not configured.
	DefaultWorkerCount = 10
	// MaxWorkerCount caps the command-execution workers whatever the source:
	// each worker is a goroutine started before the agent connects, so an
	// absurd value (a typo pushed through the device twin, a hand-edited
	// config file) would otherwise exhaust memory at every start, before the
	// agent could reach the twin where a corrected value would apply
	// (sc-129688). The CLI flag and the twin reject a larger value; a config
	// file that carries one is clamped here.
	MaxWorkerCount = 256
	// DefaultMessageQueueSize is the buffered inbound message queue capacity used
	// when MessageQueueSize is not configured.
	DefaultMessageQueueSize = 100
	// DefaultPostbackMaxAttempts is the total number of postback attempts used
	// when PostbackMaxAttempts is not configured.
	DefaultPostbackMaxAttempts = 3
	// DefaultPostbackBaseRetryBackoff is the base exponential-backoff delay used
	// between postback attempts when PostbackBaseRetryBackoffSeconds is not
	// configured.
	DefaultPostbackBaseRetryBackoff = 1 * time.Second
	// DefaultPostbackMaxRetryBackoff caps the exponential-backoff delay between
	// postback attempts regardless of how high PostbackMaxAttempts is raised. The
	// in-line schedule doubles the base delay on every retry (base * 2^n); without
	// a ceiling a moderately large postback_max_attempts produces multi-hour or
	// multi-day sleeps that pin a worker, and a large value overflows the shift
	// into a negative time.Duration that makes time.After fire immediately and the
	// retry loop busy-spin. This mirrors maxTimeout in the reconnect backoff
	// generator (see internal/utils/time.go): the per-slot wait is bounded so the
	// total retry window still widens with more attempts, but no single sleep can
	// overflow, hang a worker for days, or collapse into a tight loop.
	DefaultPostbackMaxRetryBackoff = 64 * time.Second
	// DefaultMaxOutputBytes is the ceiling on how much of a single command's
	// output the agent keeps, applied independently to stdout and stderr, used
	// when MaxOutputBytes is not configured. 10 MiB per stream is far above any
	// legitimate observed command result, so existing workflows see no
	// behavioral change, while bounding the memory one command's output can cost
	// the agent to a small constant multiple of it instead of tracking however
	// much the script decides to write.
	DefaultMaxOutputBytes = 10 * 1024 * 1024
	// DefaultLogMaxBytes is the size at which the agent's log file is rotated
	// when LogMaxBytes is not configured. With DefaultLogMaxFiles rotated copies
	// retained, the worst-case footprint is (DefaultLogMaxFiles+1) * this, 60
	// MiB - enough to hold days of info-level history on a busy device while
	// making it impossible for the log to fill a system volume, which is what
	// an unrotated log eventually did on long-lived installations.
	DefaultLogMaxBytes = 10 * 1024 * 1024
	// DefaultLogMaxFiles is how many rotated log files are kept when
	// LogMaxFiles is not configured.
	DefaultLogMaxFiles = 5
	// DefaultCommandTimeout bounds how long a single received command may run
	// when CommandTimeoutSeconds is not configured. Without a default, a hung
	// command (infinite loop, blocked on stdin, stuck network call) occupies its
	// worker forever, and a small fixed worker pool with back-pressure (rather
	// than dropping messages) means a handful of hangs — or one buggy workflow
	// that repeats the same hanging command — can silently stall all command
	// execution on the device. 30 minutes is generous enough to not affect
	// legitimate long-running commands (installers, large file operations)
	// while still guaranteeing every worker is eventually reclaimed.
	DefaultCommandTimeout = 30 * time.Minute
)

// Redacted is the device configuration as it may be written to a log: every
// SecretConfigKeys value that is set replaced by RedactedValue, the proxy
// and generic broker URLs' credentials masked (utils.RedactURL), and a
// certificate field (CertificateConfigKeys) that holds a private key replaced
// by RedactedValue too (sc-151164). The receiver is a copy, so the
// configuration itself keeps its credentials.
func (d Device) Redacted() Device {
	d.PostbackCAPEM = maskedIfPrivateKey(d.PostbackCAPEM)
	d.MqttCAPEM = maskedIfPrivateKey(d.MqttCAPEM)
	d.MqttClientCertPEM = maskedIfPrivateKey(d.MqttClientCertPEM)
	if d.SharedAccessKey != "" {
		d.SharedAccessKey = RedactedValue
	}
	if d.GithubToken != "" {
		d.GithubToken = RedactedValue
	}
	if d.MqttPassword != "" {
		d.MqttPassword = RedactedValue
	}
	if d.MqttClientKeyPEM != "" {
		d.MqttClientKeyPEM = RedactedValue
	}
	d.ProxyURL = utils.RedactURL(d.ProxyURL)
	// A broker URL may carry user:password@, which paho would log in with.
	d.MqttBrokerURL = utils.RedactURL(d.MqttBrokerURL)
	d.PostbackURL = RedactPostbackURL(d.PostbackURL)
	return d
}

// ResolvedWorkerCount returns the number of command-execution workers to start,
// honoring the per-device override when set to a positive value (clamped to
// MaxWorkerCount) and falling back to DefaultWorkerCount otherwise.
func (d Device) ResolvedWorkerCount() int {
	if d.WorkerCount != nil && *d.WorkerCount > 0 {
		return min(*d.WorkerCount, MaxWorkerCount)
	}
	return DefaultWorkerCount
}

// ResolvedMessageQueueSize returns the inbound message queue capacity, honoring
// the per-device override when set to a positive value and falling back to
// DefaultMessageQueueSize otherwise.
func (d Device) ResolvedMessageQueueSize() int {
	if d.MessageQueueSize != nil && *d.MessageQueueSize > 0 {
		return *d.MessageQueueSize
	}
	return DefaultMessageQueueSize
}

// ResolvedPostbackMaxAttempts returns the total number of postback attempts,
// honoring the per-device override when set to a positive value and falling back
// to DefaultPostbackMaxAttempts otherwise.
func (d Device) ResolvedPostbackMaxAttempts() int {
	if d.PostbackMaxAttempts != nil && *d.PostbackMaxAttempts > 0 {
		return *d.PostbackMaxAttempts
	}
	return DefaultPostbackMaxAttempts
}

// ResolvedPostbackBaseRetryBackoff returns the base exponential-backoff delay
// between postback attempts, honoring the per-device override when set to a
// positive value and falling back to DefaultPostbackBaseRetryBackoff otherwise.
func (d Device) ResolvedPostbackBaseRetryBackoff() time.Duration {
	if d.PostbackBaseRetryBackoffSeconds != nil && *d.PostbackBaseRetryBackoffSeconds > 0 {
		return time.Duration(*d.PostbackBaseRetryBackoffSeconds) * time.Second
	}
	return DefaultPostbackBaseRetryBackoff
}

// defaultCommandTimeoutOverrideStr is overridable via -ldflags for integration
// testing. When set to a valid, positive Go duration it replaces
// DefaultCommandTimeout — the fallback used only when CommandTimeoutSeconds is
// not configured — so the "hung command killed by the default timeout"
// scenario can be exercised in seconds instead of the production 30 minutes.
// Unlike sasTokenLifetimeOverrideStr, it never applies once
// CommandTimeoutSeconds is explicitly configured: an explicit value always
// takes precedence, so the override can only shrink the default, never mask
// real explicit-configuration behavior. It is empty in production builds.
// Example: -ldflags "-X github.com/RewstApp/agent-smith-go/internal/agent.defaultCommandTimeoutOverrideStr=5s"
var defaultCommandTimeoutOverrideStr = ""

// ResolvedCommandTimeout returns the per-command execution timeout, honoring
// the per-device override when set to a positive value and falling back to
// DefaultCommandTimeout (or its ldflags-injected integration-test override)
// otherwise. It is always positive, so command execution is never unbounded by
// default.
func (d Device) ResolvedCommandTimeout() time.Duration {
	if d.CommandTimeoutSeconds != nil && *d.CommandTimeoutSeconds > 0 {
		return time.Duration(*d.CommandTimeoutSeconds) * time.Second
	}
	if override := defaultCommandTimeoutOverrideStr; override != "" {
		if timeout, err := time.ParseDuration(override); err == nil && timeout > 0 {
			return timeout
		}
	}
	return DefaultCommandTimeout
}

// ResolvedMaxOutputBytes returns the per-stream ceiling on captured command
// output, honoring the per-device override when set to a positive value and
// falling back to DefaultMaxOutputBytes otherwise. It is always positive, so the
// bound can never be disabled (or collapsed to zero) by configuration.
func (d Device) ResolvedMaxOutputBytes() int {
	if d.MaxOutputBytes != nil && *d.MaxOutputBytes > 0 {
		return *d.MaxOutputBytes
	}
	return DefaultMaxOutputBytes
}

// DefaultHealthReportInterval is how often a changed fleet-health object is
// re-published to the device twin when HealthReportIntervalSeconds is unset:
// a burst of spool drops or plugin restarts becomes at most one twin update a
// minute, which is well inside IoT Hub's twin update allowance.
const DefaultHealthReportInterval = 60 * time.Second

// DefaultCommandHeartbeatInterval is how often a running command's progress is
// published to the device twin when CommandHeartbeatSeconds is unset.
const DefaultCommandHeartbeatInterval = 30 * time.Second

// ResolvedCommandHeartbeatInterval returns the command progress heartbeat
// interval, honoring the per-device override when set to a positive value and
// falling back to DefaultCommandHeartbeatInterval otherwise. Always positive.
func (d Device) ResolvedCommandHeartbeatInterval() time.Duration {
	if d.CommandHeartbeatSeconds != nil && *d.CommandHeartbeatSeconds > 0 {
		return time.Duration(*d.CommandHeartbeatSeconds) * time.Second
	}
	return DefaultCommandHeartbeatInterval
}

// DefaultUpdateVerifyTimeout is how long the auto-update helper waits for
// the release it installed to subscribe when UpdateVerifySeconds is unset
// (sc-132989): a healthy agent subscribes within seconds of starting, and an
// endpoint left on a release that cannot is offline for no longer than this.
const DefaultUpdateVerifyTimeout = 5 * time.Minute

// ResolvedUpdateVerifyTimeout returns the auto-update verification window,
// honoring the per-device override when set to a positive value and falling
// back to DefaultUpdateVerifyTimeout otherwise. Always positive.
func (d Device) ResolvedUpdateVerifyTimeout() time.Duration {
	if d.UpdateVerifySeconds != nil && *d.UpdateVerifySeconds > 0 {
		return time.Duration(*d.UpdateVerifySeconds) * time.Second
	}
	return DefaultUpdateVerifyTimeout
}

// ResolvedHealthReportInterval returns the fleet-health re-publish interval,
// honoring the per-device override when set to a positive value and falling
// back to DefaultHealthReportInterval otherwise. It is always positive.
func (d Device) ResolvedHealthReportInterval() time.Duration {
	if d.HealthReportIntervalSeconds != nil && *d.HealthReportIntervalSeconds > 0 {
		return time.Duration(*d.HealthReportIntervalSeconds) * time.Second
	}
	return DefaultHealthReportInterval
}

// ResolvedLogMaxBytes returns the size at which the log file is rotated,
// honoring the per-device override when set to a positive value and falling
// back to DefaultLogMaxBytes otherwise. It is always positive.
func (d Device) ResolvedLogMaxBytes() int {
	if d.LogMaxBytes != nil && *d.LogMaxBytes > 0 {
		return *d.LogMaxBytes
	}
	return DefaultLogMaxBytes
}

// ResolvedLogMaxFiles returns how many rotated log files are kept, honoring the
// per-device override when set to a positive value and falling back to
// DefaultLogMaxFiles otherwise. It is always positive.
func (d Device) ResolvedLogMaxFiles() int {
	if d.LogMaxFiles != nil && *d.LogMaxFiles > 0 {
		return *d.LogMaxFiles
	}
	return DefaultLogMaxFiles
}

// MqttConnectTimeout returns the per-attempt MQTT connect timeout, honoring the
// per-device override when set and falling back to the documented default.
func (d Device) MqttConnectTimeout() time.Duration {
	if d.MqttConnectTimeoutSeconds != nil && *d.MqttConnectTimeoutSeconds > 0 {
		return time.Duration(*d.MqttConnectTimeoutSeconds) * time.Second
	}
	return utils.DefaultMqttConnectTimeout
}

// MqttSubscribeTimeout returns how long to wait for the broker's SUBACK before
// treating the connection attempt as failed, honoring the per-device override
// when set to a positive value and falling back to the documented default. It is
// always positive, so the bound can never be disabled by configuration.
func (d Device) MqttSubscribeTimeout() time.Duration {
	if d.MqttSubscribeTimeoutSeconds != nil && *d.MqttSubscribeTimeoutSeconds > 0 {
		return time.Duration(*d.MqttSubscribeTimeoutSeconds) * time.Second
	}
	return utils.DefaultMqttSubscribeTimeout
}

// sasTokenLifetimeOverrideStr is overridable via -ldflags for integration
// testing. When set to a valid, positive Go duration it forces the SAS token
// lifetime — and therefore the proactive-renewal cadence (see
// utils.SasTokenRenewMargin) — to a short, seconds-scale value so the renewal
// path can be exercised in seconds instead of the production hours. It is empty
// in production builds and, when set, takes precedence over the config-driven
// sas_token_lifetime_hours.
// Example: -ldflags "-X github.com/RewstApp/agent-smith-go/internal/agent.sasTokenLifetimeOverrideStr=90s"
var sasTokenLifetimeOverrideStr = ""

// SasTokenLifetime returns the lifetime of the Azure IoT Hub SAS token minted
// for each MQTT connection. An ldflags-injected override (integration builds
// only) wins when set; otherwise it honors the per-device
// sas_token_lifetime_hours when set to a positive value and falls back to
// utils.DefaultSasTokenLifetime.
func (d Device) SasTokenLifetime() time.Duration {
	if sasTokenLifetimeOverrideStr != "" {
		if lifetime, err := time.ParseDuration(sasTokenLifetimeOverrideStr); err == nil &&
			lifetime > 0 {
			return lifetime
		}
	}
	if d.SasTokenLifetimeHours != nil && *d.SasTokenLifetimeHours > 0 {
		return time.Duration(*d.SasTokenLifetimeHours) * time.Hour
	}
	return utils.DefaultSasTokenLifetime
}

type Plugin struct {
	Name           string `json:"name"`
	ExecutablePath string `json:"executable_path"`
}
