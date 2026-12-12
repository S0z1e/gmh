//go:build !darwin

package tools

import (
	"context"
	"fmt"
	"os/exec"
)

func probePlatformSandbox() (string, error) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return "", fmt.Errorf("--sandbox needs bwrap installed (bubblewrap), not found on PATH: %w", err)
	}
	if err := ProbeSandbox(bwrap); err != nil {
		return "", err
	}
	return bwrap, nil
}

func buildPlatformSandboxCommand(ctx context.Context, root, dir, sandboxBin string, bashArgs []string) (*exec.Cmd, []string, func(), error) {
	if sandboxBin == "" {
		sandboxBin = "bwrap"
	}
	args := append(sandboxArgs(root, dir), "--")
	args = append(args, bashArgs...)
	return exec.CommandContext(ctx, sandboxBin, args...), nil, nil, nil
}
