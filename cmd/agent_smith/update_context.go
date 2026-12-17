package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/service"
	"github.com/RewstApp/agent-smith-go/internal/utils"
)

type updateContext struct {
	OrgId                string
	Update               bool
	LoggingLevel         string
	UseSyslog            bool
	DisableAgentPostback bool
	NoAutoUpdates        bool
	GithubToken          string
	MqttQos              int
	ServiceUsername      string
	ServicePassword      string
	Tuning               tuningFlags
	// ProxyURL replaces the saved proxy_url when ProxyURLProvided; an empty
	// value removes it (sc-129691).
	ProxyURL         string
	ProxyURLProvided bool
	// PostbackURL replaces the saved postback_url when PostbackURLProvided;
	// an empty value restores the default (sc-139472).
	PostbackURL         string
	PostbackURLProvided bool
	// PostbackCA is --postback-ca-file (sc-143993): it replaces the saved
	// postback_ca_pem when given, and an empty file clears it.
	PostbackCA postbackCAFlag
	// ReleaseChannel replaces the saved release_channel when
	// ReleaseChannelProvided (sc-129692); absent, the saved one stays.
	ReleaseChannel         string
	ReleaseChannelProvided bool
	// UpdateWindow replaces the saved update_window when
	// UpdateWindowProvided (sc-132993); an empty value clears it to any
	// time, and absent, the saved one stays.
	UpdateWindow         string
	UpdateWindowProvided bool
	// LogCompress replaces the saved log_compress when LogCompressProvided
	// (sc-132996); absent, the saved one stays, so an update never turns it
	// off by leaving the flag out.
	LogCompress         bool
	LogCompressProvided bool
	// VerifyUpdate makes a manual run wait for the updated agent to
	// subscribe, reinstall the previous binary and config.json when it does
	// not, and exit non-zero unless it did (sc-141247). Not saved; the
	// helper the auto-updater starts is verified without it.
	VerifyUpdate bool

	Sys    agent.SystemInfoProvider
	Domain agent.DomainInfoProvider

	ServiceManager service.ServiceManager
	FS             utils.FileSystem

	// exitWait holds the test seams for the bounded wait for the old agent
	// process to exit. Zero values select the documented defaults, so nothing
	// outside tests ever sets it.
	exitWait exitWaitOptions
	// updatesDir replaces the org's updates directory, and guardHook sees the
	// rollback guard before it is used (sc-132989). Tests only.
	updatesDir string
	guardHook  func(*updateGuard)
}

// resolvedUpdatesDir is the org's updates directory, or the one a test set.
func (params *updateContext) resolvedUpdatesDir() string {
	if params.updatesDir != "" {
		return params.updatesDir
	}
	return agent.GetUpdatesDirectory(params.OrgId)
}

// newUpdateFlagSet builds the flag set for update mode, binding flags to the
// provided params. It is shared between argument parsing and usage rendering so
// that the per-flag descriptions stay in a single place.
func newUpdateFlagSet(params *updateContext) *flag.FlagSet {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.StringVar(&params.OrgId, "org-id", "", "Organization ID")
	fs.BoolVar(&params.Update, "update", false, "Update the agent")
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
	fs.BoolVar(&params.NoAutoUpdates, "no-auto-updates", false, "No auto updates")
	fs.StringVar(&params.GithubToken, "github-token", "", "GitHub token for update checks")
	fs.IntVar(&params.MqttQos, "mqtt-qos", -1, "MQTT subscription QoS level (0 or 1)")
	bindTuningFlags(fs, &params.Tuning)
	bindProxyFlag(fs, &params.ProxyURL)
	bindPostbackURLFlag(fs, &params.PostbackURL)
	params.PostbackCA.bind(fs)
	bindReleaseChannelFlag(fs, &params.ReleaseChannel, "")
	bindUpdateWindowFlag(fs, &params.UpdateWindow)
	bindLogCompressFlag(fs, &params.LogCompress)
	fs.BoolVar(
		&params.VerifyUpdate,
		"verify-update",
		false,
		"Wait for the updated agent to subscribe; when it does not, reinstall the previous "+
			"version and config.json and exit non-zero (exit 0 only once it subscribed)",
	)
	fs.StringVar(
		&params.ServiceUsername,
		"service-username",
		"",
		"User account the service should run as (re-registers the service when set)",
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

func newUpdateContext(
	args []string,
	sys agent.SystemInfoProvider,
	domain agent.DomainInfoProvider,
	svcMgr service.ServiceManager,
	fsys utils.FileSystem,
) (*updateContext, error) {
	var params updateContext

	fs := newUpdateFlagSet(&params)

	err := fs.Parse(args)
	if err != nil {
		return nil, err
	}

	params.Tuning.captureProvided(fs)
	params.ProxyURLProvided = flagProvided(fs, "proxy-url")
	params.PostbackURLProvided = flagProvided(fs, "postback-url")
	params.PostbackURL = strings.TrimSpace(params.PostbackURL)
	if err := agent.ValidatePostbackURL(params.PostbackURL); err != nil {
		return nil, err
	}
	if err := params.PostbackCA.load(fs); err != nil {
		return nil, err
	}
	params.ReleaseChannelProvided = flagProvided(fs, "release-channel")
	if params.ReleaseChannelProvided {
		if err := agent.ValidateReleaseChannel(params.ReleaseChannel); err != nil {
			return nil, err
		}
	}
	params.UpdateWindowProvided = flagProvided(fs, "update-window")
	if params.UpdateWindowProvided {
		window, err := agent.ParseUpdateWindow(params.UpdateWindow)
		if err != nil {
			return nil, err
		}
		params.UpdateWindow = window.String()
	}
	params.LogCompressProvided = flagProvided(fs, "log-compress")

	if params.OrgId == "" {
		return nil, fmt.Errorf("missing org-id")
	}

	if !isValidOrgId(params.OrgId) {
		return nil, fmt.Errorf("invalid org-id")
	}

	// A blank --proxy-url removes a saved one, the same as an empty value.
	params.ProxyURL = strings.TrimSpace(params.ProxyURL)
	if params.ProxyURL != "" {
		if _, err := utils.ParseProxyURL(params.ProxyURL); err != nil {
			return nil, err
		}
	}

	if !params.Update {
		return nil, fmt.Errorf("missing update")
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

	if params.ServicePassword != "" && params.ServiceUsername == "" {
		return nil, fmt.Errorf("service-password requires service-username")
	}

	params.Sys = sys
	params.Domain = domain
	params.ServiceManager = svcMgr
	params.FS = fsys

	return &params, nil
}
