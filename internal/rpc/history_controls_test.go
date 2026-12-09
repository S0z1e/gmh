package rpc

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/skills"
)

func TestHistoryControlPersistence(t *testing.T) {
	const body = "Demo 技能\n"
	task := llm.Message{Role: "user", Kind: "task", Content: "original task"}
	skill := llm.Message{Role: "user", Kind: "skill", Content: "Skill demo:\n" + body}
	for _, tc := range []struct {
		command     string
		wantData    map[string]any
		wantHistory []llm.Message
	}{
		{"clear", map[string]any{"ok": true}, nil},
		{"skill", map[string]any{"loaded": true, "bytes": float64(len(body))}, []llm.Message{task, skill}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			a, runner, root := setupTestApp(t, "auto", nil)
			path := filepath.Join(root, "SKILL.md")
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			a.Skills = []skills.Skill{{Name: "demo", Path: path}}
			if err := a.Store.Append(task); err != nil {
				t.Fatal(err)
			}
			a.History = []llm.Message{task}
			d := startDriver(t, a, runner)
			d.waitFor("ready", 5*time.Second)
			defer d.quit(t)

			// A directory at the append lock path rejects transcript writes
			// while keeping the same writer, readable history and usage totals.
			lock := filepath.Join(session.Dir(), ".management", "namespace.lock")
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(lock, 0700); err != nil {
				t.Fatal(err)
			}
			req := map[string]any{"type": tc.command, "id": "first"}
			if tc.command == "skill" {
				req["name"] = "demo"
			}
			d.send(req)
			reply := waitForReply(d, "first", 5*time.Second)
			if msg, _ := reply["error"].(string); reply["type"] != "error" || msg == "" || reply["data"] != nil {
				t.Errorf("rejected append returned %v", reply)
			}
			checkHistory := func(want []llm.Message) {
				t.Helper()
				saved, err := session.Load(a.Store.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(a.History, want) || !reflect.DeepEqual(saved, want) {
					t.Errorf("history in memory = %+v, on disk = %+v, want %+v", a.History, saved, want)
				}
			}
			checkHistory([]llm.Message{task})

			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			req["id"] = "retry"
			d.send(req)
			reply = waitForReply(d, "retry", 5*time.Second)
			if reply["type"] != "response" || !reflect.DeepEqual(reply["data"], tc.wantData) {
				t.Fatalf("retry returned %v, want %v", reply, tc.wantData)
			}
			checkHistory(tc.wantHistory)
			d.send(map[string]any{"type": "resume_session", "id": "resume", "session": a.Store.ID})
			reply = waitForReply(d, "resume", 5*time.Second)
			if reply["type"] != "response" {
				t.Fatalf("resume returned %v", reply)
			}
			checkHistory(tc.wantHistory)
		})
	}
}
