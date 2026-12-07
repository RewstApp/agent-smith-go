//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func detachedCommand(path string, args []string, stdout, stderr *os.File) *exec.Cmd {
	//nolint:gosec // G204: path is the auto-update helper, the downloaded installer verified against the release's SHA-256 digest; no shell is involved
	cmd := exec.Command(path, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
	return cmd
}
