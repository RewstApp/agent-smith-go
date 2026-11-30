package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

func TestLastUpdate_RoundTripsAndIsAbsentUntilWritten(t *testing.T) {
	dir := t.TempDir()
	rec, err := ReadLastUpdate(dir)
	if err != nil || rec != nil {
		t.Fatalf("no record yet: got %+v, %v; want nil, nil", rec, err)
	}

	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	want := LastUpdate{
		From:    "v1.11.0",
		To:      "v1.12.0",
		At:      at,
		Outcome: UpdateRolledBack,
		Reason:  "it did not subscribe within 5m0s",
	}
	if err := WriteLastUpdate(utils.NewFileSystem(), dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadLastUpdate(dir)
	if err != nil || got == nil || *got != want {
		t.Fatalf("read back %+v, %v; want %+v", got, err, want)
	}

	raw, err := os.ReadFile(LastUpdatePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"from", "to", "at", "outcome", "reason"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("the record lacks %q: %s", key, raw)
		}
	}
	if fields["outcome"] != "rolled_back" {
		t.Errorf("outcome %v, want rolled_back", fields["outcome"])
	}
}

func TestReadLastUpdate_ACorruptRecordIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(LastUpdatePath(dir), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec, err := ReadLastUpdate(dir); err == nil {
		t.Fatalf("a corrupt record read as %+v", rec)
	}
}

func TestLastUpdate_SkipsOnlyTheReleaseThatFailed(t *testing.T) {
	cases := []struct {
		name string
		rec  *LastUpdate
		tag  string
		want bool
	}{
		{"no record", nil, "v1.12.0", false},
		{
			"rolled back from it",
			&LastUpdate{To: "v1.12.0", Outcome: UpdateRolledBack},
			"v1.12.0",
			true,
		},
		{
			"the rollback failed too",
			&LastUpdate{To: "v1.12.0", Outcome: UpdateRollbackFailed},
			"v1.12.0",
			true,
		},
		{
			"a newer release",
			&LastUpdate{To: "v1.12.0", Outcome: UpdateRolledBack},
			"v1.12.1",
			false,
		},
		{
			"build metadata is not a new release",
			&LastUpdate{To: "v1.12.0", Outcome: UpdateRolledBack},
			"v1.12.0+b2",
			true,
		},
		{"updated", &LastUpdate{To: "v1.12.0", Outcome: UpdateSucceeded}, "v1.12.0", false},
		{"still pending", &LastUpdate{To: "v1.12.0", Outcome: UpdatePending}, "v1.12.0", false},
		{
			"unparseable tags compare as text",
			&LastUpdate{To: "nightly", Outcome: UpdateRolledBack},
			"nightly",
			true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.Skips(tc.tag); got != tc.want {
				t.Fatalf("Skips(%q) = %t, want %t", tc.tag, got, tc.want)
			}
		})
	}
}

func TestIsDownloadedInstaller_OnlyTheUpdatersOwnDownloads(t *testing.T) {
	updates := t.TempDir()
	cases := []struct {
		name, path string
		want       bool
	}{
		{"a download", filepath.Join(updates, "installer-123456.bin"), true},
		{"another directory", filepath.Join(t.TempDir(), "installer-123456.bin"), false},
		{"a subdirectory", filepath.Join(updates, "previous", "installer-1.bin"), false},
		{"the release asset name", filepath.Join(updates, "rewst_agent_config.linux.bin"), false},
		{"not the temp pattern", filepath.Join(updates, "installer-abc.bin"), false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDownloadedInstaller(tc.path, updates); got != tc.want {
				t.Fatalf("IsDownloadedInstaller(%q) = %t, want %t", tc.path, got, tc.want)
			}
		})
	}
	if runtime.GOOS == "windows" {
		upper := filepath.Join(strings.ToUpper(updates), "installer-1.bin")
		if !IsDownloadedInstaller(upper, updates) {
			t.Error("Windows paths compare case-insensitively")
		}
	}
}

// A release an auto-update to was rolled back from is reported and not
// downloaded again; once the channel points at a newer one, it updates.
func TestRun_SkipsAReleaseThatWasRolledBack(t *testing.T) {
	f := newWindowFixture(t, "", utcAt(10, 0, 0))
	at := utcAt(9, 0, 0)
	if err := WriteLastUpdate(utils.NewFileSystem(), f.updater.updatesDir, LastUpdate{
		From:    "v1.11.0",
		To:      "v99.0.0",
		At:      at,
		Outcome: UpdateRolledBack,
		Reason:  "it stopped 3 times",
	}); err != nil {
		t.Fatal(err)
	}

	if err := waitResult(t, f.run(context.Background())); err != nil {
		t.Fatalf("a skipped release is not a failure to retry: %v", err)
	}
	if f.downloads.Load() != 0 || f.launched.Load() != 0 || len(f.activity.all()) != 0 {
		t.Fatalf("the rolled-back release was installed again: %d download(s), %d launch(es)",
			f.downloads.Load(), f.launched.Load())
	}
	out := f.log.String()
	for _, want := range []string{
		"Skipping the release: an update to it was rolled back on this endpoint",
		"version=v99.0.0", "outcome=rolled_back", "at=2026-11-20T09:00:00Z",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the skip line lacks %q:\n%s", want, out)
		}
	}
	statuses := f.reported()
	if len(statuses) != 1 || !statuses[0].Available || !statuses[0].Skipped ||
		statuses[0].Version != "v99.0.0" {
		t.Errorf("reported %+v, want the release available and skipped", statuses)
	}

	// The record names an older release now: the newer one installs.
	if err := WriteLastUpdate(utils.NewFileSystem(), f.updater.updatesDir, LastUpdate{
		From: "v1.11.0", To: "v98.0.0", At: at, Outcome: UpdateRolledBack,
	}); err != nil {
		t.Fatal(err)
	}
	if err := waitResult(t, f.run(context.Background())); err != nil {
		t.Fatal(err)
	}
	if f.downloads.Load() != 1 || f.launched.Load() != 1 {
		t.Errorf("a release newer than the rolled-back one was not installed: "+
			"%d download(s), %d launch(es)", f.downloads.Load(), f.launched.Load())
	}
}

// A record that cannot be read does not strand the endpoint on its version.
func TestRun_ACorruptRecordDoesNotBlockUpdates(t *testing.T) {
	f := newWindowFixture(t, "", utcAt(10, 0, 0))
	if err := os.WriteFile(LastUpdatePath(f.updater.updatesDir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := waitResult(t, f.run(context.Background())); err != nil {
		t.Fatal(err)
	}
	if f.launched.Load() != 1 {
		t.Errorf("a corrupt record stopped the update (%d launch(es))", f.launched.Load())
	}
	if !strings.Contains(f.log.String(), "Failed to read the last update record") {
		t.Errorf("the unreadable record was not reported:\n%s", f.log.String())
	}
}
