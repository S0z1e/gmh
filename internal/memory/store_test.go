package memory_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"nook/internal/memory"
	"nook/internal/tools"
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

func TestPromptIndexDeterministicAcrossUpdatedAtOrder(t *testing.T) {
	type memSpec struct {
		scope   string
		key     string
		content string
		tags    []string
	}
	orderA := []memSpec{
		{memory.ScopeGlobal, "zeta", "global zeta detail for deterministic truncation check", []string{"z", "a"}},
		{memory.ScopeProject, "zebra", "project zebra detail for deterministic truncation check", []string{"ci"}},
		{memory.ScopeGlobal, "alpha", "global alpha detail for deterministic truncation check", []string{"style"}},
		{memory.ScopeProject, "alpha", "project alpha detail for deterministic truncation check", []string{"go"}},
	}
	orderB := []memSpec{
		orderA[3],
		orderA[2],
		orderA[1],
		orderA[0],
	}

	saveAll := func(specs []memSpec) *memory.Store {
		s := memory.OpenAt(t.TempDir(), t.TempDir())
		for i, sp := range specs {
			if i > 0 {
				time.Sleep(2 * time.Millisecond)
			}
			if _, err := s.Save(sp.scope, sp.key, sp.content, sp.tags); err != nil {
				t.Fatalf("Save(%s, %s): %v", sp.scope, sp.key, err)
			}
		}
		return s
	}

	storeA := saveAll(orderA)
	storeB := saveAll(orderB)

	// List() must preserve recency ordering (UpdatedAt DESC).
	listA, err := storeA.List(memory.ScopeAll)
	if err != nil {
		t.Fatalf("storeA.List: %v", err)
	}
	if len(listA) != 4 || listA[0].Scope != memory.ScopeProject || listA[0].Key != "alpha" || listA[3].Scope != memory.ScopeGlobal || listA[3].Key != "zeta" {
		t.Fatalf("storeA.List did not preserve recency order: %+v", listA)
	}
	listB, err := storeB.List(memory.ScopeAll)
	if err != nil {
		t.Fatalf("storeB.List: %v", err)
	}
	if len(listB) != 4 || listB[0].Scope != memory.ScopeGlobal || listB[0].Key != "zeta" {
		t.Fatalf("storeB.List did not preserve recency order: %+v", listB)
	}

	// Search() must also preserve recency ordering.
	searchA, err := storeA.Search(memory.ScopeAll, "deterministic")
	if err != nil {
		t.Fatalf("storeA.Search: %v", err)
	}
	if len(searchA) != 4 || searchA[0].Scope != memory.ScopeProject || searchA[0].Key != "alpha" {
		t.Fatalf("storeA.Search did not preserve recency order: %+v", searchA)
	}

	// PromptIndex must be byte-identical across both insertion orders.
	idxA := storeA.PromptIndex(4096)
	idxB := storeB.PromptIndex(4096)
	if idxA != idxB {
		t.Fatalf("PromptIndex differs for different UpdatedAt orders:\n--- A ---\n%s\n--- B ---\n%s", idxA, idxB)
	}

	// Verify exact (Scope, Key) ordering: ScopeProject before ScopeGlobal, then Key ascending.
	wantLines := []string{
		"- (project) alpha [go]: project alpha detail for deterministic truncation check",
		"- (project) zebra [ci]: project zebra detail for deterministic truncation check",
		"- (global) alpha [style]: global alpha detail for deterministic truncation check",
		"- (global) zeta [a, z]: global zeta detail for deterministic truncation check",
	}
	pos := -1
	for _, line := range wantLines {
		next := strings.Index(idxA, line)
		if next < 0 {
			t.Fatalf("PromptIndex missing line %q:\n%s", line, idxA)
		}
		if next <= pos {
			t.Fatalf("PromptIndex out of order at %q (prev=%d, next=%d):\n%s", line, pos, next, idxA)
		}
		pos = next
	}

	// Pick a budget that fits the first 2 project entries and omits the 2 global entries.
	smallBudget := 430
	truncA := storeA.PromptIndex(smallBudget)
	truncB := storeB.PromptIndex(smallBudget)
	if !strings.Contains(truncA, "more memories") {
		t.Fatalf("expected truncated PromptIndex at budget=%d, got len=%d:\n%s", smallBudget, len(truncA), truncA)
	}
	if truncA != truncB {
		t.Fatalf("truncated PromptIndex differs across stores:\n--- A ---\n%s\n--- B ---\n%s", truncA, truncB)
	}

	// Touching the oldest entry updates its UpdatedAt and moves it to the top of List(),
	// but must NOT change either full or truncated PromptIndex.
	time.Sleep(2 * time.Millisecond)
	if _, err := storeA.Save(orderA[0].scope, orderA[0].key, orderA[0].content, orderA[0].tags); err != nil {
		t.Fatalf("re-saving global zeta: %v", err)
	}
	listAAfter, err := storeA.List(memory.ScopeAll)
	if err != nil {
		t.Fatalf("storeA.List after touch: %v", err)
	}
	if listAAfter[0].Scope != memory.ScopeGlobal || listAAfter[0].Key != "zeta" {
		t.Fatalf("List did not move touched entry to front: got %+v", listAAfter[0])
	}
	if got := storeA.PromptIndex(4096); got != idxA {
		t.Fatalf("PromptIndex changed after touching UpdatedAt:\n--- before ---\n%s\n--- after ---\n%s", idxA, got)
	}
	if got := storeA.PromptIndex(smallBudget); got != truncA {
		t.Fatalf("truncated PromptIndex changed after touching omitted entry:\n--- before ---\n%s\n--- after ---\n%s", truncA, got)
	}
}
