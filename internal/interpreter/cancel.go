package interpreter

import (
	"encoding/json"
	"errors"

	"github.com/hashicorp/go-hclog"
)

// ErrCommandCancelled is the cause a caller cancels a command's context with
// to stop it on a cancel request (sc-132990). Execute tells it apart from the
// service stopping (any other cause) by context.Cause: a cancelled command is
// killed through the same process-tree kill as a timeout and posts back a
// cancelled result, where one cut short by a stop posts back nothing and is
// reported as interrupted by the next start.
var ErrCommandCancelled = errors.New("command cancelled")

// CancelOutcome is what a cancel request found for the post id it named.
type CancelOutcome string

const (
	// CancelRunning: the command was executing and its process tree has been
	// killed; it posts back its own result, cancelled (or completed, when it
	// finished before the kill landed).
	CancelRunning CancelOutcome = "running"
	// CancelQueued: the command had been accepted and not started; it never
	// will be, and a cancelled result has been posted back for it.
	CancelQueued CancelOutcome = "queued"
	// CancelNotFound: nothing by that post id is running or waiting to run -
	// it finished, it was never received, or it was already cancelled.
	CancelNotFound CancelOutcome = "not_found"
)

// cancelResult is what a cancel request posts back to its own post id.
type cancelResult struct {
	Error         string        `json:"error"`
	Output        string        `json:"output"`
	CancelTarget  string        `json:"cancel_target"`
	CancelOutcome CancelOutcome `json:"cancel_outcome"`
}

// CancelResultBytes marshals the result a cancel request posts back to its
// own post id: the post id it named and what it found. Only not_found is an
// error, the workflow's signal that the cancel came too late (or too early).
func CancelResultBytes(logger hclog.Logger, target string, outcome CancelOutcome) []byte {
	r := &cancelResult{CancelTarget: target, CancelOutcome: outcome}
	switch outcome {
	case CancelRunning:
		r.Output = "cancelled the running command " + target +
			"; it posts back its own result"
	case CancelQueued:
		r.Output = "cancelled the queued command " + target + " before it started"
	default:
		r.Error = "not found: no running or queued command has post_id " + target
	}
	b, err := json.Marshal(r)
	if err != nil {
		logger.Error("Failed to marshal cancel result", "error", err)
		return []byte(`{"error":"failed to marshal cancel result","output":""}`)
	}
	return b
}

// CancelledBeforeStartResultBytes marshals the result posted back for a
// command a cancel request reached while it was still waiting to run: it was
// never executed, so there is no output.
func CancelledBeforeStartResultBytes(logger hclog.Logger) []byte {
	r := &result{Error: "command cancelled before it started", Cancelled: true}
	b, err := json.Marshal(r)
	if err != nil {
		logger.Error("Failed to marshal cancelled result", "error", err)
		return []byte(`{"error":"command cancelled","output":"","cancelled":true}`)
	}
	return b
}

// cancelledResultBytes marshals the result of a command a cancel request
// killed while it ran: the output it had produced by then, the truncation
// signal when that output overran the ceiling, and Cancelled.
func cancelledResultBytes(
	logger hclog.Logger,
	errMsg string,
	out string,
	trunc outputTruncation,
) []byte {
	r := &result{Error: errMsg, Output: out, Cancelled: true}
	trunc.applyTo(r)
	b, err := json.Marshal(r)
	if err != nil {
		logger.Error("Failed to marshal cancelled result", "error", err)
		return []byte(`{"error":"command cancelled","output":"","cancelled":true}`)
	}
	return b
}
