package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

type Asset struct {
	Id   int    `json:"id"`
	Name string `json:"name"`
	Url  string `json:"url"`
	// Digest is the SHA-256 digest GitHub's Releases API computed itself from
	// the asset's bytes when it was uploaded, formatted "sha256:<64 hex
	// chars>". See parseAssetDigest, which is what actually consumes it.
	Digest string `json:"digest"`
}

type Release struct {
	Id      int     `json:"id"`
	TagName string  `json:"tag_name"`
	Assets  []Asset `json:"assets"`
	// Prerelease and Draft are what the Releases list carries for each entry
	// (sc-129692): the beta channel takes pre-releases, nothing takes a draft.
	Prerelease bool `json:"prerelease"`
	Draft      bool `json:"draft"`
}

type Updater interface {
	Check(ctx context.Context) (Release, error)
	Update(updaterExecutablePath string) error
	SelectAsset(release Release) (Asset, error)
	Download(ctx context.Context, asset Asset) (string, error)
	Run(ctx context.Context) error
}

// updateIntervalStr is overridable via -ldflags for integration testing.
// Example: -ldflags "-X github.com/RewstApp/agent-smith-go/internal/agent.updateIntervalStr=30s"
var updateIntervalStr = ""

// baseBackoffStr is overridable via -ldflags for integration testing.
// Example: -ldflags "-X github.com/RewstApp/agent-smith-go/internal/agent.baseBackoffStr=5s"
var baseBackoffStr = ""

// maxRetriesStr is overridable via -ldflags for integration testing.
// Example: -ldflags "-X github.com/RewstApp/agent-smith-go/internal/agent.maxRetriesStr=3"
var maxRetriesStr = ""

// releaseUrlOverrideFileStr names a file inside the org's data directory whose
// contents replace the compiled-in release endpoint. It is overridable via
// -ldflags for integration testing, which points the auto-updater at a local
// stub release endpoint so the retry schedule can be observed against an
// endpoint that fails on demand (sc-106110); a real GitHub outage is not
// something CI can arrange.
// Example: -ldflags "-X github.com/RewstApp/agent-smith-go/internal/agent.releaseUrlOverrideFileStr=release_url_override"
//
// Released builds leave it empty and then never look for the file at all, so the
// update source of a shipped agent is fixed at build time and cannot be
// redirected by dropping a file on an endpoint.
var releaseUrlOverrideFileStr = ""

const (
	defaultUpdateInterval = 48 * time.Hour
	defaultBaseBackoff    = 5 * time.Minute
	defaultMaxRetries     = 5

	// DefaultUpdateMaxRetryBackoff caps the exponential-backoff delay between
	// auto-update retries regardless of how high the retry count is raised. The
	// schedule doubles the base delay on every retry (base * 2^n); without a
	// ceiling, the production base of 5 minutes reaches a 42-hour sleep by
	// attempt 10 — longer than the update check interval the retries are nested
	// inside — and a large injected maxRetries overflows the doubling into a
	// negative time.Duration that makes time.After fire immediately and the retry
	// loop busy-spin against the release endpoint. This mirrors
	// DefaultPostbackMaxRetryBackoff and maxTimeout in the reconnect backoff
	// generator (see internal/utils/time.go): the per-slot wait is bounded so the
	// total retry window still widens with more retries, but no single sleep can
	// overflow, outlive the check interval, or collapse into a tight loop.
	DefaultUpdateMaxRetryBackoff = 1 * time.Hour

	// updateBackoffIntervalDivisor bounds a single retry slot to this fraction of
	// the update check interval, so the retry schedule always stays meaningfully
	// nested inside the interval it belongs to rather than outliving it. It
	// matters most for short intervals (integration builds shorten the interval
	// via ldflags); at the production 48-hour interval the absolute
	// DefaultUpdateMaxRetryBackoff ceiling is far lower and wins.
	updateBackoffIntervalDivisor = 4
)

// updateMaxRetryBackoff returns the ceiling applied to every auto-update retry
// slot for the given check interval: the lower of DefaultUpdateMaxRetryBackoff
// and one updateBackoffIntervalDivisor-th of the interval. A non-positive
// interval (no meaningful schedule to nest inside) yields the absolute ceiling.
func updateMaxRetryBackoff(interval time.Duration) time.Duration {
	maxBackoff := DefaultUpdateMaxRetryBackoff
	if interval > 0 && interval/updateBackoffIntervalDivisor < maxBackoff {
		maxBackoff = interval / updateBackoffIntervalDivisor
	}
	if maxBackoff <= 0 {
		maxBackoff = DefaultUpdateMaxRetryBackoff
	}
	return maxBackoff
}

// DefaultUpdateInterval returns the auto-update check interval.
// Uses updateIntervalStr if set via ldflags, otherwise defaults to 48 hours.
func DefaultUpdateInterval() time.Duration {
	if updateIntervalStr != "" {
		if d, err := time.ParseDuration(updateIntervalStr); err == nil {
			return d
		}
	}
	return defaultUpdateInterval
}

// DefaultBaseBackoff returns the base backoff duration for update retries.
// Uses baseBackoffStr if set via ldflags, otherwise defaults to 5 minutes.
func DefaultBaseBackoff() time.Duration {
	if baseBackoffStr != "" {
		if d, err := time.ParseDuration(baseBackoffStr); err == nil {
			return d
		}
	}
	return defaultBaseBackoff
}

// DefaultMaxRetries returns the maximum number of update retry attempts.
// Uses maxRetriesStr if set via ldflags, otherwise defaults to 5.
func DefaultMaxRetries() int {
	if maxRetriesStr != "" {
		var n int
		if _, err := fmt.Sscanf(maxRetriesStr, "%d", &n); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxRetries
}

// ResolveLatestReleaseUrl returns the endpoint the auto-updater should query for
// the latest release: defaultUrl for released builds, and for an
// integration-test build the URL named by releaseUrlOverrideFileStr when that
// file exists in the org's data directory. A missing, unreadable, or empty
// override file falls back to defaultUrl, so a fixture that failed to write it
// leaves the agent updating normally rather than silently not updating at all.
func ResolveLatestReleaseUrl(logger hclog.Logger, orgId string, defaultUrl string) string {
	return resolveLatestReleaseUrl(logger, GetDataDirectory(orgId), defaultUrl)
}

func resolveLatestReleaseUrl(logger hclog.Logger, dataDir string, defaultUrl string) string {
	if releaseUrlOverrideFileStr == "" {
		return defaultUrl
	}

	path := filepath.Join(dataDir, releaseUrlOverrideFileStr)
	//nolint:gosec // G304: an integration-build knob (empty in release builds) naming a file in the agent's data directory
	contents, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Failed to read release url override", "path", path, "error", err)
		}
		return defaultUrl
	}

	url := strings.TrimSpace(string(contents))
	if url == "" {
		return defaultUrl
	}

	logger.Info("Using release url override", "path", path, "url", url)
	return url
}

type RunCommandFunc = func(path string, args []string) error

// CommandActivity is the updater's view of command execution in the service,
// so that an update - which stops the service, replaces the binary and starts
// it again - is not launched while a command is executing (sc-119836). Since
// sc-118039 the update was the only remaining path on which the agent killed a
// running command for a reason unrelated to the command: a long installer that
// overlapped an update check landing on a new release was cut off part-way and
// reported to the engine as interrupted by the agent's own upgrade.
type CommandActivity interface {
	// Executing reports how many commands are executing at this moment.
	Executing() int
	// HoldNewCommands stops the workers from starting any new queued command for
	// the next d (a later call replaces the deadline). Held commands stay
	// journaled and run after the restart. Without the hold a steady stream of
	// commands could keep Executing above zero and defer an update forever.
	HoldNewCommands(d time.Duration)
	// ReleaseNewCommands lifts the hold, for an update that will not happen
	// after all (the updater was stopped mid-wait, or the helper failed to
	// start).
	ReleaseNewCommands()
}

const (
	checkTimeout    = 30 * time.Second
	downloadTimeout = 5 * time.Minute

	// updateIdlePollInterval is how often a deferred update re-checks whether
	// the in-flight commands have finished.
	updateIdlePollInterval = 30 * time.Second

	// updateIdleWaitMargin is added to the per-command timeout to form the
	// longest a deferred update will wait: every command either finishes or
	// is killed by its own deadline within the timeout, so a wait that long
	// plus a margin for the postback can only be exceeded by a command the
	// timeout itself failed to end. Past it the update proceeds and says so at
	// Warn, so a hung command cannot block a security release indefinitely.
	updateIdleWaitMargin = time.Minute

	// updateHoldDuration is how long new commands stay parked once the helper
	// has been launched. The helper stops this process within seconds, and a
	// helper that never does (crashed before the stop) must not leave the
	// agent refusing commands for the rest of its life: when the hold lapses
	// the parked commands are replayed on the next connection cycle.
	updateHoldDuration = 10 * time.Minute

	// updatesDirMod is the mode of the directory downloaded installers are
	// written to. It is deliberately tighter than utils.DefaultDirMod: the agent
	// runs as root/SYSTEM and is the only thing that ever reads these files, so
	// nothing is gained by letting every local account traverse a directory that
	// holds executable agent binaries. Ignored on Windows, where the directory
	// inherits the ACL of the data directory it is created under.
	updatesDirMod os.FileMode = 0o700

	// maxInstallerDownloadSize bounds how many bytes Download will accept for the
	// installer binary. Agent Smith's compiled binaries are tens of megabytes;
	// this ceiling is generous headroom above that so a legitimate release is
	// never at risk, while a misbehaving or compromised release endpoint cannot
	// fill the updates directory (and the volume under it) by serving an
	// oversized or endless body — downloadTimeout bounds how long the request
	// runs but not how many bytes a slow-but-still-connected sender can push in
	// that window.
	maxInstallerDownloadSize int64 = 200 * 1024 * 1024

	// updateWindowRecheck is the longest the updater sleeps at a time while it
	// waits for the update window (sc-132993): each wake re-reads the wall
	// clock, so a clock step or a daylight-saving change moves the opening it
	// waits for within this long, rather than leaving a timer armed for a
	// moment that no longer means the window's start.
	updateWindowRecheck = 15 * time.Minute

	// assetDigestPrefix is the algorithm prefix GitHub's Releases API uses on
	// an asset's digest field, e.g. "sha256:<64 hex chars>". See
	// parseAssetDigest.
	assetDigestPrefix = "sha256:"
)

type defaultUpdater struct {
	logger           hclog.Logger
	device           *Device
	latestReleaseUrl string
	githubToken      string
	runCommand       RunCommandFunc
	checkClient      *http.Client
	downloadClient   *http.Client
	chmod            func(name string, mode os.FileMode) error
	// updatesDir is where Download writes the installer binary. It is resolved
	// once at construction from the device's org id so tests can point it at a
	// scratch directory instead of the real installation path.
	updatesDir string
	// activity, when set, defers the restart while commands are executing; see
	// waitForIdle. nil (the config-mode and test paths) means no deferral.
	activity CommandActivity
	// idlePoll, idleMaxWait and holdDuration are the deferral's cadence, ceiling
	// and post-launch hold; zero means the documented defaults (idleMaxWait is
	// then derived from the device's per-command timeout). Tests shorten them.
	idlePoll     time.Duration
	idleMaxWait  time.Duration
	holdDuration time.Duration
	// liveDevice, when set, supplies the device settings in effect now, so the
	// update helper inherits a logging level or auto-update toggle applied
	// from the device twin after startup (sc-129688). nil reads *device.
	liveDevice func() Device
	// proxy is the outbound proxy for the release and download requests;
	// nil resolves the device's own (sc-129691).
	proxy utils.ProxyFunc
	// reportStatus receives what each check learned and whether the update
	// is waiting for its window (sc-132993); nil reports nothing.
	reportStatus func(UpdateStatus)
	// wake ends a wait for the update window early, when the settings that
	// decide it (the window, the channel) change; nil never wakes it.
	wake <-chan struct{}
	// now and windowRecheck are the window wait's clock and re-read cadence;
	// zero values select time.Now and updateWindowRecheck. Tests only.
	now           func() time.Time
	windowRecheck time.Duration
}

// UpdateStatus is what the updater last learned about a newer release, for
// the fleet-health object (sc-132993).
type UpdateStatus struct {
	CheckedAt time.Time
	// Available is whether the release the channel points at is newer than
	// this agent, and Version is that release's tag when it is.
	Available bool
	Version   string
	// WindowOpensAt is when the update window next opens while the updater
	// waits for it with a newer release in hand; zero otherwise.
	WindowOpensAt time.Time
	// Skipped is set when Version is a release an earlier auto-update to was
	// rolled back from (sc-132989): it is not installed again.
	Skipped bool
}

// WithUpdateStatus makes the updater report each check's outcome and its
// waits for the update window to report (sc-132993).
func WithUpdateStatus(report func(UpdateStatus)) UpdaterOption {
	return func(u *defaultUpdater) { u.reportStatus = report }
}

// WithSettingsWake ends a wait for the update window as soon as wake
// delivers, so a window or channel the device twin changed is acted on at once
// rather than at the next re-read (sc-132993).
func WithSettingsWake(wake <-chan struct{}) UpdaterOption {
	return func(u *defaultUpdater) { u.wake = wake }
}

// UpdaterOption configures an optional behaviour of the updater.
type UpdaterOption func(*defaultUpdater)

// WithLiveDevice makes the updater read the device settings from current at
// the moment it needs them rather than from the device it was built with.
func WithLiveDevice(current func() Device) UpdaterOption {
	return func(u *defaultUpdater) { u.liveDevice = current }
}

func NewUpdater(
	logger hclog.Logger,
	device *Device,
	latestReleaseUrl string,
	githubToken string,
	runCommand RunCommandFunc,
	activity CommandActivity,
	opts ...UpdaterOption,
) Updater {
	u := &defaultUpdater{
		logger:           logger,
		device:           device,
		latestReleaseUrl: latestReleaseUrl,
		githubToken:      githubToken,
		runCommand:       runCommand,
		checkClient:      &http.Client{Timeout: checkTimeout},
		downloadClient:   &http.Client{Timeout: downloadTimeout},
		chmod:            os.Chmod,
		updatesDir:       GetUpdatesDirectory(device.RewstOrgId),
		activity:         activity,
	}
	for _, opt := range opts {
		opt(u)
	}
	// One transport for both clients, through the proxy the caller resolved
	// (WithProxy) or, without one, the device's own - an invalid proxy_url
	// then falls back to the environment, since this path cannot report it.
	proxy := u.proxy
	if proxy == nil {
		var err error
		if proxy, err = device.Proxy(); err != nil {
			proxy, _ = utils.ResolveProxy("")
		}
	}
	transport := utils.ProxyTransport(proxy)
	u.checkClient.Transport = transport
	u.downloadClient.Transport = transport
	return u
}

// WithProxy makes the updater's release and download requests go through
// proxy, the one the service resolved at startup (sc-129691).
func WithProxy(proxy utils.ProxyFunc) UpdaterOption {
	return func(u *defaultUpdater) { u.proxy = proxy }
}

// currentDevice is the device settings in effect now; see WithLiveDevice.
func (u *defaultUpdater) currentDevice() Device {
	if u.liveDevice != nil {
		return u.liveDevice()
	}
	return *u.device
}

// Check resolves the release the device's channel points at (sc-129692).
// The stable channel asks the latest-release endpoint, which GitHub answers
// with the newest full release and never a pre-release; the beta channel
// lists the releases (ReleasesListUrl) and takes the highest semantic
// version among them, pre-releases included - so a beta device moves to the
// full release once it is published, and a stable device never sees the
// beta. Drafts are skipped on both.
func (u *defaultUpdater) Check(ctx context.Context) (Release, error) {
	return u.check(ctx, u.currentDevice().ResolvedReleaseChannel())
}

// check is Check on a channel the caller resolved, so Run logs the channel
// the release was actually selected on.
func (u *defaultUpdater) check(ctx context.Context, channel string) (Release, error) {
	u.logger.Info("Checking for updates", "channel", channel)
	if u.githubToken != "" {
		u.logger.Info("GitHub token provided for update check")
	}
	if channel == ReleaseChannelBeta {
		url := ReleasesListUrl(u.latestReleaseUrl)
		var releases []Release
		if err := u.fetchJSON(ctx, url, &releases); err != nil {
			return Release{}, err
		}
		release, err := highestRelease(releases)
		if err != nil {
			u.logger.Error("No usable release in the list", "url", url, "error", err)
			return Release{}, err
		}
		return release, nil
	}
	var release Release
	if err := u.fetchJSON(ctx, u.latestReleaseUrl, &release); err != nil {
		return Release{}, err
	}
	return release, nil
}

// releasesListPageSize is how many releases the beta channel reads: GitHub's
// list is newest first, so the highest version is in the first page; the
// default page keeps the body small (about a tenth of the 100-entry one).
const releasesListPageSize = 30

// maxReleaseResponseSize bounds the release endpoint's body the way
// maxConfigResponseSize bounds the config fetch and maxInstallerDownloadSize
// the download: checkTimeout bounds the time, this bounds the bytes a
// misdirected override or captive portal can push in that time. A 100-entry
// list measured about 1.2 MiB; the default page about a third of that.
const maxReleaseResponseSize = 4 << 20

// ReleasesListUrl is the releases list the beta channel reads, derived from
// the latest-release endpoint: GitHub's ".../releases/latest" becomes
// ".../releases", and any other endpoint (an integration-test override) is
// asked for its list the same way, so a stub serves both shapes under one
// prefix. A trailing slash is dropped and an existing query string kept.
func ReleasesListUrl(latestReleaseUrl string) string {
	u, err := url.Parse(latestReleaseUrl)
	if err != nil {
		return strings.TrimSuffix(latestReleaseUrl, "/latest") +
			"?per_page=" + strconv.Itoa(releasesListPageSize)
	}
	u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/latest")
	q := u.Query()
	q.Set("per_page", strconv.Itoa(releasesListPageSize))
	u.RawQuery = q.Encode()
	return u.String()
}

// highestRelease picks the release with the highest semantic version,
// pre-releases included and drafts excluded. A tag that does not parse is
// skipped with the others considered, so one malformed tag cannot hide a
// valid release; an empty or all-draft list is an error.
func highestRelease(releases []Release) (Release, error) {
	var best Release
	var bestVersion semver
	found := false
	for _, r := range releases {
		if r.Draft {
			continue
		}
		v, err := parseVersion(r.TagName)
		if err != nil {
			continue
		}
		if !found || compareVersions(v, bestVersion) > 0 {
			best, bestVersion, found = r, v, true
		}
	}
	if !found {
		return Release{}, errors.New("the releases list holds no release with a usable version tag")
	}
	return best, nil
}

// fetchJSON performs one authenticated GET of the release endpoint and
// decodes a 200 body into out.
func (u *defaultUpdater) fetchJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if u.githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.githubToken)
	}

	resp, err := u.checkClient.Do(req)
	if err != nil {
		u.logger.Error("Failed to fetch latest release", "url", url, "error", err)
		return err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			u.logger.Error("Failed to close response", "error", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		u.logger.Error("Failed to fetch latest release", "url", url, "status", resp.StatusCode)
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseResponseSize+1))
	if err != nil {
		u.logger.Error("Failed to read release", "url", url, "error", err)
		return err
	}
	if len(body) > maxReleaseResponseSize {
		err := fmt.Errorf("release endpoint response exceeds %d bytes", maxReleaseResponseSize)
		u.logger.Error("Failed to read release", "url", url, "error", err)
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		u.logger.Error("Failed to parse release", "url", url, "error", err)
		return err
	}
	return nil
}

func (u *defaultUpdater) Update(updaterExecutablePath string) error {
	device := u.currentDevice()
	args := []string{
		"--org-id",
		device.RewstOrgId,
		"--update",
		"--logging-level",
		string(device.LoggingLevel),
	}

	if device.UseSyslog {
		args = append(args, "--syslog")
	}

	if device.DisableAgentPostback {
		args = append(args, "--disable-agent-postback")
	}

	if device.DisableAutoUpdates {
		args = append(args, "--no-auto-updates")
	}

	// The beta channel the check ran on reaches the restarted agent even when
	// the twin's persist of it failed (sc-129692). Stable is never forwarded:
	// it is the default, an absent flag leaves the saved channel alone, and
	// the helper is the downloaded binary - a release older than this flag
	// (what the live smoke updates an integration build to) would refuse it
	// with "flag provided but not defined". A beta device only ever moves to
	// a release that has the flag.
	if device.ResolvedReleaseChannel() == ReleaseChannelBeta {
		args = append(args, "--release-channel", ReleaseChannelBeta)
	}

	u.logger.Debug("Running update command", "path", updaterExecutablePath, "args", args)

	return u.runCommand(updaterExecutablePath, args)
}

func (u *defaultUpdater) Download(
	ctx context.Context,
	asset Asset,
) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.Url, nil)
	if err != nil {
		return "", err
	}

	req.Header.Add("Accept", "application/octet-stream")
	if u.githubToken != "" {
		req.Header.Set("Authorization", "Bearer "+u.githubToken)
	}

	resp, err := u.downloadClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download failed with status code: %d", resp.StatusCode)
	}

	// The installer is written to a directory this agent owns rather than the
	// shared system temp directory, so the startup sweep that reclaims it can
	// never reach a file another program wrote and the binary is not left
	// executable in a world-readable location. See GetUpdatesDirectory. The
	// directory is created on demand because a fresh install has never
	// downloaded an update.
	if err := os.MkdirAll(u.updatesDir, updatesDirMod); err != nil {
		return "", fmt.Errorf("failed to create updates directory %s: %w", u.updatesDir, err)
	}

	file, err := os.CreateTemp(u.updatesDir, installerTempPattern)
	if err != nil {
		return "", err
	}

	success := false
	defer func() {
		_ = file.Close()
		if !success {
			if removeErr := os.Remove(file.Name()); removeErr != nil {
				u.logger.Error(
					"Failed to remove temp installer file",
					"path", file.Name(),
					"error", removeErr,
				)
			}
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(
		io.MultiWriter(file, hasher),
		io.LimitReader(resp.Body, maxInstallerDownloadSize+1),
	)
	if err != nil {
		return "", err
	}
	if written > maxInstallerDownloadSize {
		return "", fmt.Errorf(
			"installer download for %s exceeds maximum allowed size of %d bytes",
			asset.Name, maxInstallerDownloadSize,
		)
	}
	if err = u.chmod(file.Name(), utils.DefaultExecutableFileMod); err != nil {
		return "", fmt.Errorf("failed to set executable permission on installer: %w", err)
	}

	// The download is not trusted until its bytes are verified against the
	// SHA-256 digest GitHub's own Releases API computed for this asset when it
	// was uploaded: a corrupted-but-200 download, a MITM'd release asset, or a
	// compromised release process would otherwise be written to disk, marked
	// executable, and handed straight to Update() with nothing having looked at
	// its contents. A missing or malformed digest fails closed rather than
	// falling back to running the binary unverified.
	expectedDigest, err := parseAssetDigest(asset)
	if err != nil {
		return "", fmt.Errorf("failed to verify installer for %s: %w", asset.Name, err)
	}
	actualDigest := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actualDigest, expectedDigest) {
		return "", fmt.Errorf(
			"checksum mismatch for %s: expected %s, got %s",
			asset.Name, expectedDigest, actualDigest,
		)
	}

	success = true
	return file.Name(), nil
}

// parseAssetDigest extracts and validates the SHA-256 hex digest GitHub
// computed for asset when it received the upload (asset.Digest, format
// "sha256:<64 hex chars>" — see the GitHub Releases API's asset object). It
// fails closed — callers must not fall back to installing asset unverified —
// when the digest is missing, uses an algorithm other than sha256, or isn't a
// well-formed 64-character hex string. The returned hash is lowercased for a
// case-insensitive comparison against the lowercase hex hex.EncodeToString
// produces.
func parseAssetDigest(asset Asset) (string, error) {
	hash, found := strings.CutPrefix(asset.Digest, assetDigestPrefix)
	if !found {
		return "", fmt.Errorf("release asset %s has no usable sha256 digest (got %q)",
			asset.Name, asset.Digest)
	}

	hash = strings.ToLower(hash)
	if len(hash) != sha256.Size*2 {
		return "", fmt.Errorf(
			"release asset %s has a malformed digest %q",
			asset.Name,
			asset.Digest,
		)
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return "", fmt.Errorf(
			"release asset %s has a malformed digest %q",
			asset.Name,
			asset.Digest,
		)
	}

	return hash, nil
}

func (u *defaultUpdater) Run(ctx context.Context) error {
	var latestRelease Release
	for {
		device := u.currentDevice()
		channel := device.ResolvedReleaseChannel()
		release, err := u.check(ctx, channel)
		if err != nil {
			return err
		}

		u.logger.Info(
			"Latest release",
			"tag_name", release.TagName,
			"channel", channel,
			"prerelease", release.Prerelease,
		)

		isNewer, err := isNewerVersion(version.Version, release.TagName)
		if err != nil {
			return fmt.Errorf("failed to compare current version %q against latest release %q: %w",
				version.Version, release.TagName, err)
		}
		checkedAt := u.clock()
		if !isNewer {
			u.report(UpdateStatus{CheckedAt: checkedAt})
			u.logger.Info("No updates available")
			return nil
		}

		// A release this endpoint already updated to and rolled back from
		// (sc-132989) is not installed again: it would fail the same way. The
		// skip lasts until the channel points at another release.
		if rec := u.lastUpdate(); rec.Skips(release.TagName) {
			u.report(UpdateStatus{
				CheckedAt: checkedAt,
				Available: true,
				Version:   release.TagName,
				Skipped:   true,
			})
			u.logger.Info(
				"Skipping the release: an update to it was rolled back on this endpoint; waiting for a newer one",
				"version",
				release.TagName,
				"outcome",
				rec.Outcome,
				"at",
				rec.At.Format(time.RFC3339),
				"reason",
				rec.Reason,
			)
			return nil
		}

		// The update window (sc-132993) gates the download and the restart,
		// not the check: a newer release found outside it is reported and
		// waited for, then checked again once the window opens - or the
		// settings that decide it change - so what is installed is what the
		// channel points at then, inside the window in effect then.
		window := device.ResolvedUpdateWindow()
		if window.Contains(checkedAt) {
			u.report(UpdateStatus{CheckedAt: checkedAt, Available: true, Version: release.TagName})
			latestRelease = release
			break
		}
		if err := u.waitForWindow(ctx, window, release.TagName, checkedAt); err != nil {
			return err
		}
	}

	u.logger.Info("Updating agent", "version", latestRelease.TagName)

	applicableAsset, err := u.SelectAsset(latestRelease)
	if err != nil {
		return err
	}

	executablePath, err := u.Download(ctx, applicableAsset)
	if err != nil {
		return err
	}

	// The download is done and kept: however long the wait, it is not repeated.
	if err := u.waitForIdle(ctx); err != nil {
		return err
	}

	if err := u.Update(executablePath); err != nil {
		// No restart is coming; let the workers take commands again.
		if u.activity != nil {
			u.activity.ReleaseNewCommands()
		}
		return err
	}
	return nil
}

// lastUpdate is the record of the last auto-update the --update helper kept
// in the updates directory (sc-132989), or nil. An unreadable record is a
// Warn and no skip: refusing every release over a corrupt file would strand
// the endpoint on its current version.
func (u *defaultUpdater) lastUpdate() *LastUpdate {
	rec, err := ReadLastUpdate(u.updatesDir)
	if err != nil {
		u.logger.Warn("Failed to read the last update record", "dir", u.updatesDir, "error", err)
		return nil
	}
	return rec
}

// clock is the wall clock the update window is read against.
func (u *defaultUpdater) clock() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

// report hands a check's outcome to the fleet-health object, when wired.
func (u *defaultUpdater) report(status UpdateStatus) {
	if u.reportStatus != nil {
		u.reportStatus(status)
	}
}

// waitForWindow waits for the update window to open with a newer release in
// hand (sc-132993). It logs once at Info, reports when the window opens, and
// returns nil when it has opened or when the settings that decide it changed
// (the wake channel, or a live window that differs from the one waited for),
// so Run checks again; it returns ctx's error when the updater stops. The
// wait is bounded by the next opening, at most a day away, and re-reads the
// wall clock at least every updateWindowRecheck so a clock step cannot leave
// it waiting for a moment that is no longer the window's start.
func (u *defaultUpdater) waitForWindow(
	ctx context.Context,
	window UpdateWindow,
	version string,
	now time.Time,
) error {
	// A wake delivered while nothing was waiting is stale: the check that
	// led here already read the settings it signalled.
	select {
	case <-u.wake:
	default:
	}
	opens := window.NextOpen(now)
	u.report(UpdateStatus{CheckedAt: now, Available: true, Version: version, WindowOpensAt: opens})
	u.logger.Info(
		"Update available; waiting for the update window",
		"version", version,
		"window", window.String(),
		"opens_at", opens.Format(time.RFC3339),
		"in", opens.Sub(now).Round(time.Second),
	)
	recheck := u.windowRecheck
	if recheck <= 0 {
		recheck = updateWindowRecheck
	}
	started := now
	for {
		now := u.clock()
		wait := window.NextOpen(now).Sub(now)
		if wait <= 0 {
			u.logger.Info(
				"Update window open; checking for the release again",
				"window", window.String(),
				"waited", now.Sub(started).Round(time.Second),
			)
			return nil
		}
		timer := time.NewTimer(min(wait, recheck))
		select {
		case <-ctx.Done():
			timer.Stop()
			u.logger.Info(
				"Update window wait abandoned: updater stopping",
				"waited", u.clock().Sub(started).Round(time.Second),
			)
			return ctx.Err()
		case <-u.wake:
			timer.Stop()
			u.logger.Info("Update settings changed while waiting for the window; checking again")
			return nil
		case <-timer.C:
		}
		if live := u.currentDevice().ResolvedUpdateWindow(); live != window {
			u.logger.Info(
				"Update window changed while waiting; checking again",
				"window", live.String(),
			)
			return nil
		}
	}
}

// waitForIdle defers launching the update helper until no command is
// executing, so the restart cannot cut a running command off part-way
// (sc-119836). New queued commands are parked first - they stay journaled and
// run after the restart - so a steady stream cannot keep the count above zero
// and defer the update forever; that hold is the bound. The wait itself is
// bounded by the per-command timeout plus a margin: past it the update
// proceeds with a Warn, because a command the per-command deadline failed to
// end must not block a security release. The wait is interruptible by the
// updater stopping, in which case the hold is lifted.
func (u *defaultUpdater) waitForIdle(ctx context.Context) error {
	if u.activity == nil {
		return nil
	}
	poll, maxWait, hold := u.idlePoll, u.idleMaxWait, u.holdDuration
	if poll <= 0 {
		poll = updateIdlePollInterval
	}
	if maxWait <= 0 {
		maxWait = u.currentDevice().ResolvedCommandTimeout() + updateIdleWaitMargin
	}
	if hold <= 0 {
		hold = updateHoldDuration
	}

	// Park new commands for the whole wait plus the helper's own window; the
	// hold is re-armed to the shorter post-launch window once the wait ends -
	// unless the wait was abandoned, in which case no helper is coming and the
	// hold is lifted instead. Re-arming it there parked every new command for
	// the post-launch window behind a restart that never happened (sc-129688:
	// the device twin can now stop the updater mid-wait).
	u.activity.HoldNewCommands(maxWait + hold)
	abandoned := false
	defer func() {
		if abandoned {
			u.activity.ReleaseNewCommands()
			return
		}
		u.activity.HoldNewCommands(hold)
	}()

	executing := u.activity.Executing()
	if executing == 0 {
		return nil
	}
	u.logger.Info(
		"Deferring update until in-flight commands finish",
		"executing", executing,
		"poll_interval", poll,
		"max_wait", maxWait,
	)

	started := time.Now()
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			abandoned = true
			u.logger.Info(
				"Update deferral abandoned: updater stopping",
				"executing", u.activity.Executing(),
				"waited", time.Since(started),
			)
			return ctx.Err()
		case <-deadline.C:
			u.logger.Warn(
				"Proceeding with update although commands are still executing; "+
					"they will be reported to the engine as interrupted",
				"executing", u.activity.Executing(),
				"waited", time.Since(started),
				"max_wait", maxWait,
			)
			return nil
		case <-ticker.C:
			if n := u.activity.Executing(); n == 0 {
				u.logger.Info(
					"In-flight commands finished; proceeding with update",
					"waited", time.Since(started),
				)
				return nil
			}
		}
	}
}

// isNewerVersion reports whether latest is a semantically newer version than
// current. Both are expected in the tag_format .cz.toml produces
// ("vMAJOR.MINOR.PATCH", optionally "-<prerelease>" and "+<build>"). The
// comparison follows semantic versioning 2.0 precedence (sc-129692): the
// numeric components first, then a version without a pre-release suffix is
// newer than the same version with one ("v1.7.0" after "v1.7.0-beta.1"), and
// two pre-releases compare identifier by identifier (numerically where both
// are numbers, "beta.2" after "beta.1"); build metadata is ignored. Comparing
// tags for inequality rather than "newer than" let a release process mistake
// — republishing an older tag as the one the check endpoint returns, or a
// test/staging feed pointed at a stale release — silently downgrade the whole
// fleet; comparing for equality with no ordering at all would do the same for
// a genuinely older tag. An unparseable version is reported as an error
// instead of guessed at, so a malformed tag can neither be silently skipped
// nor silently treated as newer.
func isNewerVersion(current, latest string) (bool, error) {
	c, err := parseVersion(current)
	if err != nil {
		return false, fmt.Errorf("invalid current version %q: %w", current, err)
	}
	l, err := parseVersion(latest)
	if err != nil {
		return false, fmt.Errorf("invalid latest version %q: %w", latest, err)
	}
	return compareVersions(l, c) > 0, nil
}

// semver is a parsed version: the numeric components and the pre-release
// identifiers (none for a full release).
type semver struct {
	parts [3]int
	pre   []string
}

// compareVersions orders two parsed versions by semantic-versioning
// precedence: -1 when a is lower, 1 when higher, 0 when equal.
func compareVersions(a, b semver) int {
	if c := slices.Compare(a.parts[:], b.parts[:]); c != 0 {
		return c
	}
	switch {
	case len(a.pre) == 0 && len(b.pre) == 0:
		return 0
	case len(a.pre) == 0:
		return 1 // a full release is newer than any of its pre-releases
	case len(b.pre) == 0:
		return -1
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		if c := comparePrereleaseIdentifier(a.pre[i], b.pre[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a.pre), len(b.pre)) // "beta.1" is newer than "beta"
}

// comparePrereleaseIdentifier applies the identifier rule: numeric
// identifiers compare numerically and rank below alphanumeric ones; the rest
// compare lexically in ASCII order. parseVersion has refused leading zeros,
// so two numeric identifiers compare by length and then digit by digit,
// which needs no integer conversion and cannot overflow.
func comparePrereleaseIdentifier(a, b string) int {
	aNum, bNum := isNumericIdentifier(a), isNumericIdentifier(b)
	switch {
	case aNum && bNum:
		if c := cmp.Compare(len(a), len(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	case aNum:
		return -1
	case bNum:
		return 1
	}
	return strings.Compare(a, b)
}

// isNumericIdentifier reports whether id is one or more ASCII digits.
func isNumericIdentifier(id string) bool {
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return id != ""
}

// parseVersion parses a version tag: an optional leading "v", the numeric
// MAJOR.MINOR.PATCH, an optional "-<pre-release>" whose dot-separated
// identifiers (ASCII letters, digits and hyphens; a numeric identifier has
// no leading zero) are kept for precedence, and an optional "+<build>" that
// is discarded. Every error quotes the tag as it was given.
func parseVersion(tag string) (semver, error) {
	var out semver
	v := strings.TrimPrefix(tag, "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	core := v
	if i := strings.IndexByte(v, '-'); i >= 0 {
		core = v[:i]
		pre := v[i+1:]
		if pre == "" {
			return out, fmt.Errorf("empty pre-release suffix in %q", tag)
		}
		out.pre = strings.Split(pre, ".")
		for _, id := range out.pre {
			if err := validatePrereleaseIdentifier(id); err != nil {
				return out, fmt.Errorf("pre-release identifier %q in %q: %w", id, tag, err)
			}
		}
	}
	segments := strings.Split(core, ".")
	if len(segments) != 3 {
		return out, fmt.Errorf("expected MAJOR.MINOR.PATCH in %q", tag)
	}
	for i, segment := range segments {
		if !isNumericIdentifier(segment) {
			return out, fmt.Errorf("invalid numeric component %q in %q", segment, tag)
		}
		n, err := strconv.Atoi(segment)
		if err != nil {
			return out, fmt.Errorf("invalid numeric component %q in %q", segment, tag)
		}
		out.parts[i] = n
	}
	return out, nil
}

// validatePrereleaseIdentifier applies the semantic-versioning grammar to
// one dot-separated pre-release identifier.
func validatePrereleaseIdentifier(id string) error {
	if id == "" {
		return errors.New("empty identifier")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '-' {
			return fmt.Errorf("character %q is not allowed", c)
		}
	}
	if isNumericIdentifier(id) && len(id) > 1 && id[0] == '0' {
		return errors.New("a numeric identifier cannot have a leading zero")
	}
	return nil
}

type AutoUpdateRunner struct {
	logger      hclog.Logger
	updater     Updater
	interval    time.Duration
	maxRetries  int
	baseBackoff time.Duration
	// maxBackoff caps every retry slot; derived from the check interval at
	// construction (see updateMaxRetryBackoff).
	maxBackoff time.Duration
	ctx        context.Context
	cancel     context.CancelFunc
	stop       chan struct{}
	done       chan struct{}
}

func NewAutoUpdateRunner(
	logger hclog.Logger,
	updater Updater,
	interval time.Duration,
	maxRetries int,
	baseBackoff time.Duration,
) *AutoUpdateRunner {
	ctx, cancel := context.WithCancel(context.Background())
	return &AutoUpdateRunner{
		logger:      logger,
		updater:     updater,
		interval:    interval,
		maxRetries:  maxRetries,
		baseBackoff: baseBackoff,
		maxBackoff:  updateMaxRetryBackoff(interval),
		ctx:         ctx,
		cancel:      cancel,
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
}

func (r *AutoUpdateRunner) Start() {
	r.logger.Info("Starting auto updater", "version", version.Version, "interval", r.interval)

	go func() {
		defer close(r.done)

		timer := time.NewTimer(r.interval)
		defer timer.Stop()

		for {
			select {
			case <-r.stop:
				r.logger.Info("Auto updater stopped")
				return
			case <-timer.C:
				if err := r.runUpdate(); err != nil {
					// Stop cancels the context before signalling the loop, so a
					// check or download it interrupted fails with a cancellation:
					// that is the updater being turned off, not an update failure.
					if r.ctx.Err() != nil {
						r.logger.Info("Auto updater stopped")
						return
					}
					r.logger.Error("Update failed, starting retry backoff", "error", err)
					if r.retryWithBackoff() {
						// A stop observed inside the backoff wait exits here rather
						// than through the select above, so it is logged here too:
						// otherwise the one path where a stop has to interrupt a
						// pending wait - the path the bounded, jittered schedule
						// exists for - would be the only one that leaves no record
						// of the updater shutting down.
						r.logger.Info("Auto updater stopped")
						return
					}
				}
				timer.Reset(r.interval)
			}
		}
	}()
}

// runUpdate invokes the updater's Run with panic recovery so a fault on the
// update path (malformed release JSON, a library or RPC panic, an unexpected
// nil) is recovered and logged with a stack trace instead of crashing the
// agent. A recovered panic is surfaced as an error so the normal failure path
// (retry backoff, then resume on schedule) continues unchanged.
func (r *AutoUpdateRunner) runUpdate() (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = utils.LogRecoveredPanic(r.logger, rec, "scope", "auto_update_tick")
		}
	}()

	return r.updater.Run(r.ctx)
}

func (r *AutoUpdateRunner) Stop() {
	// Cancel the context first so any in-flight update check or download HTTP
	// request is aborted promptly instead of blocking on the client Timeout,
	// then signal the run loop to exit and wait for it to finish.
	r.cancel()
	close(r.stop)
	<-r.done
}

// retryBackoff returns the delay to wait before the given zero-based retry
// attempt: the exponential schedule base * 2^attempt, clamped to the runner's
// cap (see DefaultUpdateMaxRetryBackoff) and spread with up to ±25% jitter. The
// result is always strictly positive and never exceeds the cap, for any attempt
// number, so the wait can never fire immediately or outlive the check interval.
func (r *AutoUpdateRunner) retryBackoff(attempt int) time.Duration {
	base := r.baseBackoff
	if base <= 0 {
		base = defaultBaseBackoff
	}
	maxBackoff := r.maxBackoff
	if maxBackoff <= 0 {
		maxBackoff = updateMaxRetryBackoff(r.interval)
	}

	return utils.JitteredBackoff(base, maxBackoff, attempt)
}

// retryWithBackoff re-runs a failed update on an exponential schedule, returning
// true when the runner was stopped mid-backoff so the caller exits its loop.
//
// Each slot is computed by utils.JitteredBackoff and is therefore bounded by
// r.maxBackoff (see DefaultUpdateMaxRetryBackoff) and spread with up to ±25%
// jitter. The bound keeps the doubling from overflowing into a negative duration
// that would make the wait return immediately and busy-spin against the release
// endpoint; the jitter keeps a whole fleet that failed against the same
// unavailable or rate-limiting endpoint from retrying in lockstep and sustaining
// the outage it is recovering from. The wait remains interruptible by r.stop, so
// a service stop is never delayed by a long backoff.
func (r *AutoUpdateRunner) retryWithBackoff() bool {
	for attempt := range r.maxRetries {
		backoff := r.retryBackoff(attempt)
		r.logger.Info("Retrying update", "attempt", attempt+1, "backoff", backoff)

		select {
		case <-r.stop:
			return true
		case <-time.After(backoff):
		}

		if err := r.runUpdate(); err != nil {
			r.logger.Error("Retry failed", "attempt", attempt+1, "error", err)
			continue
		}

		r.logger.Info("Update succeeded on retry", "attempt", attempt+1)
		return false
	}

	r.logger.Error("All retries exhausted")
	return false
}
