//go:build e2e && !windows

package e2e

import (
	"errors"
	"testing"
	"time"
)

// The Application event log exists only on Windows. TestEventLogForwarding
// skips before reaching these; they report an error rather than stopping the
// test so the shared test body is not dead code to the analysers here.

func removeEventSource(t *testing.T, _ string) {
	t.Helper()
	t.Error("the event log exists only on Windows")
}

func countEvents(string, time.Time, string) (int, error) {
	return 0, errors.New("the event log exists only on Windows")
}

func eventLogState(string) string { return "" }
