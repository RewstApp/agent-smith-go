package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

// Auto-update rollback (sc-132989). The --update helper the auto-updater
// starts is the release it downloaded, and until now it stopped the service,
// swapped the binary, started it and exited without knowing whether the new
// agent worked: a release that crashed on its first connect or never
// subscribed left the endpoint offline until a fix shipped and was pulled.
// The helper now keeps the binary it replaces, waits for the new agent to
// subscribe, and reinstalls the previous one when it does not. Since
// sc-141247 a manual --update does the same when given --verify-update, and
// the rollback puts config.json back too.

const (
	// updateVerifyPollInterval is how often the helper re-reads the update
	// record and the service state while it waits.
	updateVerifyPollInterval = time.Second
	// updateVerifyMaxExits is how many times the new release may be seen to
	// stop before the helper gives up on it: one that keeps crashing will not
	// subscribe, and the service manager restarting it does not change that.
	updateVerifyMaxExits = 3
	// updateVerifyStoppedGrace is how long the new release may stay stopped
	// before the helper gives up on it. The SCM does not restart a crashed
	// service and systemd stops after its start limit, so a release that
	// crashed may never be seen running again.
	updateVerifyStoppedGrace = 30 * time.Second
	// updateVerifyStatusTimeout bounds each service-state query of the wait.
	updateVerifyStatusTimeout = 10 * time.Second
	// unknownVersion names a previous binary that carries no version stamp.
	unknownVersion = "unknown"
	// updateVerifyRunMargin is what a --verify-update run may take beyond
	// its window: up to agentProcessExitTimeout for the old agent to exit
	// before the swap, as long again for the updated one in a rollback, and
	// a minute for the rest. The opening line adds it to the window as the
	// timeout to allow the command.
	updateVerifyRunMargin = 2*agentProcessExitTimeout + time.Minute
)

// updateGuard is one verified update's rollback: the executable and
// config.json it replaced, the versions on both sides, what started it, and
// the wait for the new one to subscribe.
type updateGuard struct {
	logger     hclog.Logger
	fs         utils.FileSystem
	updatesDir string
	exePath    string
	from       string
	to         string
	trigger    agent.UpdateTrigger
	previous   []byte
	window     time.Duration
	exitWait   exitWaitOptions

	// configPath and previousConfig are config.json as the run found it,
	// before it saved its flags into it (sc-141247); nil until it is read.
	configPath     string
	previousConfig []byte

	// The wait's cadence, limits and clock; zero values select the defaults.
	// Tests only.
	poll         time.Duration
	maxExits     int
	stoppedGrace time.Duration
	now          func() time.Time
	sleep        func(time.Duration)
}

// keepPreviousExecutable copies the installed agent executable into the
// updates directory's previous/ folder under the version it was stamped with,
// removes any older copy, and returns the guard that can reinstall it. It runs
// before the service is stopped, so a failure costs nothing but the update.
func keepPreviousExecutable(
	logger hclog.Logger,
	fsys utils.FileSystem,
	updatesDir string,
	exePath string,
	trigger agent.UpdateTrigger,
) (*updateGuard, error) {
	from, err := version.OfExecutable(exePath)
	if err != nil {
		logger.Warn(
			"Could not read the installed agent's version; its copy is kept as unknown",
			"path", exePath,
			"error", err,
		)
		from = unknownVersion
	}
	data, err := fsys.ReadFile(exePath)
	if err != nil {
		return nil, fmt.Errorf("reading the installed agent executable: %w", err)
	}
	dir := agent.PreviousBinaryDir(updatesDir)
	if err := fsys.EnsureSecureDir(dir); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	name := previousBinaryName(from)
	kept := filepath.Join(dir, name)
	if err := utils.WriteFileAtomic(fsys, kept, data, utils.DefaultExecutableFileMod); err != nil {
		return nil, fmt.Errorf("keeping the installed agent executable: %w", err)
	}
	removeOlderCopies(logger, fsys, dir, name)
	logger.Info("Kept the installed agent for a rollback", "version", from, "path", kept)
	return &updateGuard{
		logger:     logger,
		fs:         fsys,
		updatesDir: updatesDir,
		exePath:    exePath,
		from:       from,
		to:         version.Version,
		trigger:    trigger,
		previous:   data,
		window:     agent.DefaultUpdateVerifyTimeout,
	}, nil
}

// previousBinaryName is the file name a version's copy is kept under: the
// tag, with anything but the characters a tag uses replaced.
func previousBinaryName(v string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-', r == '+', r == '_':
			return r
		}
		return '_'
	}, v)
	if name == "" || strings.Trim(name, ".") == "" {
		return unknownVersion
	}
	return name
}

// removeOlderCopies keeps only the copy just written: every update replaces
// the one before it, so the folder holds one agent binary, not one per
// update. Best effort; a copy left behind is reported and replaced next time.
func removeOlderCopies(logger hclog.Logger, fsys utils.FileSystem, dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Warn("Failed to list previous agent copies", "dir", dir, "error", err)
		return
	}
	for _, e := range entries {
		if e.Name() == keep {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if err := fsys.RemoveAll(path); err != nil {
			logger.Warn("Failed to remove an older previous agent copy", "path", path, "error", err)
		}
	}
}

func (g *updateGuard) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *updateGuard) pause(d time.Duration) {
	if g.sleep != nil {
		g.sleep(d)
		return
	}
	time.Sleep(d)
}

func (g *updateGuard) record(outcome agent.UpdateOutcome, reason string) error {
	return agent.WriteLastUpdate(g.fs, g.updatesDir, agent.LastUpdate{
		From:    g.from,
		To:      g.to,
		At:      g.clock().UTC(),
		Outcome: outcome,
		Reason:  reason,
		Trigger: g.trigger,
	})
}

// keepConfig holds config.json as the run read it, before the run rewrites
// it, for restoreConfig.
func (g *updateGuard) keepConfig(path string, data []byte) {
	g.configPath = path
	g.previousConfig = data
}

// restoreConfig writes config.json back as the run found it, with the same
// atomic write and owner-only mode the update used. A guard that never read
// it has nothing to put back.
func (g *updateGuard) restoreConfig() error {
	if g.previousConfig == nil {
		return nil
	}
	return utils.WriteFileAtomic(g.fs, g.configPath, g.previousConfig, utils.SecureFileMode)
}

// markPending records the update as waiting for the new release to
// subscribe, before it is started: the service confirms a pending record of
// its own version, and a record it cannot see is one it cannot confirm.
func (g *updateGuard) markPending() error {
	return g.record(agent.UpdatePending, "")
}

// verify waits for the new release to subscribe, which the service records
// by confirming the pending update. It gives up at the end of the window, or
// sooner when the service has stopped updateVerifyMaxExits times or stayed
// stopped for updateVerifyStoppedGrace, and returns why.
func (g *updateGuard) verify(svc service.Service) (bool, string) {
	poll := cmpOr(g.poll, updateVerifyPollInterval)
	maxExits := g.maxExits
	if maxExits <= 0 {
		maxExits = updateVerifyMaxExits
	}
	grace := cmpOr(g.stoppedGrace, updateVerifyStoppedGrace)
	started := g.clock()
	deadline := started.Add(g.window)
	g.logger.Info(
		"Waiting for the updated agent to subscribe",
		"from", g.from,
		"to", g.to,
		"window", g.window,
	)

	exits := 0
	running := false
	var stoppedSince time.Time
	for {
		rec, err := agent.ReadLastUpdate(g.updatesDir)
		if err == nil && rec != nil && rec.Outcome == agent.UpdateSucceeded &&
			agent.SameVersion(rec.To, g.to) {
			g.logger.Info(
				"Update verified: the updated agent subscribed",
				"from", g.from,
				"to", g.to,
				"elapsed", g.clock().Sub(started).Round(time.Second),
			)
			return true, ""
		}

		now := g.clock()
		ctx, cancel := context.WithTimeout(context.Background(), updateVerifyStatusTimeout)
		status, err := svc.Status(ctx)
		cancel()
		if err == nil {
			switch status.State {
			case service.StateRunning:
				running = true
				stoppedSince = time.Time{}
			case service.StateStopped, service.StatePending:
				if running {
					running = false
					exits++
					g.logger.Warn(
						"The updated agent stopped",
						"to", g.to,
						"state", status.Raw,
						"stops", exits,
					)
					if exits >= maxExits {
						return false, fmt.Sprintf("it stopped %d times", exits)
					}
				}
				if status.State != service.StateStopped {
					stoppedSince = time.Time{}
				} else if stoppedSince.IsZero() {
					stoppedSince = now
				} else if now.Sub(stoppedSince) >= grace {
					return false, fmt.Sprintf("it stayed stopped for %s", grace)
				}
			}
		}
		if !now.Before(deadline) {
			return false, fmt.Sprintf("it did not subscribe within %s", g.window)
		}
		g.pause(poll)
	}
}

// rollback reinstalls the previous executable after the new release failed
// verification: stop the service, wait for the process to exit, write
// config.json and then the kept binary back with the same atomic writes the
// update used, record the outcome and start the service. The record is
// written before the start, so the agent it starts reports the rollback, not
// the pending update. It returns updateRolledBack, or updateRollbackFailed
// when a step failed.
func (g *updateGuard) rollback(svc service.Service, reason string) updateResult {
	g.logger.Warn(
		"The updated agent failed verification; reinstalling the previous version",
		"from", g.from,
		"to", g.to,
		"reason", reason,
	)
	if err := svc.Stop(); err != nil {
		// Stopping a service that is already stopped fails on Windows and
		// macOS; whether the process is gone is what the wait below decides.
		g.logger.Warn("Stopping the updated agent failed", "error", err)
	}
	if err := waitForAgentProcessExit(g.logger, svc, g.fs, g.exePath, g.exitWait); err != nil {
		g.fail(reason, "the updated agent did not exit: "+err.Error())
		return updateRollbackFailed
	}
	// config.json first: the run saved its flags into it before it wrote the
	// binary, and one of them - a --proxy-url, say - may be why the agent
	// never subscribed, which reinstalling the binary alone would leave in
	// place and blame on the release (sc-141247).
	if err := g.restoreConfig(); err != nil {
		g.fail(reason, "the previous configuration could not be written back: "+err.Error())
		g.startUpdatedAgain(svc)
		return updateRollbackFailed
	}
	if err := utils.WriteFileAtomic(
		g.fs,
		g.exePath,
		g.previous,
		utils.DefaultExecutableFileMod,
	); err != nil {
		step := "the previous version could not be written back: " + err.Error()
		if g.previousConfig != nil {
			step += " (the previous configuration was)"
		}
		g.fail(reason, step)
		g.startUpdatedAgain(svc)
		return updateRollbackFailed
	}
	if err := g.record(agent.UpdateRolledBack, reason); err != nil {
		g.logger.Warn("Failed to record the rollback", "error", err)
	}
	if err := svc.Start(); err != nil {
		g.fail(reason, "the previous version was reinstalled but did not start: "+err.Error())
		return updateRollbackFailed
	}
	g.logger.Error(
		"Update rolled back: the updated agent failed verification and the previous version was reinstalled",
		"from",
		g.from,
		"to",
		g.to,
		"reason",
		reason,
	)
	return updateRolledBack
}

// startUpdatedAgain starts the updated agent after the previous version could
// not be written back: it is still installed, and running it is better than
// leaving the endpoint with no agent at all.
func (g *updateGuard) startUpdatedAgain(svc service.Service) {
	if err := svc.Start(); err != nil {
		g.logger.Error("Failed to start the updated agent again", "error", err)
	}
}

// fail records and reports a rollback that could not be completed.
func (g *updateGuard) fail(reason, step string) {
	full := reason + "; " + step
	if err := g.record(agent.UpdateRollbackFailed, full); err != nil {
		g.logger.Warn("Failed to record the failed rollback", "error", err)
	}
	g.logger.Error(
		"Update rollback failed",
		"from", g.from,
		"to", g.to,
		"reason", full,
	)
}

// cmpOr is d, or def when d is not positive.
func cmpOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
