package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/utils"
)

const (
	// LastUpdateFileName is the record of the most recent update the
	// auto-update helper verified (sc-132989), kept in the updates directory.
	LastUpdateFileName = "last_update.json"
	// PreviousBinaryDirName is the subdirectory of the updates directory the
	// helper keeps the agent executable it replaced in, under that agent's
	// version, so a failed update can be rolled back. Only the last one is
	// kept.
	PreviousBinaryDirName = "previous"
)

// UpdateOutcome is where an auto-update stands.
type UpdateOutcome string

const (
	// UpdatePending: the helper has installed and started the new release
	// and is waiting for it to subscribe.
	UpdatePending UpdateOutcome = "pending"
	// UpdateSucceeded: the new release subscribed within the window; the
	// service records it the moment it does.
	UpdateSucceeded UpdateOutcome = "updated"
	// UpdateRolledBack: the new release did not subscribe in time, or kept
	// stopping, and the helper reinstalled the previous one.
	UpdateRolledBack UpdateOutcome = "rolled_back"
	// UpdateRollbackFailed: the new release failed and the helper could not
	// reinstall the previous one; Reason says which step failed.
	UpdateRollbackFailed UpdateOutcome = "rollback_failed"
)

// UpdateTrigger is what started an update the helper verifies (sc-141247).
type UpdateTrigger string

const (
	// UpdateTriggerAuto: the auto-updater started the helper.
	UpdateTriggerAuto UpdateTrigger = "auto"
	// UpdateTriggerManual: someone ran --update --verify-update by hand.
	UpdateTriggerManual UpdateTrigger = "manual"
)

// LastUpdate is the record the helper and the service keep of the last
// auto-update (sc-132989). The helper writes it before it starts the new
// release (pending) and after it has stopped a failed one (rolled_back,
// rollback_failed); the service writes it only to confirm a pending update
// of its own version once it has subscribed. The two never run at once: the
// helper writes while the service is stopped.
type LastUpdate struct {
	From    string        `json:"from"`
	To      string        `json:"to"`
	At      time.Time     `json:"at"`
	Outcome UpdateOutcome `json:"outcome"`
	// Reason is why a rollback happened (or failed); empty otherwise.
	Reason string `json:"reason,omitempty"`
	// Trigger is what started the update (sc-141247); empty in a record an
	// older helper wrote, which only the auto-updater started.
	Trigger UpdateTrigger `json:"trigger,omitempty"`
}

// LastUpdatePath is the record's path in the updates directory.
func LastUpdatePath(updatesDir string) string {
	return filepath.Join(updatesDir, LastUpdateFileName)
}

// PreviousBinaryDir is where the helper keeps the executable it replaced.
func PreviousBinaryDir(updatesDir string) string {
	return filepath.Join(updatesDir, PreviousBinaryDirName)
}

// ReadLastUpdate loads the record from the updates directory: nil without an
// error when there is none (no auto-update has been verified here yet).
func ReadLastUpdate(updatesDir string) (*LastUpdate, error) {
	data, err := os.ReadFile(LastUpdatePath(updatesDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec LastUpdate
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// WriteLastUpdate replaces the record, atomically.
func WriteLastUpdate(fsys utils.FileSystem, updatesDir string, rec LastUpdate) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(fsys, LastUpdatePath(updatesDir), data, utils.DefaultFileMod)
}

// Skips reports whether the record rules out installing release tag: the
// update to it failed on this endpoint (rolled back, or the rollback itself
// failed), so the auto-updater waits for a newer release instead of
// installing the same one again at its next check.
func (rec *LastUpdate) Skips(tag string) bool {
	if rec == nil {
		return false
	}
	if rec.Outcome != UpdateRolledBack && rec.Outcome != UpdateRollbackFailed {
		return false
	}
	return SameVersion(rec.To, tag)
}

// SameVersion reports whether two tags name the same release, by semantic
// version precedence when both parse and by their text otherwise.
func SameVersion(a, b string) bool {
	va, errA := parseVersion(a)
	vb, errB := parseVersion(b)
	if errA != nil || errB != nil {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return compareVersions(va, vb) == 0
}
