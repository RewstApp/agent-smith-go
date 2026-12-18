package mqtt

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	mqtt "github.com/eclipse/paho.mqtt.golang"
)

type (
	Client  = mqtt.Client
	Message = mqtt.Message
	Token   = mqtt.Token
)

var NewClient = mqtt.NewClient

const DefaultDisconnectQuiesce time.Duration = 250 * time.Millisecond

// TokenWaitResult reports how a bounded wait on an MQTT token ended.
type TokenWaitResult int

const (
	// TokenCompleted means the broker answered (or the operation otherwise
	// resolved) before the deadline. The caller must still inspect Token.Error.
	TokenCompleted TokenWaitResult = iota
	// TokenTimedOut means the deadline elapsed with the token unresolved.
	TokenTimedOut
	// TokenInterrupted means the caller's interrupt channel fired first.
	TokenInterrupted
)

// WaitToken waits for an MQTT token to resolve, bounded by timeout and
// interruptible by the interrupt channel.
//
// paho's Token.Wait blocks until the broker responds or the TCP connection
// breaks, with no deadline and no way to abort. A broker that keeps the socket
// open and answers PINGREQ but stops responding to control packets — a
// throttling Azure IoT Hub, or a middlebox that half-opens the connection —
// therefore parks the caller indefinitely. Selecting on Token.Done alongside a
// timer and the caller's interrupt channel gives both a hard ceiling and prompt
// cancellation, so a wedged broker can never outlive the timeout and a service
// stop is never queued behind one.
//
// interrupt may be nil, in which case the wait is bounded but not interruptible.
//
// An already-resolved token deterministically wins over an already-pending
// interrupt: it is checked on its own first, before the blocking select. Leaving
// both to the same select would let Go pick a ready case at random, so a
// connection cycle racing a stop would abandon a completed operation only some
// of the time. Preferring the resolved token costs nothing — there is nothing to
// wait for, so the stop is not delayed, and the caller honors it at its next
// wait or at its select on the stop signal.
func WaitToken(token Token, timeout time.Duration, interrupt <-chan struct{}) TokenWaitResult {
	done := token.Done()

	select {
	case <-done:
		return TokenCompleted
	default:
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
		return TokenCompleted
	case <-interrupt:
		return TokenInterrupted
	case <-timer.C:
		return TokenTimedOut
	}
}

// subackFailure is the SUBACK return code for a subscription the broker
// refused (MQTT 3.1.1 section 3.9.3).
const subackFailure byte = 0x80

// ErrSubscriptionRefused is SubscribeError's answer for a subscription the
// broker refused.
var ErrSubscriptionRefused = errors.New(
	"the broker refused the subscription; check its access rules",
)

// SubscribeError says whether a completed Subscribe failed (sc-149475). A
// refusal is not in token.Error: paho completes the token without an error
// and leaves the return code in its result, so a caller that reads only the
// error takes a refused subscription for a working one. Every return code
// counts, not the one under the topic asked for, because paho files a
// "$share/group/topic" under "topic".
func SubscribeError(token Token) error {
	if err := token.Error(); err != nil {
		return err
	}
	granted, ok := token.(interface{ Result() map[string]byte })
	if !ok {
		return nil
	}
	for _, code := range granted.Result() {
		if code == subackFailure {
			return ErrSubscriptionRefused
		}
	}
	return nil
}

// NewClientOptions builds the client options for device. proxy is the outbound
// proxy the caller resolved once (sc-129691); nil means the environment.
func NewClientOptions(device agent.Device, proxy utils.ProxyFunc) (*mqtt.ClientOptions, error) {
	var (
		opts *mqtt.ClientOptions
		err  error
	)

	switch device.Broker {
	case agent.BrokerMQTT:
		opts, err = newGenericClientOptions(device, proxy)
	default:
		// Empty and "azure_iot_hub" - and, as before sc-139471, any other
		// value a config written by an older install may hold: config mode
		// refuses an unknown broker now, but a running endpoint keeps its
		// connection.
		opts, err = newAzureIotHubClientOptions(azureIotHubDevice{
			DeviceId:        device.DeviceId,
			Host:            device.AzureIotHubHost,
			SharedAccessKey: device.SharedAccessKey,
			TokenLifetime:   device.SasTokenLifetime(),
			Proxy:           proxy,
		})
	}

	if err != nil {
		return nil, err
	}

	// Explicitly own the connect timeout instead of relying on paho's implicit
	// 30s default, so reconnect timing stays predictable across paho upgrades.
	// See utils.DefaultMqttConnectTimeout for the value and rationale.
	opts.SetConnectTimeout(device.MqttConnectTimeout())

	// Explicitly configure keepalive/ping behavior rather than relying on paho's
	// implicit defaults, so a marginal connection is detected and the reconnect
	// loop is triggered within a bounded, predictable time. See
	// utils.DefaultMqttKeepAlive / utils.DefaultMqttPingTimeout for the rationale.
	opts.SetKeepAlive(utils.DefaultMqttKeepAlive)
	opts.SetPingTimeout(utils.DefaultMqttPingTimeout)

	return opts, nil
}

type ReportedProperties struct {
	AgentVersion string `json:"agent_version"`
	// ReleaseChannel is the auto-update channel in effect (sc-129692), so
	// Rewst can see which ring a device is on; empty omits it (an older agent).
	ReleaseChannel string `json:"release_channel,omitempty"`
	// Health is the agent's own view of its state (sc-129687): the command
	// backlog and the journal's condition, the postback spool and what it has
	// dropped, the notification plugins' supervision counters, the command
	// outcomes and the connection. Every counter is since process start. nil
	// omits the object, which is what the first publish of an older agent sent.
	Health *Health `json:"health,omitempty"`
	// Commands carries the running commands' progress heartbeats (sc-129689).
	// The service sends it on every publish, empty when nothing runs, so the
	// list a previous process left behind is always overwritten; nil (an older
	// agent, or a health file written by one) omits the object.
	Commands *CommandsProgress `json:"commands,omitempty"`
	// SettingsAck acknowledges the desired properties the agent was sent, one
	// entry per key (sc-129688). IoT Hub merges reported properties key by
	// key, so a PATCH carrying some keys leaves the others' acknowledgements
	// in place; nil omits the object.
	SettingsAck map[string]SettingAck `json:"settings_ack,omitempty"`
}

// CommandsProgress is the device twin's running-commands object.
type CommandsProgress struct {
	InFlight []CommandProgress `json:"in_flight"`
}

// CommandProgress is one running command's heartbeat: the output counts are
// bytes produced, which keep growing past the output ceiling.
type CommandProgress struct {
	PostID         string `json:"post_id"`
	StartedAt      string `json:"started_at"`
	ElapsedSeconds int64  `json:"elapsed_seconds"`
	StdoutBytes    int64  `json:"stdout_bytes"`
	StderrBytes    int64  `json:"stderr_bytes"`
	LastOutputLine string `json:"last_output_line"`
}

// Health is the device twin's fleet-health object. The JSON shape is a
// documented contract (README "Fleet Health in the Device Twin"); a field is
// added, never renamed.
type Health struct {
	ReportedAt          string         `json:"reported_at"`
	UptimeSeconds       int64          `json:"uptime_seconds"`
	ConnectedAt         string         `json:"connected_at,omitempty"`
	LastConnectionError string         `json:"last_connection_error"`
	Journal             JournalHealth  `json:"journal"`
	Spool               SpoolHealth    `json:"spool"`
	Plugins             []PluginHealth `json:"plugins"`
	Commands            CommandHealth  `json:"commands"`
	// Process is what the agent process itself costs the endpoint
	// (sc-132992). Same ignores it, as it ignores the clock fields: it moves
	// on every sample, so it rides along on the next publish something else
	// causes instead of causing one. nil omits it (an older agent, or a health
	// file written by one).
	Process *ProcessHealth `json:"process,omitempty"`
	// Update is what the auto-updater last learned (sc-132993): whether the
	// release its channel points at is newer, which one, the update window in
	// effect and, while it waits for that window, when it opens. nil until a
	// check has run and no window is set.
	Update *UpdateHealth `json:"update,omitempty"`
	// LastUpdate is how the last auto-update ended (sc-132989): verified,
	// rolled back to the previous release, or still waiting. nil until an
	// auto-update has been recorded on this endpoint.
	LastUpdate *LastUpdateHealth `json:"last_update,omitempty"`
	// Certificates are the client and CA certificates the configuration
	// holds (sc-143994): a generic broker's mqtt_client_cert_pem (its leaf
	// and any intermediates) and mqtt_ca_pem, and postback_ca_pem while
	// results are posted over HTTPS. Always sent, empty when there are none,
	// so a list an earlier configuration left in the device twin, which
	// merges what it is sent, is cleared. Each entry is a fact that changes
	// once (expired, not yet valid); the days left are the reader's to
	// derive from not_after, so the passing of days causes no publish. nil
	// in a health file an older agent wrote.
	Certificates []CertificateHealth `json:"certificates"`
}

// CertificateHealth is one certificate in the health object's certificates
// list: its subject, its role (client, client_intermediate, broker_ca or
// postback_ca), its expiry in RFC 3339 UTC, whether it has expired, and
// whether its validity has yet to begin by the agent's clock.
type CertificateHealth struct {
	Subject     string `json:"subject"`
	Role        string `json:"role"`
	NotAfter    string `json:"not_after"`
	Expired     bool   `json:"expired"`
	NotYetValid bool   `json:"not_yet_valid,omitempty"`
}

// LastUpdateHealth is the record of the last verified update: the versions
// on both sides, when it reached its outcome (RFC 3339) and the outcome -
// pending, updated, rolled_back or rollback_failed - with the reason for a
// rollback, and what started it: auto or manual (sc-141247), absent in a
// record an older helper wrote.
type LastUpdateHealth struct {
	From    string `json:"from"`
	To      string `json:"to"`
	At      string `json:"at,omitempty"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	Trigger string `json:"trigger,omitempty"`
}

// sameLastUpdate compares two update records.
func sameLastUpdate(a, b *LastUpdateHealth) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// UpdateHealth is the auto-updater's view for the fleet-health object.
type UpdateHealth struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Window    string `json:"window,omitempty"`
	// WindowOpensAt (RFC 3339) is present only while a newer release waits
	// for the window.
	WindowOpensAt string `json:"window_opens_at,omitempty"`
	// CheckedAt (RFC 3339) is when the last check answered; absent before
	// the first. Same sets it aside like the other clock fields.
	CheckedAt string `json:"checked_at,omitempty"`
	// Skipped is set when Version is the release the last auto-update to
	// failed and was rolled back from (sc-132989): it is not installed again
	// until a newer one appears.
	Skipped bool `json:"skipped,omitempty"`
}

// sameUpdate compares two update objects without their check time.
func sameUpdate(a, b *UpdateHealth) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.CheckedAt, y.CheckedAt = "", ""
	return x == y
}

// ProcessHealth is the agent process's own resource usage at the time of the
// report. A field whose query failed is zero; open_files is reported on Linux
// and macOS and handles on Windows, the other omitted.
type ProcessHealth struct {
	RSSBytes   uint64  `json:"rss_bytes"`
	CPUSeconds float64 `json:"cpu_seconds"`
	Goroutines int     `json:"goroutines"`
	Threads    int32   `json:"threads"`
	OpenFiles  int32   `json:"open_files,omitempty"`
	Handles    int32   `json:"handles,omitempty"`
}

type JournalHealth struct {
	Pending          int   `json:"pending"`
	Degraded         bool  `json:"degraded"`
	ExpiredTotal     int64 `json:"expired_total"`
	InterruptedTotal int64 `json:"interrupted_total"`
}

type SpoolHealth struct {
	Entries         int   `json:"entries"`
	DroppedExpired  int64 `json:"dropped_expired"`
	DroppedCapacity int64 `json:"dropped_capacity"`
	DroppedAttempts int64 `json:"dropped_attempts"`
	DroppedCorrupt  int64 `json:"dropped_corrupt"`
	// NextAttemptAt is the RFC 3339 time before which the spool flush will not
	// attempt an entry, because the engine answered one with a throttle (429,
	// or 503 with Retry-After; sc-132997). Absent while no such pause is in
	// force.
	NextAttemptAt string `json:"next_attempt_at,omitempty"`
}

type PluginHealth struct {
	Name           string `json:"name"`
	Restarts       int64  `json:"restarts"`
	NotifyFailures int64  `json:"notify_failures"`
	NotifyTimeouts int64  `json:"notify_timeouts"`
}

type CommandHealth struct {
	Executing      int32 `json:"executing"`
	CompletedTotal int64 `json:"completed_total"`
	TimedOutTotal  int64 `json:"timed_out_total"`
	// FailedTotal counts commands that could not be run at all (script not
	// written or verified, shell not started); a command interrupted by a
	// service stop is counted by none of these - the journal replay reports
	// it as interrupted.
	FailedTotal int64 `json:"failed_total"`
	// CancelledTotal counts commands a cancel request stopped (sc-132990):
	// killed while they ran, or reached while they waited and never run.
	CancelledTotal int64 `json:"cancelled_total"`
}

// Same reports whether two health objects describe the same state once the
// fields that change on every tick (the report time, the uptime and the
// process's resource usage) are set aside, so the reporter publishes on
// change and not on the clock.
func (h *Health) Same(other *Health) bool {
	if h == nil || other == nil {
		return h == other
	}
	if h.ConnectedAt != other.ConnectedAt ||
		h.LastConnectionError != other.LastConnectionError ||
		h.Journal != other.Journal ||
		h.Spool != other.Spool ||
		h.Commands != other.Commands ||
		!sameUpdate(h.Update, other.Update) ||
		!sameLastUpdate(h.LastUpdate, other.LastUpdate) ||
		!slices.Equal(h.Certificates, other.Certificates) ||
		len(h.Plugins) != len(other.Plugins) {
		return false
	}
	for i := range h.Plugins {
		if h.Plugins[i] != other.Plugins[i] {
			return false
		}
	}
	return true
}

// UpdateReportedProperties publishes reported properties to the Azure IoT Hub
// device twin, waiting at most timeout for the publish to resolve.
//
// The wait is bounded because this publish sits between connect and subscribe on
// the connection path: a broker that accepts the connection but stops answering
// control packets would otherwise wedge the cycle here, before the agent has
// subscribed to anything. A timeout is reported as an error like any other
// publish failure; the caller already treats a failed twin update as non-fatal.
// A non-positive timeout falls back to utils.MqttPublishTimeout so the wait can
// never be unbounded.
func UpdateReportedProperties(
	client mqtt.Client,
	props ReportedProperties,
	timeout time.Duration,
) error {
	return UpdateReportedPropertiesRID(client, props, "1", timeout)
}

// UpdateReportedPropertiesRID is UpdateReportedProperties under the request id
// rid, so the hub's answer on the twin response topic can be matched to this
// publish (sc-129688).
func UpdateReportedPropertiesRID(
	client mqtt.Client,
	props ReportedProperties,
	rid string,
	timeout time.Duration,
) error {
	payload, err := json.Marshal(props)
	if err != nil {
		return fmt.Errorf("failed to marshal reported properties: %w", err)
	}

	if timeout <= 0 {
		timeout = utils.MqttPublishTimeout
	}

	topic := "$iothub/twin/PATCH/properties/reported/?$rid=" + rid
	token := client.Publish(topic, 0, false, payload)
	if !token.WaitTimeout(timeout) {
		return fmt.Errorf("timed out after %v waiting to publish reported properties", timeout)
	}
	if token.Error() != nil {
		return fmt.Errorf("failed to publish reported properties: %w", token.Error())
	}

	return nil
}
