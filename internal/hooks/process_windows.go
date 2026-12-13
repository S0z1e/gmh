//go:build windows

package hooks

import (
	"os/exec"
	"time"
)

func configureHookCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = 200 * time.Millisecond
}
