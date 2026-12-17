package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
)

// updateResult is how a run of --update ended. --verify-update makes it the
// exit status (updateResult.exitCode, sc-141247); a run without the flag
// exits 0 whatever it is, as it always has.
type updateResult int

const (
	// updateInstalled: the new release is installed and started and, when
	// the run verified it, subscribed.
	updateInstalled updateResult = iota
	// updateNotApplied: the run failed before the new release was in place.
	// The installed binary is the one that was there before, and so is
	// config.json in a verified run.
	updateNotApplied
	// updateRolledBack: the new release failed verification, and the
	// previous binary and config.json were reinstalled and started.
	updateRolledBack
	// updateRollbackFailed: the run changed the installation and could not
	// put it back; the log and last_update.json name the step.
	updateRollbackFailed
	// updateStartFailed: an unverified run installed the new release but
	// could not start it. A verified run rolls back instead.
	updateStartFailed
)

// The exit statuses of --update --verify-update (sc-141247). 2 is left out:
// the Go runtime exits 2 when it panics, and a crash must not read as a
// clean rollback.
const (
	exitUpdateNotApplied     = 1
	exitUpdateRolledBack     = 3
	exitUpdateRollbackFailed = 4
)

// exitCode is the status --verify-update exits with: 0 only when the updated
// agent subscribed.
func (r updateResult) exitCode() int {
	switch r {
	case updateInstalled:
		return 0
	case updateNotApplied:
		return exitUpdateNotApplied
	case updateRolledBack:
		return exitUpdateRolledBack
	default:
		return exitUpdateRollbackFailed
	}
}

// verifyWindowFor is how long a --verify-update run will wait for the agent
// to subscribe, for its opening line: the --update-verify-seconds it was
// given, else the saved config's, else the default. The wait itself uses the
// config as the run rewrites it, which comes to the same.
func verifyWindowFor(params *updateContext, configPath string) time.Duration {
	var device agent.Device
	if data, err := params.FS.ReadFile(configPath); err == nil {
		if err := json.Unmarshal(data, &device); err != nil {
			device = agent.Device{}
		}
	}
	if params.Tuning.UpdateVerifySeconds != tuningFlagUnset {
		device.UpdateVerifySeconds = tuningPtr(params.Tuning.UpdateVerifySeconds)
	}
	return device.ResolvedUpdateVerifyTimeout()
}

func runUpdate(params *updateContext) updateResult {
	logger := utils.ConfigureLogger("agent_smith", os.Stdout, utils.Default)

	// Show header
	logger.Info("Agent Smith started", "version", version.Version, "os", runtime.GOOS)

	// Open the service
	name := agent.GetServiceName(params.OrgId)
	svc, err := params.ServiceManager.Open(name)
	if err != nil {
		logger.Error("Failed to open service", "name", name, "error", err)
		return updateNotApplied
	}
	defer func() {
		if svc == nil {
			return
		}
		if err := svc.Close(); err != nil {
			logger.Error("Failed to close service handle", "error", err)
		}
	}()

	// Track whether this run stopped the service and whether it got as far as
	// starting it again. Registered after the handle cleanup so it runs first
	// (deferred calls run last-in-first-out) and still has a usable handle.
	stopped := false
	completed := false
	defer func() {
		if completed || !stopped {
			return
		}
		if svc == nil {
			// The registration was removed on the way to re-registering the service
			// and could not be recreated. There is nothing left to start, so say so
			// plainly instead of leaving the endpoint quietly offline.
			logger.Error(
				"Update failed after the service registration was removed; the endpoint is offline until the agent is reinstalled",
				"service",
				name,
			)
			return
		}
		logger.Info("Restarting service after failed update", "service", name)
		if err := svc.Start(); err != nil {
			logger.Error(
				"Failed to restart service after failed update; the endpoint is offline",
				"service", name,
				"error", err,
			)
			return
		}
		logger.Info("Service restarted after failed update", "service", name)
	}()

	// Get installation paths data. This is read before the service is stopped so
	// the wait below knows which executable to watch.
	pathsData, err := agent.NewPathsData(
		context.Background(),
		params.OrgId,
		logger,
		params.Sys,
		params.Domain,
	)
	if err != nil {
		logger.Error("Failed to read paths", "error", err)
		return updateNotApplied
	}
	agentExecutablePath := pathsData.AgentExecutablePath

	// An update the auto-updater started is verified and rolled back when the
	// new release does not subscribe (sc-132989), and so is one run by hand
	// with --verify-update (sc-141247), so the binary it replaces is kept
	// first, while the service is still running: a copy that cannot be kept
	// aborts the update before anything is stopped. Without the flag an
	// update run by hand is not verified: it may reinstall the version
	// already running, and it is how an agent whose connection is broken for
	// other reasons gets repaired.
	var guard *updateGuard
	var trigger agent.UpdateTrigger
	updatesDir := params.resolvedUpdatesDir()
	if self, err := params.FS.Executable(); err == nil &&
		agent.IsDownloadedInstaller(self, updatesDir) {
		trigger = agent.UpdateTriggerAuto
	} else if params.VerifyUpdate {
		trigger = agent.UpdateTriggerManual
		window := verifyWindowFor(params, pathsData.ConfigFilePath)
		logger.Info(
			"Verifying this update: once the service starts, the run waits for the updated agent "+
				"to subscribe and reinstalls the previous version and config.json when it does not",
			"window", window,
			"timeout_to_allow", window+updateVerifyRunMargin,
		)
	}
	if trigger != "" {
		guard, err = keepPreviousExecutable(
			logger,
			params.FS,
			updatesDir,
			agentExecutablePath,
			trigger,
		)
		if err != nil {
			logger.Error("Failed to keep the installed agent for a rollback", "error", err)
			logger.Error(
				"Update aborted; existing installation left untouched",
				"service", name,
				"agent_executable", "not modified",
				"config_file", "not modified",
			)
			return updateNotApplied
		}
		guard.exitWait = params.exitWait
		if params.guardHook != nil {
			params.guardHook(guard)
		}
	}

	// Stop the service if its running
	if svc.IsActive() {
		logger.Info("Stopping service", "service", name)
		err = svc.Stop()
		if err != nil {
			// Abort without touching the installation. The old process may still
			// be running and holding the agent executable open, so overwriting it
			// would either fail or leave a half-updated install behind. Leaving
			// everything in place keeps the endpoint recoverable: stop the wedged
			// process, start the service, and the next update succeeds.
			logger.Error("Failed to stop service", "service", name, "error", err)
			logger.Error(
				"Update aborted; existing installation left untouched",
				"service", name,
				"agent_executable", "not modified",
				"config_file", "not modified",
			)
			return updateNotApplied
		}
		stopped = true
	}

	// Wait for the old process to actually exit. Replacing an executable that is
	// still running fails outright on Windows and races the old process on Linux
	// and macOS, so nothing is written until the process is observably gone. This
	// runs even when the service was already stopped, since a process left over
	// from a crashed or externally stopped service holds its image just as firmly.
	// It costs a single round of probes when the process is already gone.
	logger.Info(
		"Waiting for the agent process to exit",
		"service", name,
		"agent_executable", agentExecutablePath,
	)
	if err := waitForAgentProcessExit(
		logger,
		svc,
		params.FS,
		agentExecutablePath,
		params.exitWait,
	); err != nil {
		logger.Error(
			"Agent process did not exit",
			"service", name,
			"agent_executable", agentExecutablePath,
			"error", err,
		)
		logger.Error(
			"Update aborted; existing installation left untouched",
			"service", name,
			"agent_executable", "not modified",
			"config_file", "not modified",
		)
		return updateNotApplied
	}

	// Read and parse the config file
	configFilePath := pathsData.ConfigFilePath
	configFileBytes, err := params.FS.ReadFile(configFilePath)
	if err != nil {
		logger.Error("Failed to load config", "error", err)
		return updateNotApplied
	}
	if guard != nil {
		guard.keepConfig(configFilePath, configFileBytes)
	}

	// Decode the config file
	var device agent.Device
	err = json.Unmarshal(configFileBytes, &device)
	if err != nil {
		logger.Error("Failed to decode config", "error", err)
		return updateNotApplied
	}

	// Migrate the data directory to owner-only permissions for installations
	// that pre-date this hardening (sc-108849). This runs only after the
	// config file above was successfully read, so it never touches
	// permissions on a path this process could not already access. Failures
	// are logged rather than aborting the update: a permissions migration
	// hiccup must not be able to take an otherwise-healthy agent offline.
	dataDir := filepath.Dir(configFilePath)
	if err := params.FS.EnsureSecureDir(dataDir); err != nil {
		logger.Warn("Failed to secure data directory", "path", dataDir, "error", err)
	}
	// No-op on Linux/macOS, where EnsureSecureDir above already enforced this
	// via POSIX mode/ownership bits. On Windows, ServiceUsername is passed
	// through so a service being switched to a different account by this same
	// update is not locked out of its own config file.
	if err := utils.SecureDataDirectoryACL(dataDir, params.ServiceUsername); err != nil {
		logger.Warn("Failed to secure data directory ACL", "path", dataDir, "error", err)
	}

	device.LoggingLevel = utils.LoggingLevel(params.LoggingLevel)
	device.UseSyslog = params.UseSyslog
	device.DisableAgentPostback = params.DisableAgentPostback
	device.DisableAutoUpdates = params.NoAutoUpdates
	device.GithubToken = params.GithubToken
	if params.ProxyURLProvided {
		device.ProxyURL = params.ProxyURL
	}
	if params.PostbackURLProvided {
		device.PostbackURL = params.PostbackURL
	}
	if params.PostbackCA.Provided {
		device.PostbackCAPEM = params.PostbackCA.PEM
		warnPostbackCALeftOut(logger, params.PostbackCA.LeftOut)
	}
	if params.ReleaseChannelProvided {
		device.ReleaseChannel = params.ReleaseChannel
	}
	if params.UpdateWindowProvided {
		device.UpdateWindow = params.UpdateWindow
	}
	if params.LogCompressProvided {
		device.LogCompress = params.LogCompress
	}

	if params.MqttQos != -1 {
		//nolint:gosec // G115: newUpdateContext refuses any --mqtt-qos other than -1, 0 or 1
		qos := byte(params.MqttQos)
		device.MqttQos = &qos
	} else {
		device.MqttQos = nil
	}

	// Overwrite each tuning field only when the operator provided the flag. An
	// omitted flag leaves whatever was already in the config file unchanged so
	// existing overrides are never silently reset to the default.
	if params.Tuning.MqttConnectTimeoutSeconds != tuningFlagUnset {
		device.MqttConnectTimeoutSeconds = tuningPtr(params.Tuning.MqttConnectTimeoutSeconds)
	}
	if params.Tuning.MqttSubscribeTimeoutSeconds != tuningFlagUnset {
		device.MqttSubscribeTimeoutSeconds = tuningPtr(params.Tuning.MqttSubscribeTimeoutSeconds)
	}
	if params.Tuning.WorkerCount != tuningFlagUnset {
		device.WorkerCount = tuningPtr(params.Tuning.WorkerCount)
	}
	if params.Tuning.MessageQueueSize != tuningFlagUnset {
		device.MessageQueueSize = tuningPtr(params.Tuning.MessageQueueSize)
	}
	if params.Tuning.PostbackMaxAttempts != tuningFlagUnset {
		device.PostbackMaxAttempts = tuningPtr(params.Tuning.PostbackMaxAttempts)
	}
	if params.Tuning.PostbackBaseRetryBackoffSeconds != tuningFlagUnset {
		device.PostbackBaseRetryBackoffSeconds = tuningPtr(
			params.Tuning.PostbackBaseRetryBackoffSeconds,
		)
	}
	if params.Tuning.CommandTimeoutSeconds != tuningFlagUnset {
		device.CommandTimeoutSeconds = tuningPtr(params.Tuning.CommandTimeoutSeconds)
	}
	if params.Tuning.SasTokenLifetimeHours != tuningFlagUnset {
		device.SasTokenLifetimeHours = tuningPtr(params.Tuning.SasTokenLifetimeHours)
	}
	if params.Tuning.MaxOutputBytes != tuningFlagUnset {
		device.MaxOutputBytes = tuningPtr(params.Tuning.MaxOutputBytes)
	}
	if params.Tuning.LogMaxBytes != tuningFlagUnset {
		device.LogMaxBytes = tuningPtr(params.Tuning.LogMaxBytes)
	}
	if params.Tuning.LogMaxFiles != tuningFlagUnset {
		device.LogMaxFiles = tuningPtr(params.Tuning.LogMaxFiles)
	}
	if params.Tuning.HealthReportIntervalSeconds != tuningFlagUnset {
		device.HealthReportIntervalSeconds = tuningPtr(params.Tuning.HealthReportIntervalSeconds)
	}
	if params.Tuning.CommandHeartbeatSeconds != tuningFlagUnset {
		device.CommandHeartbeatSeconds = tuningPtr(params.Tuning.CommandHeartbeatSeconds)
	}
	if params.Tuning.UpdateVerifySeconds != tuningFlagUnset {
		device.UpdateVerifySeconds = tuningPtr(params.Tuning.UpdateVerifySeconds)
	}

	// Save the updated configuration file
	configBytes, err := json.MarshalIndent(device, "", "  ")
	if err != nil {
		logger.Error("Failed to print config file", "error", err)
		return updateNotApplied
	}

	// The executable is read before config.json is written, so a run that
	// cannot read itself fails with nothing changed.
	execFilePath, err := params.FS.Executable()
	if err != nil {
		logger.Error("Failed to get executable", "error", err)
		return updateNotApplied
	}

	execFileBytes, err := params.FS.ReadFile(execFilePath)
	if err != nil {
		logger.Error("Failed to read executable file", "error", err)
		return updateNotApplied
	}

	// Written atomically: a config file truncated by a failed write would leave
	// the service unable to start at all. SecureFileMode (0600) is what keeps
	// the SharedAccessKey and GitHub token it contains from being
	// plaintext-readable by any other local account (sc-108849).
	err = utils.WriteFileAtomic(params.FS, configFilePath, configBytes, utils.SecureFileMode)
	if err != nil {
		logger.Error("Failed to save config", "error", err)
		return updateNotApplied
	}

	logger.Info("Configuration successfully updated", "path", configFilePath)

	// Written atomically so a failure here leaves the installed binary exactly as
	// it was: the endpoint keeps running the old agent rather than a truncated
	// one that cannot start.
	err = utils.WriteFileAtomic(
		params.FS,
		agentExecutablePath,
		execFileBytes,
		utils.DefaultExecutableFileMod,
	)
	if err != nil {
		logger.Error("Failed to create agent executable", "error", err)
		// The binary is untouched (the write is atomic). A verified run puts
		// config.json back too, so the agent restarted below runs exactly as
		// it did before (sc-141247).
		if guard != nil {
			if err := guard.restoreConfig(); err != nil {
				logger.Error(
					"Failed to put config.json back; the previous agent restarts with the new one",
					"path", configFilePath,
					"error", err,
				)
				return updateRollbackFailed
			}
			logger.Info("Configuration put back as it was", "path", configFilePath)
		}
		return updateNotApplied
	}

	logger.Info("Agent installed to", "path", agentExecutablePath)

	// If service credentials were provided, re-register the service so the
	// new account takes effect. Otherwise just restart the existing
	// registration.
	if params.ServiceUsername != "" {
		logger.Info(
			"Re-registering service with new account",
			"service",
			name,
			"user",
			params.ServiceUsername,
		)

		if err := svc.Delete(); err != nil {
			logger.Error("Failed to delete service", "service", name, "error", err)
			if guard != nil {
				// The registration is intact but the new release is in place:
				// a verified run reinstalls the previous one rather than
				// starting the new one unverified.
				completed = true
				return guard.rollback(svc, "the service could not be re-registered: "+err.Error())
			}
			return updateStartFailed
		}
		if err := svc.Close(); err != nil {
			logger.Error("Failed to close service handle", "error", err)
		}
		svc = nil

		// Wait for the deleted registration to disappear rather than assuming a
		// fixed sleep covered it. If it somehow outlives the deadline, still try to
		// create the service: failing here would leave the endpoint with no
		// registration at all, and Create reports the real conflict if there is one.
		logger.Info("Waiting for the service registration to be removed", "service", name)
		if err := waitForServiceDeregistration(
			params.ServiceManager,
			name,
			params.exitWait,
		); err != nil {
			logger.Error(
				"Service registration outlived its deletion; re-registering anyway",
				"service", name,
				"error", err,
			)
		}

		newSvc, err := params.ServiceManager.Create(service.AgentParams{
			Name:                name,
			AgentExecutablePath: agentExecutablePath,
			OrgId:               params.OrgId,
			ConfigFilePath:      configFilePath,
			LogFilePath:         agent.GetLogFilePath(params.OrgId),
			ServiceUsername:     params.ServiceUsername,
			ServicePassword:     params.ServicePassword,
		})
		if err != nil {
			logger.Error("Failed to create service", "service", name, "error", err)
			if guard != nil {
				guard.fail(
					"the service could not be registered again: "+err.Error(),
					"no service is left to reinstall the previous version into",
				)
				return updateRollbackFailed
			}
			return updateStartFailed
		}
		svc = newSvc
		logger.Info("Service re-registered", "service", name)
	}

	// Starting the service. From here on the start attempt is itself the recovery,
	// so a failure is reported once rather than retried by the deferred restart.
	completed = true
	if guard != nil {
		guard.window = device.ResolvedUpdateVerifyTimeout()
		if err := guard.markPending(); err != nil {
			// The service confirms the pending record; without one it cannot,
			// and the wait would roll back a release that works. The
			// auto-updater's helper goes ahead unverified; a run asked to
			// verify cannot, so it puts the previous version back.
			if guard.trigger == agent.UpdateTriggerManual {
				logger.Error(
					"Failed to record the pending update; it cannot be verified",
					"error", err,
				)
				return guard.rollback(
					svc,
					"the update could not be recorded for verification: "+err.Error(),
				)
			}
			logger.Warn(
				"Failed to record the pending update; it will not be verified",
				"error", err,
			)
			guard = nil
		}
	}
	logger.Info("Starting service", "service", name)
	err = svc.Start()
	if err != nil {
		if guard != nil {
			return guard.rollback(svc, "it did not start: "+err.Error())
		}
		logger.Error(
			"Failed to start service; the endpoint is offline",
			"service", name,
			"error", err,
		)
		return updateStartFailed
	}

	logger.Info("Service started")
	if guard == nil {
		return updateInstalled
	}
	if ok, reason := guard.verify(svc); !ok {
		return guard.rollback(svc, reason)
	}
	return updateInstalled
}
