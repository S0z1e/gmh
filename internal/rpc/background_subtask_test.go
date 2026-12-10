package rpc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
)

func TestRPCBackgroundSubtasks(t *testing.T) {
	for _, action := range []string{"fast_first", "cancel_first", "abort_and_switch"} {
		t.Run(action, func(t *testing.T) {
			abort := action == "abort_and_switch"
			const timeout = 15 * time.Second
			a, runner, _ := setupTestApp(t, "auto", []fakeStep{{kind: "text", text: "unused"}})
			oldSession := a.Store.ID
			slowStarted, fastStarted := make(chan struct{}), make(chan struct{})
			parentAdvanced, releaseFast := make(chan struct{}), make(chan struct{})
			firstSeen := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Messages []llm.Message }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				task := ""
				var launches, receipts int
				var read, full bool
				for _, m := range req.Messages {
					if m.Role == "user" && task == "" {
						task = m.Content
					}
					if m.Role == "tool" {
						launches += strings.Count(m.Content, `"status":"running"`)
						full = full || strings.Contains(m.Content, "slots are occupied")
						read = read || strings.Contains(m.Content, "theta")
					}
					if m.Role == "user" && strings.Contains(m.Content, `"invocation_id"`) {
						receipts++
					}
				}
				var calls []map[string]any
				call := func(tool, args string) {
					i := len(calls)
					calls = append(calls, map[string]any{"index": i, "id": fmt.Sprintf("call-%d", i),
						"type": "function", "function": map[string]string{"name": tool, "arguments": args}})
				}
				answer := "done"
				switch task {
				case "slow":
					close(slowStarted)
					<-r.Context().Done()
					return
				case "fast":
					close(fastStarted)
					select {
					case <-releaseFast:
						answer = "finding from the fast child"
					case <-r.Context().Done():
						return
					}
				default:
					switch {
					case launches == 0:
						for _, child := range []string{"slow", "fast", "overflow"} {
							call("delegate", fmt.Sprintf(`{"task":%q,"context":"","background":true}`, child))
						}
					case !read:
						if launches != 2 || !full {
							t.Errorf("launches=%d, capacity refusal=%v", launches, full)
						}
						for _, started := range []chan struct{}{slowStarted, fastStarted} {
							select {
							case <-started:
							case <-r.Context().Done():
								return
							}
						}
						call("read", `{"path":"t.txt"}`)
					case receipts == 0:
						close(parentAdvanced)
						answer = "waiting for findings"
					case receipts == 1:
						close(firstSeen)
						answer = "received the first finding"
					default:
						answer = "parent finished with both findings"
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				usage := map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
				if len(calls) > 0 {
					fmt.Fprint(w, sseChunk(map[string]any{"tool_calls": calls}, "tool_calls", usage))
				} else {
					fmt.Fprint(w, sseChunk(map[string]any{"content": answer}, "stop", usage))
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			})
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			a.Cfg.Client.BaseURL = srv.URL
			d := startDriver(t, a, runner)
			t.Cleanup(func() { _ = d.inW.Close() })
			d.waitFor("ready", timeout)
			d.send(map[string]any{"type": "prompt", "id": "run", "message": "parallel work"})
			d.waitForResponse("run", timeout)
			starts := map[string]string{}
			for range 2 {
				e := d.waitFor("subtask_started", timeout)
				if e["background"] != true || e["output_file"] == "" {
					t.Fatalf("invalid launch %v", e)
				}
				starts[e["tool_call_id"].(string)] = e["invocation_id"].(string)
			}
			slow, fast := starts["call-0"], starts["call-1"]
			select {
			case <-parentAdvanced:
			case <-time.After(timeout):
				t.Fatal("parent could not read its file with both child requests in flight")
			}
			live := d.query(t, "live", "subtasks", nil)["subtasks"].([]any)
			if slow == "" || fast == "" || slow == fast || len(live) != 2 {
				t.Fatalf("starts=%v live=%v", starts, live)
			}
			for _, row := range live {
				child := row.(map[string]any)
				if child["status"] != "running" || starts[child["tool_call_id"].(string)] != child["invocation_id"] {
					t.Fatalf("incorrect live identity %v", child)
				}
			}
			want := map[string]string{slow: "cancelled", fast: "completed"}
			if abort {
				want[fast] = "cancelled"
				d.send(map[string]any{"id": "switch", "type": "new_session"})
				d.send(map[string]any{"id": "abort", "type": "abort"})
				d.waitForResponse("abort", timeout)
			} else {
				cancelSlow := func() {
					t.Helper()
					r := d.query(t, "cancel", "cancel_subtask", map[string]any{"invocation_id": slow})
					if r["cancelled"] != true {
						t.Fatalf("failed to cancel slow child: %v", r)
					}
				}
				first, remaining := fast, slow
				if action == "cancel_first" {
					first, remaining = slow, fast
					cancelSlow()
				} else {
					close(releaseFast)
				}
				e := d.waitFor("subtask_done", timeout)
				if e["invocation_id"] != first || e["status"] != want[first] {
					t.Fatalf("wrong first receipt: %v", e)
				}
				select {
				case <-firstSeen:
				case <-time.After(timeout):
					t.Fatal("parent did not receive the first receipt while its sibling was running")
				}
				if r := d.query(t, "stale", "cancel_subtask", map[string]any{"invocation_id": first}); r["cancelled"] != false {
					t.Fatalf("accepted stale ID: %v", r)
				}
				live := d.query(t, "sibling", "subtasks", nil)["subtasks"].([]any)
				if len(live) != 1 || live[0].(map[string]any)["invocation_id"] != remaining || live[0].(map[string]any)["status"] != "running" {
					t.Fatalf("unexpected sibling status: %v", live)
				}
				if action == "cancel_first" {
					close(releaseFast)
				} else {
					cancelSlow()
				}
			}
			settled := d.waitFor("agent_settled", timeout)
			if abort {
				if settled["reason"] != "abort" {
					t.Fatalf("parent settlement: %v", settled)
				}
				d.waitForResponse("switch", timeout)
			} else if settled["text"] != "parent finished with both findings" {
				t.Fatalf("parent settlement: %v", settled)
			}
			if live := d.query(t, "after", "subtasks", nil)["subtasks"].([]any); len(live) != 0 {
				t.Fatalf("surviving children: %v", live)
			}
			d.quit(t)
			history, err := session.Load(oldSession)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range history {
				if m.Kind != session.SubtaskResultKind {
					continue
				}
				var r session.SubtaskResult
				if err := json.Unmarshal([]byte(m.Content), &r); err != nil || r.Status != want[m.InvocationID] || r.InvocationID != m.InvocationID {
					t.Fatalf("unexpected receipt %+v, err=%v", m, err)
				}
				if m.InvocationID == fast && !abort && r.Result != "finding from the fast child" {
					t.Fatalf("lost completed finding: %+v", r)
				}
				delete(want, m.InvocationID)
			}
			if len(want) != 0 {
				t.Fatalf("missing results %v", want)
			}
		})
	}
}
