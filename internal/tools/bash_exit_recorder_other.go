//go:build !linux

package tools

import (
	"os"
	"os/exec"
)

func prepareBashExitRecorder(*exec.Cmd, *Job) *os.File { return nil }

func readBashExitCode(string, PersistedJob) (int, bool) { return -1, false }
