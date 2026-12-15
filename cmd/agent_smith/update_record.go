package main

import (
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/internal/version"
	"github.com/hashicorp/go-hclog"
)

// loadLastUpdate reads the record of the last auto-update (sc-132989) at
// startup, for the health object, and notes whether this process is the
// release a pending update is waiting on, which confirmUpdate then records
// once it has subscribed. The record changes only while no service runs (the
// helper writes it before it starts one and after it stops one) or through
// this process's own confirmation, so it is read once.
func (svc *serviceContext) loadLastUpdate(dir string, logger hclog.Logger) {
	svc.lastUpdateDir = dir
	rec, err := agent.ReadLastUpdate(dir)
	if err != nil {
		logger.Warn("Failed to read the last update record", "dir", dir, "error", err)
		return
	}
	if rec == nil {
		return
	}
	svc.lastUpdate.Store(rec)
	if rec.Outcome == agent.UpdatePending && agent.SameVersion(rec.To, version.Version) {
		svc.updateUnconfirmed.Store(true)
		logger.Info(
			"This start completes an auto-update; it is confirmed once the agent subscribes",
			"from", rec.From,
			"to", rec.To,
		)
	}
}

// confirmUpdate records a pending auto-update to this release as done, the
// first time this process subscribes: it is the signal the waiting helper
// reads, and without it the helper reinstalls the previous release when its
// window ends. A failed write is retried at the next subscribe.
func (svc *serviceContext) confirmUpdate(logger hclog.Logger) {
	if !svc.updateUnconfirmed.CompareAndSwap(true, false) {
		return
	}
	prev := svc.lastUpdate.Load()
	if prev == nil {
		return
	}
	rec := *prev
	rec.Outcome = agent.UpdateSucceeded
	rec.At = time.Now().UTC()
	rec.Reason = ""
	if err := agent.WriteLastUpdate(utils.NewFileSystem(), svc.lastUpdateDir, rec); err != nil {
		svc.updateUnconfirmed.Store(true)
		logger.Error(
			"Failed to confirm the auto-update; the update helper reinstalls the previous version unless a later subscribe confirms it",
			"error",
			err,
		)
		return
	}
	svc.lastUpdate.Store(&rec)
	logger.Info("Auto-update confirmed", "from", rec.From, "to", rec.To)
}

// lastUpdateHealth is the health object's last_update section, nil when no
// auto-update has been recorded here.
func (svc *serviceContext) lastUpdateHealth() *mqtt.LastUpdateHealth {
	rec := svc.lastUpdate.Load()
	if rec == nil {
		return nil
	}
	h := &mqtt.LastUpdateHealth{
		From:    rec.From,
		To:      rec.To,
		Outcome: string(rec.Outcome),
		Reason:  rec.Reason,
		Trigger: string(rec.Trigger),
	}
	if !rec.At.IsZero() {
		h.At = rec.At.UTC().Format(time.RFC3339)
	}
	return h
}
