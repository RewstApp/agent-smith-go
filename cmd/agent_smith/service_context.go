package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/hashicorp/go-hclog"
)

type serviceContext struct {
	OrgId      string
	ConfigFile string
	LogFile    string

	Sys    agent.SystemInfoProvider
	Domain agent.DomainInfoProvider

	Executor   interpreter.Executor
	HTTPClient *http.Client

	// PostbackMaxAttempts is the total number of postback attempts (including
	// the initial try) before giving up. Defaults to postbackMaxAttempts.
	PostbackMaxAttempts int
	// PostbackBaseRetryBackoff is the base delay used for exponential backoff
	// between postback attempts. Defaults to postbackBaseRetryBackoff.
	PostbackBaseRetryBackoff time.Duration

	// spool is the bounded on-disk fallback for command results whose postback
	// exhausted its in-line retry budget. It survives transient engine outages so
	// results are re-attempted on a later cycle rather than dropped. It may be nil
	// (e.g. in unit tests that exercise postback logic in isolation), in which
	// case exhausted results are surfaced via log and plugin notification only.
	spool *postbackSpool

	// resultsConn is the connection cycle's MQTT client while the cycle is
	// subscribed, which command results are published through when
	// mqtt_results_topic is set (sc-143991). It is nil between cycles, so a
	// result that finishes during a reconnect fails at once and waits on the
	// postback retry schedule, then the spool, rather than on a dead client.
	resultsConn atomic.Pointer[resultsClient]

	// journal is the durable record of commands accepted from the broker but not
	// yet finished. A message is written here before its MQTT acknowledgement is
	// sent, so an ack means "durably accepted" rather than "buffered in memory",
	// and a process that dies with commands queued or executing replays them on
	// the next start (never-started ones execute; started ones are reported as
	// interrupted). See commandJournal. nil disables journaling, which is what
	// most unit tests want.
	journal *commandJournal

	// workers tracks every command worker started by any connection cycle in
	// this process. Workers outlive the cycle that started them - a cycle
	// ending for a SAS renewal or a lost connection must not kill the commands
	// it is running (sc-118039) - so the service stop path waits on this group
	// rather than on anything cycle-scoped. See startWorkers / stopWorkers.
	workers sync.WaitGroup

	// owned holds the journal keys this process has accepted: queued, running,
	// or posting back. The pre-connect replay snapshot skips them - they are
	// live in this process, not leftovers from a previous one - which is what
	// lets an outgoing cycle's workers keep running while the next cycle
	// replays only what a dead process left behind.
	owned sync.Map

	// droppedMessages counts inbound messages the agent could not accept and had
	// to discard. Under normal operation the subscribe callback applies
	// back-pressure instead of dropping, so this only increments when a payload
	// arrives during teardown (see runCycle). It is a cumulative, process-wide
	// counter exposed for observability beyond the per-drop error log.
	droppedMessages atomic.Int64

	// executing counts the commands in flight across every worker pool; it is
	// what the auto-updater consults (agent.CommandActivity) before it launches
	// the helper that stops this process, so an update never cuts a running
	// command off part-way (sc-119836).
	executing atomic.Int32

	// holdUntil, when in the future (unix nanoseconds), makes the workers park
	// every journaled command they dequeue instead of executing it: an update
	// is pending and the command will run after the restart. The bound that
	// keeps a steady stream of commands from deferring the update forever. A
	// hold that lapses without a restart (the helper never stopped us) hands
	// the parked commands to the next connection cycle's replay.
	holdUntil atomic.Int64

	// journalDegraded is true while the command journal is failing writes, so
	// the failure and the eventual recovery are each reported exactly once.
	journalDegraded atomic.Bool
	// Fleet health (sc-129687): startedAt anchors uptime; connectedAt (unix
	// nanoseconds, 0 while disconnected) and lastConnectionError describe the
	// connection; journalExpired and journalInterrupted count what the journal
	// replay reported; lastHealth is the object last published so the reporter
	// publishes on change; publishHealth is the twin publish, injectable for
	// tests.
	startedAt           time.Time
	connectedAt         atomic.Int64
	connErrMu           sync.Mutex
	lastConnectionError string
	journalExpired      atomic.Int64
	journalInterrupted  atomic.Int64
	healthMu            sync.Mutex
	lastHealth          *mqtt.Health
	publishHealth       func(client mqtt.Client, props mqtt.ReportedProperties) error
	// healthFileDir overrides where the health file is written; tests only.
	healthFileDir string
	// updateWake ends the auto-updater's wait for its update window when the
	// twin changes the settings that decide it (sc-132993); buffered, never
	// blocks the settings path. nil before the service starts.
	updateWake chan struct{}
	// updateStatus is what the auto-updater last reported, for the health
	// object (sc-132993); nil until the first check answers.
	updateStatusMu sync.Mutex
	updateStatus   *agent.UpdateStatus
	// lastUpdate is the record of the last auto-update (sc-132989), read
	// from lastUpdateDir at startup; updateUnconfirmed is set while this
	// process is the release a pending update waits on and has not yet
	// confirmed it. updatesDir replaces the org's updates directory; tests
	// only.
	lastUpdate        atomic.Pointer[agent.LastUpdate]
	lastUpdateDir     string
	updateUnconfirmed atomic.Bool
	updatesDir        string
	// genericNoted records that the IoT Hub features a generic MQTT broker
	// skips have been named in the log, once per process (sc-139471).
	genericNoted atomic.Bool
	// reportFailing is set while the publishes to a generic broker's
	// mqtt_reported_topic fail (sc-143992), so the failure and the recovery
	// are each logged once.
	reportFailing atomic.Bool
	// sampleProcess reads the process's resource usage for the health
	// object (sc-132992); nil is agent.SampleProcessUsage. Tests only.
	sampleProcess func(context.Context) (agent.ProcessUsage, error)
	// Progress heartbeats (sc-129689): healthKick wakes the twin reporter when
	// a command finishes so the list clears at once; lastInFlight records
	// whether the last publish listed running commands, so a kick with nothing
	// running publishes only when there is a list to clear; lastAttemptAt and
	// publishFailed space publishes out and hold kicks after a failure until a
	// tick succeeds; lastFileIDs and lastFileLines are the running set and
	// its last output lines the health file last recorded, so the file is
	// rewritten on change rather than every heartbeat.
	healthKick    chan struct{}
	lastInFlight  bool
	lastAttemptAt time.Time
	publishFailed bool
	lastFileIDs   []string
	lastFileLines []string
	// lastFileChannel is the release channel the health file last carried.
	lastFileChannel string
	// Runtime settings from the device twin (sc-129688): settings is the
	// device configuration in effect, which the twin can change after
	// startup; rootLogger is the logger whose level logging_level sets;
	// autoUpdate starts and stops the auto-updater; reconfigure ends the
	// connection cycle so a new worker count takes effect; twinRequests
	// numbers the twin GETs.
	settings     liveSettings
	rootLogger   hclog.Logger
	autoUpdate   *autoUpdateControl
	reconfigure  chan struct{}
	twinRequests atomic.Int64
	// logWriter is the agent log's rotating writer, whose compression the
	// log_compress twin setting turns on and off (sc-132996); nil in tests
	// that never open the log.
	logWriter *utils.RotatingFile
	// logSink is what the logger writes through, which the syslog twin
	// setting switches (sc-132991); nil in tests that never open the log.
	logSink *logSink
	// proxyFn is the outbound proxy in effect (sc-129691): resolved at
	// startup and replaced when the twin changes proxy_url (sc-132991). Empty
	// before Execute, which leaves MQTT and the updater on the environment.
	// Read it through currentProxy, or liveProxy for a client built once.
	proxyFn atomic.Pointer[utils.ProxyFunc]
	// proxyTrials is the proxy_url on trial and the one last reverted from
	// (sc-151162, proxy_trial.go); probeBrokers replaces mqtt.ProbeBrokers,
	// the check before a change is applied, in tests.
	proxyTrials  proxyTrials
	probeBrokers probeBrokersFunc
	// healthRetime tells the twin reporter to re-read its intervals when the
	// twin changes health_report_interval_seconds or command_heartbeat_seconds
	// (sc-132991); buffered, never blocks the settings path. nil before the
	// service starts.
	healthRetime chan struct{}
	// settingsAcked tells the same reporter that a generic broker's settings
	// document changed the acknowledgements the reported document carries
	// (sc-143995); buffered, never blocks the settings path. nil before the
	// service starts.
	settingsAcked chan struct{}
	// commands is how a cancel request reaches a command: the running ones
	// by post id, and those cancelled before they started (sc-132990).
	// cancelledQueued counts the latter, for the health object's
	// cancelled_total beside the executor's count of the running ones.
	commands        commandControl
	cancelledQueued atomic.Int64
	// certificates are the client and CA certificates the configuration
	// holds (sc-143994; configuredCertificates), read once at start: only an
	// install or --update changes them, and both restart the service. The
	// health object and the expiry reminder read their dates against clock
	// (nil is time.Now); certificateWait replaces the reminder's sleep (nil
	// is sleepOrDone). clock and certificateWait are for tests.
	certificates    []agent.Certificate
	clock           func() time.Time
	certificateWait func(ctx context.Context, d time.Duration) bool
}

// newServiceFlagSet builds the flag set for service mode, binding flags to the
// provided params. It is shared between argument parsing and usage rendering so
// that the per-flag descriptions stay in a single place.
func newServiceFlagSet(params *serviceContext) *flag.FlagSet {
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	fs.StringVar(&params.OrgId, "org-id", "", "Organization ID")
	fs.StringVar(&params.ConfigFile, "config-file", "", "Configuration File")
	fs.StringVar(&params.LogFile, "log-file", "", "Log file")
	fs.SetOutput(io.Discard)
	return fs
}

func newServiceContext(
	args []string,
	sys agent.SystemInfoProvider,
	domain agent.DomainInfoProvider,
	executor interpreter.Executor,
) (*serviceContext, error) {
	var params serviceContext

	fs := newServiceFlagSet(&params)

	err := fs.Parse(args)
	if err != nil {
		return nil, err
	}

	if params.OrgId == "" {
		return nil, fmt.Errorf("missing org-id")
	}

	if !isValidOrgId(params.OrgId) {
		return nil, fmt.Errorf("invalid org-id")
	}

	if params.ConfigFile == "" {
		return nil, fmt.Errorf("missing config-file")
	}

	if params.LogFile == "" {
		return nil, fmt.Errorf("missing log-file")
	}

	params.Sys = sys
	params.Domain = domain
	params.Executor = executor
	params.HTTPClient = &http.Client{Timeout: postbackHTTPTimeout}
	params.PostbackMaxAttempts = postbackMaxAttempts
	params.PostbackBaseRetryBackoff = postbackBaseRetryBackoff

	return &params, nil
}
