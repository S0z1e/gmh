package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"nook/internal/approvalmode"
	"nook/internal/llm"
	"nook/internal/session"
	"nook/internal/tools"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "hello.txt")
	run("commit", "-m", "initial commit")
	return dir
}

func TestWritableSubtaskGitWorktreeIsolation(t *testing.T) {
	repo := initTestGitRepo(t)
	c := &Config{Exec: &tools.Executor{Root: repo}, Tools: ToolDefs(), Mode: approvalmode.Auto}
	openSubtaskTestSession(t, c)

	var receipt string
	srv, _ := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		switch i {
		case 0:
			// Parent invokes writable delegate.
			return 200, toolCallSSE("del-1", tools.DelegateTool, `{"task":"update hello.txt and add new.txt","context":"","writable":true}`)
		case 1:
			// Child runs inside isolated git worktree: verify write/edit/bash are offered and delegate is not.
			if !strings.Contains(req.body, `"name":"edit"`) || !strings.Contains(req.body, `"name":"write"`) || strings.Contains(req.body, `"name":"delegate"`) {
				t.Errorf("unexpected writable child tool set: %s", req.body)
			}
			return 200, toolCallSSE("child-edit", "edit", `{"path":"hello.txt","oldText":"hello world","newText":"hello worktree"}`)
		case 2:
			return 200, toolCallSSE("child-write", "write", `{"path":"new.txt","content":"created inside worktree\n"}`)
		case 3:
			return 200, textSSE("Updated hello.txt and created new.txt in the isolated worktree.")
		case 4:
			// Parent receives the tool result containing the worktree summary.
			receipt = req.body
			return 200, textSSE("Delegation completed.")
		default:
			t.Fatalf("unexpected request %d", i)
			return 500, ""
		}
	})
	defer srv.Close()
	c.Client = &llm.Client{API: "chat", APIKey: "k", Provider: "p", Model: "m", BaseURL: srv.URL, MaxTokens: 128}

	ans, _, err := c.Run(context.Background(), []llm.Message{{Role: "user", Content: "delegate a change"}})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if ans != "Delegation completed." {
		t.Fatalf("unexpected answer: %q", ans)
	}

	// Verify parent working tree is completely untouched!
	got, err := os.ReadFile(filepath.Join(repo, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world\n" {
		t.Fatalf("parent hello.txt was modified: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("parent workspace should not have new.txt, err=%v", err)
	}

	// Verify receipt contains worktree summary, changed files, and diff.
	for _, want := range []string{"[Worktree Summary]", "cleaned up after run", "hello.txt", "new.txt", "hello worktree"} {
		if !strings.Contains(receipt, want) {
			t.Errorf("parent receipt missing %q; receipt=%s", want, receipt)
		}
	}

	// Verify git worktree list only has the main repo (temp worktree was cleaned up).
	wtList, err := runGit(context.Background(), repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(wtList, "worktree ") != 1 {
		t.Fatalf("expected temporary worktree to be removed, got:\n%s", wtList)
	}
}

func TestWritableSubtaskKeepWorktree(t *testing.T) {
	repo := initTestGitRepo(t)
	c := &Config{Exec: &tools.Executor{Root: repo}, Tools: ToolDefs(), Mode: approvalmode.Auto}
	openSubtaskTestSession(t, c)

	var keptLine string
	srv, _ := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		switch i {
		case 0:
			return 200, toolCallSSE("del-keep", tools.DelegateTool, `{"task":"create kept.txt","context":"","writable":true,"keep_worktree":true}`)
		case 1:
			return 200, toolCallSSE("child-write", "write", `{"path":"kept.txt","content":"preserved\n"}`)
		case 2:
			return 200, textSSE("Done creating kept.txt.")
		case 3:
			// Extract kept worktree path from decoded messages in the parent request.
			sub := decodeSubtaskRequest(t, req.body)
			for _, m := range sub.Messages {
				if m.Role == "tool" {
					var res session.SubtaskResult
					if err := json.Unmarshal([]byte(m.Content), &res); err == nil {
						for _, line := range strings.Split(res.Result, "\n") {
							if strings.HasPrefix(line, "Worktree (kept): ") {
								keptLine = strings.TrimPrefix(line, "Worktree (kept): ")
							}
						}
					}
				}
			}
			return 200, textSSE("Kept worktree.")
		default:
			t.Fatalf("unexpected request %d", i)
			return 500, ""
		}
	})
	defer srv.Close()
	c.Client = &llm.Client{API: "chat", APIKey: "k", Provider: "p", Model: "m", BaseURL: srv.URL, MaxTokens: 128}

	if _, _, err := c.Run(context.Background(), []llm.Message{{Role: "user", Content: "keep worktree"}}); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if keptLine == "" {
		t.Fatal("expected kept worktree path in receipt")
	}
	t.Cleanup(func() {
		_, _ = runGit(context.Background(), repo, "worktree", "remove", "--force", keptLine)
		_ = os.RemoveAll(filepath.Dir(keptLine))
	})

	data, err := os.ReadFile(filepath.Join(keptLine, "kept.txt"))
	if err != nil {
		t.Fatalf("expected kept.txt in preserved worktree %q: %v", keptLine, err)
	}
	if string(data) != "preserved\n" {
		t.Fatalf("unexpected kept.txt content: %q", string(data))
	}
	if _, err := os.Stat(filepath.Join(repo, "kept.txt")); !os.IsNotExist(err) {
		t.Fatalf("parent workspace must remain clean")
	}
}

func TestWritableDelegateApprovalAndPlanMode(t *testing.T) {
	c := &Config{Exec: &tools.Executor{Root: t.TempDir()}, Tools: ToolDefs(), Mode: approvalmode.Suggest}

	if c.ApprovalRequired(approvalmode.Suggest, ApprovalRequest{
		ToolName:  tools.DelegateTool,
		Arguments: `{"task":"read only","context":""}`,
	}) {
		t.Fatal("read-only delegate should not require approval in suggest mode")
	}
	if !c.ApprovalRequired(approvalmode.Suggest, ApprovalRequest{
		ToolName:  tools.DelegateTool,
		Arguments: `{"task":"code change","context":"","writable":true}`,
	}) {
		t.Fatal("writable delegate must require approval in suggest mode")
	}
	if c.ApprovalRequired(approvalmode.Auto, ApprovalRequest{
		ToolName:  tools.DelegateTool,
		Arguments: `{"task":"code change","context":"","writable":true}`,
	}) {
		t.Fatal("writable delegate should not require approval in auto mode")
	}

	// In plan mode with immutable Tools on the wire, writable delegation must still be rejected.
	c.ToolMode = ToolModePlan
	openSubtaskTestSession(t, c)
	_, _, _, err := c.delegate(context.Background(), llm.ToolInvocation{
		ID:        "inv-plan-mode",
		ToolName:  tools.DelegateTool,
		Arguments: `{"task":"edit","context":"","writable":true}`,
	}, approvalIntent{}, &llm.Usage{})
	if err == nil || !strings.Contains(err.Error(), "read-only mode") {
		t.Fatalf("expected read-only mode rejection with ToolModePlan, got: %v", err)
	}

	// Also when a caller explicitly filters Tools to read-only.
	c.ToolMode = ToolModeDefault
	c.Tools = ToolsForMode(ToolModePlan, ToolDefs())
	_, _, _, err = c.delegate(context.Background(), llm.ToolInvocation{
		ID:        "inv-plan",
		ToolName:  tools.DelegateTool,
		Arguments: `{"task":"edit","context":"","writable":true}`,
	}, approvalIntent{}, &llm.Usage{})
	if err == nil || !strings.Contains(err.Error(), "read-only mode") {
		t.Fatalf("expected read-only mode rejection in plan mode, got: %v", err)
	}
}
