package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

// A proxy_url from the device twin or a generic broker's settings document
// is checked, then tried (sc-151162). Validation (utils.ResolveProxy) proves
// only that the URL is well formed; a proxy that is down, on the wrong port
// or refusing the agent's credentials used to be applied, saved and used
// from the next connection, which is the connection the fix would have had
// to arrive over. So when a change alters how the agent reaches its broker
// (mqtt.BrokerRoutes):
//
//   - screenProxyChange first opens the connection the next cycle would
//     open, through the new proxy (mqtt.ProbeBrokers), while the current one
//     stays up. A failure is acknowledged rejected and changes nothing.
//   - A proxy that passes is applied as a trial: the config file keeps the
//     proxy it had until a connection subscribes through the new one
//     (confirmProxyTrial), so a restart during the trial comes back on the
//     old proxy and a reboot can never make a bad one permanent.
//   - With no subscribe within the trial, revertExpiredProxyTrial goes back to
//     the old proxy, logs one Error, and remembers the URL (proxyRevertedFile)
//     so a document that still names it is acknowledged reverted instead of
//     starting another trial, until the desired proxy_url changes.
//
// A change that leaves every broker's route as it was (a generic broker on
// tls://, a hub NO_PROXY exempts, the same proxy spelled the same way) cannot
// cut the agent off, so it is applied and saved at once, as before.

// proxyTrialTimeout is how long a proxy_url on trial has to carry a
// connection through to the command subscription before the agent goes back
// to the proxy it had. A variable so tests can shorten it.
var proxyTrialTimeout = 5 * time.Minute

// proxyRevertedFile is where the proxy_url the agent last went back from is
// remembered, beside the config file in the data directory.
const proxyRevertedFile = "proxy_reverted.json"

// proxyTrial is a proxy_url in effect but not yet saved.
type proxyTrial struct {
	// previous is the proxy_url to go back to: the one the config file
	// holds, which a second change during a trial keeps.
	previous string
	trying   string
	version  int64
	deadline time.Time
}

// revertedProxy is a proxy_url the agent went back from. It holds the URL's
// SHA-256 to recognise it and its masked form to name it, never the
// credentials, which stay only in the config file.
type revertedProxy struct {
	ProxyURL       string `json:"proxy_url"`
	SHA256         string `json:"sha256"`
	DesiredVersion int64  `json:"desired_version"`
	RevertedAt     string `json:"reverted_at"`
	Reason         string `json:"reason"`
}

// matches reports whether raw is the URL the agent reverted from.
func (r *revertedProxy) matches(raw string) bool {
	return r != nil && r.SHA256 == proxyDigest(raw)
}

// detail is the acknowledgement's explanation for a document that still
// names the URL.
func (r *revertedProxy) detail() string {
	return fmt.Sprintf(
		"not applied again: reverted from at %s because %s; set a different proxy_url, "+
			"or remove it and set it again, to try it again",
		r.RevertedAt, r.Reason,
	)
}

func proxyDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// proxyTrials is the service's trial state: the proxy on trial, if any, and
// the one last reverted from.
type proxyTrials struct {
	mu       sync.Mutex
	active   *proxyTrial
	reverted *revertedProxy
}

// describeProxySetting names a proxy_url value for the log: masked, or the
// environment's settings for an empty one.
func describeProxySetting(raw string) string {
	if raw == "" {
		return "the environment's proxy settings"
	}
	return utils.RedactURL(raw)
}

// screenProxyChange checks a proxy_url the update would change before it is
// applied, and reports whether it is to be applied as a trial. On the way it
// forgets the URL last reverted from once the desired proxy_url names
// something else, and turns a change back into that URL into a reverted
// acknowledgement. A refused change is undone in the update, so applyUpdate
// sees no change to proxy_url.
func (svc *serviceContext) screenProxyChange(
	ctx context.Context,
	update *desiredUpdate,
	logger hclog.Logger,
) bool {
	const key = "proxy_url"
	ack, named := update.acks[key]
	if !named {
		// A whole document without proxy_url no longer asks for the URL
		// reverted from; a PATCH that leaves it out says nothing about it.
		if update.full {
			svc.forgetRevertedProxy(logger)
		}
		return false
	}
	if _, changed := update.changed[key]; ack.Status != settingApplied || !changed {
		// Removed, invalid, or the value already in effect: either way the
		// desired value is no longer one to keep from trying.
		svc.forgetRevertedProxy(logger)
		return false
	}
	setting := runtimeSettings[key]
	keep := func(status, detail string) {
		update.device.ProxyURL = update.base.ProxyURL
		delete(update.changed, key)
		update.acks[key] = mqtt.SettingAck{
			Value:          setting.ackValue(update.device),
			Status:         status,
			DesiredVersion: update.version,
			Detail:         detail,
		}
	}

	desired := update.device.ProxyURL
	if reverted := svc.revertedProxyRecord(); reverted.matches(desired) {
		keep(settingReverted, reverted.detail())
		logger.Info(
			"Not trying proxy_url again: the agent reverted from it; set a different one, "+
				"or remove it and set it again, to try it again",
			"proxy", reverted.ProxyURL,
			"reverted_at", reverted.RevertedAt,
			"desired_version", update.version,
		)
		return false
	}
	svc.forgetRevertedProxy(logger)

	// Both values passed utils.ResolveProxy when they were read. The route
	// is compared with the saved proxy's, the one subscribed through last:
	// during a trial the proxy in effect is the one not proven yet.
	proxy, err := utils.ResolveProxy(desired)
	if err != nil {
		keep(settingRejected, err.Error())
		return false
	}
	previous, err := utils.ResolveProxy(svc.savedProxyURL(update.base.ProxyURL))
	if err == nil {
		before, errBefore := mqtt.BrokerRoutes(update.base, previous)
		after, errAfter := mqtt.BrokerRoutes(update.device, proxy)
		if errBefore == nil && errAfter == nil && slices.Equal(before, after) {
			return false
		}
	}

	probe := svc.probeBrokers
	if probe == nil {
		probe = mqtt.ProbeBrokers
	}
	if err := probe(ctx, update.device, proxy); err != nil {
		if ctx.Err() != nil {
			keep(settingRejected, "the connection ended before the broker could be reached "+
				"through it; it is checked again on the next connection")
			return false
		}
		keep(settingRejected, "the broker could not be reached through it, so it was not applied: "+
			err.Error())
		return false
	}
	ack.Detail = fmt.Sprintf(
		"on trial: kept once a connection subscribes through it, "+
			"reverted to the previous proxy if none does within %s",
		proxyTrialTimeout,
	)
	update.acks[key] = ack
	return true
}

// startProxyTrial records a proxy_url applied as a trial. A trial already
// running keeps the proxy it would go back to: the one the config file still
// holds.
func (svc *serviceContext) startProxyTrial(
	previous, trying string,
	version int64,
	logger hclog.Logger,
) {
	timeout := proxyTrialTimeout
	svc.proxyTrials.mu.Lock()
	if svc.proxyTrials.active != nil {
		previous = svc.proxyTrials.active.previous
	}
	svc.proxyTrials.active = &proxyTrial{
		previous: previous,
		trying:   trying,
		version:  version,
		deadline: time.Now().Add(timeout),
	}
	svc.proxyTrials.mu.Unlock()
	logger.Info(
		"Trying proxy_url: it is saved once a connection subscribes through it, "+
			"and the previous proxy comes back if none does in time",
		"proxy", describeProxySetting(trying),
		"previous", describeProxySetting(previous),
		"trial", timeout,
	)
}

// savedProxyURL is the proxy_url the config file holds: the one a trial
// would go back to, or current when none is running.
func (svc *serviceContext) savedProxyURL(current string) string {
	svc.proxyTrials.mu.Lock()
	defer svc.proxyTrials.mu.Unlock()
	if svc.proxyTrials.active != nil {
		return svc.proxyTrials.active.previous
	}
	return current
}

// cancelProxyTrial ends a trial without going back: a later change that
// needed none replaced the proxy on trial and was saved.
func (svc *serviceContext) cancelProxyTrial() {
	svc.proxyTrials.mu.Lock()
	svc.proxyTrials.active = nil
	svc.proxyTrials.mu.Unlock()
}

// proxyTrialDeadline is when the proxy on trial is reverted, if there is one.
func (svc *serviceContext) proxyTrialDeadline() (time.Time, bool) {
	svc.proxyTrials.mu.Lock()
	defer svc.proxyTrials.mu.Unlock()
	if svc.proxyTrials.active == nil {
		return time.Time{}, false
	}
	return svc.proxyTrials.active.deadline, true
}

// reconnectWait is the wait before the next connection: the backoff, cut
// short at the deadline of a proxy_url on trial, so the proxy is reverted
// when its trial ends rather than at the end of the backoff after it.
func (svc *serviceContext) reconnectWait(backoff time.Duration) time.Duration {
	if deadline, ok := svc.proxyTrialDeadline(); ok {
		return max(min(backoff, time.Until(deadline)), 0)
	}
	return backoff
}

// confirmProxyTrial ends the trial of the proxy a cycle subscribed through,
// and saves it. A cycle that started before the change used the old proxy
// and confirms nothing.
func (svc *serviceContext) confirmProxyTrial(cycleProxyURL string, logger hclog.Logger) {
	svc.proxyTrials.mu.Lock()
	trial := svc.proxyTrials.active
	if trial == nil || trial.trying != cycleProxyURL {
		svc.proxyTrials.mu.Unlock()
		return
	}
	svc.proxyTrials.active = nil
	svc.proxyTrials.mu.Unlock()

	err := svc.persistSettings(map[string]json.RawMessage{"proxy_url": settingValue(trial.trying)})
	if err != nil {
		logger.Warn(
			"Keeping proxy_url, which a connection subscribed through, for this process only: "+
				"the config file could not be updated, so a restart returns to its value",
			"proxy", describeProxySetting(trial.trying),
			"path", svc.ConfigFile,
			"error", err,
		)
		return
	}
	logger.Info(
		"Kept proxy_url: a connection subscribed through it, and the config file now holds it",
		"proxy", describeProxySetting(trial.trying),
	)
}

// revertExpiredProxyTrial goes back to the previous proxy once a trial has
// run its course without a subscribe, and reports whether it did. The config
// file already holds the previous proxy; what changes is the proxy in effect
// for the next connection, the postbacks and the updater, and the record of
// the URL reverted from.
func (svc *serviceContext) revertExpiredProxyTrial(logger hclog.Logger) bool {
	svc.proxyTrials.mu.Lock()
	trial := svc.proxyTrials.active
	if trial == nil || time.Now().Before(trial.deadline) {
		svc.proxyTrials.mu.Unlock()
		return false
	}
	svc.proxyTrials.active = nil
	svc.proxyTrials.mu.Unlock()

	proxy, err := utils.ResolveProxy(trial.previous)
	if err != nil {
		// Not reachable: the previous value was resolved when it was applied.
		proxy, _ = utils.ResolveProxy("")
	}
	svc.settings.mu.Lock()
	svc.settings.device.ProxyURL = trial.previous
	svc.settings.mu.Unlock()
	svc.proxyFn.Store(&proxy)
	if svc.HTTPClient != nil {
		svc.HTTPClient.CloseIdleConnections()
	}

	timeout := proxyTrialTimeout
	svc.rememberRevertedProxy(&revertedProxy{
		ProxyURL:       utils.RedactURL(trial.trying),
		SHA256:         proxyDigest(trial.trying),
		DesiredVersion: trial.version,
		RevertedAt:     time.Now().UTC().Format(time.RFC3339),
		Reason:         fmt.Sprintf("no connection subscribed through it within %s", timeout),
	}, logger)
	logger.Error(
		"Reverted proxy_url: no connection subscribed through it within the trial; "+
			"outbound connections go back to the previous proxy",
		"proxy", describeProxySetting(trial.trying),
		"restored", describeProxySetting(trial.previous),
		"desired_version", trial.version,
		"trial", timeout,
	)
	return true
}

// revertedProxyPath is the record's path, empty without a config file.
func (svc *serviceContext) revertedProxyPath() string {
	if svc.ConfigFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(svc.ConfigFile), proxyRevertedFile)
}

func (svc *serviceContext) revertedProxyRecord() *revertedProxy {
	svc.proxyTrials.mu.Lock()
	defer svc.proxyTrials.mu.Unlock()
	return svc.proxyTrials.reverted
}

// loadRevertedProxy reads the URL a previous process reverted from, at
// service start. A record that cannot be read is a Warn and remembers
// nothing: the worst that follows is one more check and trial.
func (svc *serviceContext) loadRevertedProxy(logger hclog.Logger) {
	path := svc.revertedProxyPath()
	if path == "" {
		return
	}
	data, err := utils.NewFileSystem().ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var record revertedProxy
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err == nil && record.SHA256 == "" {
		err = errors.New("no sha256")
	}
	if err != nil {
		logger.Warn(
			"Ignoring the record of the proxy_url last reverted from",
			"path", path,
			"error", err,
		)
		return
	}
	svc.proxyTrials.mu.Lock()
	svc.proxyTrials.reverted = &record
	svc.proxyTrials.mu.Unlock()
}

// rememberRevertedProxy records the URL reverted from, in memory and on disk.
func (svc *serviceContext) rememberRevertedProxy(record *revertedProxy, logger hclog.Logger) {
	svc.proxyTrials.mu.Lock()
	svc.proxyTrials.reverted = record
	svc.proxyTrials.mu.Unlock()
	path := svc.revertedProxyPath()
	if path == "" {
		return
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err == nil {
		err = utils.WriteFileAtomic(utils.NewFileSystem(), path, data, utils.SecureFileMode)
	}
	if err != nil {
		logger.Warn(
			"Could not record the proxy_url reverted from; after a restart a document "+
				"that still names it is checked and tried again",
			"path", path,
			"error", err,
		)
	}
}

// forgetRevertedProxy drops the record once the desired proxy_url no longer
// names the URL reverted from, so that URL is checked and tried again the
// next time it is asked for.
func (svc *serviceContext) forgetRevertedProxy(logger hclog.Logger) {
	svc.proxyTrials.mu.Lock()
	record := svc.proxyTrials.reverted
	svc.proxyTrials.reverted = nil
	svc.proxyTrials.mu.Unlock()
	if record == nil {
		return
	}
	if path := svc.revertedProxyPath(); path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.Warn(
				"Could not remove the record of the proxy_url last reverted from",
				"path", path,
				"error", err,
			)
		}
	}
	logger.Info(
		"Forgot the proxy_url reverted from: the desired properties no longer ask for it, "+
			"or it is in effect; it is checked and tried again if asked for",
		"proxy", record.ProxyURL,
	)
}

// probeBrokersFunc is mqtt.ProbeBrokers' signature, for serviceContext's
// test seam.
type probeBrokersFunc func(ctx context.Context, device agent.Device, proxy utils.ProxyFunc) error
