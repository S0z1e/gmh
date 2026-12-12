//go:build darwin

package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func sbplQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// seatbeltProfile confines file writes exclusively to canonicalRoot,
// canonicalTmp, and standard character devices (/dev/null, /dev/tty, etc.).
// Reads of system binaries, libraries, and toolchains remain permitted so
// standard developer tools work inside the workspace without container setup.
func seatbeltProfile(canonicalRoot, canonicalTmp string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	b.WriteString("(deny file-write*)\n")
	b.WriteString("(allow file-write*\n")
	b.WriteString("  (subpath " + sbplQuote(canonicalRoot) + ")\n")
	if canonicalTmp != "" {
		b.WriteString("  (subpath " + sbplQuote(canonicalTmp) + ")\n")
	}
	b.WriteString("  (literal \"/dev/null\")\n")
	b.WriteString("  (literal \"/dev/zero\")\n")
	b.WriteString("  (literal \"/dev/tty\")\n")
	b.WriteString("  (literal \"/dev/dtracehelper\")\n")
	b.WriteString("  (literal \"/dev/stdout\")\n")
	b.WriteString("  (literal \"/dev/stderr\")\n")
	b.WriteString("  (subpath \"/dev/fd\")\n")
	b.WriteString(")\n")
	return b.String()
}

func probePlatformSandbox() (string, error) {
	bin, err := exec.LookPath("sandbox-exec")
	if err != nil {
		return "", fmt.Errorf("--sandbox on macOS needs sandbox-exec on PATH: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-p", "(version 1)(allow default)(deny file-write*)", "/usr/bin/true")
	cmd.Env = bashEnvironment(nil)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("sandbox-exec probe failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return bin, nil
}

func buildPlatformSandboxCommand(ctx context.Context, root, dir, sandboxBin string, bashArgs []string) (*exec.Cmd, []string, func(), error) {
	// If the caller explicitly configured a custom bwrap binary (e.g. unit tests),
	// honour bwrap invocation semantics.
	if sandboxBin != "" && filepath.Base(sandboxBin) != "sandbox-exec" {
		args := append(sandboxArgs(root, dir), "--")
		args = append(args, bashArgs...)
		return exec.CommandContext(ctx, sandboxBin, args...), nil, nil, nil
	}
	if sandboxBin == "" {
		sandboxBin = "sandbox-exec"
	}
	canonRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		canonRoot = filepath.Clean(root)
	}
	tmpDir, err := os.MkdirTemp("", "gmh-sb-*")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create sandbox temp dir: %w", err)
	}
	canonTmp, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		canonTmp = tmpDir
	}
	profile := seatbeltProfile(canonRoot, canonTmp)
	args := make([]string, 0, 2+len(bashArgs))
	args = append(args, "-p", profile)
	args = append(args, bashArgs...)
	cmd := exec.CommandContext(ctx, sandboxBin, args...)
	cmd.Dir = dir
	extraEnv := []string{
		"HOME=" + canonRoot,
		"TMPDIR=" + canonTmp,
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	return cmd, extraEnv, cleanup, nil
}
