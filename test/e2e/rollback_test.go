//go:build e2e

package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/version"
)

// rollbackVerifySeconds is the verification window the scenario installs
// (--update-verify-seconds): long enough for a healthy agent to subscribe on
// a slow runner, short enough to keep the scenario to a few minutes.
const rollbackVerifySeconds = "20"

// exitUpdateRolledBack is the status --update --verify-update exits with when
// it rolled back (exitUpdateRolledBack in cmd/agent_smith/update.go), pinned
// here as the literal scripts check for.
const exitUpdateRolledBack = 3

// TestUpdateRollback drives a real auto-update to a release that never
// subscribes (sc-132989). The integration build runs with auto-updates on
// against a release stub that serves the release binary under the version it
// was stamped with; the integration build downloads it, verifies its digest
// and starts it as the --update helper. The helper keeps the integration
// build in updates/previous, installs itself and starts it - and the release
// build, configured with this suite's unreachable hub, never subscribes. When
// the window ends the helper reinstalls the integration build, records the
// rollback, and the integration build's next check skips the release rather
// than downloading it again.
//
// The release served is not one that exits at once, as the story sketched:
// the helper is the downloaded binary itself, so one that cannot run cannot
// install anything. A release that cannot connect fails the same check, and
// the unit tests cover a release that keeps stopping.
func TestUpdateRollback(t *testing.T) {
	h := New(t)
	h.Install()

	tag, err := version.OfExecutable(h.Binary)
	if err != nil {
		t.Fatalf("reading the release binary's version: %v", err)
	}
	body, err := os.ReadFile(h.Binary)
	if err != nil {
		t.Fatal(err)
	}
	stub := newBinaryReleaseStub(t, tag, assetName(t), body)
	stub.SetOK(true)
	h.SetReleaseURL(stub.URL())
	itDigest := sha256File(t, h.ITBinary)
	rolledBack := h.LogCount("Update rolled back")
	h.Update(h.ITBinary, true, "--update-verify-seconds", rollbackVerifySeconds)
	t.Logf(
		"integration build %s installed; the stub serves the release build as %s",
		itVersionTag,
		tag,
	)

	t.Run("RollsBackAReleaseThatNeverSubscribes", func(t *testing.T) {
		// The first check is an interval after the start; then the download,
		// the helper's stop and swap, the window and the rollback itself.
		h.WaitForLogCount("Update rolled back", rolledBack, updateInterval+4*time.Minute)
		lines := h.LogLines("Update rolled back")
		last := lines[len(lines)-1]
		for _, want := range []string{
			"from=" + itVersionTag,
			"to=" + tag,
			"it did not subscribe within " + rollbackVerifySeconds + "s",
		} {
			if !strings.Contains(last, want) {
				t.Errorf("the rollback line lacks %q: %s", want, last)
			}
		}
		if h.LogCount("Waiting for the updated agent to subscribe") == 0 {
			t.Error("the helper never waited for the release to subscribe")
		}
		h.WaitForServiceStatus("running", 2*time.Minute)
		if got := sha256File(t, h.ExePath()); got != itDigest {
			t.Errorf(
				"the installed executable is %s, want the integration build %s back",
				got,
				itDigest,
			)
		}
		kept := filepath.Join(agent.PreviousBinaryDir(h.UpdatesDir()), itVersionTag)
		if got := sha256File(t, kept); got != itDigest {
			t.Errorf("the kept copy %s is %s, want the integration build %s", kept, got, itDigest)
		}
		rec, err := agent.ReadLastUpdate(h.UpdatesDir())
		if err != nil || rec == nil {
			t.Fatalf("no update record: %v", err)
		}
		if rec.Outcome != agent.UpdateRolledBack || rec.From != itVersionTag || rec.To != tag {
			t.Errorf("record %+v, want rolled_back from %s to %s", rec, itVersionTag, tag)
		}
		if stub.Downloads() != 1 {
			t.Errorf("the release was downloaded %d times, want once", stub.Downloads())
		}
	})

	t.Run("SkipsTheRolledBackRelease", func(t *testing.T) {
		skips := h.LogCount("Skipping the release: an update to it was rolled back")
		h.WaitForLogCount(
			"Skipping the release: an update to it was rolled back",
			skips,
			updateInterval+2*time.Minute,
		)
		lines := h.LogLines("Skipping the release")
		if last := lines[len(lines)-1]; !strings.Contains(last, "version="+tag) {
			t.Errorf("the skip names another release: %s", last)
		}
		if stub.Downloads() != 1 {
			t.Errorf(
				"the rolled-back release was downloaded again (%d downloads)",
				stub.Downloads(),
			)
		}
		if got := sha256File(t, h.ExePath()); got != itDigest {
			t.Errorf("the installed executable changed after the skip: %s", got)
		}
	})

	// sc-141247: the same release run by hand with --verify-update. The
	// suite's hub is unreachable, so it never subscribes; the run must put
	// back the integration build and the config.json it found, byte for
	// byte, and say so in its exit status.
	t.Run("ManualVerifyUpdateRollsBack", func(t *testing.T) {
		configBefore, err := os.ReadFile(h.ConfigPath())
		if err != nil {
			t.Fatal(err)
		}
		out, code := h.UpdateExit(
			h.Binary, true,
			"--verify-update",
			"--update-verify-seconds", rollbackVerifySeconds,
			"--logging-level", "debug",
		)
		if code != exitUpdateRolledBack {
			t.Fatalf("exit status %d, want %d (rolled back):\n%s", code, exitUpdateRolledBack, out)
		}
		for _, want := range []string{
			"Verifying this update",
			"it did not subscribe within " + rollbackVerifySeconds + "s",
			"Update rolled back",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the run's output lacks %q:\n%s", want, out)
			}
		}
		h.WaitForServiceStatus("running", 2*time.Minute)
		if got := sha256File(t, h.ExePath()); got != itDigest {
			t.Errorf(
				"the installed executable is %s, want the integration build %s back",
				got,
				itDigest,
			)
		}
		configAfter, err := os.ReadFile(h.ConfigPath())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(configAfter, configBefore) {
			t.Errorf(
				"config.json after the rollback:\n%s\nwant it byte-identical to before:\n%s",
				configAfter,
				configBefore,
			)
		}
		rec, err := agent.ReadLastUpdate(h.UpdatesDir())
		if err != nil || rec == nil {
			t.Fatalf("no update record: %v", err)
		}
		if rec.Outcome != agent.UpdateRolledBack || rec.Trigger != agent.UpdateTriggerManual ||
			rec.From != itVersionTag || rec.To != tag {
			t.Errorf(
				"record %+v, want rolled_back from %s to %s with trigger manual",
				rec,
				itVersionTag,
				tag,
			)
		}
	})

	h.ClearReleaseURL()
	h.Update(h.Binary, false)
}
