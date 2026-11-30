package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/RewstApp/agent-smith-go/internal/interpreter"
	"github.com/hashicorp/go-hclog"
)

// engineRecorder is the engine's postback endpoint: it accepts every postback
// and keeps the bodies by post id, so a test can count what each received.
type engineRecorder struct {
	mu     sync.Mutex
	bodies map[string][]string
	srv    *httptest.Server
}

func newEngineRecorder(t *testing.T) *engineRecorder {
	t.Helper()
	r := &engineRecorder{bodies: map[string][]string{}}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id := strings.TrimPrefix(req.URL.Path, "/webhooks/custom/action/")
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies[id] = append(r.bodies[id], string(b))
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *engineRecorder) got(postID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies[postID]...)
}

func (r *engineRecorder) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, b := range r.bodies {
		n += len(b)
	}
	return n
}

// field decodes one postback body and returns a top-level field as text.
func field(t *testing.T, body, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("postback body %q: %v", body, err)
	}
	v, ok := m[name]
	if !ok {
		return ""
	}
	return fmt.Sprint(v)
}

// cancellableExecutor behaves like the base executor towards a cancel: it
// runs until hold elapses (forever when zero) or its context ends, and
// answers cancelled when the context was cancelled with ErrCommandCancelled.
type cancellableExecutor struct {
	hold      time.Duration
	started   chan string
	runs      atomic.Int32
	cancelled atomic.Int64
}

func (e *cancellableExecutor) AlwaysPostback() bool { return false }

func (e *cancellableExecutor) Execute(
	ctx context.Context,
	msg *interpreter.Message,
	_ agent.Device,
	_ hclog.Logger,
	_ agent.SystemInfoProvider,
	_ agent.DomainInfoProvider,
) []byte {
	e.runs.Add(1)
	if e.started != nil {
		e.started <- msg.PostId
	}
	var done <-chan time.Time
	if e.hold > 0 {
		done = time.After(e.hold)
	}
	select {
	case <-ctx.Done():
		if errors.Is(context.Cause(ctx), interpreter.ErrCommandCancelled) {
			e.cancelled.Add(1)
			return []byte(`{"error":"command cancelled","output":"partial","cancelled":true}`)
		}
		return []byte(`{"error":"stopped"}`)
	case <-done:
		return []byte(`{"error":"","output":"done"}`)
	}
}

func (e *cancellableExecutor) ExecutionStats() interpreter.ExecutionStats {
	return interpreter.ExecutionStats{Cancelled: e.cancelled.Load()}
}

// cancelFixture is a journaled service posting back to an engineRecorder.
type cancelFixture struct {
	svc      *serviceContext
	engine   *engineRecorder
	device   agent.Device
	logger   hclog.Logger
	notifier *recordingNotifierWrapper
	queue    *cycleQueue
}

func newCancelFixture(t *testing.T, exec interpreter.Executor) *cancelFixture {
	t.Helper()
	f := &cancelFixture{
		svc:      svcWithJournal(t, exec),
		engine:   newEngineRecorder(t),
		logger:   hclog.NewNullLogger(),
		notifier: &recordingNotifierWrapper{},
		queue:    newCycleQueue(256),
	}
	f.svc.HTTPClient = &http.Client{Transport: &schemeRewriteTransport{scheme: "http"}}
	f.svc.PostbackMaxAttempts = 1
	f.svc.PostbackBaseRetryBackoff = time.Millisecond
	f.device = deviceWithEngine(f.engine.srv.Listener.Addr().String())
	return f
}

// receive delivers a command the way the subscribe callback does.
func (f *cancelFixture) receive(t *testing.T, postID string) inboundMessage {
	t.Helper()
	f.svc.receiveMessage(
		&fakeMQTTMessage{payload: postbackPayload("work", postID)},
		f.queue, 256, f.logger, f.notifier,
	)
	select {
	case item := <-f.queue.ch:
		return item
	default:
		t.Fatalf("%s was not enqueued", postID)
		return inboundMessage{}
	}
}

// cancel delivers a cancel request and returns the message, for its acks.
func (f *cancelFixture) cancel(t *testing.T, target, requestID string) *fakeMQTTMessage {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"cancel": target, "post_id": requestID})
	msg := &fakeMQTTMessage{payload: payload}
	if !f.svc.receiveCancel(context.Background(), msg, f.device, f.logger, f.notifier) {
		t.Fatalf("a cancel request for %s was not taken as one", target)
	}
	return msg
}

func (f *cancelFixture) process(item inboundMessage) {
	f.svc.processInbound(item, context.Background(), f.device, f.logger, f.notifier)
}

func TestCancel_RunningCommandIsKilledAndPostsCancelledOnce(t *testing.T) {
	exec := &cancellableExecutor{started: make(chan string, 1)}
	f := newCancelFixture(t, exec)
	item := f.receive(t, "run-1")

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.process(item)
	}()
	<-exec.started

	msg := f.cancel(t, "run-1", "req-1")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the running command did not end on the cancel")
	}
	f.svc.workers.Wait()

	if msg.ackCount() != 1 {
		t.Errorf("cancel acked %d times, want once", msg.ackCount())
	}
	target := f.engine.got("run-1")
	if len(target) != 1 || field(t, target[0], "cancelled") != "true" ||
		field(t, target[0], "output") != "partial" {
		t.Errorf("run-1 postbacks %v, want one cancelled result with its output", target)
	}
	request := f.engine.got("req-1")
	if len(request) != 1 || field(t, request[0], "cancel_outcome") != "running" ||
		field(t, request[0], "cancel_target") != "run-1" || field(t, request[0], "error") != "" {
		t.Errorf("req-1 postbacks %v, want one running outcome", request)
	}
	key := postJournalKey("run-1")
	if svc := f.svc; svc.journal.isPending(key) || !fileExists(svc.journal.donePath(key)) {
		t.Error("the cancelled command's entry was not completed")
	}
	if !fileExists(f.svc.journal.donePath(postJournalKey("req-1"))) {
		t.Error("the cancel request was not recorded against a redelivery")
	}
	if has(f.notifier.all(), "AgentCommandCancelled:run-1") != 1 {
		t.Errorf("notifications %v", f.notifier.all())
	}
	h := f.svc.healthSnapshot(context.Background(), f.notifier, f.logger)
	if h.Commands.CancelledTotal != 1 {
		t.Errorf("cancelled_total = %d, want the executor's 1", h.Commands.CancelledTotal)
	}
}

func TestCancel_QueuedCommandIsNeverRunAndPostsCancelled(t *testing.T) {
	exec := &cancellableExecutor{hold: time.Millisecond}
	f := newCancelFixture(t, exec)
	item := f.receive(t, "queued-1")

	f.cancel(t, "queued-1", "req-2")
	f.process(item) // the worker reaches it after the cancel
	f.svc.workers.Wait()

	if n := exec.runs.Load(); n != 0 {
		t.Errorf("the cancelled command ran %d times", n)
	}
	target := f.engine.got("queued-1")
	if len(target) != 1 || field(t, target[0], "cancelled") != "true" ||
		field(t, target[0], "error") != "command cancelled before it started" {
		t.Errorf("queued-1 postbacks %v, want one cancelled-before-start result", target)
	}
	request := f.engine.got("req-2")
	if len(request) != 1 || field(t, request[0], "cancel_outcome") != "queued" {
		t.Errorf("req-2 postbacks %v, want one queued outcome", request)
	}
	key := postJournalKey("queued-1")
	if f.svc.journal.isPending(key) || !fileExists(f.svc.journal.donePath(key)) {
		t.Error("the cancelled command's entry was not completed")
	}
	if _, owned := f.svc.owned.Load(key); owned {
		t.Error("the cancelled command's key is still owned")
	}
	h := f.svc.healthSnapshot(context.Background(), f.notifier, f.logger)
	if h.Commands.CancelledTotal != 1 {
		t.Errorf("cancelled_total = %d, want 1", h.Commands.CancelledTotal)
	}

	// A redelivery of the cancelled command is acknowledged and not run.
	redelivery := &fakeMQTTMessage{payload: postbackPayload("work", "queued-1")}
	f.svc.receiveMessage(redelivery, f.queue, 256, f.logger, f.notifier)
	if redelivery.ackCount() != 1 || len(f.queue.ch) != 0 {
		t.Error("a redelivery of the cancelled command was queued again")
	}
}

func TestCancel_ParkedCommandIsCancelledAndNotParkedAgain(t *testing.T) {
	exec := &cancellableExecutor{hold: time.Millisecond}
	f := newCancelFixture(t, exec)
	item := f.receive(t, "parked-1")
	f.svc.HoldNewCommands(time.Minute)
	if !f.svc.parkIfUpdatePending(item, f.logger) {
		t.Fatal("the command was not parked for the update")
	}

	f.cancel(t, "parked-1", "req-p")
	f.svc.workers.Wait()

	if got := f.engine.got("parked-1"); len(got) != 1 || field(t, got[0], "cancelled") != "true" {
		t.Errorf("parked-1 postbacks %v, want one cancelled result", got)
	}
	if f.svc.journal.isPending(postJournalKey("parked-1")) {
		t.Error("the parked command is still pending; the restart would run it")
	}
	// Were the replay to hand it to a worker anyway, it is skipped, not parked.
	if f.svc.parkIfUpdatePending(item, f.logger) {
		t.Error("a cancelled command was parked")
	}
	f.process(item)
	if n := exec.runs.Load(); n != 0 {
		t.Errorf("the cancelled command ran %d times", n)
	}
}

func TestCancel_UnknownPostIDPostsNotFoundToTheRequest(t *testing.T) {
	f := newCancelFixture(t, &cancellableExecutor{})

	f.cancel(t, "never-seen", "req-3")
	f.svc.workers.Wait()

	request := f.engine.got("req-3")
	if len(request) != 1 || field(t, request[0], "cancel_outcome") != "not_found" ||
		!strings.Contains(field(t, request[0], "error"), "never-seen") {
		t.Errorf("req-3 postbacks %v, want one not_found error naming the target", request)
	}
	if f.engine.total() != 1 {
		t.Errorf("the engine received %d postbacks, want only the request's", f.engine.total())
	}
	if has(f.notifier.all(), "AgentCommandCancelled:") != 0 {
		t.Errorf("a not-found cancel notified plugins: %v", f.notifier.all())
	}
}

func TestCancel_CommandLeftStartedByADeadProcessIsNotFound(t *testing.T) {
	f := newCancelFixture(t, &cancellableExecutor{})
	key := postJournalKey("dead-1")
	if _, err := f.svc.journal.put(key, postbackPayload("work", "dead-1")); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.journal.markStarted(key); err != nil {
		t.Fatal(err)
	}

	f.cancel(t, "dead-1", "req-4")
	f.svc.workers.Wait()

	if got := f.engine.got("req-4"); len(got) != 1 ||
		field(t, got[0], "cancel_outcome") != "not_found" {
		t.Errorf("req-4 postbacks %v, want not_found", got)
	}
	fresh, _, err := f.svc.journal.pending()
	if err != nil || len(fresh) != 1 || fresh[0].StartedAt.IsZero() ||
		!fresh[0].CancelledAt.IsZero() {
		t.Errorf("the started entry changed: %+v %v; the replay reports it as interrupted",
			fresh, err)
	}
}

func TestCancel_RedeliveredRequestIsNotActedOnTwice(t *testing.T) {
	f := newCancelFixture(t, &cancellableExecutor{})

	f.cancel(t, "gone", "req-5")
	f.svc.workers.Wait()
	again := f.cancel(t, "gone", "req-5")
	f.svc.workers.Wait()

	if again.ackCount() != 1 {
		t.Errorf("redelivery acked %d times, want once", again.ackCount())
	}
	if got := f.engine.got("req-5"); len(got) != 1 {
		t.Errorf("req-5 received %d postbacks, want 1", len(got))
	}
}

func TestReceiveCancel_LeavesEveryOtherMessageToReceiveMessage(t *testing.T) {
	f := newCancelFixture(t, &cancellableExecutor{})
	for _, payload := range [][]byte{
		postbackPayload("work", "cmd-1"),
		[]byte(`{"get_installation":true,"post_id":"gi-1"}`),
		[]byte(`not json`),
		[]byte(`{"cancel":"","post_id":"empty"}`),
	} {
		msg := &fakeMQTTMessage{payload: payload}
		if f.svc.receiveCancel(context.Background(), msg, f.device, f.logger, f.notifier) {
			t.Errorf("%s was taken as a cancel request", payload)
		}
		if msg.ackCount() != 0 {
			t.Errorf("%s was acknowledged by receiveCancel", payload)
		}
	}
}

// Whichever wins - the worker starting the command, the cancel marking it, or
// the command finishing first - the command posts back exactly once, and so
// does the request.
func TestCancel_RacingTheWorkerAndCompletionPostsEachResultOnce(t *testing.T) {
	exec := &cancellableExecutor{hold: 2 * time.Millisecond}
	f := newCancelFixture(t, exec)

	const rounds = 60
	for i := range rounds {
		target := fmt.Sprintf("race-%d", i)
		item := f.receive(t, target)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			jitter(3 * time.Millisecond)
			f.process(item)
		}()
		payload, _ := json.Marshal(map[string]string{"cancel": target, "post_id": "req-" + target})
		go func() {
			defer wg.Done()
			jitter(3 * time.Millisecond)
			f.svc.receiveCancel(
				context.Background(), &fakeMQTTMessage{payload: payload},
				f.device, f.logger, f.notifier,
			)
		}()
		wg.Wait()
	}
	f.svc.workers.Wait()

	outcomes := map[string]int{}
	for i := range rounds {
		target := fmt.Sprintf("race-%d", i)
		results := f.engine.got(target)
		requests := f.engine.got("req-" + target)
		if len(results) != 1 || len(requests) != 1 {
			t.Fatalf("%s: %d results and %d request outcomes, want one each",
				target, len(results), len(requests))
		}
		outcome := field(t, requests[0], "cancel_outcome")
		outcomes[outcome]++
		cancelled := field(t, results[0], "cancelled") == "true"
		switch outcome {
		case "queued":
			if !cancelled {
				t.Errorf("%s: cancelled while queued but posted %s", target, results[0])
			}
		case "not_found":
			if cancelled {
				t.Errorf("%s: cancel came too late but the result says cancelled", target)
			}
		}
		if f.svc.journal.isPending(postJournalKey(target)) {
			t.Errorf("%s: entry still pending", target)
		}
	}
	t.Logf("outcomes over %d rounds: %v", rounds, outcomes)
}

// jitter waits up to limit, so the two sides of a race start in either order.
func jitter(limit time.Duration) {
	time.Sleep(time.Duration(rand.Int64N(int64(limit)))) // sleep-ok: randomises the race
}

// A process that stopped after cancelling a queued command but before its
// cancelled result went out leaves the entry marked; the next start posts the
// result instead of running the command.
func TestReplay_PostsACancelledEntryInsteadOfRunningIt(t *testing.T) {
	exec := &cancellableExecutor{hold: time.Millisecond}
	f := newCancelFixture(t, exec)
	key := postJournalKey("left-1")
	if _, err := f.svc.journal.put(key, postbackPayload("work", "left-1")); err != nil {
		t.Fatal(err)
	}
	if marked, err := f.svc.journal.cancelQueued(key); err != nil || !marked {
		t.Fatalf("cancelQueued = %v, %v", marked, err)
	}

	fresh, expired := f.svc.snapshotJournal(f.logger)
	f.svc.replayJournal(
		context.Background(), fresh, expired, f.queue, 256, f.device, f.logger, f.notifier,
	)

	if len(f.queue.ch) != 0 || exec.runs.Load() != 0 {
		t.Error("the cancelled entry was replayed for execution")
	}
	if got := f.engine.got("left-1"); len(got) != 1 || field(t, got[0], "cancelled") != "true" {
		t.Errorf("left-1 postbacks %v, want one cancelled result", got)
	}
	if f.svc.journal.isPending(key) {
		t.Error("the cancelled entry is still pending after it was reported")
	}
}

// A cancelled entry whose result is still being posted is owned, so a cycle
// starting meanwhile does not replay it and post it a second time.
func TestCancel_EntryIsOwnedWhileItsResultIsPosted(t *testing.T) {
	release := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{}`))
	}))
	defer engine.Close()
	f := newCancelFixture(t, &cancellableExecutor{})
	f.device = deviceWithEngine(engine.Listener.Addr().String())
	f.receive(t, "slow-1")
	f.svc.owned.Delete(postJournalKey("slow-1")) // as if left by a previous process

	f.cancel(t, "slow-1", "")
	fresh, _ := f.svc.snapshotJournal(f.logger)
	for _, e := range fresh {
		if e.Key == postJournalKey("slow-1") {
			t.Error("a cycle starting while the cancelled result was posted would replay it")
		}
	}
	close(release)
	f.svc.workers.Wait()
	if _, owned := f.svc.owned.Load(postJournalKey("slow-1")); owned {
		t.Error("the key is still owned after the cancelled result was posted")
	}
}
