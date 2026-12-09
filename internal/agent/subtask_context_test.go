package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"minimalharness/internal/checkpoint"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
)

func TestSubtaskReceiptsAcrossCompaction(t *testing.T) {
	const count = 64
	marker := func(i int) string { return fmt.Sprintf("child%03d", i) }
	for _, mode := range []string{"prune", "summary"} {
		t.Run(mode, func(t *testing.T) {
			cfg := subtaskConfig(t, nil)
			cfg.ContextLimit = 50000
			legacy := session.SubtaskResult{Status: "completed", Transcript: "legacy.jsonl", Result: strings.Repeat("old-text", 512)}
			snapshot, err := checkpointMessage(checkpoint.State{Version: checkpoint.Version, Decisions: []checkpoint.Text{
				{Source: "tool/subtask_result:initial:2:digest", Content: legacy.Text()},
			}})
			if err != nil {
				t.Fatal(err)
			}
			history := []llm.Message{snapshot, {Role: "user", Kind: "task", Content: "collect evidence"}}
			want := make(map[string]string)
			for i := range count {
				if i == count/2 {
					history = append(history, llm.Message{Role: "user", Kind: "task", Content: "continue investigating"})
				}
				id := fmt.Sprintf("inv-%d", i)
				path := fmt.Sprintf("transcripts/%d.jsonl", i)
				report := session.SubtaskResult{Status: "completed", Transcript: path, Result: strings.Repeat(marker(i), 512)}
				call := llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: "delegate", Arguments: "{}"}}
				inv := llm.ToolInvocation{ID: id, ToolCallID: id, ToolName: "delegate", OriginalArguments: "{}", Arguments: "{}"}
				history = append(history, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}, ToolInvocations: []llm.ToolInvocation{inv}})
				receipt := llm.Message{Role: "tool", Kind: session.SubtaskResultKind, ToolCallID: id, InvocationID: id,
					Observation: &llm.ToolObservation{Tool: "delegate", OutputFile: path}}
				if i%2 == 1 {
					history = append(history, llm.Message{Role: "tool", Kind: "subtask_started", ToolCallID: id, InvocationID: id, Content: "started"})
					receipt.Role, receipt.ToolCallID = "user", ""
					report.InvocationID = id
				}
				receipt.Content = report.Text()
				history = append(history, receipt)
				want[id] = receipt.Content
			}
			if err := cfg.Session.Rewrite(history); err != nil {
				t.Fatal(err)
			}
			check := func(messages []llm.Message) {
				t.Helper()
				var prompt strings.Builder
				for _, m := range messages {
					prompt.WriteString(m.Content)
				}
				text := prompt.String()
				if strings.Contains(text, "old-text") || !strings.Contains(text, legacy.Transcript) {
					t.Fatal("legacy checkpoint must keep the transcript reference and omit the answer")
				}
				for i := range count {
					wantBytes := 0
					if i == count-1 {
						wantBytes = session.MaxSubtaskResultBytes
					}
					gotBytes := strings.Count(text, marker(i)) * len(marker(i))
					if gotBytes != wantBytes || !strings.Contains(text, fmt.Sprintf("transcripts/%d.jsonl", i)) {
						t.Fatalf("receipt %d retained %d answer bytes, want %d with its transcript reference", i, gotBytes, wantBytes)
					}
				}
			}
			var archive string
			cfg.OnCompact = func(_ []llm.Message, _ llm.Usage, path string) { archive = path }
			cfg.CompactHistory = func(_ context.Context, input []llm.Message) (string, llm.Usage, error) {
				if mode != "summary" {
					t.Fatal("receipt pruning should fit without a model call")
				}
				check(input)
				return "investigation in progress", llm.Usage{TotalTokens: 1}, nil
			}
			var out []llm.Message
			if mode == "prune" {
				if !cfg.needsCompact(history) {
					t.Fatal("fixture did not reach the compaction threshold")
				}
				out, _, err = cfg.compactInLoop(t.Context(), history, nil)
			} else {
				out, _, err = cfg.Compact(t.Context(), history)
			}
			if err != nil {
				t.Fatal(err)
			}
			check(cfg.promptView(out))
			reloaded, err := cfg.Session.Load()
			if err != nil {
				t.Fatal(err)
			}
			check(reloaded)
			// Lookup by invocation still returns the exact original receipt,
			// including older foreground JSON without an embedded invocation_id.
			original, err := session.Load(strings.TrimSuffix(filepath.Base(archive), ".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range original {
				if m.Kind != session.SubtaskResultKind {
					continue
				}
				if m.Content != want[m.InvocationID] {
					t.Fatalf("archived receipt changed for %s", m.InvocationID)
				}
				delete(want, m.InvocationID)
			}
			if len(want) != 0 {
				t.Fatalf("archive missing %d receipts", len(want))
			}
		})
	}
}

func TestSubtaskAnswersInLegacySummaryPrompt(t *testing.T) {
	last := session.SubtaskResult{Status: "completed", Transcript: "last.jsonl", Result: "newest answer"}
	state := checkpoint.State{Version: checkpoint.Version, Decisions: []checkpoint.Text{
		{Source: "tool/subtask_result:initial:2:old", Content: session.SubtaskResult{Status: "completed", Transcript: "old.jsonl", Result: "earlier answer"}.Text()},
		{Source: "tool/subtask_result:initial:4:last", Content: last.Text()},
	}}
	snapshot, err := checkpointMessage(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, nextTask := range []bool{false, true} {
		input := []llm.Message{snapshot}
		if nextTask {
			input = append(input, llm.Message{Role: "user", Kind: "task", Content: "new task"})
		}
		prompt, err := BuildCompactPrompt(input, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(prompt, "earlier answer") || strings.Contains(prompt, last.Result) == nextTask ||
			!strings.Contains(prompt, "old.jsonl") || !strings.Contains(prompt, last.Transcript) {
			t.Fatalf("unexpected legacy receipt projection (next task = %t)", nextTask)
		}
	}
}
