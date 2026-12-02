//go:build e2e

package e2e

import (
	"runtime"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
)

// eventLogRestarts is how many times TestEventLogForwarding restarts the
// agent; every other start is the source's first registration.
const eventLogRestarts = 12

// TestEventLogForwarding restarts the agent, installed with --syslog, as the
// LocalSystem service it runs as in the field (sc-139470). The live Windows
// smoke saw RegisterEventSource denied 40 ms after the service had installed
// the source's key on a fresh runner, and the event log missed everything the
// agent logged for the next minute; a loop that installs a key and opens it
// at once in a test process did not reproduce the denial in 200 tries.
//
// Before every other start the source's key is removed, so that start
// registers it for the first time, as there. Whatever registration does, each
// start's "Agent Smith started" must reach the Application log within the
// retry schedule: a denial now costs a second and the held lines are
// replayed. Every failure note the agent writes is logged with the state
// around it, which is what finding the cause needs.
func TestEventLogForwarding(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the Application event log exists only on Windows")
	}
	h := New(t)
	h.Install("--syslog")
	source := agent.GetServiceName(h.OrgID)
	t.Cleanup(func() { removeEventSource(t, source) })

	denied := 0
	for i := range eventLogRestarts {
		h.StopService()
		h.WaitForServiceStatus("stopped", 2*time.Minute)
		firstRegistration := i%2 == 0
		if firstRegistration {
			removeEventSource(t, source)
		}

		failures := h.LogCount("event log forwarding failed")
		started := h.LogCount("Agent Smith started")
		since := time.Now().Add(-time.Second)
		h.StartService()
		h.WaitForLogCount("Agent Smith started", started, time.Minute)

		var lastErr error
		arrived := waitFor(30*time.Second, func() bool {
			n, err := countEvents(source, since, "Agent Smith started")
			lastErr = err
			return err == nil && n > 0
		})
		if !arrived {
			t.Errorf(
				"start %d (first registration: %t): \"Agent Smith started\" never reached the Application log (last query error: %v)\n---- log tail ----\n%s\n---- event log state ----\n%s",
				i,
				firstRegistration,
				lastErr,
				h.LogTail(30),
				eventLogState(source),
			)
		}

		if h.LogCount("event log forwarding failed") > failures {
			denied++
			failed := h.LogLines("event log forwarding failed")
			recovered := h.LogLines("event log forwarding recovered")
			t.Logf(
				"start %d (first registration: %t) hit a forwarding failure:\n%s\n%v\n---- event log state ----\n%s",
				i,
				firstRegistration,
				failed[len(failed)-1],
				recovered,
				eventLogState(source),
			)
		}
	}

	t.Logf(
		"%d restart(s), %d with an event log forwarding failure; every start's lines reached the Application log",
		eventLogRestarts,
		denied,
	)
}
