//go:build e2e && windows

package e2e

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

const eventLogKey = `SYSTEM\CurrentControlSet\Services\EventLog`

// removeEventSource deletes the source's registry key, so the agent's next
// start registers it for the first time, as on a fresh endpoint. A key that is
// not there is not an error.
func removeEventSource(t *testing.T, source string) {
	t.Helper()
	if err := eventlog.Remove(source); err != nil &&
		!errors.Is(err, registry.ErrNotExist) {
		t.Fatalf("removing the event source %s: %v", source, err)
	}
}

// countEvents counts the Application log entries from source since the given
// time whose message contains needle.
func countEvents(source string, since time.Time, needle string) (int, error) {
	query := fmt.Sprintf(
		"*[System[Provider[@Name='%s'] and TimeCreated[@SystemTime>='%s']]]",
		source, since.UTC().Format("2006-01-02T15:04:05.000Z"),
	)
	script := fmt.Sprintf(
		"$e = Get-WinEvent -LogName Application -FilterXPath \"%s\" -ErrorAction SilentlyContinue; "+
			"@($e | Where-Object { $_.Message -like '*%s*' }).Count",
		query,
		needle,
	)
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).
		CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("querying the Application log: %w: %s", err, out)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("reading the event count %q: %w", out, err)
	}
	return n, nil
}

// eventLogState is what sc-139470 asked to record when RegisterEventSource is
// denied: the EventLog service's state, which logs hold a key for the source,
// that key's values and permissions, and the Application log's access.
func eventLogState(source string) string {
	var b strings.Builder

	if m, err := mgr.Connect(); err != nil {
		fmt.Fprintf(&b, "service manager: %v\n", err)
	} else {
		if s, err := m.OpenService("EventLog"); err != nil {
			fmt.Fprintf(&b, "EventLog service: %v\n", err)
		} else {
			if st, err := s.Query(); err != nil {
				fmt.Fprintf(&b, "EventLog service: %v\n", err)
			} else {
				fmt.Fprintf(&b, "EventLog service: state=%d pid=%d\n", st.State, st.ProcessId)
			}
			_ = s.Close()
		}
		_ = m.Disconnect()
	}

	logs, err := registry.OpenKey(registry.LOCAL_MACHINE, eventLogKey, registry.READ)
	if err != nil {
		fmt.Fprintf(&b, "event logs: %v\n", err)
		return b.String()
	}
	names, _ := logs.ReadSubKeyNames(-1)
	_ = logs.Close()
	for _, log := range names {
		path := eventLogKey + `\` + log + `\` + source
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.READ)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "source key under %s:", log)
		values, _ := k.ReadValueNames(-1)
		for _, v := range values {
			if s, _, err := k.GetStringValue(v); err == nil {
				fmt.Fprintf(&b, " %s=%q", v, s)
			} else if n, _, err := k.GetIntegerValue(v); err == nil {
				fmt.Fprintf(&b, " %s=%d", v, n)
			}
		}
		_ = k.Close()
		sd, err := windows.GetNamedSecurityInfo(
			`MACHINE\`+path,
			windows.SE_REGISTRY_KEY,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
		)
		if err != nil {
			fmt.Fprintf(&b, " security: %v\n", err)
		} else {
			fmt.Fprintf(&b, " security=%s\n", sd.String())
		}
	}

	out, err := exec.Command("wevtutil", "gl", "Application").CombinedOutput()
	if err != nil {
		fmt.Fprintf(&b, "wevtutil gl Application: %v\n", err)
	} else {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "channelAccess") {
				fmt.Fprintf(&b, "Application %s\n", strings.TrimSpace(line))
			}
		}
	}

	return b.String()
}
