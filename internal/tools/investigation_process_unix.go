//go:build !windows

package tools

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// StartInvestigation assigns the worker a private process tree. The caller
// must invoke the returned stop function before Wait releases its PID.
func StartInvestigation(cmd *exec.Cmd) (func() error, error) {
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() error {
		err := stopBashProcessGroup(cmd)
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}, nil
}

func ExitOrphanedInvestigation() {
	if syscall.Getpgrp() == os.Getpid() {
		_ = syscall.Kill(-os.Getpid(), syscall.SIGKILL)
	}
	os.Exit(1)
}
