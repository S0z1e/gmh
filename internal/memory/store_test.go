package memory_test

import (
	"context"
	"strings"
	"testing"

	"minimalharness/internal/memory"
	"minimalharness/internal/tools"
)

func TestMemoryStorePersistenceScopingSearchAndPromptIndex(t *testing.T) {
	base := t.TempDir()
	wsA := t.TempDir()
	wsB := t.TempDir()

	storeA := memory.OpenAt(base, wsA)
	if idx := storeA.PromptIndex(4096); idx != "" {
		t.Fatalf("empty store should produce empty prompt index, got %q", idx)
	}

	if _, err := storeA.Save(memory.ScopeProject, "build-cmd", "Always run go test -race ./...", []string{"go", "testing"}); err != nil {
		t.Fatal(err)
	}
	if _, err := storeA.Save(memory.ScopeGlobal, "user-style", "Prefer concise Chinese responses with file links.", []string{"style"}); err != nil {
		t.Fatal(err)
	}

	// Reopen from disk to verify persistence across sessions.
	reopenedA := memory.OpenAt(base, wsA)
	e, ok, err := reopenedA.Get("", "build-cmd")
	if err != nil || !ok || e.Scope != memory.ScopeProject || !strings.Contains(e.Content, "go test -race") {
		t.Fatalf("reopened project memory = %+v, ok=%v, err=%v", e, ok, err)
	}
	eg, ok, err := reopenedA.Get("", "user-style")
	if err != nil || !ok || eg.Scope != memory.ScopeGlobal {
		t.Fatalf("reopened global memory = %+v, ok=%v, err=%v", eg, ok, err)
	}

	// Workspace B should see global memory, NOT workspace A's project memory.
	storeB := memory.OpenAt(base, wsB)
	if _, ok, err := storeB.Get("", "build-cmd"); err != nil || ok {
		t.Fatalf("workspace B should not see workspace A project memory (ok=%v, err=%v)", ok, err)
	}
	if _, ok, err := storeB.Get("", "user-style"); err != nil || !ok {
		t.Fatalf("workspace B should see global memory (ok=%v, err=%v)", ok, err)
	}

	// Search by tag and content tokens.
	found, err := reopenedA.Search("", "testing race")
	if err != nil || len(found) != 1 || found[0].Key != "build-cmd" {
		t.Fatalf("search results = %+v, err=%v", found, err)
	}

	// PromptIndex includes both and stays within maxBytes.
	idx := reopenedA.PromptIndex(4096)
	if !strings.Contains(idx, "<persistent_memory>") || !strings.Contains(idx, "build-cmd") || !strings.Contains(idx, "user-style") {
		t.Fatalf("unexpected prompt index:\n%s", idx)
	}
	// Tiny cap truncates gracefully.
	for i := 0; i < 30; i++ {
		_, _ = reopenedA.Save(memory.ScopeProject, "note-"+string(rune('a'+i%26))+"-"+strings.Repeat("x", i%5+1), strings.Repeat("detail ", 20), nil)
	}
	smallIdx := reopenedA.PromptIndex(512)
	if len(smallIdx) > 512 || !strings.Contains(smallIdx, "more memories") {
		t.Fatalf("PromptIndex did not bound cleanly: len=%d\n%s", len(smallIdx), smallIdx)
	}

	// Delete removes entry.
	deleted, err := reopenedA.Delete(memory.ScopeProject, "build-cmd")
	if err != nil || !deleted {
		t.Fatalf("delete = %v, err=%v", deleted, err)
	}
	if _, ok, err := reopenedA.Get(memory.ScopeProject, "build-cmd"); err != nil || ok {
		t.Fatalf("deleted memory still present")
	}
}

func TestMemoryToolDispatch(t *testing.T) {
	store := memory.OpenAt(t.TempDir(), t.TempDir())
	exec := &tools.Executor{Root: t.TempDir(), Memory: store}
	ctx := context.Background()

	res, err := exec.Dispatch(ctx, tools.MemoryTool, `{"action":"save","key":"arch","content":"Uses JSONL sessions","tags":["architecture"]}`)
	if err != nil || !strings.Contains(res.Text, "Saved memory") {
		t.Fatalf("save failed: res=%+v err=%v", res, err)
	}
	res, err = exec.Dispatch(ctx, tools.MemoryTool, `{"action":"get","key":"arch"}`)
	if err != nil || !strings.Contains(res.Text, "Uses JSONL sessions") {
		t.Fatalf("get failed: res=%+v err=%v", res, err)
	}
	res, err = exec.Dispatch(ctx, tools.MemoryTool, `{"action":"search","query":"jsonl"}`)
	if err != nil || !strings.Contains(res.Text, "arch") {
		t.Fatalf("search failed: res=%+v err=%v", res, err)
	}
	res, err = exec.Dispatch(ctx, tools.MemoryTool, `{"action":"list"}`)
	if err != nil || !strings.Contains(res.Text, "arch") {
		t.Fatalf("list failed: res=%+v err=%v", res, err)
	}
	res, err = exec.Dispatch(ctx, tools.MemoryTool, `{"action":"delete","key":"arch"}`)
	if err != nil || !strings.Contains(res.Text, "Deleted memory") {
		t.Fatalf("delete failed: res=%+v err=%v", res, err)
	}
}
