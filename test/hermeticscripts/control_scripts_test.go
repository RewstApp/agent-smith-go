package hermeticscripts

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The sc-126322 helper scripts drive and read the fixture's control surface
// (scripted postback responses, the lost-PUBACK arm, the device snapshot) or
// write files the agent reads (the seeded journal). This stub records what
// they send and serves what they poll, so a drift between a script and the
// surface fails here rather than ten minutes into a CI run.
type edgeStub struct {
	mu        sync.Mutex
	scripts   []map[string]any
	loseCalls []string
	refusals  []string
	responses map[string]any
	snapshot  map[string]any
	srv       *httptest.Server
}

func newEdgeStub(t *testing.T) *edgeStub {
	t.Helper()
	s := &edgeStub{responses: map[string]any{}, snapshot: map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/_control/postback-responses", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.scripts = append(s.scripts, req)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"post_id": req["post_id"], "attempts": 0})
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(s.responses)
	})
	mux.HandleFunc("/_control/devices/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/lose-next-puback") {
			s.mu.Lock()
			s.loseCalls = append(s.loseCalls, r.URL.Path)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"lose_next_puback": true})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/refuse-commands") {
			s.mu.Lock()
			s.refusals = append(s.refusals, r.Method+" "+r.URL.RequestURI())
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"refuse": r.URL.Query().Get("refuse") == "true", "dropped": 1,
			})
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(s.snapshot)
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// serve publishes what the GET handlers answer; the handlers run on the
// server's goroutines, so the hand-off goes through the mutex (the test
// workflow runs this package under -race).
func (s *edgeStub) serve(responses, snapshot map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if responses != nil {
		s.responses = responses
	}
	if snapshot != nil {
		s.snapshot = snapshot
	}
}

func TestScriptPostbackResponses_PostsTheStatusesInOrder(t *testing.T) {
	s := newEdgeStub(t)
	code, out := run(t, "hermetic-script-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL, "POST_ID=spool-1", "STATUSES=503, 503,200")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	s.mu.Lock()
	scripts := append([]map[string]any(nil), s.scripts...)
	s.mu.Unlock()
	if len(scripts) != 1 {
		t.Fatalf("scripts posted: %d", len(scripts))
	}
	if got := fmt.Sprint(scripts[0]["statuses"]); got != "[503 503 200]" {
		t.Errorf("statuses %s", got)
	}
	if scripts[0]["post_id"] != "spool-1" {
		t.Errorf("post_id %v", scripts[0]["post_id"])
	}
}

func TestScriptPostbackResponses_RequiresAPostIDAndStatuses(t *testing.T) {
	s := newEdgeStub(t)
	code, _ := run(t, "hermetic-script-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL, "POST_ID=x", "STATUSES=")
	if code == 0 {
		t.Error("an empty STATUSES passed")
	}
}

func TestAssertPostbackResponses_PassesWhenRecordedAndAttemptsMatch(t *testing.T) {
	s := newEdgeStub(t)
	s.serve(map[string]any{
		"post_id":   "spool-1",
		"attempts":  4,
		"recorded":  true,
		"remaining": []int{},
	}, nil)
	code, out := run(
		t,
		"hermetic-assert-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL,
		"POST_ID=spool-1",
		"RECORDED=true",
		"MIN_ATTEMPTS=3",
		"MAX_ATTEMPTS=4",
		"TIMEOUT_SECONDS=5",
	)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestAssertPostbackResponses_FailsOnAnUnexpectedRecord(t *testing.T) {
	s := newEdgeStub(t)
	s.serve(map[string]any{"post_id": "reject-1", "attempts": 7, "recorded": true}, nil)
	code, out := run(
		t,
		"hermetic-assert-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL,
		"POST_ID=reject-1",
		"RECORDED=false",
		"MIN_ATTEMPTS=7",
		"TIMEOUT_SECONDS=3",
	)
	if code == 0 {
		t.Fatal("a recorded result passed a RECORDED=false assertion")
	}
	if !strings.Contains(out, "recorded is True, expected False") {
		t.Errorf("output does not name the mismatch:\n%s", out)
	}
	s.serve(map[string]any{"post_id": "dup-1", "attempts": 2, "recorded": true}, nil)
	code, out = run(
		t,
		"hermetic-assert-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL,
		"POST_ID=dup-1",
		"RECORDED=true",
		"MAX_ATTEMPTS=1",
		"TIMEOUT_SECONDS=3",
	)
	if code == 0 || !strings.Contains(out, "at most 1") {
		t.Errorf("a second postback passed MAX_ATTEMPTS=1 (exit %d):\n%s", code, out)
	}
}

// The stub engine's attempts_at are Go time.Time values, which encode with the
// fraction's trailing zeros trimmed. pwsh's JSON reader turns a stamp with 7 or
// fewer fractional digits into a DateTime and leaves a longer one a string, so
// the gap check must read both kinds alike (sc-152028): the middle stamp below
// is the DateTime kind. Parsed through a string it lost its fraction (a 20.02 s
// gap measured as 19.6 s) and was read as local time, which moved it hours
// either way outside UTC; the third stamp makes that fail in every time zone
// too, so this case fails without the fix wherever it runs.
func TestAssertPostbackResponses_MinGapReadsEveryStampKindAlike(t *testing.T) {
	s := newEdgeStub(t)
	s.serve(map[string]any{
		"post_id":  "throttle-1",
		"attempts": 3,
		"recorded": true,
		"attempts_at": []string{
			"2026-12-21T12:59:08.400000001Z",
			"2026-12-21T12:59:28.4235Z",
			"2026-12-21T12:59:48.912345678Z",
		},
	}, nil)
	code, out := run(
		t,
		"hermetic-assert-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL,
		"POST_ID=throttle-1",
		"RECORDED=true",
		"MIN_GAP_SECONDS=20",
		"TIMEOUT_SECONDS=5",
	)
	if code != 0 {
		t.Fatalf("gaps of 20.02 s and 20.49 s failed MIN_GAP_SECONDS=20 (exit %d):\n%s", code, out)
	}
	if !strings.Contains(out, ":28.423") {
		t.Errorf("the attempts line lost the short stamp's fraction:\n%s", out)
	}
}

func TestAssertPostbackResponses_MinGapStillFailsAShortGap(t *testing.T) {
	s := newEdgeStub(t)
	s.serve(map[string]any{
		"post_id":  "throttle-1",
		"attempts": 3,
		"recorded": true,
		"attempts_at": []string{
			"2026-12-21T12:59:08.900000001Z",
			"2026-12-21T12:59:28.4235Z",
			"2026-12-21T12:59:48.912345678Z",
		},
	}, nil)
	code, out := run(
		t,
		"hermetic-assert-postback-responses.ps1",
		"ENGINE_URL="+s.srv.URL,
		"POST_ID=throttle-1",
		"RECORDED=true",
		"MIN_GAP_SECONDS=20",
		"TIMEOUT_SECONDS=5",
	)
	if code == 0 {
		t.Fatalf("a 19.52 s gap passed MIN_GAP_SECONDS=20:\n%s", out)
	}
	if !strings.Contains(out, "FAIL: attempt 2 landed 19.5 s after attempt 1, inside the 20 s") {
		t.Errorf("output does not name the short gap:\n%s", out)
	}
	if strings.Contains(out, "attempt 3 landed") {
		t.Errorf("the 20.49 s gap after it was reported too:\n%s", out)
	}
}

func TestLoseNextPuback_PostsTheDeviceControl(t *testing.T) {
	s := newEdgeStub(t)
	code, out := run(t, "hermetic-lose-next-puback.ps1", "ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-9")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	s.mu.Lock()
	calls := append([]string(nil), s.loseCalls...)
	s.mu.Unlock()
	if len(calls) != 1 || calls[0] != "/_control/devices/dev-9/lose-next-puback" {
		t.Errorf("control calls %v", calls)
	}
}

func TestRefuseCommands_PostsTheDeviceControl(t *testing.T) {
	s := newEdgeStub(t)
	code, out := run(t, "hermetic-refuse-commands.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-9", "REFUSE=true")
	if code != 0 || !strings.Contains(out, "refused: True; 1 connection(s) dropped") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	s.mu.Lock()
	calls := append([]string(nil), s.refusals...)
	s.mu.Unlock()
	if len(calls) != 1 || calls[0] != "POST /_control/devices/dev-9/refuse-commands?refuse=true" {
		t.Errorf("control calls %v", calls)
	}
}

func TestAssertDeviceSnapshot_ChecksEveryGivenField(t *testing.T) {
	s := newEdgeStub(t)
	s.serve(nil, map[string]any{
		"queued":    0,
		"inflight":  1,
		"delivered": 0,
		"pubacks":   1,
		"connects":  1,
	})
	code, out := run(
		t,
		"hermetic-assert-device-snapshot.ps1",
		"ENGINE_URL="+s.srv.URL,
		"DEVICE_ID=dev-9",
		"INFLIGHT=1",
		"DELIVERED=0",
		"MIN_PUBACKS=1",
		"TIMEOUT_SECONDS=5",
	)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-device-snapshot.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-9", "DELIVERED=1", "TIMEOUT_SECONDS=3")
	if code == 0 || !strings.Contains(out, "delivered=0, expected 1") {
		t.Errorf("a wrong delivered count passed (exit %d):\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-device-snapshot.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-9", "MIN_SUBSCRIBE_REFUSALS=2", "TIMEOUT_SECONDS=3")
	if code == 0 || !strings.Contains(out, "subscribe_refusals=, expected at least 2") {
		t.Errorf("no refusals passed MIN_SUBSCRIBE_REFUSALS=2 (exit %d):\n%s", code, out)
	}
}

func TestAssertLogCountExactly_FailsOnMoreAsWellAsFewer(t *testing.T) {
	log := filepath.Join(t.TempDir(), "agent.log")
	write := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(log, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("old: Command journal unavailable", "x", "new: Command journal unavailable")
	code, out := run(
		t,
		"hermetic-assert-log-count-exactly.ps1",
		"LOG_FILE="+log,
		"PATTERN=Command journal unavailable",
		"EXPECTED=1",
		"BASELINE=1",
		"TIMEOUT_SECONDS=3",
	)
	if code != 0 {
		t.Fatalf("exactly one past the baseline failed: exit %d\n%s", code, out)
	}
	write(
		"a: Command journal unavailable",
		"b: Command journal unavailable",
		"c: Command journal unavailable",
	)
	code, out = run(
		t,
		"hermetic-assert-log-count-exactly.ps1",
		"LOG_FILE="+log,
		"PATTERN=Command journal unavailable",
		"EXPECTED=1",
		"BASELINE=1",
		"TIMEOUT_SECONDS=3",
	)
	if code == 0 || !strings.Contains(out, "appeared 2 time(s)") {
		t.Errorf("two past the baseline passed EXPECTED=1 (exit %d):\n%s", code, out)
	}
	write("nothing here")
	code, _ = run(t, "hermetic-assert-log-count-exactly.ps1",
		"LOG_FILE="+log, "PATTERN=Command journal unavailable",
		"EXPECTED=1", "BASELINE=0", "TIMEOUT_SECONDS=2")
	if code == 0 {
		t.Error("a missing line passed EXPECTED=1")
	}
}

// The seeded journal entry must be exactly what cmd/agent_smith/command_journal.go
// reads: <hex(sha256("post:<id>"))[:32]>.json holding {key, payload, received_at}
// with the payload the C2D message (commands UTF-16LE then base64), a
// heartbeat in RFC3339Nano UTC, and the clock offset override when asked for.
func TestSeedJournal_WritesWhatTheAgentReads(t *testing.T) {
	data := t.TempDir()
	code, out := run(
		t,
		"hermetic-seed-journal.ps1",
		"DATA_DIR="+data,
		"POST_ID=clock-1",
		"COMMANDS=echo ok",
		"RECEIVED_AGO_SECONDS=120",
		"CLOCK_OFFSET=25h",
	)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	sum := sha256.Sum256([]byte("post:clock-1"))
	entryPath := filepath.Join(data, "command_journal", hex.EncodeToString(sum[:16])+".json")
	raw, err := os.ReadFile(entryPath)
	if err != nil {
		t.Fatalf("entry not where the agent looks: %v\n%s", err, out)
	}
	var entry struct {
		Key        string    `json:"key"`
		Payload    []byte    `json:"payload"`
		ReceivedAt time.Time `json:"received_at"`
		StartedAt  time.Time `json:"started_at"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("entry does not decode as a journalEntry: %v\n%s", err, raw)
	}
	if entry.Key != "post:clock-1" || !entry.StartedAt.IsZero() {
		t.Errorf("entry %+v", entry)
	}
	age := time.Since(entry.ReceivedAt)
	if age < 110*time.Second || age > 130*time.Second {
		t.Errorf("received_at is %s old, expected ~120 s", age.Round(time.Second))
	}
	var msg struct {
		PostID   string `json:"post_id"`
		Commands string `json:"commands"`
	}
	if err := json.Unmarshal(entry.Payload, &msg); err != nil || msg.PostID != "clock-1" {
		t.Fatalf("payload is not the C2D message: %v %s", err, entry.Payload)
	}
	utf16, err := base64.StdEncoding.DecodeString(msg.Commands)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []byte
	for i := 0; i+1 < len(utf16); i += 2 {
		decoded = append(decoded, utf16[i])
		if utf16[i+1] != 0 {
			t.Fatalf("commands are not UTF-16LE: %x", utf16)
		}
	}
	if string(decoded) != "echo ok" {
		t.Errorf("commands decode to %q", decoded)
	}
	hb, err := os.ReadFile(filepath.Join(data, "command_journal", "heartbeat"))
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := time.Parse(time.RFC3339Nano, string(hb))
	if err != nil || time.Since(stamp) > time.Minute {
		t.Errorf("heartbeat %q: %v", hb, err)
	}
	offset, err := os.ReadFile(filepath.Join(data, "clock_offset_override"))
	if err != nil || string(offset) != "25h" {
		t.Errorf("clock offset override %q: %v", offset, err)
	}
	code, _ = run(t, "hermetic-seed-journal.ps1",
		"DATA_DIR="+data, "POST_ID=clock-2", "COMMANDS=echo ok",
		"RECEIVED_AGO_SECONDS=1", "CLOCK_OFFSET=")
	if code != 0 {
		t.Fatal("re-seeding without an offset failed")
	}
	if _, err := os.Stat(filepath.Join(data, "clock_offset_override")); !os.IsNotExist(err) {
		t.Error("an empty CLOCK_OFFSET did not remove the override file")
	}
}

func TestEnqueue_HonoursThePostIDPrefix(t *testing.T) {
	s := newControlStub(t, nil)
	code, out := run(
		t,
		"hermetic-enqueue-commands.ps1",
		"ENGINE_URL="+s.srv.URL,
		"DEVICE_ID=dev-1",
		"COUNT=2",
		"COMMANDS=echo ok",
		"POST_ID_PREFIX=spool",
	)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	s.mu.Lock()
	enqueued := append([]map[string]any(nil), s.enqueued...)
	s.mu.Unlock()
	if len(enqueued) != 2 || enqueued[0]["post_id"] != "spool-1" ||
		enqueued[1]["post_id"] != "spool-2" {
		t.Errorf("enqueued %v", enqueued)
	}
}

func TestAssertTwin_ReadsADottedPathAndFailsOnAMismatch(t *testing.T) {
	s := newEdgeStub(t)
	s.srv.Config.Handler.(*http.ServeMux).HandleFunc(
		"/_control/devices/dev-7/twin",
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_id":"dev-7","reported":{"agent_version":"v1.6.1",` +
				`"health":{"journal":{"pending":3,"degraded":true},"spool":{"dropped_attempts":1}},` +
				`"commands":{"in_flight":[{"post_id":"hold-1","elapsed_seconds":12}]}}}`))
		},
	)
	code, out := run(t, "hermetic-assert-twin.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-7", "PROPERTY=health.journal.degraded",
		"EXPECTED=True", "TIMEOUT_SECONDS=5")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-twin.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-7", "PROPERTY=health.spool.dropped_attempts",
		"EXPECTED=1", "TIMEOUT_SECONDS=5")
	if code != 0 {
		t.Fatalf("numeric: exit %d\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-twin.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-7", "PROPERTY=health.journal.pending",
		"EXPECTED=0", "TIMEOUT_SECONDS=3")
	if code == 0 || !strings.Contains(out, "is '3', expected '0'") {
		t.Errorf("a mismatch passed (exit %d):\n%s", code, out)
	}
	// Array index, Count and a numeric floor (sc-129689).
	for _, tc := range []struct{ prop, expected, min string }{
		{"commands.in_flight[0].post_id", "hold-1", ""},
		{"commands.in_flight.Count", "1", ""},
		{"commands.in_flight[0].elapsed_seconds", "", "10"},
	} {
		env := []string{
			"ENGINE_URL=" + s.srv.URL,
			"DEVICE_ID=dev-7",
			"PROPERTY=" + tc.prop,
			"TIMEOUT_SECONDS=5",
		}
		if tc.min != "" {
			env = append(env, "MIN="+tc.min)
		} else {
			env = append(env, "EXPECTED="+tc.expected)
		}
		if code, out := run(t, "hermetic-assert-twin.ps1", env...); code != 0 {
			t.Errorf("%s: exit %d\n%s", tc.prop, code, out)
		}
	}
	code, out = run(t, "hermetic-assert-twin.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-7",
		"PROPERTY=commands.in_flight[0].elapsed_seconds", "MIN=60", "TIMEOUT_SECONDS=3")
	if code == 0 {
		t.Errorf("a value below MIN passed:\n%s", out)
	}
	// A regular expression (sc-143992).
	for match, ok := range map[string]bool{`^v\d+\.\d+\.\d+`: true, `^v2\.`: false} {
		code, out = run(t, "hermetic-assert-twin.ps1",
			"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-7",
			"PROPERTY=agent_version", "MATCH="+match, "TIMEOUT_SECONDS=1")
		if (code == 0) != ok {
			t.Errorf("MATCH %s: exit %d, want success %t\n%s", match, code, ok, out)
		}
	}
	code, _ = run(t, "hermetic-assert-twin.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-7",
		"PROPERTY=commands.in_flight[3].post_id", "EXPECTED=x", "TIMEOUT_SECONDS=3")
	if code == 0 {
		t.Error("an out-of-range index passed")
	}
}

// With TOPIC the same paths read the message retained on a generic broker's
// topic (sc-143992), which must have been retained at QoS 1.
func TestAssertTwin_ReadsTheMessageRetainedOnATopic(t *testing.T) {
	s := newEdgeStub(t)
	s.srv.Config.Handler.(*http.ServeMux).HandleFunc(
		"/_control/retained",
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("topic") {
			case "agents/dev-7/status":
				_, _ = w.Write([]byte(`{"topic":"agents/dev-7/status","qos":1,"retain":true,` +
					`"will":true,"payload":{"online":false}}`))
			case "agents/dev-7/loose":
				_, _ = w.Write([]byte(`{"topic":"agents/dev-7/loose","qos":0,"retain":true,` +
					`"payload":{"online":false}}`))
			default:
				http.Error(w, "no retained message on the topic", http.StatusNotFound)
			}
		},
	)
	for _, tc := range []struct {
		name, topic, expected, output string
		ok                            bool
	}{
		{"the value", "agents/dev-7/status", "False", "property online = False", true},
		{"a mismatch", "agents/dev-7/status", "True", "is 'False', expected 'True'", false},
		{"not at QoS 1", "agents/dev-7/loose", "False", "expected QoS 1, retained", false},
		{"nothing retained", "agents/dev-7/none", "False", "last control-surface error", false},
	} {
		code, out := run(t, "hermetic-assert-twin.ps1", "ENGINE_URL="+s.srv.URL,
			"TOPIC="+tc.topic, "PROPERTY=online", "EXPECTED="+tc.expected, "TIMEOUT_SECONDS=1")
		if (code == 0) != tc.ok || !strings.Contains(out, tc.output) {
			t.Errorf(
				"%s: exit %d, want success %t and %q\n%s",
				tc.name,
				code,
				tc.ok,
				tc.output,
				out,
			)
		}
	}
}

// The sc-129688 helpers: hermetic-set-desired posts the desired properties to
// the fixture, hermetic-assert-config-value reads the agent's config file next
// to its log.
func TestSetDesired_PostsTheJSONObjectToTheDeviceControl(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotBody, gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotBody, gotType = r.URL.Path, string(body), r.Header.Get("Content-Type")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"device_id":"dev-9","version":3,"desired":{"worker_count":-1}}`))
	}))
	t.Cleanup(srv.Close)
	code, out := run(t, "hermetic-set-desired.ps1",
		"ENGINE_URL="+srv.URL, "DEVICE_ID=dev-9", `DESIRED={"worker_count": -1}`)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	mu.Lock()
	path, posted, contentType := gotPath, gotBody, gotType
	mu.Unlock()
	if path != "/_control/devices/dev-9/desired" ||
		!strings.HasPrefix(contentType, "application/json") {
		t.Errorf("posted to %s as %s", path, contentType)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(posted), &body); err != nil ||
		body["worker_count"] != float64(-1) {
		t.Errorf("body %q: %v", posted, err)
	}
	if !strings.Contains(out, "version 3") {
		t.Errorf("output does not name the version: %s", out)
	}
	code, out = run(t, "hermetic-set-desired.ps1",
		"ENGINE_URL="+srv.URL, "DEVICE_ID=dev-9", "DESIRED=not json")
	if code == 0 {
		t.Errorf("a malformed DESIRED was posted:\n%s", out)
	}
}

func TestAssertConfigValue_ReadsTheConfigBesideTheLog(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "rewst_agent.log")
	config := `{"command_timeout_seconds": 3, "logging_level": "debug", "disable_auto_updates": true}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"command_timeout_seconds": "3",
		"logging_level":           "debug",
		"disable_auto_updates":    "True",
	} {
		code, out := run(t, "hermetic-assert-config-value.ps1",
			"LOG_FILE="+logFile, "KEY="+key, "EXPECTED="+want)
		if code != 0 {
			t.Errorf("%s: exit %d\n%s", key, code, out)
		}
	}
	code, out := run(t, "hermetic-assert-config-value.ps1",
		"LOG_FILE="+logFile, "KEY=command_timeout_seconds", "EXPECTED=120")
	if code == 0 || !strings.Contains(out, "expected '120'") {
		t.Errorf("a mismatch passed: exit %d\n%s", code, out)
	}
}

// hermetic-assert-diagnostic pipes the menu choices into the agent's
// --diagnostic mode and checks its output (sc-131253). A PowerShell script
// stands in for the agent binary so the test runs on every platform.
func TestAssertDiagnostic_PipesTheMenuAndChecksTheOutput(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "fake-agent.ps1")
	script := `$in = @($input)
Write-Output "args: $($args -join ' ')"
Write-Output "menu: $($in -join ',')"
Write-Output "  Fleet Health"
Write-Output "    commands: executing=0 completed_total=2 timed_out_total=1 failed_total=0"
`
	if err := os.WriteFile(fake, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out := run(
		t,
		"hermetic-assert-diagnostic.ps1",
		"AGENT_BINARY="+fake,
		"ORG_ID=org-1",
		"MENU=8,0",
		"PATTERNS=Fleet Health\ncompleted_total=2 timed_out_total=1\nmenu: 8,0\nargs: --org-id org-1 --diagnostic",
	)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-diagnostic.ps1",
		"AGENT_BINARY="+fake, "ORG_ID=org-1", "MENU=8,0",
		"PATTERNS=Fleet Health\ninterrupted_total=1")
	if code == 0 || !strings.Contains(out, "interrupted_total=1") {
		t.Errorf("a missing line passed: exit %d\n%s", code, out)
	}
	// No pattern at all, and a menu that does not end in exit, are refused
	// before the agent runs.
	for _, env := range [][]string{
		{"MENU=8,0", "PATTERNS="},
		{"MENU=8,0", "PATTERNS=\n\n"},
		{"MENU=8", "PATTERNS=Fleet Health"},
	} {
		code, out := run(t, "hermetic-assert-diagnostic.ps1",
			append([]string{"AGENT_BINARY=" + fake, "ORG_ID=org-1"}, env...)...)
		if code == 0 {
			t.Errorf("%v passed:\n%s", env, out)
		}
	}
}

// hermetic-assert-proxy-stats reads the fixture proxy's counters (sc-129691).
func TestAssertProxyStats_ChecksTheCountForTheTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_control/proxy" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"tunnels":{"127.0.0.1:443":2,"127.0.0.1:8443":1},"forwards":{"127.0.0.1:8766":1},"auth_failures":0}`,
			),
		)
	}))
	t.Cleanup(srv.Close)
	base := []string{"ENGINE_URL=" + srv.URL, "TIMEOUT_SECONDS=2"}
	for _, env := range [][]string{
		{"KIND=tunnels", "TARGET=127.0.0.1:443", "MIN=2"},
		{"KIND=forwards", "TARGET=127.0.0.1:8766", "MIN=1"},
	} {
		if code, out := run(
			t,
			"hermetic-assert-proxy-stats.ps1",
			append(base, env...)...); code != 0 {
			t.Errorf("%v: exit %d\n%s", env, code, out)
		}
	}
	for _, env := range [][]string{
		{"KIND=tunnels", "TARGET=127.0.0.1:443", "MIN=3"},
		{"KIND=tunnels", "TARGET=10.0.0.1:443", "MIN=1"},
		{"KIND=bogus", "TARGET=127.0.0.1:443", "MIN=1"},
		{"KIND=tunnels", "TARGET=127.0.0.1:443"},
		{"KIND=tunnels", "TARGET=127.0.0.1:443", "MIN=0"},
		{"KIND=tunnels", "TARGET=127.0.0.1:443", "MIN=lots"},
		{"KIND=tunnels", "MIN=1"},
	} {
		if code, out := run(
			t,
			"hermetic-assert-proxy-stats.ps1",
			append(base, env...)...); code == 0 {
			t.Errorf("%v passed:\n%s", env, out)
		}
	}
}

func TestAssertDiagnostic_AbsentLinesFailTheAssertion(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "fake-agent.ps1")
	script := "$null = @($input)\nWrite-Output 'Proxy: http://agent:s3cret@127.0.0.1:3128'\n"
	if err := os.WriteFile(fake, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"AGENT_BINARY=" + fake, "ORG_ID=org-1", "MENU=3,0", "PATTERNS=Proxy:"}
	if code, out := run(
		t,
		"hermetic-assert-diagnostic.ps1",
		append(env, "ABSENT=s3cret")...); code == 0 {
		t.Errorf("an absent line that appeared passed:\n%s", out)
	}
	if code, out := run(
		t,
		"hermetic-assert-diagnostic.ps1",
		append(env, "ABSENT=xxxxx")...); code != 0 {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// hermetic-assert-bundle writes the bundle through the agent binary and checks
// its entries and that no secret leaked (sc-129690). A PowerShell fake stands
// in for the agent: it zips a bundle for the known org and fails for any other.
func TestAssertBundle_ChecksEntriesAndSecrets(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "rewst_agent.log")
	config := `{"shared_access_key": "SAK-SECRET-VALUE", "device_id": "d"}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fake agent is a script behind a native wrapper, since the helper
	// launches the stdout form (`--bundle-path -`, sc-132995) as a process
	// of its own to capture the zip's bytes. The fake plays every form the
	// helper exercises: a file, `-` (the zip's bytes on stdout, the sections
	// and the closing line on stderr) and a directory (the default name
	// inside it), and the closing line names the hand-over the helper
	// expects on this platform.
	fakeScript := filepath.Join(t.TempDir(), "fake-agent.ps1")
	script := `$argv = $env:FAKE_ARGS -split ' '
$org = $argv[[array]::IndexOf($argv, '--org-id') + 1]
$path = $argv[[array]::IndexOf($argv, '--bundle-path') + 1]
if ($org -ne 'org-1') { Write-Output "no agent for org $org is installed under /x; nothing to bundle"; exit 1 }
$stage = Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid())
New-Item -ItemType Directory -Path (Join-Path $stage 'logs') | Out-Null
'{"shared_access_key": "***"}' | Set-Content (Join-Path $stage 'config.json')
foreach ($n in 'host.txt','journal.txt','spool.txt','version.txt') { 'x' | Set-Content (Join-Path $stage $n) }
$nl = [string][char]10
$service = if ($null -ne $env:FAKE_SERVICE_TEXT) { $env:FAKE_SERVICE_TEXT } else { '$ stub print system/svc-org-1' + $nl + 'state = running' + $nl }
$service | Set-Content (Join-Path $stage 'service.txt')
$status = if ($env:FAKE_STATUS) { $env:FAKE_STATUS } else { '[PASS] org-1 - RUNNING (svc-org-1)' }
$diag = "  -- Service Status --" + $nl + "    " + $status + $nl + $env:FAKE_DIAGNOSTIC
$installed = Get-Content (Join-Path (Split-Path $env:LOG_FILE -Parent) 'config.json') -Raw | ConvertFrom-Json
if ($installed.worker_count -is [string] -and -not $env:FAKE_NO_CONFIG_SECTION) {
  $diag = "  -- Configuration --" + $nl + "    [FAIL] config.json does not load as the agent's configuration: json: cannot unmarshal string into Go struct field Device.worker_count of type int" + $nl + $diag
}
$diag | Set-Content (Join-Path $stage 'diagnostic.txt')
$line = if ($null -ne $env:FAKE_HEALTH_LINE) { $env:FAKE_HEALTH_LINE } else { '(withheld from the bundle)' }
(@{ commands = @{ in_flight = @(@{ post_id = 'progress-1'; last_output_line = $line }) } } | ConvertTo-Json -Depth 5) | Set-Content (Join-Path $stage 'health.json')
'tail' | Set-Content (Join-Path $stage 'logs/rewst_agent.log')
foreach ($entry in @(($env:FAKE_ROTATED -split ',') | Where-Object { $_ })) {
  $text = '2026-11-27T12:00:00Z [INFO]  agent_smith: rotated line'
  if ($entry.EndsWith('!gzip')) {
    $entry = $entry.Substring(0, $entry.Length - 5)
    $ms = [IO.MemoryStream]::new()
    $gz = [IO.Compression.GZipStream]::new($ms, [IO.Compression.CompressionMode]::Compress)
    $raw = [Text.Encoding]::UTF8.GetBytes($text)
    $gz.Write($raw, 0, $raw.Length)
    $gz.Dispose()
    [IO.File]::WriteAllBytes((Join-Path $stage "logs/$entry"), $ms.ToArray())
  } else {
    $text | Set-Content (Join-Path $stage "logs/$entry")
  }
}
$zip = Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid().ToString() + '.zip')
Compress-Archive -Path (Join-Path $stage '*') -DestinationPath $zip
if ($path -eq '-') {
  [Console]::Error.WriteLine('=== Service Status ===')
  $bytes = [IO.File]::ReadAllBytes($zip)
  $stdout = [Console]::OpenStandardOutput()
  $stdout.Write($bytes, 0, $bytes.Length)
  $stdout.Flush()
  [Console]::Error.WriteLine("Diagnostic bundle written: stdout ($($bytes.Length) bytes)")
  exit 0
}
if (Test-Path $path -PathType Container) { $path = Join-Path $path "diagnostic-$org-20261112T000000Z.zip" }
Move-Item $zip $path
if ($IsWindows) { $handed = "read granted to $env:USERNAME, the console session's user" }
else { $handed = "owned by uid $env:SUDO_UID gid 20, the user behind sudo" }
Write-Output "Diagnostic bundle written: $path ($((Get-Item $path).Length) bytes, $handed)"
`
	if err := os.WriteFile(fakeScript, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := fakeAgentWrapper(t, fakeScript)
	bundle := filepath.Join(t.TempDir(), "b.zip")
	base := []string{
		"AGENT_BINARY=" + fake, "ORG_ID=org-1", "LOG_FILE=" + logFile,
		"BUNDLE_PATH=" + bundle, "ABSENT=PROXY-PASS",
	}
	if runtime.GOOS != "windows" {
		// The helper runs under sudo in the job; here the file is the test
		// user's already, so the sudo user is the test user.
		base = append(base, "SUDO_UID="+strconv.Itoa(os.Getuid()))
	}
	if code, out := run(
		t,
		"hermetic-assert-bundle.ps1",
		append(base, "FAKE_DIAGNOSTIC=all clean")...); code != 0 {
		t.Fatalf("a clean bundle failed: exit %d\n%s", code, out)
	}
	// Run the way Invoke-Elevated.ps1 runs every helper - in its own
	// `pwsh -File` process: the deliberately failing agent call the script
	// ends on must not leak its exit code into the step.
	cmd := exec.Command(
		pwshPath(t), "-NoProfile", "-File", scriptPath(t, "hermetic-assert-bundle.ps1"),
	)
	cmd.Env = append(os.Environ(), append(base, "FAKE_DIAGNOSTIC=all clean")...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf(
			"run as Invoke-Elevated runs it, a clean bundle exited %v\n%s",
			err,
			out,
		)
	}
	for _, leak := range []string{"key SAK-SECRET-VALUE here", "proxy PROXY-PASS here"} {
		code, out := run(t, "hermetic-assert-bundle.ps1", append(base, "FAKE_DIAGNOSTIC="+leak)...)
		if code == 0 || !strings.Contains(out, "contains a secret") {
			t.Errorf("a leak (%s) passed: exit %d\n%s", leak, code, out)
		}
	}

	// The service manager's account (sc-132999): service.txt must name the
	// service without an error and the Service Status section must report
	// it running, in every mode.
	const noAccount = "does not carry the service manager's account"
	const notRunning = "does not report the service running"
	for _, tc := range []struct{ env, want string }{
		{"FAKE_SERVICE_TEXT=service svc-org-1 is not registered: no such service\n", noAccount},
		{"FAKE_SERVICE_TEXT=$ stub print system/svc-org-1\n(error: SCM wedged)\n", noAccount},
		{"FAKE_SERVICE_TEXT=\n", noAccount},
		{"FAKE_STATUS=[FAIL] org-1 - STOPPED: inactive (dead) (svc-org-1)", notRunning},
		{"FAKE_STATUS=[FAIL] Service not found (svc-org-1): no such service", notRunning},
	} {
		code, out := run(
			t, "hermetic-assert-bundle.ps1", append(base, "FAKE_DIAGNOSTIC=all clean", tc.env)...,
		)
		if code == 0 || !strings.Contains(out, tc.want) {
			t.Errorf("%s passed or failed for another reason: exit %d\n%s", tc.env, code, out)
		}
	}
	if code, out := run(
		t, "hermetic-assert-bundle.ps1", append(base, "FAKE_DIAGNOSTIC=all clean")...,
	); code != 0 || !strings.Contains(out, "both come from the service manager: running") {
		t.Errorf("the service manager's account was not reported: exit %d\n%s", code, out)
	}

	// EXPECT_WITHHELD (sc-133003): the running command's line must appear
	// nowhere and health.json must carry the marker in its place.
	withheld := append(base, "EXPECT_WITHHELD=progress: past the ceiling")
	if code, out := run(
		t, "hermetic-assert-bundle.ps1", append(withheld, "FAKE_DIAGNOSTIC=all clean")...,
	); code != 0 || !strings.Contains(out, "carry the marker") {
		t.Errorf("a withholding bundle failed: exit %d\n%s", code, out)
	}
	if code, out := run(
		t, "hermetic-assert-bundle.ps1",
		append(withheld, "FAKE_DIAGNOSTIC=last line progress: past the ceiling")...,
	); code == 0 || !strings.Contains(out, "carries the running command's output line") {
		t.Errorf("a bundle carrying the line passed: exit %d\n%s", code, out)
	}
	if code, out := run(
		t, "hermetic-assert-bundle.ps1",
		append(withheld, "FAKE_DIAGNOSTIC=all clean", "FAKE_HEALTH_LINE=")...,
	); code == 0 || !strings.Contains(out, "does not withhold") {
		t.Errorf("a health.json without the marker passed: exit %d\n%s", code, out)
	}

	// CORRUPT_CONFIG_FIELD (sc-133003): the installed config is corrupted
	// for the run, diagnostic.txt must open with the Configuration section
	// naming the field, and the file is restored byte for byte either way.
	corrupt := append(base, "CORRUPT_CONFIG_FIELD=worker_count", "FAKE_DIAGNOSTIC=all clean")
	if code, out := run(t, "hermetic-assert-bundle.ps1", corrupt...); code != 0 ||
		!strings.Contains(out, "opens with the Configuration section naming worker_count") {
		t.Errorf("a bundle of a corrupted config failed: exit %d\n%s", code, out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(got) != config {
		t.Errorf("the config was not restored after a passing run: %s", got)
	}
	if code, out := run(
		t, "hermetic-assert-bundle.ps1", append(corrupt, "FAKE_NO_CONFIG_SECTION=1")...,
	); code == 0 || !strings.Contains(out, "does not open with the Configuration section") {
		t.Errorf(
			"a diagnostic.txt without the Configuration section passed: exit %d\n%s", code, out,
		)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(got) != config {
		t.Errorf("the config was not restored after a failing run: %s", got)
	}

	// EXPECT_ROTATED_LOGS (sc-132996): the compressed copies must be carried
	// as plain text named without .gz.
	rotated := append(base, "EXPECT_ROTATED_LOGS=2", "FAKE_DIAGNOSTIC=all clean")
	if code, out := run(
		t, "hermetic-assert-bundle.ps1",
		append(rotated, "FAKE_ROTATED=rewst_agent.log.1,rewst_agent.log.2")...,
	); code != 0 || !strings.Contains(out, "2 compressed log cop(ies) as plain text") {
		t.Errorf("a bundle with two plain copies failed: exit %d\n%s", code, out)
	}
	for _, tc := range []struct{ fake, want string }{
		{"FAKE_ROTATED=rewst_agent.log.1", "expected at least 2"},
		{"FAKE_ROTATED=rewst_agent.log.1,rewst_agent.log.2!gzip", "is still gzip"},
		{"FAKE_ROTATED=rewst_agent.log.1,rewst_agent.log.2,rewst_agent.log.3.gz", "names compressed log entries"},
	} {
		code, out := run(t, "hermetic-assert-bundle.ps1", append(rotated, tc.fake)...)
		if code == 0 || !strings.Contains(out, tc.want) {
			t.Errorf("%s passed or failed for another reason: exit %d\n%s", tc.fake, code, out)
		}
	}
}

// fakeAgentWrapper wraps a PowerShell fake of the agent in a native
// executable - a .cmd file on Windows, a shell script elsewhere - so a helper
// can launch it as a process the way it launches the real binary. The
// arguments reach the script whole in FAKE_ARGS: `pwsh -File` would bind
// `--org-id` as a parameter name.
func fakeAgentWrapper(t *testing.T, script string) string {
	t.Helper()
	pwsh := pwshPath(t)
	dir := filepath.Dir(script)
	if runtime.GOOS == "windows" {
		wrapper := filepath.Join(dir, "fake-agent.cmd")
		body := "@set FAKE_ARGS=%*\r\n@\"" + pwsh + "\" -NoProfile -File \"" + script + "\"\r\n"
		if err := os.WriteFile(wrapper, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return wrapper
	}
	wrapper := filepath.Join(dir, "fake-agent")
	body := "#!/bin/sh\nFAKE_ARGS=\"$*\" exec '" + pwsh + "' -NoProfile -File '" + script + "'\n"
	if err := os.WriteFile(wrapper, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

// The sc-132990 helpers: hermetic-send-cancel owes the device a raw cancel
// payload, hermetic-assert-postback-body reads fields of one recorded result.
func TestSendCancel_EnqueuesTheRawCancelPayload(t *testing.T) {
	s := newControlStub(t, nil)
	code, out := run(t, "hermetic-send-cancel.ps1",
		"ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-9", "TARGET=cancel-1", "POST_ID=cancel-request-1")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	s.mu.Lock()
	enqueued := append([]map[string]any(nil), s.enqueued...)
	s.mu.Unlock()
	if len(enqueued) != 1 || enqueued[0]["device_id"] != "dev-9" {
		t.Fatalf("enqueued %v", enqueued)
	}
	payload, _ := enqueued[0]["payload"].(map[string]any)
	if payload["cancel"] != "cancel-1" || payload["post_id"] != "cancel-request-1" {
		t.Errorf("payload %v, want the cancel and its own post_id", enqueued[0]["payload"])
	}
	if _, ok := enqueued[0]["commands"]; ok {
		t.Error("a cancel request carried commands")
	}

	code, _ = run(t, "hermetic-send-cancel.ps1", "ENGINE_URL="+s.srv.URL, "DEVICE_ID=dev-9")
	if code == 0 {
		t.Error("a cancel without TARGET and POST_ID passed")
	}
}

func TestAssertPostbackBody_ChecksEachNamedField(t *testing.T) {
	s := newControlStub(t, []postback{
		{PostID: "other", Body: json.RawMessage(`{"cancelled":false}`)},
		{PostID: "cancel-1", Body: json.RawMessage(
			`{"error":"command cancelled","output":"xx","cancelled":true,"truncated":true}`)},
	})
	code, out := run(t, "hermetic-assert-postback-body.ps1",
		"ENGINE_URL="+s.srv.URL, "POST_ID=cancel-1",
		"FIELDS=cancelled=True\ntruncated=True\nerror=command cancelled", "TIMEOUT_SECONDS=5")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-postback-body.ps1",
		"ENGINE_URL="+s.srv.URL, "POST_ID=cancel-1",
		"FIELDS=cancelled=True\ncancel_outcome=running", "TIMEOUT_SECONDS=5")
	if code == 0 || !strings.Contains(out, "cancel_outcome is '', expected 'running'") {
		t.Errorf("a missing field passed (exit %d):\n%s", code, out)
	}
	code, out = run(t, "hermetic-assert-postback-body.ps1",
		"ENGINE_URL="+s.srv.URL, "POST_ID=never", "FIELDS=cancelled=True", "TIMEOUT_SECONDS=3")
	if code == 0 || !strings.Contains(out, "no postback arrived for never") {
		t.Errorf("a post_id with no postback passed (exit %d):\n%s", code, out)
	}
}
