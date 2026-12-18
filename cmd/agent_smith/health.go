package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/plugins"
	"github.com/hashicorp/go-hclog"
)

// healthFileName is where the service leaves its last fleet-health object in
// the data directory, so --diagnostic can show what the twin was told without
// a channel to the running service.
const healthFileName = "health.json"

// healthSnapshot gathers the fleet-health object (sc-129687) from the counters
// the service already keeps: the journal's pending count and degraded flag,
// the spool's size and drops, the executors' outcomes, the plugins'
// supervision counters and the connection. Every counter is since process
// start.
func (svc *serviceContext) healthSnapshot(
	ctx context.Context,
	notifier plugins.NotifierWrapper,
	logger hclog.Logger,
) *mqtt.Health {
	now := time.Now()
	h := &mqtt.Health{
		ReportedAt:          now.UTC().Format(time.RFC3339),
		LastConnectionError: svc.connectionError(),
		Plugins:             []mqtt.PluginHealth{},
		Commands: mqtt.CommandHealth{
			Executing: svc.executing.Load(),
		},
	}
	if !svc.startedAt.IsZero() {
		h.UptimeSeconds = int64(now.Sub(svc.startedAt).Seconds())
	}
	if at := svc.connectedAt.Load(); at != 0 {
		h.ConnectedAt = time.Unix(0, at).UTC().Format(time.RFC3339)
	}
	if svc.journal != nil {
		h.Journal = mqtt.JournalHealth{
			Pending:          svc.journal.pendingCount(),
			Degraded:         svc.journalDegraded.Load(),
			ExpiredTotal:     svc.journalExpired.Load(),
			InterruptedTotal: svc.journalInterrupted.Load(),
		}
	}
	if svc.spool != nil {
		h.Spool = svc.spool.health()
	}
	if reporter, ok := svc.Executor.(interpreter.StatsReporter); ok {
		stats := reporter.ExecutionStats()
		h.Commands.CompletedTotal = stats.Completed
		h.Commands.TimedOutTotal = stats.TimedOut
		h.Commands.FailedTotal = stats.Failed
		h.Commands.CancelledTotal = stats.Cancelled
	}
	h.Commands.CancelledTotal += svc.cancelledQueued.Load()
	if notifier != nil {
		for _, p := range notifier.PluginStats() {
			h.Plugins = append(h.Plugins, mqtt.PluginHealth{
				Name:           p.Name,
				Restarts:       p.Restarts,
				NotifyFailures: p.NotifyFailures,
				NotifyTimeouts: p.NotifyTimeouts,
			})
		}
	}
	h.Process = svc.processHealth(ctx, logger)
	h.Update = svc.updateHealth()
	h.LastUpdate = svc.lastUpdateHealth()
	h.Certificates = certificateHealth(svc.certificates, svc.timeNow())
	return h
}

// recordUpdateStatus keeps what the auto-updater last learned (sc-132993); it
// rides on the next health report, and a change to it is a change the
// reporter publishes.
func (svc *serviceContext) recordUpdateStatus(status agent.UpdateStatus) {
	svc.updateStatusMu.Lock()
	defer svc.updateStatusMu.Unlock()
	svc.updateStatus = &status
}

// updateHealth is the health object's update section: the last check's
// outcome and the window in effect, nil while there is neither.
func (svc *serviceContext) updateHealth() *mqtt.UpdateHealth {
	window := svc.currentDevice().ResolvedUpdateWindow().String()
	svc.updateStatusMu.Lock()
	status := svc.updateStatus
	svc.updateStatusMu.Unlock()
	if status == nil && window == "" {
		return nil
	}
	u := &mqtt.UpdateHealth{Window: window}
	if status != nil {
		u.Available = status.Available
		u.Version = status.Version
		u.Skipped = status.Skipped
		if !status.CheckedAt.IsZero() {
			u.CheckedAt = status.CheckedAt.UTC().Format(time.RFC3339)
		}
		if !status.WindowOpensAt.IsZero() {
			u.WindowOpensAt = status.WindowOpensAt.Format(time.RFC3339)
		}
	}
	return u
}

// processHealth samples the agent process's own resource usage (sc-132992)
// under the host-query bound. A query that fails or overruns leaves its field
// zero with one Debug line: the report is informational, and a slow sample
// must never cost the publish it rides on.
func (svc *serviceContext) processHealth(
	ctx context.Context,
	logger hclog.Logger,
) *mqtt.ProcessHealth {
	sample := svc.sampleProcess
	if sample == nil {
		sample = agent.SampleProcessUsage
	}
	usage, err := sample(ctx)
	if err != nil {
		logger.Debug("Process resource usage partly unavailable", "error", err)
	}
	return &mqtt.ProcessHealth{
		RSSBytes:   usage.RSSBytes,
		CPUSeconds: usage.CPUSeconds,
		Goroutines: usage.Goroutines,
		Threads:    usage.Threads,
		OpenFiles:  usage.OpenFiles,
		Handles:    usage.Handles,
	}
}

// progressSnapshot gathers the running commands' heartbeats (sc-129689) from
// the executor, when it reports them. Never nil: an empty list is what clears
// the twin's view, including the list a previous process left behind.
func (svc *serviceContext) progressSnapshot() *mqtt.CommandsProgress {
	out := &mqtt.CommandsProgress{InFlight: []mqtt.CommandProgress{}}
	reporter, ok := svc.Executor.(interpreter.ProgressReporter)
	if !ok {
		return out
	}
	now := time.Now()
	for _, p := range reporter.InFlight() {
		out.InFlight = append(out.InFlight, mqtt.CommandProgress{
			PostID:         p.PostID,
			StartedAt:      p.StartedAt.UTC().Format(time.RFC3339),
			ElapsedSeconds: int64(now.Sub(p.StartedAt).Seconds()),
			StdoutBytes:    p.StdoutBytes,
			StderrBytes:    p.StderrBytes,
			LastOutputLine: p.LastOutputLine,
		})
	}
	return out
}

// kickHealth wakes the twin reporter without blocking, for a command that
// just finished: once nothing is running its entry should clear now, not at
// the next tick.
func (svc *serviceContext) kickHealth() {
	svc.healthMu.Lock()
	kick := svc.healthKick
	svc.healthMu.Unlock()
	if kick == nil {
		return
	}
	select {
	case kick <- struct{}{}:
	default:
	}
}

// recordConnectionError keeps the most recent connection-lost reason for the
// health object; an empty string clears it.
func (svc *serviceContext) recordConnectionError(err error) {
	svc.connErrMu.Lock()
	defer svc.connErrMu.Unlock()
	if err == nil {
		svc.lastConnectionError = ""
		return
	}
	svc.lastConnectionError = err.Error()
}

func (svc *serviceContext) connectionError() string {
	svc.connErrMu.Lock()
	defer svc.connErrMu.Unlock()
	return svc.lastConnectionError
}

// reportReason is why the reporter is being asked to publish; it decides what
// has to have changed for a publish to go out.
type reportReason int

const (
	// reportConnected is the publish after a subscribe: everything, always, so
	// the twin reflects this process whatever a previous one left there.
	reportConnected reportReason = iota
	// reportHealthTick is the health interval: publish when the counters
	// differ from the last object published (whichever reason published it).
	reportHealthTick
	// reportHeartbeat is the heartbeat interval: publish while anything runs,
	// since its elapsed time and output counts moved.
	reportHeartbeat
	// reportFinished is a command finishing: publish only once nothing runs
	// and the last publish still listed something, to clear the list at once.
	// A completion while other commands run waits for the heartbeat, so a
	// steady stream of short commands beside a long one cannot publish at the
	// spacing floor.
	reportFinished
	// reportSettings is a generic broker's settings document acknowledged
	// (sc-143995): publish, always, since settings_ack changed. The twin's
	// acknowledgements are published by twinSettingsLoop; a retained document
	// is replaced whole, so there it takes one publisher, or an older copy
	// could be the one that stays.
	reportSettings
)

// reportHealth publishes the current health object and the running commands
// to the device twin, or to a generic broker's mqtt_reported_topic
// (sc-143992), when the reason calls for it, and leaves a copy in the data
// directory for --diagnostic when the health or the set of running commands
// changed. A failed publish is a Warn: the report is informational and must
// never affect command handling. It reports whether it published.
//
// Three things differ on a generic broker. A publish that failed is tried
// again at the next tick even if the state has since returned to what was
// last published: the broker may hold the failed one, whose PUBACK alone was
// lost. The Warn is logged once until a publish succeeds. And health.json is
// written even then, as it was when such a broker was told nothing.
func (svc *serviceContext) reportHealth(
	ctx context.Context,
	client mqtt.Client,
	notifier plugins.NotifierWrapper,
	logger hclog.Logger,
	reason reportReason,
) bool {
	// A cycle that is already ending publishes nothing: the service may be
	// closing its log and the twin is about to be republished by the next
	// connection anyway.
	if ctx.Err() != nil {
		return false
	}
	// The cheap, in-memory checks come first; the health snapshot lists the
	// journal and spool directories under their locks and is taken only when
	// a publish is still possible.
	progress := svc.progressSnapshot()
	inFlight := len(progress.InFlight) > 0
	svc.healthMu.Lock()
	lastInFlight, failed := svc.lastInFlight, svc.publishFailed
	svc.healthMu.Unlock()
	switch reason {
	case reportHeartbeat:
		if !inFlight {
			return false
		}
	case reportFinished:
		// After a failed publish the clear waits for a tick rather than
		// retrying on every completion.
		if inFlight || !lastInFlight || failed {
			return false
		}
	}
	generic := svc.currentDevice().GenericBroker()
	retry := generic && failed
	health := svc.healthSnapshot(ctx, notifier, logger)
	props := svc.reportedBase()
	props.Health = health
	props.Commands = progress
	if reason == reportHealthTick {
		// A list the last publish left behind that no kick has cleared (the
		// clearing publish failed) counts as a change too, and so does a
		// release channel the twin changed since the file was written
		// (sc-129692): the file carries it, and --diagnostic --bundle copies
		// the file beside the config it must agree with.
		svc.healthMu.Lock()
		pendingClear := lastInFlight && !inFlight
		same := health.Same(svc.lastHealth) && !pendingClear && !retry &&
			props.ReleaseChannel == svc.lastFileChannel
		svc.healthMu.Unlock()
		if same {
			return false
		}
	}
	err := svc.publishReported(ctx, client, props, healthReportRID)
	svc.healthMu.Lock()
	svc.lastAttemptAt = time.Now()
	svc.publishFailed = err != nil
	svc.healthMu.Unlock()
	if err != nil {
		switch {
		case ctx.Err() != nil:
		case generic:
			if !svc.reportFailing.Swap(true) {
				logger.Warn(
					"Failed to publish the agent's state; trying again at each report",
					"topic", svc.currentDevice().ReportedTopic(),
					"error", err,
				)
			}
			svc.writeHealthFile(&props, logger)
		default:
			logger.Warn("Failed to update device twin fleet health", "error", err)
		}
		return false
	}
	if svc.reportFailing.Swap(false) {
		logger.Info(
			"The agent's state is published again",
			"topic", svc.currentDevice().ReportedTopic(),
		)
	}
	if ctx.Err() != nil {
		return false
	}
	ids, lines := postIDs(progress), lastLines(progress)
	svc.healthMu.Lock()
	// The file carries the channel too, so a twin-driven channel change
	// rewrites it even when the health object is unchanged (sc-129692), and
	// a running command's last output line moving rewrites it as well
	// (sc-133003): --diagnostic's Fleet Health and the bundle read the file,
	// and the bundle's proof that it withholds that line needs the file to
	// hold the line the twin was sent.
	fileChanged := reason == reportConnected || reason == reportSettings || retry ||
		!health.Same(svc.lastHealth) ||
		!slices.Equal(ids, svc.lastFileIDs) || !slices.Equal(lines, svc.lastFileLines) ||
		props.ReleaseChannel != svc.lastFileChannel
	svc.lastHealth = health
	svc.lastInFlight = inFlight
	if fileChanged {
		svc.lastFileIDs = ids
		svc.lastFileLines = lines
		svc.lastFileChannel = props.ReleaseChannel
	}
	svc.healthMu.Unlock()
	// The file is for --diagnostic, which shows the state at the last report;
	// rewriting it (two fsyncs) every heartbeat just to move elapsed_seconds
	// would compete with the journal and spool for the directory for nothing.
	if fileChanged {
		svc.writeHealthFile(&props, logger)
	}
	reported := "Device twin fleet health updated"
	if generic {
		reported = "Fleet health reported"
	}
	logger.Debug(
		reported,
		"journal_pending", health.Journal.Pending,
		"journal_degraded", health.Journal.Degraded,
		"spool_entries", health.Spool.Entries,
		"executing", health.Commands.Executing,
		"in_flight", len(progress.InFlight),
	)
	return true
}

// postIDs lists the running commands' post ids, in report order.
func postIDs(p *mqtt.CommandsProgress) []string {
	ids := make([]string, 0, len(p.InFlight))
	for _, c := range p.InFlight {
		ids = append(ids, c.PostID)
	}
	return ids
}

// lastLines is each running command's last output line, in the list's order.
func lastLines(p *mqtt.CommandsProgress) []string {
	lines := make([]string, 0, len(p.InFlight))
	for _, c := range p.InFlight {
		lines = append(lines, c.LastOutputLine)
	}
	return lines
}

func inFlightOrNone(p *mqtt.CommandsProgress) []mqtt.CommandProgress {
	if p == nil {
		return nil
	}
	return p.InFlight
}

// recentPublish reports whether a publish was attempted within the spacing
// floor, so two ticks that align (the 60 s health tick and the 30 s heartbeat
// do, every minute) do not send two PATCHes a few milliseconds apart.
func (svc *serviceContext) recentPublish() (bool, time.Duration) {
	svc.healthMu.Lock()
	defer svc.healthMu.Unlock()
	since := time.Since(svc.lastAttemptAt)
	return since < kickMinSpacing, kickMinSpacing - since
}

// healthLoop keeps the twin current for the life of the connection cycle: the
// health counters are re-checked every health interval and published when
// they changed, the running commands are republished every heartbeat
// interval while anything runs, and a command finishing publishes the
// clearing update at once. Publishes are spaced at least kickMinSpacing
// apart: a tick inside the floor is skipped (the next one comes), a kick
// inside it is deferred to the end of the floor rather than dropped, so the
// clearing update is coalesced, never lost.
func (svc *serviceContext) healthLoop(
	ctx context.Context,
	client mqtt.Client,
	device agent.Device,
	notifier plugins.NotifierWrapper,
	logger hclog.Logger,
) {
	kick := make(chan struct{}, 1)
	svc.healthMu.Lock()
	svc.healthKick = kick
	svc.healthMu.Unlock()
	defer func() {
		svc.healthMu.Lock()
		svc.healthKick = nil
		svc.healthMu.Unlock()
	}()
	healthInterval := device.ResolvedHealthReportInterval()
	healthTicker := time.NewTicker(healthInterval)
	defer healthTicker.Stop()
	heartbeatInterval := device.ResolvedCommandHeartbeatInterval()
	heartbeatTicker := time.NewTicker(heartbeatInterval)
	defer heartbeatTicker.Stop()
	var deferred *time.Timer
	var deferredC <-chan time.Time
	deferredReason := reportFinished
	defer func() {
		if deferred != nil {
			deferred.Stop()
		}
	}()
	// spaced reports now, or at the end of the spacing floor.
	spaced := func(reason reportReason) {
		if deferredC != nil {
			// Already waiting; the deferred publish reports the state then.
			// One for the settings goes out whatever else holds.
			if reason == reportSettings {
				deferredReason = reason
			}
			return
		}
		recent, wait := svc.recentPublish()
		if !recent {
			svc.reportHealth(ctx, client, notifier, logger, reason)
			return
		}
		deferredReason = reason
		deferred = time.NewTimer(wait)
		deferredC = deferred.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-healthTicker.C:
			if recent, _ := svc.recentPublish(); !recent {
				svc.reportHealth(ctx, client, notifier, logger, reportHealthTick)
			}
		case <-heartbeatTicker.C:
			if recent, _ := svc.recentPublish(); !recent {
				svc.reportHealth(ctx, client, notifier, logger, reportHeartbeat)
			}
		case <-kick:
			spaced(reportFinished)
		case <-svc.settingsAcked:
			spaced(reportSettings)
		case <-deferredC:
			deferredC = nil
			svc.reportHealth(ctx, client, notifier, logger, deferredReason)
		case <-svc.healthRetime:
			// The twin changed an interval (sc-132991): re-arm the ticker
			// whose interval changed, counting from now, so a shorter one
			// does not wait out the rest of the old period.
			live := svc.liveDeviceOr(device)
			if d := live.ResolvedHealthReportInterval(); d != healthInterval {
				healthInterval = d
				healthTicker.Reset(d)
			}
			if d := live.ResolvedCommandHeartbeatInterval(); d != heartbeatInterval {
				heartbeatInterval = d
				heartbeatTicker.Reset(d)
			}
			logger.Debug(
				"Twin reporter intervals in effect",
				"health_report_interval", healthInterval,
				"command_heartbeat_interval", heartbeatInterval,
			)
		}
	}
}

// kickMinSpacing is the least time between two twin publishes from this
// reporter, whatever triggered them.
const kickMinSpacing = time.Second

// healthDir is where the health file lives: the org's data directory, or the
// directory a test injected.
func (svc *serviceContext) healthDir() string {
	if svc.healthFileDir != "" {
		return svc.healthFileDir
	}
	return agent.GetDataDirectory(svc.OrgId)
}

// writeHealthFile leaves the health object in the data directory for
// --diagnostic. Best effort: a failure is logged at Debug and never retried.
func (svc *serviceContext) writeHealthFile(props *mqtt.ReportedProperties, logger hclog.Logger) {
	data, err := json.MarshalIndent(props, "", "  ")
	if err != nil {
		return
	}
	path := filepath.Join(svc.healthDir(), healthFileName)
	if err := utils.WriteFileAtomic(
		utils.NewFileSystem(),
		path,
		data,
		utils.DefaultFileMod,
	); err != nil {
		logger.Debug("Failed to write the fleet-health file", "path", path, "error", err)
	}
}

// readHealthFileFrom loads the reported properties the service last
// published (health and running commands) from the org's data directory dir,
// for --diagnostic and the bundle.
func readHealthFileFrom(dir string) (*mqtt.ReportedProperties, error) {
	data, err := utils.NewFileSystem().ReadFile(filepath.Join(dir, healthFileName))
	if err != nil {
		return nil, err
	}
	var props mqtt.ReportedProperties
	if err := json.Unmarshal(data, &props); err != nil {
		return nil, err
	}
	if props.Health == nil {
		return nil, errors.New("the fleet-health file carries no health object")
	}
	return &props, nil
}
