//go:build !windows

package tools

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureProcess(cmd *exec.Cmd) {
	// Start each background bash command in its own Unix session (SID = PGID = PID)
	// so surviving descendants cannot collide with unrelated jobs sharing a login session.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func configureSharedSessionProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if errors.Is(err, syscall.EPERM) {
		// On Darwin, kill(-pgid, SIGKILL) returns EPERM when the session
		// leader has already exited into a zombie waiting for Wait().
		if kerr := cmd.Process.Kill(); kerr == nil || errors.Is(kerr, os.ErrProcessDone) || errors.Is(kerr, syscall.ESRCH) {
			return os.ErrProcessDone
		}
	}
	return err
}
