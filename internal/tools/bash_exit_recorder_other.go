//go:build !linux

package tools

import (
	"os"
	"os/exec"
)

func prepareBashExitRecorder(*exec.Cmd, *Job) *bashExitRecorder { return nil }

func readBashExitCode(string, PersistedJob) (int, bool) { return -1, false }

func bashOutputPipeTargets(*os.File) []string { return nil }
