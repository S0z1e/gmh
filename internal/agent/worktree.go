package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"minimalharness/internal/textutil"
)

const (
	worktreeGitTimeout    = 30 * time.Second
	worktreeMaxDiffBytes  = 2048
	worktreeMaxFilesBytes = 1024
)

type worktreeHandle struct {
	repoRoot string
	tmpBase  string
	dir      string
	keep     bool
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, worktreeGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", append([]string{"-C", dir}, args...)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return out.String(), nil
}

// createWorktree creates an isolated detached git worktree at HEAD so a
// writable subagent can edit files and run commands without touching the
// parent workspace working tree.
func createWorktree(ctx context.Context, workspaceRoot string, keep bool) (*worktreeHandle, error) {
	topOut, err := runGit(ctx, workspaceRoot, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("writable delegation requires a git repository: %w", err)
	}
	repoRoot := strings.TrimSpace(topOut)
	if repoRoot == "" {
		return nil, errors.New("writable delegation requires a git repository")
	}
	if _, err := runGit(ctx, repoRoot, "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, fmt.Errorf("writable delegation requires at least one commit (HEAD): %w", err)
	}
	tmpBase, err := os.MkdirTemp("", "gmh-worktree-*")
	if err != nil {
		return nil, fmt.Errorf("create worktree temp dir: %w", err)
	}
	wtDir := filepath.Join(tmpBase, "wt")
	if _, err := runGit(ctx, repoRoot, "worktree", "add", "--detach", wtDir, "HEAD"); err != nil {
		_ = os.RemoveAll(tmpBase)
		return nil, fmt.Errorf("create git worktree: %w", err)
	}
	canonical := wtDir
	if resolved, err := filepath.EvalSymlinks(wtDir); err == nil {
		canonical = resolved
	}
	return &worktreeHandle{
		repoRoot: repoRoot,
		tmpBase:  tmpBase,
		dir:      canonical,
		keep:     keep,
	}, nil
}

func (w *worktreeHandle) summary(ctx context.Context) string {
	if w == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Worktree Summary]\n")
	if w.keep {
		b.WriteString("Worktree (kept): ")
		b.WriteString(w.dir)
		b.WriteByte('\n')
	} else {
		b.WriteString("Worktree: cleaned up after run\n")
	}

	status, statusErr := runGit(ctx, w.dir, "status", "--short")
	status = strings.TrimSpace(status)
	if statusErr != nil {
		fmt.Fprintf(&b, "Status error: %v\n", statusErr)
		return strings.TrimSpace(b.String())
	}
	if status == "" {
		b.WriteString("Changed files: (none)")
		return strings.TrimSpace(b.String())
	}
	b.WriteString("Changed files:\n")
	if len(status) > worktreeMaxFilesBytes {
		b.WriteString(textutil.Prefix(status, worktreeMaxFilesBytes))
		b.WriteString("\n... (truncated)")
	} else {
		b.WriteString(status)
	}

	diff, diffErr := runGit(ctx, w.dir, "diff", "--no-color")
	diff = strings.TrimSpace(diff)
	if diffErr == nil && diff != "" {
		b.WriteString("\nDiff:\n")
		if len(diff) > worktreeMaxDiffBytes {
			b.WriteString(textutil.Prefix(diff, worktreeMaxDiffBytes))
			b.WriteString("\n... (diff truncated)")
		} else {
			b.WriteString(diff)
		}
	}
	return strings.TrimSpace(b.String())
}

func (w *worktreeHandle) cleanup() {
	if w == nil || w.keep {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = runGit(ctx, w.repoRoot, "worktree", "remove", "--force", w.dir)
	_ = os.RemoveAll(w.tmpBase)
	_, _ = runGit(ctx, w.repoRoot, "worktree", "prune")
}

func mergeWorktreeSummary(answer, wtSummary string, maxBytes int) (string, bool) {
	if wtSummary == "" {
		return textutil.Prefix(answer, maxBytes), len(answer) > maxBytes
	}
	if answer == "" {
		return textutil.Prefix(wtSummary, maxBytes), len(wtSummary) > maxBytes
	}
	const sep = "\n\n"
	if len(answer)+len(sep)+len(wtSummary) <= maxBytes {
		return answer + sep + wtSummary, false
	}
	wtBudget := min(len(wtSummary), maxBytes/2)
	ansBudget := maxBytes - len(sep) - wtBudget
	ans := textutil.Prefix(answer, ansBudget)
	wt := textutil.Prefix(wtSummary, maxBytes-len(sep)-len(ans))
	return ans + sep + wt, true
}
