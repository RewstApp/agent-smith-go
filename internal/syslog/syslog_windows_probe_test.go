//go:build windows

package syslog

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// TEMPORARY probe for sc-139470, removed before review: does
// RegisterEventSource fail right after the source's key is created, the way
// the live-lifecycle smoke saw? It always fails so `go test ./...` prints the
// numbers on the windows-latest runner.
func TestProbe_RegisterRightAfterInstall(t *testing.T) {
	const iterations = 200
	var report []string
	denied := 0
	var waits []time.Duration
	for i := range iterations {
		name := fmt.Sprintf("AgentSmithProbe_%d_%d", os.Getpid(), i)
		if err := eventlog.InstallAsEventCreate(name, eventlog.Info|eventlog.Error|eventlog.Warning); err != nil {
			t.Fatalf("install %s: %v (not elevated?)", name, err)
		}
		installedAt := time.Now()
		l, err := eventlog.Open(name)
		if err != nil {
			denied++
			first := err
			state := probeState(name)
			var opened time.Duration
			for time.Since(installedAt) < 30*time.Second {
				time.Sleep(10 * time.Millisecond)
				l, err = eventlog.Open(name)
				if err == nil {
					opened = time.Since(installedAt)
					break
				}
			}
			waits = append(waits, opened)
			if len(report) < 10 {
				report = append(report, fmt.Sprintf(
					"#%d: %v (errno=%d) %s; opened after %s, last err %v",
					i, first, errnoOf(first), state, opened, err,
				))
			}
		}
		if l != nil {
			if err := l.Info(100, "probe"); err != nil {
				report = append(report, fmt.Sprintf("#%d: report after open failed: %v", i, err))
			}
			_ = l.Close()
		}
		if err := eventlog.Remove(name); err != nil {
			report = append(report, fmt.Sprintf("#%d: remove: %v", i, err))
		}
	}

	// Control: a key that has existed for a while.
	controlDenied := 0
	for i := range 20 {
		name := fmt.Sprintf("AgentSmithProbeCtl_%d_%d", os.Getpid(), i)
		if err := eventlog.InstallAsEventCreate(name, eventlog.Info|eventlog.Error|eventlog.Warning); err != nil {
			t.Fatalf("install %s: %v", name, err)
		}
		time.Sleep(2 * time.Second)
		l, err := eventlog.Open(name)
		if err != nil {
			controlDenied++
			report = append(report, fmt.Sprintf("control #%d: %v", i, err))
		} else {
			_ = l.Close()
		}
		_ = eventlog.Remove(name)
	}

	t.Errorf(
		"PROBE: fresh key opened at once: %d/%d denied; waits until open: %v\ncontrol (key 2 s old): %d/20 denied\n%s",
		denied, iterations, waits, controlDenied, strings.Join(report, "\n"),
	)
}

func errnoOf(err error) uintptr {
	var errno windows.Errno
	if errors.As(err, &errno) {
		return uintptr(errno)
	}
	return 0
}

func probeState(name string) string {
	var b strings.Builder
	k, err := registry.OpenKey(
		registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\EventLog\Application\`+name,
		registry.READ,
	)
	if err != nil {
		fmt.Fprintf(&b, "key: %v", err)
	} else {
		names, _ := k.ReadValueNames(-1)
		fmt.Fprintf(&b, "key values: %v", names)
		_ = k.Close()
	}
	m, err := mgr.Connect()
	if err != nil {
		fmt.Fprintf(&b, "; scm: %v", err)
		return b.String()
	}
	defer m.Disconnect()
	s, err := m.OpenService("EventLog")
	if err != nil {
		fmt.Fprintf(&b, "; eventlog service: %v", err)
		return b.String()
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		fmt.Fprintf(&b, "; eventlog query: %v", err)
		return b.String()
	}
	fmt.Fprintf(&b, "; eventlog state=%d pid=%d", st.State, st.ProcessId)
	return b.String()
}
