//go:build !linux

package tools

import (
	"os"
	"os/exec"
)

func prepareBashExitRecorder(*exec.Cmd, *Job) (*bashExitRecorder, error) { return nil, nil }

func readBashExitCode(string, PersistedJob) (int, bool, error) { return -1, false, nil }

func bashOutputPipeTargets(*os.File) []string { return nil }
