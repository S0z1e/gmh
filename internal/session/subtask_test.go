package session

import (
	"encoding/json"
	"os"
	"testing"

	"minimalharness/internal/llm"
)

func TestInterruptedSubtaskSettledOnceOnReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	store, err := New("parent")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	call := llm.ToolCall{ID: "call", Type: "function", Function: llm.FunctionCall{Name: "delegate", Arguments: "{}"}}
	inv := llm.ToolInvocation{ID: "inv", ToolCallID: call.ID, ToolName: call.Function.Name, OriginalArguments: "{}", Arguments: "{}"}
	if err := store.Append(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordInvocation(inv); err != nil {
		t.Fatal(err)
	}
	const transcript = "child.jsonl"
	if err := store.RecordSubtaskStart(inv, transcript); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		history, err := Load(store.ID)
		if err != nil || len(history) != 2 {
			t.Fatalf("history=%+v err=%v", history, err)
		}
		m := history[1]
		var report SubtaskResult
		if err := json.Unmarshal([]byte(m.Content), &report); err != nil || report.Status != want || report.Transcript != transcript || m.InvocationID != inv.ID || m.ToolError != (want == "interrupted") {
			t.Fatalf("history result=%+v err=%v", m, err)
		}
	}
	check("pending")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var size int64
	for i := range 2 {
		reopened, err := Open(store.ID, OpenOptions{Existing: true})
		if err != nil {
			t.Fatal(err)
		}
		check("interrupted")
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(store.Path)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && info.Size() != size {
			t.Fatal("second reopen appended another result")
		}
		size = info.Size()
	}
}
