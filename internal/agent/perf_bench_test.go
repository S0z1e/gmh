package agent

import (
	"fmt"
	"strings"
	"testing"

	"minimalharness/internal/llm"
	"minimalharness/internal/tools"
)

func BenchmarkPruneCheckpoint500(b *testing.B) {
	defs := tools.Defs()
	cfg := Config{ContextLimit: 120000}
	var history []llm.Message
	history = append(history, llm.Message{Role: "user", Content: "refactor the codebase"})
	payload := strings.Repeat("output line with data\n", 180)
	for i := range 250 {
		callID := fmt.Sprintf("call_%04d", i)
		history = append(history, llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{{
				ID:   callID,
				Type: "function",
				Function: llm.FunctionCall{
					Name:      "read",
					Arguments: `{"path":"README.md"}`,
				},
			}},
		})
		history = append(history, llm.Message{
			Role:       "tool",
			ToolCallID: callID,
			Content:    payload,
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, ok := cfg.pruneCheckpoint(history, defs)
		if !ok || len(out) != len(history) {
			b.Fatalf("pruneCheckpoint: ok=%v len=%d", ok, len(out))
		}
	}
}
