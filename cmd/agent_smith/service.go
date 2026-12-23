package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/syslog"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/RewstApp/agent-smith-go/plugins"
	"github.com/hashicorp/go-hclog"
)

const (
	// workerCount and messageQueueSize are the defaults applied when the device
	// config does not override them via worker_count / message_queue_size. The
	// effective values are resolved per cycle from the device config; see
	// agent.Device.ResolvedWorkerCount / ResolvedMessageQueueSize.
	workerCount         = agent.DefaultWorkerCount
	messageQueueSize    = agent.DefaultMessageQueueSize
	postbackHTTPTimeout = 30 * time.Second

	// defaultLatestReleaseUrl is the release endpoint the auto-updater queries.
	// Released builds always use it; an integration-test build can be pointed at
	// a stub endpoint instead (see agent.ResolveLatestReleaseUrl).
	defaultLatestReleaseUrl = "https://api.github.com/repos/rewstapp/agent-smith-go/releases/latest"

	postbackMaxAttempts      = agent.DefaultPostbackMaxAttempts
	postbackBaseRetryBackoff = agent.DefaultPostbackBaseRetryBackoff
	postbackMaxRetryBackoff  = agent.DefaultPostbackMaxRetryBackoff

	// maxNotificationPayloadBytes bounds how many bytes of a received message
	// payload are embedded in the AgentReceivedMessage notification forwarded to
	// plugins. Payloads at or below this size are sent verbatim (preserving the
	// existing behaviour for normal-sized messages); larger payloads are
	// summarised so a single oversized workflow message cannot inflate agent
	// memory or overflow the plugin RPC pipe.
	maxNotificationPayloadBytes = 4096
)

type errorResponse struct {
	Error string `json:"error"`
}

// engineThrottled is the error a postback attempt returns when the engine
// answered that it is overloaded rather than anything about the result: a 429,
// or a 503 carrying Retry-After (sc-132997). retryAfter is the wait the next
// attempt honours, already bounded: never below the delay the postback backoff
// would have waited for that attempt anyway, never above
// postbackMaxRetryBackoff, and the backoff's own delay when the engine named
// no time. INC-39353 was the engine throttling under persistence delays while
// every agent kept retrying on its own schedule; the header is the engine's
// half of the fix and this is the agent's.
type engineThrottled struct {
	status     int
	retryAfter time.Duration
	// fromHeader records whether the engine named the wait, for the log line.
	fromHeader bool
}

func (e *engineThrottled) Error() string {
	if e.fromHeader {
		return fmt.Sprintf(
			"postback throttled: status %d, engine asked to retry after %s",
			e.status, e.retryAfter,
		)
	}
	return fmt.Sprintf("postback throttled: status %d (no Retry-After)", e.status)
}

// RetryAfter implements retryLater for the spool flush.
func (e *engineThrottled) RetryAfter() time.Duration { return e.retryAfter }

// throttleWait reads a throttling answer: a 429 whatever it carries, or a 503
// with a Retry-After header that parses. The returned wait is the header's
// value bounded by the backoff schedule for the attempt that will follow
// attempt - floored at it so the header can only ever delay a retry, capped at
// postbackMaxRetryBackoff so a wrong or hostile value cannot hold a command
// worker for hours - or that schedule's own delay when there is no header.
func throttleWait(
	res *http.Response,
	baseBackoff time.Duration,
	attempt int,
) (wait time.Duration, fromHeader, throttled bool) {
	header, ok := utils.ParseRetryAfter(res.Header.Get("Retry-After"), time.Now())
	switch res.StatusCode {
	case http.StatusTooManyRequests:
	case http.StatusServiceUnavailable:
		if !ok {
			return 0, false, false
		}
	default:
		return 0, false, false
	}

	floor := postbackRetryBackoff(baseBackoff, postbackMaxRetryBackoff, attempt+1)
	if !ok {
		return floor, false, true
	}
	return utils.BoundRetryAfter(header, floor, postbackMaxRetryBackoff), true, true
}

func (svc *serviceContext) loadConfig() (agent.Device, error) {
	var device agent.Device

	// Read and parse the config file
	configFileBytes, err := os.ReadFile(svc.ConfigFile)
	if err != nil {
		return device, err
	}

	// Decode the config file
	err = json.Unmarshal(configFileBytes, &device)
	if err != nil {
		return device, err
	}

	if device.MqttQos != nil && *device.MqttQos > 1 {
		return device, fmt.Errorf("mqtt_qos must be 0 or 1; got %d", *device.MqttQos)
	}

	return device, nil
}

// validReleaseChannel is the saved release_channel as the service follows it
// (sc-129692): a value that is not a channel name would be followed as
// stable while being reported verbatim in the twin, so it is reported once
// at start and reset to stable, the way an invalid proxy_url is set aside.
// An empty value stays empty (ResolvedReleaseChannel reads it as stable).
func validReleaseChannel(saved string, logger hclog.Logger) string {
	if saved == "" {
		return ""
	}
	if err := agent.ValidateReleaseChannel(saved); err != nil {
		logger.Error("Ignoring the configured release_channel; following stable", "error", err)
		return agent.ReleaseChannelStable
	}
	return saved
}

// validUpdateWindow is the saved update_window as the service honours it
// (sc-132993): a value that does not parse would be read as any time while
// being reported verbatim, so it is reported once at start and cleared, the
// way an invalid release_channel is reset. A valid one is kept in its
// canonical form.
func validUpdateWindow(saved string, logger hclog.Logger) string {
	w, err := agent.ParseUpdateWindow(saved)
	if err != nil {
		logger.Error("Ignoring the configured update_window; updating at any time", "error", err)
		return ""
	}
	return w.String()
}

// validPostbackURL returns the saved postback_url template, or empty - the
// default, Rewst's path on rewst_engine_host - with one Error when it is not
// a valid template (sc-139472): a template that cannot build a URL would
// otherwise fail every postback. A valid one is named once, credentials
// masked, so where results go is in the log.
func validPostbackURL(saved string, logger hclog.Logger) string {
	saved = strings.TrimSpace(saved)
	if err := agent.ValidatePostbackURL(saved); err != nil {
		logger.Error(
			"Ignoring the configured postback_url; posting results to rewst_engine_host",
			"error", err,
		)
		return ""
	}
	if saved != "" {
		logger.Info("Command results are posted to postback_url", "postback_url",
			agent.RedactPostbackURL(saved))
	}
	return saved
}

// loadLog opens the agent's log file for appending through a size-bounded
// rotating writer. The log used to be a bare append-only *os.File that nothing
// ever rotated, truncated or swept, so on a long-lived endpoint it grew for the
// life of the installation and could fill the system volume - the same volume
// that holds the data directory, the postback spool and the OS. Every other
// file the agent writes there was already bounded; this was the last one that
// was not. See utils.RotatingFile for the rotation and failure semantics, and
// device.ResolvedLogMaxBytes / ResolvedLogMaxFiles for the bounds.
func (svc *serviceContext) loadLog(device agent.Device) (*utils.RotatingFile, error) {
	return utils.NewRotatingFile(
		svc.LogFile,
		int64(device.ResolvedLogMaxBytes()),
		device.ResolvedLogMaxFiles(),
		utils.DefaultFileMod,
		agentLoggerName,
	)
}

// agentLoggerName is the hclog logger name every line in the agent's log file
// carries. The rotating writer stamps its own diagnostics with the same name so
// they parse like the logger's lines; keeping it in one place means the two
// cannot drift apart.
const agentLoggerName = "agent_smith"

// sweepOrgId returns the org id whose directories the startup sweeps reclaim
// files from. The executor and the updater both derive their paths from the
// device config's org id, so the sweeps must use the same value; svc.OrgId (from
// the command line) is only a fallback for a config that omits it.
// resolvedUpdatesDir is the org's updates directory, or the one a test set.
func (svc *serviceContext) resolvedUpdatesDir(device agent.Device) string {
	if svc.updatesDir != "" {
		return svc.updatesDir
	}
	return agent.GetUpdatesDirectory(svc.sweepOrgId(device))
}

func (svc *serviceContext) sweepOrgId(device agent.Device) string {
	if device.RewstOrgId != "" {
		return device.RewstOrgId
	}
	return svc.OrgId
}

func (svc *serviceContext) Name() string {
	return agent.GetServiceName(svc.OrgId)
}

func (svc *serviceContext) Execute(
	stop <-chan struct{},
	running chan<- struct{},
) service.ServiceExitCode {
	// Create context to cancel running commands
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Load config
	device, err := svc.loadConfig()
	if err != nil {
		return service.ConfigError
	}

	// Configure the logger
	logFile, err := svc.loadLog(device)
	if err != nil {
		return service.LogFileError
	}
	defer func() {
		_ = logFile.Close()
	}()
	// Rotated copies are gzipped when log_compress is on (sc-132996); the
	// twin can change it while the service runs.
	logFile.SetCompress(device.LogCompress)
	svc.logWriter = logFile

	// The logger writes through a sink the syslog setting switches, so the
	// twin can turn forwarding to the system log on and off (sc-132991).
	svc.logSink = newLogSink(logFile, func(out io.Writer) (syslog.Syslog, error) {
		return syslog.New(svc.Name(), out)
	})
	logger := utils.ConfigureLogger(agentLoggerName, svc.logSink, device.LoggingLevel)

	// Migrate the data directory and config file to owner-only permissions for
	// installations that pre-date this hardening (sc-108849), so an endpoint
	// that never goes through install.go/update.go again (e.g. a service that
	// is just restarted) still gets corrected. This runs only now that
	// loadConfig has already proven this process can read svc.ConfigFile, so
	// it never touches permissions on an unvalidated path. Best effort: a
	// failure here must not prevent an otherwise-healthy agent from starting.
	//
	// Deliberately not calling utils.SecureDataDirectoryACL (the Windows ACL
	// lockdown) here: unlike the install/update migration, this runs with the
	// agent's own log file already open for writing (logFile above), and
	// SecureDataDirectoryACL resets ACLs recursively across every file in the
	// directory via icacls /T — including that open one. Relocking an
	// actively-open file's ACL from underneath the same process holding it is
	// what corrupted read/write access to it during integration testing.
	// EnsureSecureFile targets only the config file, which is not held open
	// past loadConfig, so it does not carry that risk.
	dataDir := filepath.Dir(svc.ConfigFile)
	if err := utils.EnsureSecureDir(dataDir); err != nil {
		logger.Warn("Failed to secure data directory", "path", dataDir, "error", err)
	}
	if err := utils.EnsureSecureFile(svc.ConfigFile); err != nil {
		logger.Warn("Failed to secure config file", "path", svc.ConfigFile, "error", err)
	}

	// Configure syslogger if needed
	if device.UseSyslog {
		if err := svc.logSink.SetSyslog(true); err != nil {
			// Neither platform's writer fails here any more (the Windows one
			// used to, on any event-source error, and this exit was the only
			// trace: an empty log file, sc-133002). Should one ever fail
			// again, say so in the file first.
			logger.Error("Failed to open the system log; the service cannot start", "error", err)
			return service.LogFileError
		}
	}
	defer func() {
		// Whether the config or the twin turned it on.
		if err := svc.logSink.SetSyslog(false); err != nil {
			logger.Error("Failed to close sys logger handle", "error", err)
		}
	}()

	// The settings in effect start as the config file has them; the device
	// twin can change some of them at run time (sc-129688). This also resolves
	// the postback retry budget, falling back to the documented defaults when
	// unset.
	// Outbound proxy (sc-129691): every connection resolves it the same way
	// (utils.ResolveProxy). An invalid proxy_url would otherwise fail every
	// connection cycle, so it is reported and set aside instead.
	// It is resolved here, at startup, and again only when the twin changes
	// proxy_url (sc-132991, validated before it is applied); everything that
	// dials reads the one in effect (currentProxy, liveProxy). This is the one
	// place an invalid saved value is handled.
	device.ReleaseChannel = validReleaseChannel(device.ReleaseChannel, logger)
	device.UpdateWindow = validUpdateWindow(device.UpdateWindow, logger)
	device.PostbackURL = validPostbackURL(device.PostbackURL, logger)
	device.MqttResultsTopic = validResultsTopic(device, logger)
	device = validTopics(device, logger)
	reportMisplacedPrivateKeys(device, logger)
	device.ProxyURL = strings.TrimSpace(device.ProxyURL)
	proxy, err := device.Proxy()
	if err != nil {
		logger.Error(
			"Ignoring the configured proxy_url; connecting as the environment says",
			"error", err,
		)
		device.ProxyURL = ""
		proxy, _ = utils.ResolveProxy("")
	}
	svc.proxyFn.Store(&proxy)
	if svc.HTTPClient != nil && svc.HTTPClient.Transport == nil {
		svc.HTTPClient.Transport = utils.ProxyTransportWithRoots(
			svc.liveProxy, postbackRoots(device, logger),
		)
	}
	if device.ProxyURL != "" {
		logger.Info(
			"Outbound connections go through a proxy",
			"proxy", utils.RedactURL(device.ProxyURL),
			"source", "proxy_url",
		)
	}

	svc.setLiveDevice(device)
	// The proxy_url a previous process went back from (sc-151162), so a
	// settings document that still names it is not tried again.
	svc.loadRevertedProxy(logger)
	svc.rootLogger = logger
	svc.reconfigure = make(chan struct{}, 1)
	svc.healthRetime = make(chan struct{}, 1)
	svc.settingsAcked = make(chan struct{}, 1)

	// Create the durable command journal so an inbound command is persisted
	// before it is acknowledged to the broker. Without it, paho sent the QoS 1
	// PUBACK the instant the subscribe callback returned - i.e. once the payload
	// sat in the in-memory queue - so up to message_queue_size commands could be
	// acknowledged-but-unexecuted at any moment, and a crash, OOM kill or power
	// loss in that window discarded all of them with no redelivery. See
	// commandJournal for why the acknowledgement cannot simply be held until
	// execution finishes.
	if svc.startedAt.IsZero() {
		svc.startedAt = time.Now()
	}
	svc.journal = newCommandJournal(
		filepath.Join(agent.GetDataDirectory(svc.OrgId), "command_journal"),
		resolveJournalMaxPending(),
		defaultJournalMaxAge,
	)

	// Create the durable postback spool so results that exhaust their in-line
	// retry budget are persisted and re-attempted on a later cycle instead of
	// being dropped.
	svc.spool = newPostbackSpool(
		filepath.Join(agent.GetDataDirectory(svc.OrgId), "postback_spool"),
		defaultSpoolMaxEntries,
		defaultSpoolMaxAge,
		defaultSpoolMaxAttempts,
		logger,
	)

	// Both age bounds run on clock evidence rather than the wall clock at the
	// moment of the decision (sc-119838). A backward step is reported once;
	// the cycle that found it expires nothing, and the evidence restarts in the
	// new timeline. The timer keeps the heartbeat current while the agent is
	// idle, so the next process knows how long this one actually ran.
	clockStepBack := func(what string) func(last, now time.Time) {
		return func(last, now time.Time) {
			logger.Error(
				"System clock stepped backwards; "+what+" expiry and pruning are suspended "+
					"for this cycle and time is measured from the new clock",
				"last_observed", last,
				"now", now,
				"step", last.Sub(now),
			)
		}
	}
	svc.journal.onClockStepBack = clockStepBack("command journal")
	svc.spool.onClockStepBack = clockStepBack("postback spool")
	// An integration build may shift the clock these two read (see
	// clockOffsetOverrideFileStr); a released build never does.
	if offset := resolveClockOffset(agent.GetDataDirectory(svc.OrgId)); offset != 0 {
		logger.Warn(
			"Clock offset override in effect for the command journal and postback spool",
			"offset", offset,
		)
		shifted := func() time.Time { return time.Now().Add(offset) }
		svc.journal.now = shifted
		svc.spool.now = shifted
	}
	utils.SafeGo(logger, func() {
		ticker := time.NewTicker(clockHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				svc.journal.observeClock()
				svc.spool.clock.observe()
			}
		}
	}, "scope", "clock_heartbeat")

	// The auto-updater runs while disable_auto_updates is false; the device
	// twin can turn it off and on again at run time (sc-129688), and change
	// the update window it waits for (sc-132993).
	svc.updateWake = make(chan struct{}, 1)
	svc.autoUpdate = newAutoUpdateControl(func() *agent.AutoUpdateRunner {
		updater := agent.NewUpdater(
			logger,
			&device,
			agent.ResolveLatestReleaseUrl(logger, svc.OrgId, defaultLatestReleaseUrl),
			device.GithubToken,
			func(path string, args []string) error {
				// The helper is detached and outlives this process, so it needs a
				// real file descriptor to inherit rather than the rotating writer.
				// A fresh append handle on the active log file gives it one; this
				// process closes its own copy once the child has started, and the
				// child keeps writing through its inherited copy. On Windows that
				// inherited handle blocks a rotation for as long as the helper runs
				// (rotation then degrades to appending and retries), and on
				// Linux/macOS a rotation during the helper's run leaves its output
				// in the rotated copy - both acceptable for a short-lived helper.
				out, err := logFile.OpenAppendHandle()
				if err != nil {
					return err
				}
				defer func() { _ = out.Close() }()
				return detachedCommand(path, args, out, out).Start()
			},
			svc, // the updater waits for in-flight commands before restarting us
			agent.WithLiveDevice(svc.currentDevice),
			agent.WithProxy(svc.liveProxy),
			agent.WithUpdateStatus(svc.recordUpdateStatus),
			agent.WithSettingsWake(svc.updateWake),
		)
		return agent.NewAutoUpdateRunner(
			logger,
			updater,
			agent.DefaultUpdateInterval(),
			agent.DefaultMaxRetries(),
			agent.DefaultBaseBackoff(),
		)
	})
	svc.autoUpdate.set(!device.DisableAutoUpdates)
	defer svc.autoUpdate.set(false)

	// Show header
	logger.Info(
		"Agent Smith started",
		"version",
		version.Version,
		"os",
		runtime.GOOS,
		"device_id",
		device.DeviceId,
		"logging_level",
		device.LoggingLevel,
	)

	defer func() {
		logger.Info("Service stopped")
	}()

	// Certificate expiry (sc-143994): a certificate within 30 days of
	// expiring, or expired, is named now, before the first connection, and
	// once a day after, by a reminder that lives as long as the service so a
	// reconnect never repeats it. Its stop joins it before the log closes.
	svc.certificates = configuredCertificates(device)
	defer svc.watchCertificates(ctx, logger)()

	notifier, err := plugins.LoadNotifer(device.Plugins, logFile, logger)
	if err != nil {
		logger.Warn("Failed to load plugin", "error", err)
	}
	defer func() {
		// Notification delivery is best effort at every call site, so a plugin that
		// dies mid-run would otherwise leave no trace at all. Surface the cumulative
		// counters once on the way out whenever anything went wrong.
		if stats := notifier.Stats(); stats != (plugins.NotifierStats{}) {
			logger.Warn(
				"Plugin notification health summary",
				"notify_failures", stats.NotifyFailures,
				"notify_timeouts", stats.NotifyTimeouts,
				"plugin_restarts", stats.Restarts,
				"restart_failures", stats.RestartFailures,
			)
		}

		notifier.Kill()
	}()

	loadedPlugins := notifier.Plugins()
	if len(loadedPlugins) == 1 {
		logger.Info("Plugin loaded", "plugin", loadedPlugins[0])
	} else if len(loadedPlugins) > 1 {
		logger.Info("Plugins loaded", "plugins", loadedPlugins)
	}

	// Create a channel for stopped signal. It is closed (never sent to) when a
	// stop is requested so that closing can never block the monitor goroutine.
	// A closed channel makes every select on <-stopped return immediately and
	// permanently, decoupling teardown timing from the reconnect backoff
	// schedule: a stop arriving while no runCycle is draining stopped (e.g.
	// during the time.After reconnect wait) is still honored at once.
	stopped := make(chan struct{})

	// Monitor the request for the stopped signal
	utils.SafeGo(logger, func() {
		select {
		case <-stop:
			close(stopped)
		case <-ctx.Done():
		}
	}, "scope", "stop_monitor")

	running <- struct{}{}
	_ = notifier.Notify("AgentStarted") // Best effort notification

	// Supervise the plugin subprocesses for the lifetime of the service. A plugin
	// that exits or crashes leaves its RPC client permanently broken, and because
	// every Notify call is best effort the loss of all status notifications would
	// otherwise be completely silent until the agent is restarted. Polling for
	// exits relaunches the plugin proactively instead of waiting for the next
	// notification, which on an idle agent may be a long way off. The monitor is
	// only started when a plugin actually loaded, so a deployment without plugins
	// keeps exactly its previous behaviour. Its stop channel is closed before the
	// deferred notifier.Kill (later defers run first), so the monitor can never
	// resurrect a plugin during teardown.
	if len(loadedPlugins) > 0 {
		monitorStopped := make(chan struct{})
		defer close(monitorStopped)

		utils.SafeGo(logger, func() {
			ticker := time.NewTicker(plugins.DefaultHealthCheckInterval)
			defer ticker.Stop()

			for {
				select {
				case <-monitorStopped:
					return
				case <-ticker.C:
					notifier.CheckHealth()
				}
			}
		}, "scope", "plugin_health_monitor")
	}

	// Reclaim script files left behind by previous runs that were killed before
	// their deferred cleanup could run (force-stop, host power loss, OOM kill).
	// Nothing else ever removes them, so without this sweep they accumulate for
	// the lifetime of the installation. It runs after the service has reported
	// itself running so a slow or crowded scripts directory can never delay
	// startup, and it is best effort by construction — failures are logged inside.
	// The org id is taken from the device config rather than the command line so
	// the swept directory is exactly the one the executor writes to.
	interpreter.SweepStaleScripts(
		agent.GetScriptsDirectory(svc.sweepOrgId(device)),
		interpreter.DefaultStaleScriptAge,
		logger,
	)

	// Reclaim the installer binaries the auto-updater downloaded for previous
	// updates. Download has to keep the file it created so the installer can be
	// executed, and the process that could delete it afterwards is the one the
	// installer replaces, so the only safe moment to remove it is a later start —
	// by which time an installer that is still running is far younger than the
	// age threshold and is left alone. Same placement and best-effort contract as
	// the script sweep above.
	agent.SweepStaleInstallers(
		agent.GetUpdatesDirectory(svc.sweepOrgId(device)),
		agent.DefaultStaleInstallerAge,
		logger,
	)

	// Agents released before the download moved into the org's own updates
	// directory left their installers in the shared system temp directory, where
	// nothing has ever removed them. Sweep that location too so an upgraded
	// endpoint reclaims the binaries it has been accumulating since it was
	// installed, rather than only stopping the growth from here on. The matcher
	// is the same conservative one — this agent's exact temp name pattern,
	// regular files only, a day old at minimum — which is what makes it safe to
	// point at a directory shared with the rest of the system.
	agent.SweepStaleInstallers(os.TempDir(), agent.DefaultStaleInstallerAge, logger)

	// The record of the last auto-update (sc-132989): reported in the health
	// object, and confirmed once this process subscribes when it is the
	// release the update helper is waiting on.
	svc.loadLastUpdate(svc.resolvedUpdatesDir(device), logger)

	rg := utils.ReconnectTimeoutGenerator{}

	for {
		// Wait for the timeout.
		if rg.Timeout() > 0 {
			wait := svc.reconnectWait(rg.Timeout())
			logger.Info("Reconnecting in", "timeout", wait)
			select {
			case <-stopped:
				svc.stopWorkers(cancel, logger)
				return 0
			case <-time.After(wait):
				logger.Info("Reconnecting...")
				_ = notifier.Notify("AgentStatus:Reconnecting") // Best effort notification
			}
		}

		// Move to the next timeout
		rg.Next()

		// A proxy_url no connection subscribed through within its trial goes
		// back to the previous proxy before the next connection (sc-151162).
		svc.revertExpiredProxyTrial(logger)

		// Each cycle starts from the settings in effect, so a worker count the
		// device twin changed takes effect here (sc-129688). A reconfigure
		// request still queued from before - the previous cycle ended for
		// another reason first - is satisfied by this snapshot, so it is
		// discarded rather than left to end the new cycle for nothing; one
		// made after the snapshot stays queued.
		select {
		case <-svc.reconfigure:
		default:
		}
		shouldReturn, clearBackoff, exitCode := svc.runCycle(
			ctx,
			svc.liveDeviceOr(device),
			logger,
			notifier,
			stopped,
		)
		if clearBackoff {
			rg.Clear()
			rg.Next()
		}
		if shouldReturn {
			svc.stopWorkers(cancel, logger)
			return exitCode
		}
	}
}

// workerExitTimeout bounds how long a stopping service waits for its command
// workers after cancelling them. Cancellation kills a running command's process
// group, so the wait is normally milliseconds; the bound only guards against a
// worker wedged somewhere that ignores the context.
const workerExitTimeout = 30 * time.Second

// startWorkers launches the command workers for one connection cycle. They take
// work from msgQueue until it is closed and drained, and they execute under the
// service ctx - not the cycle's - so a cycle that ends for a SAS renewal or a
// lost connection leaves a running command running and lets its result post
// back over HTTP, which needs no broker connection. Before this, every cycle
// end killed whatever was executing: with the default 24h token that was a
// routine kill of any long command once a day, and a kill on every connection
// blip (sc-118039). While an outgoing pool finishes its last commands the next
// cycle's pool is already receiving, so the live worker count can briefly reach
// twice worker_count; it cannot exceed that, because a pool exits as soon as its
// closed queue is drained. Only a service stop cancels commands: stopWorkers
// then waits on svc.workers for every pool to exit.
func (svc *serviceContext) startWorkers(
	ctx context.Context,
	msgQueue <-chan inboundMessage,
	count int,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	for i := range count {
		svc.workers.Add(1)
		go func() {
			defer svc.workers.Done()
			logger.Debug("Message worker started", "worker", i)
			for {
				select {
				case item, ok := <-msgQueue:
					if !ok {
						logger.Debug("Message worker stopped: queue closed", "worker", i)
						return
					}
					logger.Debug(
						"Message worker processing",
						"worker", i,
						"queue_length", len(msgQueue),
					)
					if svc.parkIfUpdatePending(item, logger) {
						continue
					}
					svc.processInboundGuarded(i, item, ctx, device, logger, notifier)
				case <-ctx.Done():
					logger.Debug("Message worker stopped: service stopping", "worker", i)
					return
				}
			}
		}()
	}
}

// stopWorkers cancels every running command (the only place that happens) and
// waits, bounded, for all worker pools to exit so the process does not leave
// with a postback in flight. A command cancelled here stays "started" in the
// journal, and the next process reports it to the engine as interrupted.
func (svc *serviceContext) stopWorkers(cancel context.CancelFunc, logger hclog.Logger) {
	cancel()
	done := make(chan struct{})
	go func() {
		svc.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(workerExitTimeout):
		logger.Warn(
			"Command workers did not exit before the stop deadline; exiting anyway",
			"timeout", workerExitTimeout,
		)
	}
}

// runCycle runs one MQTT connection attempt through to disconnect. It returns
// (shouldReturn, clearBackoff, exitCode): shouldReturn signals Execute to exit
// with exitCode; clearBackoff signals that a successful connection was
// established and the reconnect backoff should be reset.
//
// A fresh cycleCtx is derived from the parent ctx for each invocation and
// bounds only the cycle's own goroutines (spool flush, journal replay). The
// command workers deliberately do NOT run under it: a cycle ends for a SAS
// renewal or a lost connection far more often than for a service stop, and
// cancelling the workers there killed whatever command was executing and
// reported it as failed or interrupted (sc-118039). Workers run under the
// service ctx, drain the closed queue, and exit on their own; see
// startWorkers.
//
// Cleanup is guaranteed on all exit paths. The deferred teardown runs in LIFO
// order: MQTT teardown (Unsubscribe → Disconnect) first so no new messages
// arrive, then cycleCancel for the cycle-scoped goroutines, then close the
// queue so the workers finish what is queued and stop. Consolidating
// Unsubscribe and Disconnect in one defer ensures persistent (non-clean)
// Azure IoT Hub sessions don't retain server-side subscriptions across
// reconnects, which would re-deliver buffered messages and cause duplicate
// command execution.
func (svc *serviceContext) runCycle(
	ctx context.Context,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
	stopped <-chan struct{},
) (bool, bool, service.ServiceExitCode) {
	cycleCtx, cycleCancel := context.WithCancel(ctx)

	resolvedWorkerCount := device.ResolvedWorkerCount()
	resolvedQueueSize := device.ResolvedMessageQueueSize()

	// The queue's draining signal is raised at the very start of teardown (its
	// defer is registered last, so it runs first) to release the subscribe
	// callback if it is blocked applying back-pressure on a full queue.
	// Releasing the callback before the MQTT Unsubscribe/Disconnect is what
	// keeps teardown deadlock-free: paho dispatches messages on a single ordered
	// goroutine, so a permanently blocked callback would also stall the
	// UNSUBACK/disconnect handling. The queue itself is closed last, and only
	// once no producer can still be mid-send: cycleQueue holds a read lock for
	// the duration of every send and takes the write lock to close, with the
	// draining signal (raised without the lock) guaranteeing the readers let go
	// first. That ordering, not a recovered panic, is what makes a message
	// arriving at exactly the wrong moment an ordinary event (sc-119839); see
	// cycleQueue.
	queue := newCycleQueue(resolvedQueueSize)

	svc.startWorkers(ctx, queue.ch, resolvedWorkerCount, device, logger, notifier)
	defer func() {
		// End the cycle-scoped goroutines and stop feeding the workers. The
		// workers themselves are not cancelled: they run under the service ctx,
		// finish - or time out on their own per-command deadline - whatever they
		// are executing, post the result back over HTTP, drain what is still
		// queued, and exit when the closed queue is empty. Only the service
		// stopping cancels a running command (stopWorkers).
		cycleCancel()
		queue.close()
	}()

	// Create a channel to wait for lost connection
	lost := make(chan struct{}, 1)

	// The proxy in effect when the cycle starts; a proxy_url the twin changes
	// ends the cycle, so the next one connects through the new one.
	proxy := svc.currentProxy()
	opts, err := mqtt.NewClientOptions(device, proxy)
	if err != nil {
		logger.Error("Failed to create client options", "error", err)
		return true, false, service.GenericError
	}

	opts.SetAutoReconnect(false)
	// Record the broker of each attempt so the successful one can be logged
	// with its transport and proxy (sc-129691). paho tries the brokers in
	// order, one at a time, so the last attempt before CONNACK is the one that
	// connected.
	var attempted atomic.Pointer[url.URL]
	opts.SetConnectionAttemptHandler(func(broker *url.URL, tlsCfg *tls.Config) *tls.Config {
		attempted.Store(broker)
		return tlsCfg
	})
	// Acknowledge explicitly, after the message has been journaled, rather than
	// letting paho acknowledge on return from the subscribe callback. The
	// difference is what the PUBACK means: with auto-ack it meant "the payload is
	// in an in-memory queue"; now it means "the payload is on disk and will be
	// executed or reported even if this process dies". It also lets a message
	// that could not be accepted at all (journal failed while the cycle was
	// tearing down) stay unacknowledged so the broker redelivers it.
	opts.SetAutoAckDisabled(true)
	opts.OnConnectionLost = func(client mqtt.Client, err error) {
		logger.Error("Connection lost", "error", err)
		svc.recordConnectionError(err)
		svc.connectedAt.Store(0)
		lost <- struct{}{}
	}

	// IoT Hub's cloud-to-device topic, or a generic broker's
	// mqtt_command_topic (sc-139471).
	topic := device.CommandTopic()
	// Only IoT Hub has a device twin and a SAS token; a generic broker's cycle
	// skips the token renewal, its health reporter publishes to
	// mqtt_reported_topic instead of the twin (sc-143992), which carries the
	// version and channel too, and its runtime settings come from
	// mqtt_desired_topic (sc-143995).
	hasTwin := !device.GenericBroker()
	qos := byte(1)
	if device.MqttQos != nil {
		qos = *device.MqttQos
	}

	disconnectQuiesce := uint(mqtt.DefaultDisconnectQuiesce / time.Millisecond)
	client := mqtt.NewClient(opts)
	subscribed := false
	defer func() {
		if subscribed && client.IsConnected() {
			// Bounded rather than an open-ended Wait: against a black-holed
			// connection (packets dropped with no RST) the UNSUBACK never arrives
			// and an unbounded wait would hold teardown until keepalive plus ping
			// timeout elapsed, blowing the platform's stop deadline. The
			// unsubscribe is only an optimization against persistent sessions, so
			// exceeding the bound warns and falls through to Disconnect.
			token := client.Unsubscribe(topic)
			switch {
			case !token.WaitTimeout(utils.MqttUnsubscribeTimeout):
				logger.Warn(
					"Timed out waiting for unsubscribe; disconnecting anyway",
					"topic", topic,
					"timeout", utils.MqttUnsubscribeTimeout,
				)
			case token.Error() != nil:
				logger.Warn("Failed to unsubscribe", "topic", topic, "error", token.Error())
			}
		}
		client.Disconnect(disconnectQuiesce)
	}()

	// Bound the CONNACK wait as a backstop against a token that never resolves,
	// and make it interruptible so a stop issued mid-handshake is honored at once
	// instead of after the timeout. See utils.MqttConnectWaitMargin for why the
	// bound sits above paho's own ConnectTimeout. paho tries the brokers one
	// after another, each for up to ConnectTimeout, so the bound covers every
	// one of them: sized for a single attempt, a first broker that hangs (a
	// proxy that stalls the tunnel, a firewall that drops 8883 silently) used
	// it all up and the fallback was never tried (sc-129691).
	brokers := max(len(opts.Servers), 1)
	connectTimeout := device.MqttConnectTimeout()*time.Duration(brokers) +
		utils.MqttConnectWaitMargin
	connectStarted := time.Now()
	// Snapshot what a previous *process* left in the journal before this cycle
	// can receive anything. Replay acts only on this snapshot, minus every key
	// this process owns: an entry the current cycle accepts is already in a
	// worker's hands, and so is anything the previous cycle's workers are still
	// finishing. Listing it later, or replaying an owned key, would report a
	// running command as interrupted or enqueue a queued one a second time (run
	// 35745811929 did the former within a second of subscribing).
	replayFresh, replayExpired := svc.snapshotJournal(logger)

	token := client.Connect()
	switch mqtt.WaitToken(token, connectTimeout, stopped) {
	case mqtt.TokenTimedOut:
		logger.Error(
			"Failed to connect: timed out waiting for broker",
			"timeout", connectTimeout,
			"elapsed", time.Since(connectStarted),
		)
		return false, false, 0
	case mqtt.TokenInterrupted:
		logger.Info("Connect abandoned: service is stopping")
		_ = notifier.Notify("AgentStatus:Stopped") // Best effort notification
		return true, false, 0
	}
	if token.Error() != nil {
		logger.Error("Failed to connect", "error", token.Error())
		return false, false, 0
	}
	if broker := attempted.Load(); broker != nil {
		logger.Info(
			"Connected to the broker",
			"transport", mqtt.Transport(broker),
			"proxy", utils.DescribeProxy(mqtt.BrokerProxy(proxy, broker)),
		)
	}

	if hasTwin {
		base := svc.reportedBase()
		err = mqtt.UpdateReportedProperties(client, base, utils.MqttPublishTimeout)
		if err != nil {
			logger.Warn("Failed to update device twin reported properties", "error", err)
		} else {
			logger.Info(
				"Device twin reported properties updated",
				"agent_version", base.AgentVersion,
				"release_channel", base.ReleaseChannel,
			)
		}
	} else {
		svc.noteGenericBroker(device, logger)
	}

	// A service stop, or a reconfigure (sc-151163), replaces the retained
	// presence before the MQTT teardown above disconnects, and after
	// everything registered below: the reporter and the online presence are
	// joined by then, so nothing follows it. The clean DISCONNECT drops the
	// last will, so a reconfigure whose next connection cannot be made would
	// otherwise leave the presence saying online. A lost connection leaves
	// it to the last will.
	var offlineReason string
	if topic := device.StatusTopic(); topic != "" {
		defer func() {
			reason := offlineReason
			select {
			case <-stopped:
				reason = mqtt.StoppedReason
			default:
			}
			if reason != "" {
				announceOffline(client, topic, reason, logger)
			}
		}()
	}

	// Raised first during teardown (registered after the MQTT teardown defer so
	// it runs before it under LIFO) to unblock a back-pressured callback.
	defer queue.startDraining()

	// enqueueMessage applies back-pressure instead of dropping; see its doc for
	// the delivery guarantee and the single (loudly surfaced) teardown drop path.
	token = client.Subscribe(topic, qos, func(client mqtt.Client, msg mqtt.Message) {
		// A cancel request is acted on here, never queued behind the
		// commands it may be meant to stop (sc-132990).
		if svc.receiveCancel(ctx, msg, device, logger, notifier) {
			return
		}
		svc.receiveMessage(msg, queue, resolvedQueueSize, logger, notifier)
	})

	// paho puts no deadline on a subscribe token, so a broker that keeps the
	// connection open and answers PINGREQ but never sends SUBACK — a throttling
	// Azure IoT Hub, or a middlebox that half-opens the connection — used to park
	// the cycle here forever: connected, never subscribed, executing nothing, and
	// unable to reach the stop select below. The wait is now bounded and
	// stop-interruptible. A timeout is handled exactly like a subscribe error:
	// the cycle ends and the caller's reconnect backoff (deliberately not
	// cleared) governs the retry, so a throttling broker is backed off from
	// rather than hammered. subscribed stays false on both failure paths, so
	// teardown skips the unsubscribe a broker in this state would not answer
	// either.
	subscribeTimeout := device.MqttSubscribeTimeout()
	subscribeStarted := time.Now()
	switch mqtt.WaitToken(token, subscribeTimeout, stopped) {
	case mqtt.TokenTimedOut:
		logger.Error(
			"Failed to subscribe: timed out waiting for broker acknowledgement",
			"topic", topic,
			"timeout", subscribeTimeout,
			"elapsed", time.Since(subscribeStarted),
		)
		return false, false, 0
	case mqtt.TokenInterrupted:
		logger.Info("Subscribe abandoned: service is stopping", "topic", topic)
		_ = notifier.Notify("AgentStatus:Stopped") // Best effort notification
		return true, false, 0
	}
	// A refused subscription ends the cycle like any other failure, before
	// anything below can say the agent is reachable: online to the plugins and
	// on mqtt_status_topic, and an update confirmed that should be rolled back
	// (sc-149475).
	if err := mqtt.SubscribeError(token); err != nil {
		logger.Error("Failed to subscribe", "topic", topic, "error", err)
		if status := device.StatusTopic(); status != "" &&
			errors.Is(err, mqtt.ErrSubscriptionRefused) {
			announceOffline(client, status, mqtt.SubscriptionRefusedReason, logger)
		}
		return false, false, 0
	}
	subscribed = true
	// Results published to mqtt_results_topic (sc-143991) go through this
	// cycle's client from now until its teardown begins: registered after the
	// MQTT teardown above, this defer runs before Unsubscribe and Disconnect.
	results := &resultsClient{client: client}
	svc.resultsConn.Store(results)
	defer svc.resultsConn.CompareAndSwap(results, nil)

	logger.Info("Subscribed to messages", "topic", topic, "qos", qos)
	_ = notifier.Notify("AgentStatus:Online") // Best effort notification
	subscribedAt := time.Now()
	svc.connectedAt.Store(subscribedAt.UnixNano())
	// The update helper waiting on this release reads the confirmation
	// (sc-132989); it is written before the first health report so that
	// report already says how the update ended.
	svc.confirmUpdate(logger)
	// A proxy_url on trial that this cycle connected through is kept and
	// saved (sc-151162).
	svc.confirmProxyTrial(device.ProxyURL, logger)

	// Now that connectivity is restored, re-attempt any postbacks that were
	// spooled to disk when the engine was previously unreachable. Run it on a
	// cycle-scoped goroutine so it cannot block the connection loop or teardown.
	utils.SafeGo(logger, func() {
		svc.flushPostbackSpool(cycleCtx, device, logger, notifier)
	}, "scope", "postback_spool_flush")

	// Publish the fleet-health object for this connection and keep it current
	// while the cycle lasts (sc-129687). Cycle-scoped and off the connection
	// path: a slow twin publish can delay a health update, never a command.
	// The cycle joins it on the way out - after cancelling it - so a report in
	// flight when the service stops cannot write the health file or log after
	// the service has closed its log (the test suite's temp-dir cleanup caught
	// exactly that on Windows and macOS).
	// On a generic broker it publishes to mqtt_reported_topic, and with that
	// off still keeps health.json current for --diagnostic and the bundle.
	healthDone := make(chan struct{})
	utils.SafeGo(logger, func() {
		defer close(healthDone)
		svc.reportHealth(cycleCtx, client, notifier, logger, reportConnected)
		svc.healthLoop(cycleCtx, client, device, notifier, logger)
	}, "scope", "fleet_health")
	// The online presence on a generic broker's mqtt_status_topic
	// (sc-143992), off the connection path and joined for the same reasons.
	presenceDone := make(chan struct{})
	if topic := device.StatusTopic(); topic != "" {
		utils.SafeGo(logger, func() {
			defer close(presenceDone)
			announceOnline(
				cycleCtx, client, topic, subscribedAt,
				device.ResolvedHealthReportInterval(), logger,
			)
		}, "scope", "presence")
	} else {
		close(presenceDone)
	}
	// Runtime settings from the device twin (sc-129688): subscribe to the
	// desired properties, read the whole twin, and apply changes for the life
	// of the cycle. Cycle-scoped and joined like the health reporter. A
	// generic broker's agent takes them from the retained document on
	// mqtt_desired_topic instead (sc-143995).
	settingsDone := make(chan struct{})
	switch {
	case hasTwin:
		utils.SafeGo(logger, func() {
			defer close(settingsDone)
			svc.twinSettingsLoop(cycleCtx, client, device, logger)
		}, "scope", "twin_settings")
	case device.DesiredTopic() != "":
		utils.SafeGo(logger, func() {
			defer close(settingsDone)
			svc.desiredTopicLoop(cycleCtx, client, device, logger)
		}, "scope", "desired_settings")
	default:
		close(settingsDone)
	}
	defer func() {
		cycleCancel()
		<-healthDone
		<-presenceDone
		<-settingsDone
	}()

	// Replay commands a previous run accepted from the broker but never
	// finished - the acknowledged-but-unexecuted window this journal closes.
	// Cycle-scoped like the spool flush so it can neither block the connection
	// loop nor delay teardown; a replay that is still feeding the queue when the
	// cycle ends leaves the remaining entries journaled for the next one.
	utils.SafeGo(logger, func() {
		svc.replayJournal(
			cycleCtx,
			replayFresh,
			replayExpired,
			queue,
			resolvedQueueSize,
			device,
			logger,
			notifier,
		)
	}, "scope", "command_journal_replay")

	// Proactively renew the SAS token before Azure IoT Hub expires it. The token
	// minted for this connection is valid for device.SasTokenLifetime(); Azure
	// tears down the MQTT connection the instant it expires, which would surface
	// as an Error-level "Connection lost" (indistinguishable from a real fault)
	// and a forced reconnect on a fixed cadence. Instead we end this cycle
	// gracefully a safety margin ahead of expiry so the next cycle mints a fresh
	// token — keeping the connection effectively continuous and reserving the
	// "Connection lost" log for genuine faults. Like the lost-connection path it
	// clears the reconnect backoff so the fresh cycle starts promptly.
	// A generic broker has no SAS token, so its cycle has no renewal: the
	// nil channel never fires.
	tokenLifetime := device.SasTokenLifetime()
	renewAfter, renews := sasRenewal(device)
	var renew <-chan time.Time
	if renews {
		renewTimer := time.NewTimer(renewAfter)
		defer renewTimer.Stop()
		renew = renewTimer.C
	}

	select {
	case <-stopped:
		_ = notifier.Notify("AgentStatus:Stopped") // Best effort notification
		return true, true, 0
	case <-lost:
		_ = notifier.Notify("AgentStatus:Offline") // Best effort notification
		return false, true, 0
	case <-svc.reconfigure:
		// A worker count or proxy_url from the device twin, or from a generic
		// broker's settings document (sc-143995): end this cycle the
		// way a SAS renewal does, so the next one starts its pool at the new
		// size and connects through the proxy now in effect while this one's
		// workers finish what they are running (sc-129688, sc-132991).
		live := svc.liveDeviceOr(device)
		logger.Info(
			"Ending the connection cycle to apply new runtime settings",
			"worker_count", live.ResolvedWorkerCount(),
			"proxy_url", utils.RedactURL(live.ProxyURL),
		)
		_ = notifier.Notify("AgentStatus:Reconnecting") // Best effort notification
		offlineReason = mqtt.ReconfiguringReason
		return false, true, 0
	case <-renew:
		logger.Info(
			"Renewing SAS token before expiry",
			"token_lifetime", tokenLifetime,
			"renew_after", renewAfter,
		)
		_ = notifier.Notify("AgentStatus:Reconnecting") // Best effort notification
		return false, true, 0
	}
}

// buildReceivedMessageNotification builds the bounded "AgentReceivedMessage"
// notification string forwarded to plugins for a received payload. Payloads at
// or below maxNotificationPayloadBytes are embedded verbatim. Larger payloads
// are summarised as their total byte length plus a truncated prefix, so the
// resulting notification stays a fixed maximum size regardless of payload size —
// avoiding extra full-payload copies and the risk of overflowing the plugin RPC
// pipe.
func buildReceivedMessageNotification(payload []byte) string {
	const prefix = "AgentReceivedMessage:"

	if len(payload) <= maxNotificationPayloadBytes {
		return prefix + string(payload)
	}

	return fmt.Sprintf(
		"%s[truncated %d bytes] %s",
		prefix,
		len(payload),
		payload[:maxNotificationPayloadBytes],
	)
}

// inboundMessage is one command travelling from the subscribe callback to a
// worker. Key is its command-journal key, or empty when the message could not
// be journaled and is being carried in memory only.
type inboundMessage struct {
	Payload []byte
	Key     string
}

// receiveMessage is the subscribe callback: journal the payload, hand it to a
// worker, then acknowledge it to the broker.
//
// The order is the point. Azure IoT Hub redelivers a QoS 1 message it has not
// received a PUBACK for after a fixed one-minute lock, forever, without
// counting toward the delivery limit - so the acknowledgement cannot wait for
// execution (the default command timeout is thirty minutes). It also must not
// be sent before the command is safe: the auto-ack this replaced fired the
// moment the payload reached the in-memory queue, which is how a crash with a
// full queue lost every queued command. Writing the entry first makes the
// acknowledgement mean "durably accepted": if this process dies, the next
// start replays the entry.
//
// Outcomes:
//   - journaled and enqueued: acknowledged.
//   - journaled but the cycle is tearing down: acknowledged; the entry is
//     replayed on the next cycle. This used to be a drop.
//   - already journaled or completed (a redelivery, e.g. the broker resending
//     on reconnect a message whose PUBACK was lost): acknowledged, not enqueued.
//   - journal write failed: accepted in memory and acknowledged anyway, as
//     before this journal existed - a disk problem must not stop commands from
//     running - with the failure reported once per transition. If the cycle is
//     also tearing down there is nowhere to put it: it is left unacknowledged,
//     so the broker redelivers it, and that is counted.
func (svc *serviceContext) receiveMessage(
	msg mqtt.Message,
	queue *cycleQueue,
	queueSize int,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	payload := msg.Payload()
	item := inboundMessage{Payload: payload}

	if svc.journal != nil {
		key := journalKey(payload)
		existed, err := svc.journal.put(key, payload)
		switch {
		case err != nil:
			svc.recordJournalOutcome(err, logger, notifier)
		case existed:
			logger.Info(
				"Duplicate delivery acknowledged without execution",
				"key", key,
				"broker_dup_flag", msg.Duplicate(),
			)
			msg.Ack()
			return
		default:
			svc.recordJournalOutcome(nil, logger, notifier)
			item.Key = key
			svc.owned.Store(key, struct{}{})
		}
	}

	enqueued := svc.enqueueMessage(item, queue, queueSize, logger, notifier)
	if enqueued || item.Key != "" {
		msg.Ack()
	}
}

// recordJournalOutcome folds one journal write result into a once-per-
// transition report, the same "counted, not fatal" treatment the syslog
// forwarder and the log rotator give their own failures.
func (svc *serviceContext) recordJournalOutcome(
	err error,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	if err == nil {
		if svc.journalDegraded.CompareAndSwap(true, false) {
			logger.Info("Command journal recovered; inbound commands are durable again")
		}
		return
	}
	if svc.journalDegraded.CompareAndSwap(false, true) {
		logger.Error(
			"Command journal unavailable; inbound commands are accepted in memory only "+
				"and a crash before they finish would lose them",
			"error", err,
		)
		_ = notifier.Notify("AgentCommandJournalDegraded") // Best effort notification
	}
}

// enqueueMessage hands a received command to the worker queue, applying
// back-pressure rather than dropping. The subscribe callback (and thus this
// function) runs on paho's single ordered dispatch goroutine, and the caller
// acknowledges only after this returns, so blocking here stops the broker from
// considering the message delivered: when the queue is full the call waits until
// a worker frees a slot, and if the agent stays saturated paho's inbound buffer
// fills so the broker holds later messages instead of the agent discarding them.
//
// The escape is a command arriving while the cycle is tearing down (draining
// closed), selected so teardown can never deadlock on a full queue. A journaled
// command is not lost by it - the entry is replayed on the next cycle - and the
// caller still acknowledges it. Only a command that could not be journaled is
// lost from this process's point of view; it is left unacknowledged, which is
// what actually makes the broker redeliver it, and that case is surfaced
// loudly: an Error log, a cumulative counter, and a best-effort plugin
// notification.
//
// Returns true when the command was enqueued, false when it was not. The send
// itself cannot panic on a queue the cycle has closed: cycleQueue.send holds
// the queue's read lock for the duration and close waits for it (sc-119839).
func (svc *serviceContext) enqueueMessage(
	item inboundMessage,
	queue *cycleQueue,
	queueSize int,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) bool {
	if queue.send(item) {
		return true
	}
	return svc.rejectDuringDrain(item, queueSize, logger, notifier)
}

// rejectDuringDrain records a message that arrived while the cycle was tearing
// down. A journaled one is simply left for the next cycle's replay; an
// unjournaled one is counted and left unacknowledged so the broker redelivers.
func (svc *serviceContext) rejectDuringDrain(
	item inboundMessage,
	queueSize int,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) bool {
	if item.Key != "" {
		logger.Info(
			"Message received during shutdown; journaled for replay on the next connection",
			"key", item.Key,
		)
		return false
	}
	dropped := svc.droppedMessages.Add(1)
	logger.Error(
		"Message not accepted: received during shutdown and could not be journaled; "+
			"left unacknowledged so the broker redelivers it after its lock expires",
		"queue_size", queueSize,
		"unaccepted_total", dropped,
	)
	_ = notifier.Notify(
		fmt.Sprintf("AgentMessageDropped:shutdown (dropped_total=%d)", dropped),
	) // Best effort notification
	return false
}

// processInboundGuarded runs processInbound with per-message panic recovery.
// Because the payload is untrusted (received over MQTT), a malformed message,
// an unexpected nil, a plugin RPC fault, or any library panic on this path must
// not crash the process. Recovering per-message — rather than per-worker-loop —
// contains the fault to the single offending message and keeps the worker alive
// to process the next item, so the pool stays at full strength. The recovered
// value and a stack trace are logged at Error level (with the worker id) to aid
// diagnosis. Normal error returns are unaffected.
func (svc *serviceContext) processInboundGuarded(
	workerId int,
	item inboundMessage,
	ctx context.Context,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	defer utils.Recover(logger, "worker", workerId, "scope", "processMessage")
	// A command runs under the settings in effect when it starts: a timeout or
	// output ceiling the device twin changed applies from the next command on
	// (sc-129688).
	device = svc.liveDeviceOr(device)
	svc.executing.Add(1)
	defer svc.executing.Add(-1)
	svc.processInbound(item, ctx, device, logger, notifier)
}

// Executing implements agent.CommandActivity: the number of commands in flight.
func (svc *serviceContext) Executing() int {
	return int(svc.executing.Load())
}

// HoldNewCommands implements agent.CommandActivity: park every journaled
// command dequeued in the next d. A later call replaces the deadline.
func (svc *serviceContext) HoldNewCommands(d time.Duration) {
	svc.holdUntil.Store(time.Now().Add(d).UnixNano())
}

// ReleaseNewCommands implements agent.CommandActivity: lift the hold.
func (svc *serviceContext) ReleaseNewCommands() {
	svc.holdUntil.Store(0)
}

// commandsHeld reports whether an update is pending and new commands are to be
// parked rather than executed.
func (svc *serviceContext) commandsHeld() bool {
	until := svc.holdUntil.Load()
	return until != 0 && time.Now().UnixNano() < until
}

// parkIfUpdatePending leaves a journaled command for the restarted agent when
// an update is pending, and reports whether it did. The entry is still pending
// and not started, so the next process replays it exactly as if it had been
// queued when the old one died; ownership is released so that, if the restart
// never comes and the hold lapses, this process's next connection cycle replays
// it instead. An unjournaled command (the journal is failing) cannot be parked
// without losing it, so it runs; the update's wait covers it like any other.
func (svc *serviceContext) parkIfUpdatePending(item inboundMessage, logger hclog.Logger) bool {
	if item.Key == "" || !svc.commandsHeld() {
		return false
	}
	// A command a cancel reached is not parked: the worker skips it, and the
	// cancel keeps owning its entry until the cancelled result is posted
	// (sc-132990).
	if svc.commands.wasCancelled(postIDOf(item.Payload)) {
		return false
	}
	svc.owned.Delete(item.Key)
	logger.Info(
		"Holding queued command for the pending update; it runs after the restart",
		"key", item.Key,
	)
	return true
}

// processInbound brackets processMessage with the journal's lifecycle: the
// entry is marked started before execution begins, so a replay after a crash
// knows not to run the command a second time, and completed once the result
// has settled - delivered, spooled, or terminally dropped. An outcome that did
// not settle (the cycle was cancelled mid-way) leaves the entry as it is, and
// the next cycle's replay reports it as interrupted. A command a cancel
// request reached while it waited is skipped before any of that
// (sc-132990): the cancel posts its result and completes its entry.
func (svc *serviceContext) processInbound(
	item inboundMessage,
	ctx context.Context,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	run, ok := svc.commands.begin(ctx, postIDOf(item.Payload))
	if !ok {
		svc.skipCancelled(item, logger)
		return
	}
	defer run.end()

	journaled := item.Key != "" && svc.journal != nil
	if journaled {
		if err := svc.journal.markStarted(item.Key); err != nil {
			logger.Warn(
				"Failed to mark journaled command as started",
				"key", item.Key,
				"error", err,
			)
		}
	}

	settled := svc.runMessage(item.Payload, ctx, run, device, logger, notifier)

	if journaled && settled {
		if err := svc.journal.complete(item.Key); err != nil {
			logger.Warn("Failed to complete journaled command", "key", item.Key, "error", err)
		}
		svc.owned.Delete(item.Key)
	}
}

// processMessage parses, executes and posts back one command. It reports
// whether the command's outcome settled: true when the result was delivered,
// spooled, terminally dropped, or there was nothing to post back; false only
// when the cycle was cancelled before the outcome was known, in which case a
// journaled command is reported as interrupted on the next cycle rather than
// silently lost.
func (svc *serviceContext) processMessage(
	payload []byte,
	ctx context.Context,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) bool {
	run, ok := svc.commands.begin(ctx, postIDOf(payload))
	if !ok {
		return true
	}
	defer run.end()
	return svc.runMessage(payload, ctx, run, device, logger, notifier)
}

// runMessage is processMessage for a command already registered with
// svc.commands: it executes under run's context, which a cancel request
// cancels (sc-132990), and posts back under ctx, which only the service stop
// cancels - a cancelled command's result is still delivered.
func (svc *serviceContext) runMessage(
	payload []byte,
	ctx context.Context,
	run *runningCommand,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) bool {
	var message interpreter.Message
	err := message.Parse(payload)
	if err != nil {
		logger.Error("Parse failed", "error", err)
		// A payload that does not parse will not parse on replay either.
		return true
	}

	_ = notifier.Notify(
		buildReceivedMessageNotification(payload),
	) // Best effort notification

	// Execute the message
	resultBytes := message.Execute(
		svc.Executor,
		run.ctx,
		device,
		logger,
		svc.Sys,
		svc.Domain,
	)
	// From here a cancel request finds nothing to kill: the result is on its
	// way.
	run.end()
	// The command's heartbeat entry disappeared when Execute returned; wake
	// the twin reporter now rather than after the postback and its retries,
	// which can take a minute and a half against an unreachable engine.
	svc.kickHealth()

	// A command cut short by the cycle ending did not produce a result the
	// engine should trust; leave it for the replay to report.
	if ctx.Err() != nil {
		return false
	}

	// Skip if there is no post_id specified
	if message.PostId == "" {
		return true
	}

	// Skip postback if disabled in config (ignored when executor always posts back)
	if device.DisableAgentPostback && !svc.Executor.AlwaysPostback() {
		return true
	}

	return svc.sendPostbackWithRetry(ctx, &message, device, resultBytes, logger, notifier)
}

// replayJournal feeds the commands a previous run left in the journal back
// through the worker queue. Entries that had not started execute exactly as
// they would have; entries that had started are reported to the engine as
// interrupted rather than run again, because a partial first run of a
// non-idempotent script followed by a second full run is the failure mode
// at-least-once delivery is most often criticised for; entries older than the
// journal's max age - the broker would have expired them too - are reported
// and discarded.
// snapshotJournal lists what previous cycles left in the journal. It must run
// before the cycle can receive a message - before Connect - because
// replayJournal acts only on what it returns: anything journaled afterwards
// belongs to this cycle and is being handled by a worker.
func (svc *serviceContext) snapshotJournal(logger hclog.Logger) (fresh, expired []journalEntry) {
	if svc.journal == nil {
		return nil, nil
	}
	fresh, expired, err := svc.journal.pending()
	if err != nil {
		logger.Error("Failed to read the command journal for replay", "error", err)
		return nil, nil
	}
	return svc.notOwned(fresh), svc.notOwned(expired)
}

// notOwned drops the entries this process has accepted itself - queued,
// running, or posting back in a worker pool that may belong to the previous
// cycle - leaving only what a previous process left behind.
func (svc *serviceContext) notOwned(entries []journalEntry) []journalEntry {
	out := make([]journalEntry, 0, len(entries))
	for _, e := range entries {
		if _, live := svc.owned.Load(e.Key); live {
			continue
		}
		out = append(out, e)
	}
	return out
}

func (svc *serviceContext) replayJournal(
	ctx context.Context,
	fresh, expired []journalEntry,
	queue *cycleQueue,
	queueSize int,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	if svc.journal == nil || (len(fresh) == 0 && len(expired) == 0) {
		return
	}

	svc.journalExpired.Add(int64(len(expired)))
	for _, e := range expired {
		logger.Error(
			"Journaled command expired before it could run; discarding it",
			"key", e.Key,
			"received_at", e.ReceivedAt,
			"max_age", svc.journal.maxAge,
		)
		_ = notifier.Notify("AgentCommandExpired:" + e.Key) // Best effort notification
		if err := svc.journal.discard(e.Key); err != nil {
			logger.Warn("Failed to discard expired journal entry", "key", e.Key, "error", err)
		}
	}

	executed, interrupted, cancelled := 0, 0, 0
	for _, e := range fresh {
		if ctx.Err() != nil {
			break
		}
		if !e.CancelledAt.IsZero() {
			// A cancel request reached it before it started and the process
			// stopped before the cancelled result was posted (sc-132990).
			logger.Info(
				"Reporting a command cancelled before it started",
				"key", e.Key,
				"cancelled_at", e.CancelledAt,
			)
			svc.reportCancelled(ctx, e.Key, postIDOf(e.Payload), device, logger, notifier)
			cancelled++
			continue
		}
		if !e.StartedAt.IsZero() {
			svc.reportInterrupted(ctx, e, device, logger, notifier)
			interrupted++
			svc.journalInterrupted.Add(1)
			continue
		}
		logger.Info(
			"Replaying command a previous run accepted but never executed",
			"key", e.Key,
			"received_at", e.ReceivedAt,
		)
		item := inboundMessage{Payload: e.Payload, Key: e.Key}
		svc.owned.Store(e.Key, struct{}{})
		if !svc.enqueueMessage(item, queue, queueSize, logger, notifier) {
			svc.owned.Delete(e.Key)
			break // tearing down; the rest stay journaled for the next cycle
		}
		executed++
	}

	logger.Info(
		"Command journal replayed",
		"executed", executed,
		"reported_interrupted", interrupted,
		"reported_cancelled", cancelled,
		"expired", len(expired),
	)
}

// reportInterrupted tells the engine that a command started and did not
// finish, then completes the journal entry so it is not reported again.
func (svc *serviceContext) reportInterrupted(
	ctx context.Context,
	e journalEntry,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	var message interpreter.Message
	canReport := message.Parse(e.Payload) == nil &&
		message.PostId != "" &&
		(!device.DisableAgentPostback || svc.Executor.AlwaysPostback())

	logger.Error(
		"Command was interrupted by an agent stop after it had started; "+
			"reporting it to the engine instead of running it again",
		"key", e.Key,
		"post_id", message.PostId,
		"received_at", e.ReceivedAt,
		"started_at", e.StartedAt,
		"reported", canReport,
	)
	_ = notifier.Notify("AgentCommandInterrupted:" + e.Key) // Best effort notification

	settled := true
	if canReport {
		reason := fmt.Sprintf(
			"the agent stopped after starting this command at %s (received %s) and did not finish it",
			e.StartedAt.UTC().Format(time.RFC3339),
			e.ReceivedAt.UTC().Format(time.RFC3339),
		)
		result := interpreter.InterruptedResultBytes(logger, reason)
		settled = svc.sendPostbackWithRetry(ctx, &message, device, result, logger, notifier)
	}
	if settled {
		if err := svc.journal.complete(e.Key); err != nil {
			logger.Warn("Failed to complete interrupted journal entry", "key", e.Key, "error", err)
		}
	}
}

// postbackRetryBackoff computes the delay to wait before the given postback
// retry attempt. attempt is 1-based and counts the initial try, so the first
// backoff is paid before attempt 2; the uncapped schedule is base * 2^(attempt-2).
//
// The schedule is computed by utils.JitteredBackoff, which performs the doubling
// by iterated multiplication with an early exit at maxBackoff rather than the
// naive base * (1 << (attempt-2)) shift. That shift grows without bound and, for
// a large operator-configured postback_max_attempts, overflows int64 nanoseconds
// into a negative time.Duration — time.After then fires immediately and the retry
// loop busy-spins. Clamping to maxBackoff before any overflow can occur keeps
// every slot strictly positive and bounded, so raising the attempt count widens
// the total retry window without ever producing a negative, zero, or multi-day
// sleep. Up to ±25% jitter is applied to avoid synchronized retry storms across
// many agents. The same helper backs the auto-update retry schedule (see
// agent.DefaultUpdateMaxRetryBackoff).
func postbackRetryBackoff(base, maxBackoff time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = postbackBaseRetryBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = postbackMaxRetryBackoff
	}

	return utils.JitteredBackoff(base, maxBackoff, attempt-2)
}

// sendPostbackWithRetry posts the command result to the Rewst engine, retrying
// transient failures (network errors and 5xx responses) with exponential
// backoff. Non-retryable responses (2xx success, 400 "already fulfilled", and
// other 4xx errors) terminate the loop immediately. When all in-line attempts
// fail the result is not silently dropped: the failure is surfaced via a
// best-effort AgentPostbackFailed plugin notification and the result is spooled
// to disk for re-attempt on a later cycle.
func (svc *serviceContext) sendPostbackWithRetry(
	ctx context.Context,
	message *interpreter.Message,
	device agent.Device,
	resultBytes []byte,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) bool {
	maxAttempts, baseBackoff := svc.postbackBudget()
	if maxAttempts < 1 {
		maxAttempts = postbackMaxAttempts
	}
	if baseBackoff <= 0 {
		baseBackoff = postbackBaseRetryBackoff
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			backoff := postbackRetryBackoff(baseBackoff, postbackMaxRetryBackoff, attempt)
			// A throttled answer carries the wait the engine asked for, already
			// floored at this schedule's delay and capped at its ceiling.
			var throttled *engineThrottled
			if errors.As(lastErr, &throttled) {
				backoff = throttled.retryAfter
			}
			logger.Info(
				"Retrying postback",
				"post_id", message.PostId,
				"attempt", attempt,
				"max_attempts", maxAttempts,
				"backoff", backoff,
				"engine_asked", throttled != nil && throttled.fromHeader,
			)
			select {
			case <-ctx.Done():
				logger.Error(
					"Postback aborted before retry: context cancelled",
					"post_id", message.PostId,
					"attempts", attempt-1,
					"error", ctx.Err(),
				)
				return false
			case <-time.After(backoff):
			}
		}

		// Both failure outcomes retry in-line: whether the engine was unreachable
		// or rejected the request, another attempt is the right response while the
		// budget lasts. The distinction only matters to the spool flush, which has
		// other entries to get to.
		outcome, err := svc.attemptPostback(ctx, message, device, resultBytes, logger, attempt)
		if outcome == deliveryDone {
			return true
		}
		lastErr = err
	}

	// A budget exhausted only because the cycle was cancelled mid-way has not
	// settled anything; the journal will report the command as interrupted.
	if ctx.Err() != nil {
		return false
	}

	// All in-line attempts failed. Surface the failure beyond the log and, when a
	// spool is configured, persist the result for re-attempt on a later cycle so
	// a transient engine outage does not silently lose it.
	logger.Error(
		"Postback failed: all in-line retries exhausted",
		"post_id", message.PostId,
		"attempts", maxAttempts,
		"last_error", lastErr,
	)
	_ = notifier.Notify(
		fmt.Sprintf("AgentPostbackFailed:%s", message.PostId),
	) // Best effort notification

	if svc.spool == nil {
		logger.Error("Postback result dropped: no spool configured", "post_id", message.PostId)
		return true
	}

	entry := spoolEntry{
		PostId:    message.PostId,
		Result:    resultBytes,
		CreatedAt: time.Now(),
	}
	// A budget that ended on a throttle carries the engine's time into the
	// spool: without it the flush on the next cycle, which can start seconds
	// later, would knock inside the window the engine just named.
	var throttled *engineThrottled
	if errors.As(lastErr, &throttled) {
		entry.NextAttemptAt = entry.CreatedAt.Add(throttled.retryAfter)
	}
	if err := svc.spool.enqueue(entry); err != nil {
		logger.Error(
			"Postback result dropped: failed to spool for later delivery",
			"post_id", message.PostId,
			"error", err,
		)
		return true
	}

	logger.Warn(
		"Postback result spooled for later delivery",
		"post_id", message.PostId,
	)
	return true
}

// flushPostbackSpool re-attempts delivery of any command results whose in-line
// postback previously exhausted its retry budget and was spooled to disk. Each
// entry is given a single attempt per cycle: a success or permanent (4xx)
// rejection removes it from the spool, an unreachable engine leaves it (and the
// rest) for a later cycle, and an entry the engine rejects is passed over so the
// entries behind it still get their attempt. It is bound to the cycle context so
// it neither blocks the connection loop nor delays teardown — cycle cancellation
// aborts any in-flight request and stops the flush between entries.
//
// Abandoning an entry that exhausted its attempts is surfaced the same way an
// exhausted in-line retry budget is: a best-effort plugin notification, so the
// loss is visible outside the log file.
func (svc *serviceContext) flushPostbackSpool(
	ctx context.Context,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	if svc.spool == nil {
		return
	}

	deliver := func(entry spoolEntry) (deliveryOutcome, error) {
		msg := &interpreter.Message{PostId: entry.PostId}
		return svc.attemptPostback(ctx, msg, device, entry.Result, logger, 1)
	}
	abandon := func(entry spoolEntry, err error) {
		logger.Error(
			"Postback result abandoned: engine kept rejecting it",
			"post_id", entry.PostId,
			"attempts", entry.Attempts,
			"last_error", entry.LastError,
		)
		if notifier != nil {
			_ = notifier.Notify(
				fmt.Sprintf("AgentPostbackAbandoned:%s", entry.PostId),
			) // Best effort notification
		}
	}

	// A flush the engine throttled (429, or 503 with Retry-After; sc-132997)
	// names the time the next attempt may start. Waiting for it here and
	// running the flush again keeps the result's delivery inside this cycle - a
	// cycle lasts until the SAS renewal, hours away - while the wait itself,
	// bounded by postbackMaxRetryBackoff per answer, guarantees no attempt
	// lands before the engine's time. The wait ends with the cycle.
	for {
		retryAt := svc.spool.flush(ctx, deliver, abandon)
		if retryAt.IsZero() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryAt.Sub(svc.spool.now())):
		}
	}
}

// attemptPostback performs a single postback attempt and classifies the result
// (see deliveryOutcome). deliveryDone means no further attempt should be made —
// success, "already fulfilled", or a non-retryable 4xx. deliveryRetryEntry means
// the engine answered but would not take this request (5xx, or a body that could
// not be parsed). deliveryUnreachable means no answer arrived at all: a
// transport error, or a connection that broke while the response was being read.
// The returned error describes the failure for the caller's summary log.
//
// The reachable/unreachable split is what lets the spool flush tell an engine
// outage apart from one entry the engine refuses; do not collapse the two
// failure outcomes back into a single boolean.
func (svc *serviceContext) attemptPostback(
	ctx context.Context,
	message *interpreter.Message,
	device agent.Device,
	resultBytes []byte,
	logger hclog.Logger,
	attempt int,
) (deliveryOutcome, error) {
	// Results go to the generic broker's mqtt_results_topic instead, when one
	// is set (sc-143991): the same outcomes, so the retry and spool are shared.
	if topic := device.ResultsTopic(); topic != "" {
		return svc.attemptPublishResult(ctx, message, topic, resultBytes, logger, attempt)
	}

	postbackReq, err := message.CreatePostbackRequest(
		ctx,
		device,
		bytes.NewReader(resultBytes),
	)
	if err != nil {
		logger.Error(
			"Failed to create postback request",
			"post_id", message.PostId,
			"attempt", attempt,
			"error", err,
		)
		// Local and permanent: a request this message cannot build will not build
		// on a later cycle either.
		return deliveryDone, err
	}

	if attempt == 1 {
		logger.Info("Sending postback", "post_id", message.PostId, "url", postbackReq.URL)
	}

	res, err := svc.HTTPClient.Do(postbackReq)
	if err != nil {
		logger.Error(
			"Failed to send postback",
			"post_id", message.PostId,
			"attempt", attempt,
			"error", err,
		)
		// No answer at all — the engine is unreachable, not refusing this entry.
		return deliveryUnreachable, err
	}
	defer func() {
		if cerr := res.Body.Close(); cerr != nil {
			logger.Error("Failed to close response", "error", cerr)
		}
	}()

	bodyBytes, err := io.ReadAll(res.Body)
	if err != nil {
		logger.Error(
			"Failed to read postback response body",
			"post_id", message.PostId,
			"attempt", attempt,
			"error", err,
		)
		// The connection broke mid-response: the engine answered but the exchange
		// did not complete, so treat it as connectivity rather than rejection.
		return deliveryUnreachable, err
	}

	if res.StatusCode == http.StatusOK {
		logger.Info("Postback sent", "post_id", message.PostId, "attempt", attempt)
		if len(bodyBytes) > 0 {
			logger.Info("Received response", "data", string(bodyBytes))
		}
		return deliveryDone, nil
	}

	// A throttle is read before the body: it says the engine is overloaded,
	// nothing about this result, so it is neither the refusal a 429 with a JSON
	// body used to be read as (the result was dropped on the spot) nor the
	// rejection a 503 is counted as against a spooled entry. The wait it
	// carries is honoured by the retry loop and the spool flush (sc-132997).
	_, baseBackoff := svc.postbackBudget()
	if wait, fromHeader, throttled := throttleWait(res, baseBackoff, attempt); throttled {
		logger.Warn(
			"Postback throttled by the engine (will retry after the wait it asked for)",
			"post_id", message.PostId,
			"attempt", attempt,
			"status_code", res.StatusCode,
			"retry_after", wait,
			"engine_asked", fromHeader,
		)
		return deliveryThrottled, &engineThrottled{
			status:     res.StatusCode,
			retryAfter: wait,
			fromHeader: fromHeader,
		}
	}

	var response errorResponse
	parseErr := json.Unmarshal(bodyBytes, &response)

	if parseErr == nil && res.StatusCode == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(response.Error), "fulfilled") {
		logger.Info("Postback already sent", "post_id", message.PostId)
		return deliveryDone, nil
	}

	// 5xx responses (and any other unexpected non-2xx without a parseable body)
	// are treated as transient. 4xx responses with a parseable error body are
	// terminal — retrying a malformed request will not help.
	//
	// Transient is not the same as unreachable: the engine answered, so it is
	// plainly up and every other spooled entry may still be deliverable. This is
	// the case that used to be misread as an outage and stall the whole spool.
	retryable := res.StatusCode >= 500 || parseErr != nil

	if retryable {
		logger.Error(
			"Postback failed (will retry if attempts remain)",
			"post_id", message.PostId,
			"attempt", attempt,
			"status_code", res.StatusCode,
			"message", response.Error,
		)
		if parseErr != nil && len(bodyBytes) > 0 {
			logger.Error("Received error response", "data", string(bodyBytes))
		}
		return deliveryRetryEntry, fmt.Errorf(
			"postback failed: status %d: %s",
			res.StatusCode,
			response.Error,
		)
	}

	logger.Error(
		"Postback failed (non-retryable)",
		"post_id", message.PostId,
		"attempt", attempt,
		"status_code", res.StatusCode,
		"message", response.Error,
	)
	return deliveryDone, fmt.Errorf(
		"postback failed: status %d: %s",
		res.StatusCode,
		response.Error,
	)
}

func runService(params *serviceContext) {
	exitCode, _ := service.Run(params)
	os.Exit(exitCode)
}
