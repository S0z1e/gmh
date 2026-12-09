package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"minimalharness/internal/llm"
)

func TestSubtaskTranscriptFollowsParentArtifactLifetime(t *testing.T) {
	setTestHome(t, t.TempDir())
	parent, err := New("parent")
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	child, err := parent.NewSubtask()
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	img := llm.Image{MediaType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("child image"))}
	if err := child.Append(llm.Message{Role: "user", Images: []llm.Image{img}}); err != nil {
		t.Fatal(err)
	}
	history, err := child.Load()
	if err != nil || len(history) != 1 || len(history[0].Images) != 1 {
		t.Fatalf("child history=%v err=%v", history, err)
	}
	blob := filepath.Join(imageBlobDir(), history[0].Images[0].Digest)
	now := time.Now()
	old := now.Add(-2 * artifactRetention)
	if err := os.Chtimes(blob, old, old); err != nil {
		t.Fatal(err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	sessions, err := List()
	if err != nil || len(sessions) != 1 || sessions[0].ID != parent.ID {
		t.Fatalf("session list=%v err=%v", sessions, err)
	}
	if err := RenameSession(child.ID, "renamed-child"); err == nil {
		t.Fatal("renamed a parent-owned transcript")
	}
	if err := parent.Rename("renamed-parent"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(child.Path); err != nil {
		t.Fatal(err)
	}
	if report, err := PruneArtifacts(context.Background(), now); err != nil || report.DeletedBlobs != 0 {
		t.Fatalf("prune with live subtask: %+v err=%v", report, err)
	}
	if err := parent.Close(); err != nil {
		t.Fatal(err)
	}
	if err := DeleteSession(parent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(child.Path); !os.IsNotExist(err) {
		t.Fatalf("subtask survived deletion: %v", err)
	}
	if report, err := PruneArtifacts(context.Background(), now); err != nil || report.DeletedBlobs != 1 {
		t.Fatalf("prune after parent deletion: %+v err=%v", report, err)
	}
}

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
