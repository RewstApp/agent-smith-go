package main

import (
	"context"
	"sync"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/RewstApp/agent-smith-go/internal/mqtt"
	"github.com/RewstApp/agent-smith-go/internal/utils"
	"github.com/RewstApp/agent-smith-go/plugins"
	"github.com/hashicorp/go-hclog"
)

// cancelledBeforeStartMaxAge bounds how long a post id cancelled before it
// started is remembered for the worker that would dequeue it. It matches the
// journal's max age: a command older than that is expired, not run, so there
// is nothing left to skip. Without the bound a cancelled command no worker
// ever dequeues (it had been parked for an update) would stay for the life of
// the process.
const cancelledBeforeStartMaxAge = defaultJournalMaxAge

// commandControl is how a cancel request (sc-132990) reaches a command: the
// commands executing now, by post id, each under a context a cancel cancels
// with interpreter.ErrCommandCancelled, and the post ids a cancel reached
// before a worker started them. Both sides of the race between a worker
// starting a command and a cancel arriving for it take mu - begin, and
// cancelCommand across its journal check - so exactly one wins: the worker
// starts the command and the cancel kills it, or the cancel marks it and the
// worker skips it. Either way the command posts back once. The zero value is
// ready.
type commandControl struct {
	mu        sync.Mutex
	running   map[string]*runningCommand
	cancelled map[string]time.Time
}

// runningCommand is one command a worker has started, and the context it
// executes under.
type runningCommand struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	postID string
	ctrl   *commandControl
}

// begin registers the command with this post id as running and returns the
// context to execute it under, or reports false when a cancel reached it
// first: the worker skips it. A command without a post id cannot be named by
// a cancel and is not registered.
func (c *commandControl) begin(ctx context.Context, postID string) (*runningCommand, bool) {
	run := &runningCommand{postID: postID, ctrl: c}
	run.ctx, run.cancel = context.WithCancelCause(ctx)
	if postID == "" {
		return run, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.cancelled[postID]; ok {
		delete(c.cancelled, postID)
		run.cancel(nil)
		return nil, false
	}
	if c.running == nil {
		c.running = map[string]*runningCommand{}
	}
	c.running[postID] = run
	return run, true
}

// end is called once the command's execution has returned: from here a
// cancel finds nothing to kill (its result is on its way). Idempotent.
func (r *runningCommand) end() {
	r.cancel(nil)
	if r.postID == "" {
		return
	}
	r.ctrl.mu.Lock()
	defer r.ctrl.mu.Unlock()
	if r.ctrl.running[r.postID] == r {
		delete(r.ctrl.running, r.postID)
	}
}

// wasCancelled reports whether a cancel reached the command with this post id
// before it started.
func (c *commandControl) wasCancelled(postID string) bool {
	if postID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.cancelled[postID]
	return ok
}

// markCancelledLocked remembers a post id a cancel reached before it started,
// forgetting any remembered past cancelledBeforeStartMaxAge.
func (c *commandControl) markCancelledLocked(postID string, now time.Time) {
	if c.cancelled == nil {
		c.cancelled = map[string]time.Time{}
	}
	for id, at := range c.cancelled {
		if now.Sub(at) > cancelledBeforeStartMaxAge {
			delete(c.cancelled, id)
		}
	}
	c.cancelled[postID] = now
}

// postIDOf is the post id a command payload names, or empty.
func postIDOf(payload []byte) string {
	var msg interpreter.Message
	if msg.Parse(payload) != nil {
		return ""
	}
	return msg.PostId
}

// receiveCancel handles a cancel request (sc-132990) as it arrives and
// reports whether the message was one; anything else goes on to
// receiveMessage. It runs on the subscribe callback rather than through the
// worker queue on purpose: a cancel is most wanted when every worker is busy,
// and queued behind them it would wait for the very command it names.
// Acting on it is quick - a context cancelled, a journal entry rewritten -
// and its postbacks, which can retry for minutes, go to a goroutine the
// service stop waits for like a worker.
//
// It is journaled only as a tombstone, written after it has been acted on
// and before it is acknowledged, so a redelivery is recognised and not acted
// on twice; it is not replayed. Its own post_id, when it has one, receives
// its outcome (interpreter.CancelResultBytes); the command it names posts
// back its own result.
func (svc *serviceContext) receiveCancel(
	ctx context.Context,
	msg mqtt.Message,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) bool {
	payload := msg.Payload()
	var request interpreter.Message
	if request.Parse(payload) != nil || request.Cancel == "" {
		return false
	}

	key := journalKey(payload)
	if svc.journal != nil && svc.journal.seen(key) {
		logger.Info(
			"Duplicate cancel request acknowledged without acting on it again",
			"key", key,
			"cancel", request.Cancel,
		)
		msg.Ack()
		return true
	}

	outcome := svc.cancelCommand(request.Cancel, logger)
	switch outcome {
	case interpreter.CancelRunning:
		logger.Info("Cancelling the running command on request", "post_id", request.Cancel)
	case interpreter.CancelQueued:
		logger.Info(
			"Cancelled the queued command on request; it will not run",
			"post_id", request.Cancel,
		)
	default:
		logger.Warn(
			"Cancel request found no running or queued command",
			"post_id", request.Cancel,
		)
	}
	if outcome != interpreter.CancelNotFound {
		_ = notifier.Notify("AgentCommandCancelled:" + request.Cancel) // Best effort notification
	}

	if svc.journal != nil {
		if err := svc.journal.complete(key); err != nil {
			logger.Warn("Failed to record the cancel request", "key", key, "error", err)
		}
	}
	msg.Ack()

	device = svc.liveDeviceOr(device)
	svc.workers.Add(1)
	utils.SafeGo(logger, func() {
		defer svc.workers.Done()
		svc.finishCancel(ctx, request, outcome, device, logger, notifier)
	}, "scope", "command_cancel")
	return true
}

// cancelCommand stops the command with this post id, or reports that there is
// none to stop. A running one has its context cancelled - the executor kills
// its process tree and posts back cancelled. A journaled one that has not
// started is marked cancelled in the journal and remembered, so the worker
// that dequeues it skips it; finishCancel posts its result. Anything else -
// finished, posting back, left started by a process that died, or never
// received - is not found.
func (svc *serviceContext) cancelCommand(
	target string,
	logger hclog.Logger,
) interpreter.CancelOutcome {
	c := &svc.commands
	c.mu.Lock()
	defer c.mu.Unlock()

	if run, ok := c.running[target]; ok {
		run.cancel(interpreter.ErrCommandCancelled)
		return interpreter.CancelRunning
	}
	if svc.journal == nil {
		return interpreter.CancelNotFound
	}
	key := postJournalKey(target)
	marked, err := svc.journal.cancelQueued(key)
	if err != nil {
		logger.Warn(
			"Failed to mark the queued command as cancelled; it is left to run",
			"post_id", target,
			"error", err,
		)
		return interpreter.CancelNotFound
	}
	if !marked {
		return interpreter.CancelNotFound
	}
	c.markCancelledLocked(target, time.Now())
	// Owned while its result is posted back, so a connection cycle starting
	// meanwhile does not replay the entry and post it a second time.
	svc.owned.Store(key, struct{}{})
	svc.cancelledQueued.Add(1)
	return interpreter.CancelQueued
}

// finishCancel posts back what a cancel request did: the cancelled result of
// a command it reached before it started, and the request's own outcome.
func (svc *serviceContext) finishCancel(
	ctx context.Context,
	request interpreter.Message,
	outcome interpreter.CancelOutcome,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	if outcome == interpreter.CancelQueued {
		svc.reportCancelled(
			ctx,
			postJournalKey(request.Cancel),
			request.Cancel,
			device,
			logger,
			notifier,
		)
	}
	if request.PostId == "" || !svc.postbacksEnabled(device) {
		return
	}
	result := interpreter.CancelResultBytes(logger, request.Cancel, outcome)
	svc.sendPostbackWithRetry(ctx, &request, device, result, logger, notifier)
}

// reportCancelled posts back the cancelled result of a command a cancel
// reached before it started, then completes its journal entry. A postback
// that does not settle (the service is stopping) leaves the entry, cancelled,
// for the next start's replay to post.
func (svc *serviceContext) reportCancelled(
	ctx context.Context,
	key string,
	postID string,
	device agent.Device,
	logger hclog.Logger,
	notifier plugins.NotifierWrapper,
) {
	settled := true
	if postID != "" && svc.postbacksEnabled(device) {
		message := interpreter.Message{PostId: postID}
		result := interpreter.CancelledBeforeStartResultBytes(logger)
		settled = svc.sendPostbackWithRetry(ctx, &message, device, result, logger, notifier)
	}
	if !settled {
		return
	}
	if svc.journal != nil {
		if err := svc.journal.complete(key); err != nil {
			logger.Warn("Failed to complete cancelled journal entry", "key", key, "error", err)
		}
	}
	svc.owned.Delete(key)
}

// skipCancelled is the worker's side of a command cancelled before it
// started: it is not executed and posts back nothing (finishCancel does).
// The key stays owned while that postback is in flight; once the entry is
// gone it is released here too, for the case the replay owned it again
// after finishCancel had already released it.
func (svc *serviceContext) skipCancelled(item inboundMessage, logger hclog.Logger) {
	logger.Info("Skipping a command cancelled before it started", "key", item.Key)
	if item.Key != "" && svc.journal != nil && !svc.journal.isPending(item.Key) {
		svc.owned.Delete(item.Key)
	}
}

// postbacksEnabled reports whether results are posted back to the engine:
// always, unless the device disables it for an executor that allows that.
func (svc *serviceContext) postbacksEnabled(device agent.Device) bool {
	return !device.DisableAgentPostback ||
		(svc.Executor != nil && svc.Executor.AlwaysPostback())
}
