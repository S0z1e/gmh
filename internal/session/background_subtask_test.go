package session

import (
	"encoding/json"
	"os"
	"testing"

	"minimalharness/internal/llm"
)

func TestBackgroundSubtasksRecoverByInvocation(t *testing.T) {
	setTestHome(t, t.TempDir())
	store, err := New("parent")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	appendMessage := func(m llm.Message) {
		t.Helper()
		if err := store.Append(m); err != nil {
			t.Fatal(err)
		}
	}
	launch := func(id string) (SubtaskResult, *Store) {
		t.Helper()
		child, err := store.NewSubtask()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = child.Close() })
		// Providers may reuse a call ID in a later batch.
		call := llm.ToolCall{ID: "call", Type: "function", Function: llm.FunctionCall{Name: "delegate", Arguments: "{}"}}
		appendMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}})
		r := SubtaskResult{InvocationID: id, Status: "running", Transcript: child.Path}
		appendMessage(llm.Message{Role: "tool", Kind: SubtaskStartedKind, ToolCallID: call.ID,
			InvocationID: id, Content: r.Text(), Observation: &llm.ToolObservation{Tool: "delegate", OutputFile: child.Path}})
		return r, child
	}
	first, _ := launch("first")
	second, fast := launch("second")
	if err := store.MarkCompact("two investigations started"); err != nil {
		t.Fatal(err)
	}
	second.Status, second.Result = "completed", "answer from the faster child"
	if err := fast.FinalizeSubtask(second); err != nil {
		t.Fatal(err)
	}
	appendMessage(second.BackgroundDelivery())
	third, thirdStore := launch("third")
	// A killed worker can leave part of its last record in the transcript.
	// Finalize using the supervisor's descriptor, then crash before delivery.
	writer, err := os.OpenFile(thirdStore.Path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString(`{"role":"assistant","content":"unfinished`); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	third.Status, third.Reason = "cancelled", "forced_stop"
	if err := thirdStore.FinalizeSubtask(third); err != nil {
		t.Fatal(err)
	}
	if _, err := thirdStore.Load(); err != nil {
		t.Fatalf("finalized transcript is unreadable: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	first.Status = "interrupted"
	want := map[string]SubtaskResult{first.InvocationID: first, second.InvocationID: second, third.InvocationID: third}
	var size int64
	for i := range 2 {
		reopened, err := Open(store.ID, OpenOptions{Existing: true})
		if err != nil {
			t.Fatal(err)
		}
		history, err := reopened.Load()
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, m := range history {
			if m.Kind != SubtaskResultKind {
				continue
			}
			var r SubtaskResult
			if err := json.Unmarshal([]byte(m.Content), &r); err != nil {
				t.Fatal(err)
			}
			if m.Role != "user" || r != want[m.InvocationID] || seen[m.InvocationID] || m.Observation.Recovery != (r.InvocationID != second.InvocationID) {
				t.Fatalf("unexpected recovered receipt %+v, report %+v", m, r)
			}
			seen[m.InvocationID] = true
		}
		if len(seen) != len(want) {
			t.Fatalf("recovered invocations %v", seen)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(store.Path)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && size != info.Size() {
			t.Fatal("second reopen appended another receipt")
		}
		size = info.Size()
	}
}
