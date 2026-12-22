package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

// Runtime settings from the device twin (sc-129688). Rewst sets a desired
// property on the agent's twin; the agent validates it with the same rules as
// the matching CLI flag, applies it live where the component allows it and at
// the next safe point where it does not, rewrites the config file so a restart
// keeps it, and acknowledges every key under reported.settings_ack. A generic
// broker's agent takes the same settings, through the same allow-list and
// apply step, from a retained document on mqtt_desired_topic (sc-143995,
// desired_topic.go); only the transport differs.

// Acknowledgement statuses; see mqtt.SettingAck.
const (
	settingApplied     = "applied"
	settingRejected    = "rejected"
	settingUnsupported = "unsupported"
	settingCleared     = "cleared"
	// settingReverted is proxy_url's alone: a document that still names the
	// proxy the agent went back from (sc-151162, proxy_trial.go).
	settingReverted = "reverted"
)

// maxUnsupportedAcks bounds how many unknown keys one desired document can
// make the agent echo back, so a document full of junk cannot push the
// reported properties past IoT Hub's size limit.
const maxUnsupportedAcks = 32

// twinGetTimeout is how long the agent waits for the twin GET it sends on each
// connection before giving up on it for the cycle; PATCHes still apply.
const twinGetTimeout = 30 * time.Second

// runtimeSetting is one key on the allow-list: how to parse a desired value
// (validated like the CLI flag), read the value in effect, and set it. shown,
// when set, renders a value for the acknowledgement, which the hub stores and
// anyone who can read the twin sees: proxy_url's credentials are masked there.
type runtimeSetting struct {
	parse func(raw json.RawMessage) (any, error)
	get   func(d agent.Device) any
	set   func(d *agent.Device, v any)
	shown func(v any) any
}

// ackValue renders the value in effect for an acknowledgement.
func (s runtimeSetting) ackValue(d agent.Device) json.RawMessage {
	v := s.get(d)
	if s.shown != nil {
		v = s.shown(v)
	}
	return settingValue(v)
}

// runtimeSettings is the allow-list. The keys are the config file's own keys,
// so the file is rewritten under the same names.
var runtimeSettings = map[string]runtimeSetting{
	"logging_level": {
		parse: parseLoggingLevel,
		get: func(d agent.Device) any {
			if d.LoggingLevel == utils.Default {
				return string(utils.Info)
			}
			return string(d.LoggingLevel)
		},
		set: func(d *agent.Device, v any) { d.LoggingLevel = utils.LoggingLevel(v.(string)) },
	},
	"command_timeout_seconds": intSetting(
		"command-timeout-seconds",
		func(d agent.Device) int { return int(d.ResolvedCommandTimeout() / time.Second) },
		func(d *agent.Device, v *int) { d.CommandTimeoutSeconds = v },
	),
	"worker_count": {
		parse: func(raw json.RawMessage) (any, error) {
			n, err := parsePositiveSetting("worker-count", raw)
			if err != nil {
				return nil, err
			}
			if err := validateWorkerCount(n); err != nil {
				return nil, err
			}
			return n, nil
		},
		get: func(d agent.Device) any { return d.ResolvedWorkerCount() },
		set: func(d *agent.Device, v any) {
			n := v.(int)
			d.WorkerCount = &n
		},
	},
	"max_output_bytes": intSetting(
		"max-output-bytes",
		func(d agent.Device) int { return d.ResolvedMaxOutputBytes() },
		func(d *agent.Device, v *int) { d.MaxOutputBytes = v },
	),
	"postback_max_attempts": intSetting(
		"postback-max-attempts",
		func(d agent.Device) int { return d.ResolvedPostbackMaxAttempts() },
		func(d *agent.Device, v *int) { d.PostbackMaxAttempts = v },
	),
	"postback_base_retry_backoff_seconds": intSetting(
		"postback-base-retry-backoff-seconds",
		func(d agent.Device) int { return int(d.ResolvedPostbackBaseRetryBackoff() / time.Second) },
		func(d *agent.Device, v *int) { d.PostbackBaseRetryBackoffSeconds = v },
	),
	"disable_auto_updates": {
		parse: func(raw json.RawMessage) (any, error) {
			var b bool
			if err := json.Unmarshal(raw, &b); err != nil {
				return nil, errors.New("invalid disable_auto_updates: must be true or false")
			}
			return b, nil
		},
		get: func(d agent.Device) any { return d.DisableAutoUpdates },
		set: func(d *agent.Device, v any) { d.DisableAutoUpdates = v.(bool) },
	},
	// Applies from the next update check: the updater reads the live device
	// (agent.WithLiveDevice) when it resolves the release (sc-129692).
	"release_channel": {
		parse: func(raw json.RawMessage) (any, error) {
			var channel string
			if err := json.Unmarshal(raw, &channel); err != nil {
				return nil, errors.New("invalid release-channel: must be a string")
			}
			if err := agent.ValidateReleaseChannel(channel); err != nil {
				return nil, err
			}
			return channel, nil
		},
		get: func(d agent.Device) any { return d.ResolvedReleaseChannel() },
		set: func(d *agent.Device, v any) { d.ReleaseChannel = v.(string) },
	},
	// Applies at once: a change wakes an updater waiting for its window
	// (svc.wakeUpdater) and is read on every check (sc-132993). "" is any
	// time; the value is stored as written canonically ("02:00-04:00").
	"update_window": {
		parse: func(raw json.RawMessage) (any, error) {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return nil, errors.New("invalid update-window: must be a string")
			}
			w, err := agent.ParseUpdateWindow(text)
			if err != nil {
				return nil, err
			}
			return w.String(), nil
		},
		get: func(d agent.Device) any { return d.ResolvedUpdateWindow().String() },
		set: func(d *agent.Device, v any) { d.UpdateWindow = v.(string) },
	},
	// Applies at once: the log writer starts or stops compressing rotated
	// copies (sc-132996); turning it on also compresses the plain ones there.
	"log_compress": {
		parse: func(raw json.RawMessage) (any, error) {
			var b bool
			if err := json.Unmarshal(raw, &b); err != nil {
				return nil, errors.New("invalid log_compress: must be true or false")
			}
			return b, nil
		},
		get: func(d agent.Device) any { return d.LogCompress },
		set: func(d *agent.Device, v any) { d.LogCompress = v.(bool) },
	},
	// sc-132991. The reporter re-arms its tickers at once (svc.retimeHealth).
	"health_report_interval_seconds": intSetting(
		"health-report-interval-seconds",
		func(d agent.Device) int { return int(d.ResolvedHealthReportInterval() / time.Second) },
		func(d *agent.Device, v *int) { d.HealthReportIntervalSeconds = v },
	),
	"command_heartbeat_seconds": intSetting(
		"command-heartbeat-seconds",
		func(d agent.Device) int { return int(d.ResolvedCommandHeartbeatInterval() / time.Second) },
		func(d *agent.Device, v *int) { d.CommandHeartbeatSeconds = v },
	),
	// The log writer takes both at once; the next rotation uses them.
	"log_max_bytes": intSetting(
		"log-max-bytes",
		func(d agent.Device) int { return d.ResolvedLogMaxBytes() },
		func(d *agent.Device, v *int) { d.LogMaxBytes = v },
	),
	"log_max_files": intSetting(
		"log-max-files",
		func(d agent.Device) int { return d.ResolvedLogMaxFiles() },
		func(d *agent.Device, v *int) { d.LogMaxFiles = v },
	),
	// Applies at once: the logger's sink starts or stops forwarding to the
	// system log; the log file keeps every line either way.
	"syslog": {
		parse: func(raw json.RawMessage) (any, error) {
			var b bool
			if err := json.Unmarshal(raw, &b); err != nil {
				return nil, errors.New("invalid syslog: must be true or false")
			}
			return b, nil
		},
		get: func(d agent.Device) any { return d.UseSyslog },
		set: func(d *agent.Device, v any) { d.UseSyslog = v.(bool) },
	},
	// Validated like --proxy-url, then resolved with utils.ResolveProxy; ""
	// returns to the environment's proxy. Applied by ending the connection
	// cycle the way worker_count is, so the next connection dials through
	// it; the postback client and the updater read it per request. The ack
	// masks the credentials (utils.RedactURL); the config file keeps them.
	"proxy_url": {
		parse: func(raw json.RawMessage) (any, error) {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return nil, errors.New("invalid proxy-url: must be a string")
			}
			text = strings.TrimSpace(text)
			if _, err := utils.ResolveProxy(text); err != nil {
				return nil, err
			}
			return text, nil
		},
		get:   func(d agent.Device) any { return d.ProxyURL },
		set:   func(d *agent.Device, v any) { d.ProxyURL = v.(string) },
		shown: func(v any) any { return utils.RedactURL(v.(string)) },
	},
}

// intSetting is a positive-integer setting validated like its CLI flag.
func intSetting(
	flag string,
	get func(agent.Device) int,
	set func(*agent.Device, *int),
) runtimeSetting {
	return runtimeSetting{
		parse: func(raw json.RawMessage) (any, error) { return parsePositiveSetting(flag, raw) },
		get:   func(d agent.Device) any { return get(d) },
		set: func(d *agent.Device, v any) {
			n := v.(int)
			set(d, &n)
		},
	}
}

// parsePositiveSetting accepts a JSON integer that passes the CLI flag's
// rule (validatePositiveSetting). A string, a fraction, or a value too large
// to be a sensible count or duration is rejected.
func parsePositiveSetting(flag string, raw json.RawMessage) (int, error) {
	text := strings.TrimSpace(string(raw))
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: must be a positive integer", flag)
	}
	if n > math.MaxInt32 {
		return 0, fmt.Errorf("invalid %s: must be at most %d", flag, math.MaxInt32)
	}
	if err := validatePositiveSetting(flag, int(n)); err != nil {
		return 0, err
	}
	return int(n), nil
}

func parseLoggingLevel(raw json.RawMessage) (any, error) {
	var level string
	if err := json.Unmarshal(raw, &level); err != nil || level == "" ||
		!allowedLoggingLevels[level] {
		return nil, fmt.Errorf(
			"invalid logging-level: must be one of %s",
			getAllowedConfigLevelsString(", "),
		)
	}
	return level, nil
}

// settingValue renders a value for an acknowledgement.
func settingValue(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}

// desiredUpdate is the outcome of reading one desired document.
type desiredUpdate struct {
	version int64
	acks    map[string]mqtt.SettingAck
	// changed holds the keys whose value in effect changed, with the value to
	// write to the config file.
	changed map[string]json.RawMessage
	device  agent.Device
	// base is the device the document was read against: the settings in
	// effect before it.
	base agent.Device
	// full marks the whole desired state - a twin GET answer or a generic
	// broker's settings document - rather than a PATCH, so a key it leaves
	// out is no longer asked for.
	full bool
}

// liveSettings is the service's view of the settings in effect: the device as
// loaded from the config file and then changed by the twin. Everything that
// reads a setting the twin can change at run time reads it here.
type liveSettings struct {
	mu      sync.RWMutex
	device  agent.Device
	loaded  bool
	version int64
	// acks acknowledges the settings document a generic broker's
	// mqtt_desired_topic holds (sc-143995); nil on IoT Hub, whose hub keeps
	// the acknowledgements it was sent. Every reported document carries it, so
	// it is replaced whole and never changed in place.
	acks map[string]mqtt.SettingAck
}

// liveDeviceOr returns the settings in effect, or fallback before the service
// has loaded its configuration (tests drive the command path directly).
func (svc *serviceContext) liveDeviceOr(fallback agent.Device) agent.Device {
	svc.settings.mu.RLock()
	defer svc.settings.mu.RUnlock()
	if !svc.settings.loaded {
		return fallback
	}
	return svc.settings.device
}

// currentDevice is the settings in effect, for the updater.
func (svc *serviceContext) currentDevice() agent.Device {
	return svc.liveDeviceOr(agent.Device{})
}

// reportedBase is what every twin publish carries: the version in tag form
// ("v1.5.7", intentionally unlike the bare-number HTTP header and
// AGENT_SMITH_VERSION variable - the twin has always carried the release tag
// and Rewst-side consumers key on it; see version.Version / version.Number)
// and the auto-update channel in effect (sc-129692) - and, on a generic
// broker, whose retained document each publish replaces whole, the settings
// acknowledgements (sc-143995).
func (svc *serviceContext) reportedBase() mqtt.ReportedProperties {
	return mqtt.ReportedProperties{
		AgentVersion:   version.Version,
		ReleaseChannel: svc.currentDevice().ResolvedReleaseChannel(),
		SettingsAck:    svc.settingsAcks(),
	}
}

func (svc *serviceContext) setLiveDevice(d agent.Device) {
	svc.settings.mu.Lock()
	defer svc.settings.mu.Unlock()
	svc.settings.device = d
	svc.settings.loaded = true
	svc.PostbackMaxAttempts = d.ResolvedPostbackMaxAttempts()
	svc.PostbackBaseRetryBackoff = d.ResolvedPostbackBaseRetryBackoff()
}

// postbackBudget is the in-line postback retry budget in effect.
func (svc *serviceContext) postbackBudget() (int, time.Duration) {
	svc.settings.mu.RLock()
	defer svc.settings.mu.RUnlock()
	return svc.PostbackMaxAttempts, svc.PostbackBaseRetryBackoff
}

// parseDesired reads a desired document: its keys and its $version, 0 when it
// has none.
func parseDesired(payload []byte) (map[string]json.RawMessage, int64, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(payload, &doc); err != nil {
		return nil, 0, fmt.Errorf("the desired properties are not a JSON object: %w", err)
	}
	if doc == nil {
		return nil, 0, errors.New("the desired properties are not a JSON object: null")
	}
	var version int64
	if raw, ok := doc["$version"]; ok {
		if err := json.Unmarshal(raw, &version); err != nil {
			return nil, 0, fmt.Errorf("the desired properties carry an invalid $version: %w", err)
		}
	}
	return doc, version, nil
}

// readDesired validates a desired document against the settings in effect;
// full marks a whole-twin GET answer rather than a PATCH. It returns nil when
// the document is older than one already applied (a GET answer racing a
// PATCH, or a redelivery). Nothing is applied here.
func (svc *serviceContext) readDesired(payload []byte, full bool) (*desiredUpdate, error) {
	doc, version, err := parseDesired(payload)
	if err != nil {
		return nil, err
	}
	svc.settings.mu.RLock()
	current, applied := svc.settings.device, svc.settings.version
	svc.settings.mu.RUnlock()
	// A PATCH no newer than the last document applied is a redelivery or
	// arrived out of order. A whole-twin GET answer at the same version is
	// still applied: it is the complete desired state, so it fills in a PATCH
	// that was dropped (see twinSettingsLoop) and re-acknowledges every key on
	// reconnect, which repairs an acknowledgement the hub never stored. Only a
	// strictly older GET answer is skipped. A document without a $version is
	// applied but never moves the version back (applyDesired).
	if version != 0 && (version < applied || (!full && version == applied)) {
		return nil, nil
	}
	update := validateDesired(doc, version, current)
	update.full = full
	return update, nil
}

// validateDesired checks every key of a desired document against the
// allow-list and its flag's rule, and works out what current becomes with the
// valid ones set. Keys starting with $ are the document's own metadata.
func validateDesired(
	doc map[string]json.RawMessage,
	version int64,
	current agent.Device,
) *desiredUpdate {
	keys := make([]string, 0, len(doc))
	for k := range doc {
		if !strings.HasPrefix(k, "$") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	update := &desiredUpdate{
		version: version,
		acks:    map[string]mqtt.SettingAck{},
		changed: map[string]json.RawMessage{},
		device:  current,
		base:    current,
	}
	unsupported := 0
	for _, key := range keys {
		raw := doc[key]
		setting, ok := runtimeSettings[key]
		if !ok {
			if unsupported < maxUnsupportedAcks {
				update.acks[key] = mqtt.SettingAck{
					Status:         settingUnsupported,
					DesiredVersion: version,
					Detail:         "not a runtime setting; ignored",
				}
			}
			unsupported++
			continue
		}
		if string(raw) == "null" {
			update.acks[key] = clearedAck(setting, update.device, version)
			continue
		}
		value, err := setting.parse(raw)
		if err != nil {
			update.acks[key] = mqtt.SettingAck{
				Value:          setting.ackValue(update.device),
				Status:         settingRejected,
				DesiredVersion: version,
				Detail:         err.Error(),
			}
			continue
		}
		if setting.get(update.device) != value {
			setting.set(&update.device, value)
			update.changed[key] = settingValue(value)
		}
		update.acks[key] = mqtt.SettingAck{
			Value:          setting.ackValue(update.device),
			Status:         settingApplied,
			DesiredVersion: version,
		}
	}
	return update
}

// clearedAck acknowledges a desired property that was removed.
func clearedAck(setting runtimeSetting, device agent.Device, version int64) mqtt.SettingAck {
	return mqtt.SettingAck{
		Value:          setting.ackValue(device),
		Status:         settingCleared,
		DesiredVersion: version,
		Detail:         "desired property removed; the value in effect is kept",
	}
}

// applyDesired reads a desired document from the device twin and applies it
// (applyUpdate). It returns the acknowledgements to report, nil when there is
// nothing to report.
func (svc *serviceContext) applyDesired(
	ctx context.Context,
	payload []byte,
	full bool,
	logger hclog.Logger,
) map[string]mqtt.SettingAck {
	update, err := svc.readDesired(payload, full)
	if err != nil {
		logger.Warn("Ignored the device twin's desired properties", "error", err)
		return nil
	}
	if update == nil {
		logger.Debug("Desired properties already applied; ignored")
		return nil
	}
	return svc.applyUpdate(ctx, update, "the device twin", logger)
}

// applyUpdate applies a validated desired document; source names where it
// came from in the log. The new settings take effect for everything that
// reads them live (logging, the per-command timeout and output ceiling, the
// postback budget), the auto-updater is started or stopped, a worker-count
// change ends the connection cycle at its next safe point so the next cycle
// starts with the new pool (running commands finish; none is killed), and the
// config file is rewritten so a restart keeps the values. A proxy_url that
// changes how the agent reaches its broker is checked first and applied as a
// trial, saved only once a connection subscribes through it (sc-151162,
// screenProxyChange). It returns the acknowledgements to report.
func (svc *serviceContext) applyUpdate(
	ctx context.Context,
	update *desiredUpdate,
	source string,
	logger hclog.Logger,
) map[string]mqtt.SettingAck {
	trial := svc.screenProxyChange(ctx, update, logger)

	svc.settings.mu.Lock()
	svc.settings.device = update.device
	svc.settings.version = max(svc.settings.version, update.version)
	svc.PostbackMaxAttempts = update.device.ResolvedPostbackMaxAttempts()
	svc.PostbackBaseRetryBackoff = update.device.ResolvedPostbackBaseRetryBackoff()
	svc.settings.mu.Unlock()

	for key, ack := range update.acks {
		if ack.Status == settingRejected {
			logger.Warn(
				"Rejected a runtime setting from "+source+"; the value in effect is kept",
				"setting", key,
				"desired_version", update.version,
				"error", ack.Detail,
			)
		}
	}
	if len(update.changed) == 0 {
		return update.acks
	}

	changed := make([]string, 0, len(update.changed))
	for key := range update.changed {
		changed = append(changed, key)
	}
	sort.Strings(changed)
	// A proxy_url on trial stays out of the config file until a connection
	// subscribes through it (confirmProxyTrial).
	persist := update.changed
	if trial {
		persist = maps.Clone(update.changed)
		delete(persist, "proxy_url")
	}
	if len(persist) > 0 {
		if err := svc.persistSettings(persist); err != nil {
			saved := slices.DeleteFunc(slices.Clone(changed), func(key string) bool {
				_, ok := persist[key]
				return !ok
			})
			logger.Warn(
				"Applied runtime settings for this process but could not rewrite the config file; "+
					"a restart returns to the file's values",
				"settings", saved,
				"path", svc.ConfigFile,
				"error", err,
			)
			for _, key := range saved {
				ack := update.acks[key]
				ack.Detail = "applied for this process; the config file could not be updated: " +
					err.Error()
				update.acks[key] = ack
			}
		}
	}

	if slices.Contains(changed, "logging_level") && svc.rootLogger != nil {
		svc.rootLogger.SetLevel(hclog.LevelFromString(string(update.device.LoggingLevel)))
	}
	if slices.Contains(changed, "disable_auto_updates") && svc.autoUpdate != nil {
		svc.autoUpdate.set(!update.device.DisableAutoUpdates)
	}
	if slices.Contains(changed, "worker_count") {
		svc.requestReconfigure()
	}
	if slices.Contains(changed, "log_compress") && svc.logWriter != nil {
		svc.logWriter.SetCompress(update.device.LogCompress)
	}
	if slices.Contains(changed, "update_window") || slices.Contains(changed, "release_channel") {
		svc.wakeUpdater()
	}
	if slices.Contains(changed, "health_report_interval_seconds") ||
		slices.Contains(changed, "command_heartbeat_seconds") {
		svc.retimeHealth()
	}
	if (slices.Contains(changed, "log_max_bytes") || slices.Contains(changed, "log_max_files")) &&
		svc.logWriter != nil {
		// Both are positive once resolved, so this cannot fail.
		_ = svc.logWriter.SetLimits(
			int64(update.device.ResolvedLogMaxBytes()),
			update.device.ResolvedLogMaxFiles(),
		)
	}
	if slices.Contains(changed, "syslog") && svc.logSink != nil {
		if err := svc.logSink.SetSyslog(update.device.UseSyslog); err != nil {
			logger.Error("Failed to switch forwarding to the system log", "error", err)
			ack := update.acks["syslog"]
			ack.Detail = "the system log could not be opened; lines still reach the log file: " +
				err.Error()
			update.acks["syslog"] = ack
		}
	}
	if slices.Contains(changed, "proxy_url") {
		if trial {
			svc.startProxyTrial(
				update.base.ProxyURL,
				update.device.ProxyURL,
				update.version,
				logger,
			)
		} else {
			svc.cancelProxyTrial()
		}
		svc.applyProxy(update.device.ProxyURL, logger)
	}
	logger.Info(
		"Applied runtime settings from "+source,
		"settings", changed,
		"desired_version", update.version,
	)
	return update.acks
}

// persistSettings rewrites the config file with the changed keys, preserving
// every other key as written, through utils.WriteFileAtomic so a failed write
// or a power loss leaves the previous file byte-identical.
func (svc *serviceContext) persistSettings(changed map[string]json.RawMessage) error {
	if svc.ConfigFile == "" {
		return errors.New("no config file")
	}
	data, err := os.ReadFile(svc.ConfigFile)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	for key, value := range changed {
		doc[key] = value
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(utils.NewFileSystem(), svc.ConfigFile, out, utils.SecureFileMode)
}

// applyProxy puts a proxy_url the twin changed into effect (sc-132991): the
// postback client and the updater read it from their next request
// (liveProxy), and the connection cycle ends at its next safe point so the
// next one connects through it - the way a worker_count change does, with no
// running command killed. readDesired has already validated the value.
func (svc *serviceContext) applyProxy(raw string, logger hclog.Logger) {
	proxy, err := utils.ResolveProxy(raw)
	if err != nil {
		// Not reachable: the same check passed when the value was read.
		logger.Error("Ignoring the proxy_url from the device twin", "error", err)
		return
	}
	svc.proxyFn.Store(&proxy)
	if svc.HTTPClient != nil {
		// Pooled connections are keyed by proxy and never reused across a
		// change; closing them returns the sockets now.
		svc.HTTPClient.CloseIdleConnections()
	}
	if raw != "" {
		logger.Info(
			"Outbound connections go through a proxy from the next connection",
			"proxy", utils.RedactURL(raw),
			"source", "proxy_url",
		)
	} else {
		logger.Info(
			"proxy_url cleared; outbound connections use the environment's proxy settings " +
				"from the next connection",
		)
	}
	svc.requestReconfigure()
}

// currentProxy is the outbound proxy in effect, nil before Execute resolves
// it (MQTT then reads the environment).
func (svc *serviceContext) currentProxy() utils.ProxyFunc {
	if p := svc.proxyFn.Load(); p != nil {
		return *p
	}
	return nil
}

// liveProxy is a utils.ProxyFunc that asks the proxy in effect at each
// request, for the clients built once at startup - the postback client and
// the updater - so a proxy_url the twin changes reaches them without a
// restart (sc-132991).
func (svc *serviceContext) liveProxy(req *http.Request) (*url.URL, error) {
	proxy := svc.currentProxy()
	if proxy == nil {
		var err error
		if proxy, err = utils.ResolveProxy(""); err != nil {
			return nil, err
		}
	}
	return proxy(req)
}

// retimeHealth tells the twin reporter to re-read its intervals (sc-132991).
// Never blocks; with no reporter running the next one starts from the
// settings in effect anyway.
func (svc *serviceContext) retimeHealth() {
	if svc.healthRetime == nil {
		return
	}
	select {
	case svc.healthRetime <- struct{}{}:
	default:
	}
}

// wakeUpdater ends an auto-updater's wait for its update window so it checks
// again under the settings now in effect (sc-132993). Never blocks; a wake
// with nothing waiting is discarded by the next wait.
func (svc *serviceContext) wakeUpdater() {
	if svc.updateWake == nil {
		return
	}
	select {
	case svc.updateWake <- struct{}{}:
	default:
	}
}

// requestReconfigure asks the connection cycle to end at its next safe point
// so the next one starts with the settings now in effect. Never blocks.
func (svc *serviceContext) requestReconfigure() {
	if svc.reconfigure == nil {
		return
	}
	select {
	case svc.reconfigure <- struct{}{}:
	default:
	}
}

// twinEvent is one message the twin subscription delivered.
type twinEvent struct {
	topic   string
	payload []byte
}

// Twin request ids. The fleet-health reporter's reported PATCHes all carry
// healthReportRID; GETs and settings acknowledgements are numbered from
// twinRequestIDBase so an answer can be matched to what it answers.
const (
	healthReportRID   = "1"
	twinRequestIDBase = 1000
)

// ackResponseTimeout is how long an acknowledgement waits for the hub's
// answer before it is sent again, and the first retry delay; ackRetryMax caps
// the doubling. Variables so tests can shorten them.
var (
	ackResponseTimeout = 30 * time.Second
	ackRetryMax        = 10 * time.Minute
)

// twinSettingsLoop subscribes the connection to the twin's desired-properties
// PATCHes and responses, asks for the whole twin so a change made while the
// agent was offline is applied now, and applies every PATCH that follows, for
// the life of the connection cycle. Acknowledgements are re-sent until the hub
// answers one with a 2xx. A failure here is a Warn and leaves the command path
// untouched: the settings then stay what the config file says.
func (svc *serviceContext) twinSettingsLoop(
	ctx context.Context,
	client mqtt.Client,
	device agent.Device,
	logger hclog.Logger,
) {
	events := make(chan twinEvent, 64)
	// overflowed records a message paho delivered while the buffer was full;
	// wake makes the loop notice even if nothing else arrives. The flag is
	// consumed only when a GET can actually be sent, so a drop while a GET is
	// outstanding (even a dropped GET answer) still gets its own GET.
	var overflowed atomic.Bool
	wake := make(chan struct{}, 1)
	handler := func(topic string, payload []byte) {
		select {
		case events <- twinEvent{topic: topic, payload: payload}:
		default:
			// paho's delivery goroutine must not block.
			overflowed.Store(true)
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}
	if err := mqtt.SubscribeTwin(
		client,
		device.MqttSubscribeTimeout(),
		ctx.Done(),
		handler,
	); err != nil {
		if ctx.Err() == nil {
			logger.Warn(
				"Runtime settings from the device twin are unavailable on this connection",
				"error", err,
			)
		}
		return
	}
	logger.Info("Subscribed to device twin desired properties")

	nextRID := func() string {
		return strconv.FormatInt(svc.twinRequests.Add(1)+twinRequestIDBase, 10)
	}

	// The outstanding GET, if any.
	pending := ""
	getTimer := time.NewTimer(twinGetTimeout)
	defer getTimer.Stop()
	requestFull := func() {
		pending = nextRID()
		if err := mqtt.RequestTwin(client, pending, utils.MqttPublishTimeout); err != nil {
			if ctx.Err() == nil {
				logger.Warn("Failed to request the device twin", "error", err)
			}
			pending = ""
			return
		}
		getTimer.Reset(twinGetTimeout)
	}
	recoverOverflow := func() {
		if pending == "" && overflowed.CompareAndSwap(true, false) {
			logger.Warn("Device twin messages arrived faster than they were applied; " +
				"reading the whole twin again")
			requestFull()
		}
	}

	// Acknowledgements not yet confirmed by the hub, newest per key; ackRID is
	// the request id of the publish awaiting an answer.
	unconfirmed := map[string]mqtt.SettingAck{}
	ackRID := ""
	ackDelay := ackResponseTimeout
	ackTimer := time.NewTimer(time.Hour)
	ackTimer.Stop()
	defer ackTimer.Stop()
	sendAcks := func() {
		if len(unconfirmed) == 0 || ctx.Err() != nil {
			return
		}
		rid := nextRID()
		props := svc.reportedBase()
		props.SettingsAck = unconfirmed
		if err := svc.publishReported(ctx, client, props, rid); err != nil {
			if ctx.Err() == nil {
				logger.Warn(
					"Failed to acknowledge runtime settings in the device twin; retrying",
					"error", err,
					"retry_in", ackDelay,
				)
			}
			ackRID = ""
			ackTimer.Reset(ackDelay)
			ackDelay = min(2*ackDelay, ackRetryMax)
			return
		}
		ackRID = rid
		ackTimer.Reset(ackResponseTimeout)
	}
	acknowledge := func(acks map[string]mqtt.SettingAck) {
		if len(acks) == 0 {
			return
		}
		for key, ack := range acks {
			unconfirmed[key] = ack
		}
		ackDelay = ackResponseTimeout
		sendAcks()
	}

	requestFull()

	rejecting := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-getTimer.C:
			if pending != "" {
				logger.Warn(
					"The device twin did not answer the GET; desired properties apply as they change",
					"timeout",
					twinGetTimeout,
				)
				pending = ""
			}
		case <-ackTimer.C:
			// Unanswered or refused: send the acknowledgements again.
			ackRID = ""
			sendAcks()
		case ev := <-events:
			status, rid, isResponse := mqtt.ParseTwinResponse(ev.topic)
			switch {
			case mqtt.IsDesiredPatch(ev.topic):
				acknowledge(svc.applyDesired(ctx, ev.payload, false, logger))
			case !isResponse:
			case rid != "" && rid == pending:
				pending = ""
				getTimer.Stop()
				if status != 200 {
					logger.Warn("The device twin GET failed", "status", status)
					break
				}
				var doc mqtt.TwinDocument
				if err := json.Unmarshal(ev.payload, &doc); err != nil {
					logger.Warn("The device twin GET answer is not a twin document", "error", err)
					break
				}
				if len(doc.Desired) > 0 {
					acknowledge(svc.applyDesired(ctx, doc.Desired, true, logger))
				}
			case rid != "" && rid == ackRID:
				ackRID = ""
				if status/100 == 2 {
					clear(unconfirmed)
					ackDelay = ackResponseTimeout
					ackTimer.Stop()
					break
				}
				logger.Warn(
					"The device twin refused the settings acknowledgement; retrying",
					"status", status,
					"retry_in", ackDelay,
				)
				ackTimer.Reset(ackDelay)
				ackDelay = min(2*ackDelay, ackRetryMax)
			case rid == healthReportRID:
				// An answer to a fleet-health PATCH. A refusal (throttled, too
				// large) is logged once per streak of refusals.
				if status >= 300 {
					if !rejecting {
						logger.Warn(
							"The device twin rejected a reported-properties update",
							"status", status,
						)
					}
					rejecting = true
				} else {
					rejecting = false
				}
			default:
				logger.Debug(
					"Ignored a device twin answer to a request no longer awaited",
					"status", status,
					"rid", rid,
				)
			}
		}
		recoverOverflow()
	}
}

// publishReported publishes reported properties: through the test seam when
// one is set, to a generic broker's mqtt_reported_topic (sc-143992), otherwise
// to the hub's twin under the request id rid. The fleet-health reporter and
// the settings acknowledgements share it, so both publish the same way.
//
// On a generic broker the message is retained and replaces the last one
// whole, so props is every section the topic should keep; with the topic off
// nothing is published and nothing has failed. ctx's end abandons the wait
// for the broker's PUBACK.
func (svc *serviceContext) publishReported(
	ctx context.Context,
	client mqtt.Client,
	props mqtt.ReportedProperties,
	rid string,
) error {
	if svc.publishHealth != nil {
		return svc.publishHealth(client, props)
	}
	if live := svc.currentDevice(); live.GenericBroker() {
		topic := live.ReportedTopic()
		if topic == "" {
			return nil
		}
		return mqtt.PublishState(client, topic, props, utils.MqttPublishTimeout, ctx.Done())
	}
	return mqtt.UpdateReportedPropertiesRID(client, props, rid, utils.MqttPublishTimeout)
}

// autoUpdateControl starts and stops the auto-update runner as the
// disable_auto_updates setting changes. Stopping cancels a check or download
// in progress; an installer already launched is not recalled.
type autoUpdateControl struct {
	mu        sync.Mutex
	runner    *agent.AutoUpdateRunner
	newRunner func() *agent.AutoUpdateRunner
}

func newAutoUpdateControl(newRunner func() *agent.AutoUpdateRunner) *autoUpdateControl {
	return &autoUpdateControl{newRunner: newRunner}
}

func (c *autoUpdateControl) set(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case enabled && c.runner == nil:
		c.runner = c.newRunner()
		c.runner.Start()
	case !enabled && c.runner != nil:
		c.runner.Stop()
		c.runner = nil
	}
}
