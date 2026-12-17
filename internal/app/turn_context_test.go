package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nook/internal/agent"
	"nook/internal/config"
	"nook/internal/guidance"
	"nook/internal/llm"
	"nook/internal/session"
	"nook/internal/tools"
)

func TestTurnContextKeepsWirePrefixAcrossTurnsAndResume(t *testing.T) {
	for _, api := range []string{"chat", "responses", "anthropic"} {
		t.Run(api, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("OPENAI_API_KEY", "fake")
			root := t.TempDir()
			statePath := filepath.Join(root, ".agents", "plugins", "state", "data", "state.txt")
			if err := os.MkdirAll(filepath.Dir(statePath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statePath, []byte("Open todos: old"), 0600); err != nil {
				t.Fatal(err)
			}
			writeMockProvider(t, root)
			writePhase4Plugin(t, root, "state", `harness.on("before_agent_start", () => harness.readFile("state.txt"));`)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch api {
				case "chat":
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n")
				case "responses":
					fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
				case "anthropic":
					fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0}}}\n\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
				}
			}))
			defer srv.Close()
			t.Setenv("OPENAI_BASE_URL", srv.URL)
			a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, API: api, Mode: "auto", MaxSteps: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Store.Close() }()
			var traces []llm.RequestTrace
			a.Cfg.OnEvent = func(e agent.Event) {
				if e.Request != nil {
					traces = append(traces, *e.Request)
				}
			}
			r := &Runner{App: a, Print: func(string, ...any) {}}
			r.Handle(context.Background(), "first task")
			if r.LastErr != nil {
				t.Fatal(r.LastErr)
			}
			if err := os.WriteFile(statePath, []byte(""), 0600); err != nil {
				t.Fatal(err)
			}
			r.Handle(context.Background(), "second task")
			if r.LastErr != nil {
				t.Fatal(r.LastErr)
			}
			if len(traces) != 2 || traces[1].Relation != "append" || traces[1].SystemChanged || traces[1].ToolsChanged {
				t.Fatalf("second-turn trace=%+v", traces)
			}
			if len(a.History) != 6 || a.History[1].Kind != "turn_context" || a.History[4].Kind != "turn_context" {
				t.Fatalf("unexpected history: %+v", a.History)
			}
			if !strings.Contains(a.History[1].Content, "Open todos: old") || strings.Contains(a.History[4].Content, "Open todos:") {
				t.Fatal("new empty snapshot did not supersede old todos")
			}
			loaded, err := session.Load(a.Store.ID)
			if err != nil || loaded[1].Content != a.History[1].Content || loaded[4].Content != a.History[4].Content {
				t.Fatalf("snapshot did not survive reload: %v", err)
			}
			if _, err := a.LoadSession(a.Store.ID); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statePath, []byte("Open todos: new"), 0600); err != nil {
				t.Fatal(err)
			}
			r.Handle(context.Background(), "after resume")
			if r.LastErr != nil || len(traces) != 3 || traces[2].Relation != "append" {
				t.Fatalf("resume trace=%+v err=%v", traces, r.LastErr)
			}
			if !strings.Contains(a.History[len(a.History)-2].Content, "Open todos: new") {
				t.Fatal("resumed turn missed fresh plugin state")
			}
			if r.Turns != 3 {
				t.Fatal("context snapshots counted as turns")
			}
		})
	}
}

func TestTurnContextCapturesModeChangedByHook(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "fake")
	root := t.TempDir()
	writeMockProvider(t, root)
	writePhase4Plugin(t, root, "mode", `harness.on("before_agent_start", () => { harness.setMode("plan"); return "plugin state"; });`)
	var bodies [][]byte
	srv := recordingServer(t, &bodies)
	defer srv.Close()
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, Mode: "auto", MaxSteps: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Store.Close()
	r := &Runner{App: a, Print: func(string, ...any) {}}
	r.Handle(context.Background(), "task")
	if r.LastErr != nil || len(bodies) != 1 {
		t.Fatalf("turn=%v, calls=%d", r.LastErr, len(bodies))
	}
	var req struct {
		Messages []llm.Message `json:"messages"`
		Tools    []llm.ToolDef `json:"tools"`
	}
	if err := json.Unmarshal(bodies[0], &req); err != nil {
		t.Fatal(err)
	}
	snapshot := req.Messages[len(req.Messages)-1].Content
	if a.ToolMode() != agent.ToolModePlan || a.Cfg.ActiveToolMode() != agent.ToolModePlan || !strings.Contains(snapshot, "Tool mode: plan") || !strings.Contains(snapshot, agent.PlanModeReminder) || a.pendingReminder != "" {
		t.Fatal("snapshot did not capture hook-selected mode and reminder")
	}
	hasWrite := false
	for _, tool := range req.Tools {
		if tool.Function.Name == "write" {
			hasWrite = true
		}
	}
	if !hasWrite {
		t.Fatal("plan mode should keep wire tool schemas immutable (write omitted)")
	}
}

func wireToolCallSSE(api, callID, name, argsJSON string) string {
	switch api {
	case "chat":
		chunk, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0, "id": callID, "type": "function",
						"function": map[string]any{"name": name, "arguments": argsJSON},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
		return fmt.Sprintf("data: %s\n\ndata: [DONE]\n\n", chunk)
	case "responses":
		added, _ := json.Marshal(map[string]any{
			"type": "response.output_item.added",
			"item": map[string]any{"type": "function_call", "id": "item_" + callID, "call_id": callID, "name": name},
		})
		delta, _ := json.Marshal(map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": "item_" + callID, "delta": argsJSON,
		})
		completed := `{"type":"response.completed","response":{"output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
		return fmt.Sprintf("data: %s\n\ndata: %s\n\ndata: %s\n\n", added, delta, completed)
	case "anthropic":
		start, _ := json.Marshal(map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": callID, "name": name, "input": map[string]any{}},
		})
		delta, _ := json.Marshal(map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": argsJSON},
		})
		return "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0}}}\n\n" +
			fmt.Sprintf("data: %s\n\ndata: %s\n\n", start, delta) +
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":1}}\n\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
	default:
		panic("unsupported api: " + api)
	}
}

func wireTextSSE(api, text string) string {
	switch api {
	case "chat":
		chunk, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": text}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
		return fmt.Sprintf("data: %s\n\ndata: [DONE]\n\n", chunk)
	case "responses":
		delta, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": text})
		return fmt.Sprintf("data: %s\n\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", delta)
	case "anthropic":
		delta, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}})
		return "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"cache_creation_input_tokens\":0,\"cache_read_input_tokens\":0}}}\n\n" +
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			fmt.Sprintf("data: %s\n\n", delta) +
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
			"data: {\"type\":\"message_stop\"}\n\n"
	default:
		panic("unsupported api: " + api)
	}
}

func wireRequestMessages(t *testing.T, api string, body []byte) []string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("unmarshal wire body: %v", err)
	}
	field := "messages"
	if api == "responses" {
		field = "input"
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(fields[field], &raw); err != nil {
		t.Fatalf("unmarshal wire %s: %v", field, err)
	}
	out := make([]string, len(raw))
	for i, m := range raw {
		if api == "anthropic" {
			// Anthropic moves the sliding cache_control breakpoint forward
			// across turns; strip only cache_control so content comparison
			// verifies every role/block/text byte is unchanged.
			var obj map[string]any
			if err := json.Unmarshal(m, &obj); err == nil {
				if blocks, ok := obj["content"].([]any); ok {
					for _, b := range blocks {
						if bm, ok := b.(map[string]any); ok {
							delete(bm, "cache_control")
						}
					}
				}
				if normalized, err := json.Marshal(obj); err == nil {
					out[i] = string(normalized)
					continue
				}
			}
		}
		out[i] = string(m)
	}
	return out
}

func TestProjectGuidanceKeepsWirePrefixAcrossTurnsAndResume(t *testing.T) {
	for _, api := range []string{"chat", "responses", "anthropic"} {
		t.Run(api, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("OPENAI_API_KEY", "fake")
			root := t.TempDir()
			writeMockProvider(t, root)
			const headMarker = "HEAD-GUIDANCE-MARKER-V1"
			const tailMarker = "TAIL-GUIDANCE-MARKER-V1"
			agentsPath := filepath.Join(root, "AGENTS.md")
			if err := os.WriteFile(agentsPath, []byte(headMarker+strings.Repeat("x", guidance.PrefixBytes)+tailMarker), 0600); err != nil {
				t.Fatal(err)
			}

			var bodies [][]byte
			var readArgsJSON string
			call := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, b)
				w.Header().Set("Content-Type", "text/event-stream")
				if call == 0 {
					fmt.Fprint(w, wireToolCallSSE(api, "read_1", tools.GuidanceTool, readArgsJSON))
				} else {
					fmt.Fprint(w, wireTextSSE(api, "OK"))
				}
				call++
			}))
			defer srv.Close()
			t.Setenv("OPENAI_BASE_URL", srv.URL)

			a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, API: api, Mode: "auto", MaxSteps: 4})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Store.Close() }()

			snap, err := a.Cfg.Exec.Guidance.Resolve(context.Background(), "")
			if err != nil || len(snap.Files) != 1 || !snap.Files[0].More {
				t.Fatalf("resolve fixture AGENTS.md: files=%d err=%v", len(snap.Files), err)
			}
			argsBytes, err := json.Marshal(map[string]any{
				"target": snap.Target, "path": snap.Files[0].Path,
				"sha256": snap.Files[0].SHA256, "offset": len(snap.Files[0].Prefix),
			})
			if err != nil {
				t.Fatal(err)
			}
			readArgsJSON = string(argsBytes)

			var traces []llm.RequestTrace
			a.Cfg.OnEvent = func(e agent.Event) {
				if e.Request != nil {
					traces = append(traces, *e.Request)
				}
			}
			r := &Runner{App: a, Print: func(string, ...any) {}}

			// Turn 1: sends AGENTS.md preview, calls read_guidance, completes.
			r.Handle(context.Background(), "first task")
			if r.LastErr != nil || len(traces) != 2 {
				t.Fatalf("turn 1: err=%v traces=%d", r.LastErr, len(traces))
			}
			if traces[1].Relation != "append" || traces[1].SharedMessages != len(traces[0].MessageHashes) {
				t.Fatalf("turn 1 step 2 trace=%+v", traces[1])
			}
			if !strings.Contains(string(bodies[0]), headMarker) || !strings.Contains(string(bodies[1]), tailMarker) {
				t.Fatalf("turn 1 missing head or read_guidance tail")
			}

			// Turn 2: AGENTS.md unchanged -> strictly append-only, preserves Turn 1 guidance and read_guidance chunk byte-for-byte.
			r.Handle(context.Background(), "second task")
			if r.LastErr != nil || len(traces) != 3 {
				t.Fatalf("turn 2: err=%v traces=%d", r.LastErr, len(traces))
			}
			if traces[2].Relation != "append" || traces[2].SharedMessages != len(traces[1].MessageHashes) || traces[2].SystemChanged || traces[2].ToolsChanged {
				t.Fatalf("turn 2 broke prefix: trace=%+v prevLen=%d", traces[2], len(traces[1].MessageHashes))
			}
			turn1Msgs := wireRequestMessages(t, api, bodies[1])
			turn2Msgs := wireRequestMessages(t, api, bodies[2])
			for i := range turn1Msgs {
				if string(turn1Msgs[i]) != string(turn2Msgs[i]) {
					t.Fatalf("turn 2 mutated message %d:\nwant: %s\ngot:  %s", i, turn1Msgs[i], turn2Msgs[i])
				}
			}
			if !strings.Contains(string(bodies[2]), tailMarker) {
				t.Fatal("turn 2 dropped read_guidance output")
			}

			// Turn 3: in-process LoadSession resume -> strictly append-only.
			if _, err := a.LoadSession(a.Store.ID); err != nil {
				t.Fatal(err)
			}
			r.Handle(context.Background(), "after load session")
			if r.LastErr != nil || len(traces) != 4 || traces[3].Relation != "append" || traces[3].SharedMessages != len(traces[2].MessageHashes) {
				t.Fatalf("LoadSession resume trace=%+v err=%v", traces, r.LastErr)
			}

			// Turn 4: edit AGENTS.md between turns -> appends updated guidance without mutating earlier messages.
			if err := os.WriteFile(agentsPath, []byte("UPDATED-GUIDANCE-V2"), 0600); err != nil {
				t.Fatal(err)
			}
			r.Handle(context.Background(), "after edit")
			if r.LastErr != nil || len(traces) != 5 || traces[4].Relation != "append" || traces[4].SharedMessages != len(traces[3].MessageHashes) {
				t.Fatalf("edit turn broke append-only prefix: trace=%+v err=%v", traces, r.LastErr)
			}
			if !strings.Contains(string(bodies[4]), "UPDATED-GUIDANCE-V2") || !strings.Contains(string(bodies[4]), headMarker) || !strings.Contains(string(bodies[4]), tailMarker) {
				t.Fatal("edit turn did not append updated guidance while preserving earlier prefix")
			}

			// Turn 5: fresh process --resume (new App + new Client) with unchanged edited AGENTS.md.
			sessionID := a.Store.ID
			if err := a.Store.Close(); err != nil {
				t.Fatal(err)
			}
			resumed, err := Setup(Params{WorkspaceTrust: "trust", Root: root, API: api, Mode: "auto", MaxSteps: 4, Resume: sessionID})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resumed.Store.Close() }()
			r2 := &Runner{App: resumed, Print: func(string, ...any) {}}
			r2.Handle(context.Background(), "after fresh resume")
			if r2.LastErr != nil || len(bodies) != 6 {
				t.Fatalf("fresh resume failed: err=%v bodies=%d", r2.LastErr, len(bodies))
			}
			preResumeMsgs := wireRequestMessages(t, api, bodies[4])
			postResumeMsgs := wireRequestMessages(t, api, bodies[5])
			if len(postResumeMsgs) <= len(preResumeMsgs) {
				t.Fatalf("fresh resume did not extend messages: pre=%d post=%d", len(preResumeMsgs), len(postResumeMsgs))
			}
			for i := range preResumeMsgs {
				if string(preResumeMsgs[i]) != string(postResumeMsgs[i]) {
					t.Fatalf("fresh --resume mutated message %d:\nwant: %s\ngot:  %s", i, preResumeMsgs[i], postResumeMsgs[i])
				}
			}
			guidanceCount := 0
			for _, m := range resumed.History {
				if m.Kind == "project_guidance" {
					guidanceCount++
				}
			}
			if guidanceCount != 2 {
				t.Fatalf("expected 2 guidance snapshots (v1 + v2), got %d", guidanceCount)
			}
		})
	}
}

func TestProjectGuidanceRebindWithoutContextHookAndUntrustedResume(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, wireTextSSE("chat", "OK"))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_API_KEY", "fake")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	globalCfg, _ := config.GlobalPath()
	if err := os.MkdirAll(filepath.Dir(globalCfg), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(globalCfg, []byte(fmt.Sprintf(`{"providers":{"mock":{"baseUrl":%q,"api":"chat","model":"mock"}}}`, srv.URL)), 0600); err != nil {
		t.Fatal(err)
	}

	setupRoot := func(marker string) string {
		t.Helper()
		root := t.TempDir()
		writeMockProvider(t, root)
		if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(marker), 0600); err != nil {
			t.Fatal(err)
		}
		return root
	}

	// 1. Rebinding to another workspace with NO context hook still strips old workspace guidance
	// and delivers only the new workspace's guidance, then stays append-only in the new workspace.
	first := setupRoot("FIRST-WORKSPACE-SECRET")
	second := setupRoot("SECOND-WORKSPACE-RULES")
	a1, err := Setup(Params{Root: first, WorkspaceTrust: "trust", Mode: "auto", MaxSteps: 2})
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{App: a1, Print: func(string, ...any) {}}
	r.Handle(context.Background(), "task in first")
	if r.LastErr != nil || len(bodies) != 1 || !strings.Contains(bodies[0], "FIRST-WORKSPACE-SECRET") {
		t.Fatalf("first turn failed: err=%v bodies=%d", r.LastErr, len(bodies))
	}
	sessionID := a1.Store.ID
	if err := a1.Store.Close(); err != nil {
		t.Fatal(err)
	}

	a2, err := Setup(Params{Root: second, WorkspaceTrust: "trust", Mode: "auto", MaxSteps: 2, Resume: sessionID, RebindSession: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a2.Store.Close() }()
	var reboundTraces []llm.RequestTrace
	a2.Cfg.OnEvent = func(e agent.Event) {
		if e.Request != nil {
			reboundTraces = append(reboundTraces, *e.Request)
		}
	}
	r = &Runner{App: a2, Print: func(string, ...any) {}}
	r.Handle(context.Background(), "task in second")
	if r.LastErr != nil || len(bodies) != 2 {
		t.Fatalf("rebound turn failed: err=%v bodies=%d", r.LastErr, len(bodies))
	}
	if strings.Contains(bodies[1], "FIRST-WORKSPACE-SECRET") || !strings.Contains(bodies[1], "SECOND-WORKSPACE-RULES") || !strings.Contains(bodies[1], "task in first") {
		t.Fatalf("rebound turn leaked old guidance or lacked new guidance: %s", bodies[1])
	}
	r.Handle(context.Background(), "second task in second")
	if r.LastErr != nil || len(reboundTraces) != 2 || reboundTraces[1].Relation != "append" || reboundTraces[1].SharedMessages != len(reboundTraces[0].MessageHashes) {
		t.Fatalf("subsequent turn in rebound workspace broke append-only prefix: traces=%+v err=%v", reboundTraces, r.LastErr)
	}

	// 2. Revoking trust and resuming masks earlier persisted guidance via decoratePromptView.
	third := setupRoot("TRUSTED-ONLY-GUIDANCE")
	a3, err := Setup(Params{Root: third, WorkspaceTrust: "trust", Mode: "auto", MaxSteps: 2})
	if err != nil {
		t.Fatal(err)
	}
	r = &Runner{App: a3, Print: func(string, ...any) {}}
	r.Handle(context.Background(), "trusted turn")
	if r.LastErr != nil || !strings.Contains(bodies[len(bodies)-1], "TRUSTED-ONLY-GUIDANCE") {
		t.Fatalf("trusted turn lacked guidance: err=%v", r.LastErr)
	}
	trustedSessionID := a3.Store.ID
	if err := a3.Store.Close(); err != nil {
		t.Fatal(err)
	}

	untrusted, err := Setup(Params{Root: third, WorkspaceTrust: "untrust", Mode: "auto", MaxSteps: 2, Resume: trustedSessionID})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = untrusted.Store.Close() }()
	if untrusted.Cfg.Exec.GuidanceEnabled() {
		t.Fatal("untrusted workspace still enabled guidance")
	}
	r = &Runner{App: untrusted, Print: func(string, ...any) {}}
	r.Handle(context.Background(), "untrusted resumed turn")
	if r.LastErr != nil {
		t.Fatalf("untrusted resumed turn failed: %v", r.LastErr)
	}
	lastBody := bodies[len(bodies)-1]
	if strings.Contains(lastBody, "TRUSTED-ONLY-GUIDANCE") || !strings.Contains(lastBody, "[Earlier project guidance is unavailable in this workspace.]") {
		t.Fatalf("untrusted resumed turn did not mask historical guidance: %s", lastBody)
	}
}

func TestPlanModeTransitionsKeepWirePrefixImmutable(t *testing.T) {
	for _, api := range []string{"chat", "responses", "anthropic"} {
		t.Run(api, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("OPENAI_API_KEY", "fake")
			root := t.TempDir()
			writeMockProvider(t, root)
			installPlanPlugin(t, root)
			if err := os.WriteFile(filepath.Join(root, "readme.txt"), []byte("plan-mode-readable\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			step := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				step++
				switch step {
				case 1:
					// Turn 1 (default mode): plain answer.
					fmt.Fprint(w, wireTextSSE(api, "turn 1 default ok"))
				case 2:
					// Turn 2 (plan mode): model attempts forbidden write call -> must be denied without mutating fs.
					fmt.Fprint(w, wireToolCallSSE(api, "call_write_plan", "write", `{"path":"forbidden.txt","content":"nope"}`))
				case 3:
					// Turn 2 step 2 (plan mode): model falls back to read-only read -> must succeed.
					fmt.Fprint(w, wireToolCallSSE(api, "call_read_plan", "read", `{"path":"readme.txt"}`))
				case 4:
					// Turn 2 step 3 (plan mode): final text.
					fmt.Fprint(w, wireTextSSE(api, "turn 2 plan ok"))
				case 5:
					// Turn 3 (back in default mode): write now succeeds.
					fmt.Fprint(w, wireToolCallSSE(api, "call_write_default", "write", `{"path":"allowed.txt","content":"ok"}`))
				default:
					fmt.Fprint(w, wireTextSSE(api, "turn 3 default ok"))
				}
			}))
			defer srv.Close()
			t.Setenv("OPENAI_BASE_URL", srv.URL)

			a, err := Setup(Params{WorkspaceTrust: "trust", Root: root, API: api, Mode: "auto", MaxSteps: 5})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Store.Close() }()

			var traces []llm.RequestTrace
			var toolEnds []agent.Event
			a.Cfg.OnEvent = func(e agent.Event) {
				if e.Request != nil {
					traces = append(traces, *e.Request)
				}
				if e.Kind == agent.EventToolEnd {
					toolEnds = append(toolEnds, e)
				}
			}
			r := &Runner{App: a, Print: func(string, ...any) {}}
			ctx := context.Background()

			// Turn 1: default mode.
			r.Handle(ctx, "initial default turn")
			if r.LastErr != nil {
				t.Fatalf("turn 1 err=%v", r.LastErr)
			}

			// Enter plan mode via /plan and run Turn 2.
			r.Handle(ctx, "/plan")
			if a.ToolMode() != agent.ToolModePlan {
				t.Fatalf("expected plan mode, got %q", a.ToolMode())
			}
			r.Handle(ctx, "explore in plan mode")
			if r.LastErr != nil {
				t.Fatalf("turn 2 err=%v", r.LastErr)
			}
			if _, statErr := os.Stat(filepath.Join(root, "forbidden.txt")); !os.IsNotExist(statErr) {
				t.Fatal("plan mode allowed write to create forbidden.txt")
			}

			// Exit plan mode via /execute and run Turn 3.
			r.Handle(ctx, "/execute")
			if a.ToolMode() != agent.ToolModeDefault {
				t.Fatalf("expected default mode, got %q", a.ToolMode())
			}
			r.Handle(ctx, "apply in default mode")
			if r.LastErr != nil {
				t.Fatalf("turn 3 err=%v", r.LastErr)
			}
			if data, readErr := os.ReadFile(filepath.Join(root, "allowed.txt")); readErr != nil || string(data) != "ok" {
				t.Fatalf("default mode write failed: data=%q err=%v", string(data), readErr)
			}

			// Verify tool execution outcomes: write denied in plan, read allowed in plan, write allowed in default.
			if len(toolEnds) != 3 {
				t.Fatalf("got %d tool ends, want 3: %+v", len(toolEnds), toolEnds)
			}
			if toolEnds[0].ToolName != "write" || toolEnds[0].ToolErr == nil || !strings.Contains(toolEnds[0].ToolOutput, "plan mode") {
				t.Fatalf("expected plan-mode write denial, got %+v", toolEnds[0])
			}
			if toolEnds[1].ToolName != "read" || toolEnds[1].ToolErr != nil || !strings.Contains(toolEnds[1].ToolOutput, "plan-mode-readable") {
				t.Fatalf("expected plan-mode read to succeed, got %+v", toolEnds[1])
			}
			if toolEnds[2].ToolName != "write" || toolEnds[2].ToolErr != nil {
				t.Fatalf("expected default-mode write to succeed, got %+v", toolEnds[2])
			}

			// Verify every single wire request across default -> plan -> default kept SystemHash,
			// ToolsHash, and append-only message prefix completely immutable.
			if len(traces) != 6 {
				t.Fatalf("got %d traces, want 6", len(traces))
			}
			for i := 1; i < len(traces); i++ {
				if traces[i].SystemHash != traces[0].SystemHash || traces[i].SystemChanged {
					t.Fatalf("trace[%d] changed SystemHash: got %q want %q", i, traces[i].SystemHash, traces[0].SystemHash)
				}
				if traces[i].ToolsHash != traces[0].ToolsHash || traces[i].ToolsChanged {
					t.Fatalf("trace[%d] changed ToolsHash: got %q want %q", i, traces[i].ToolsHash, traces[0].ToolsHash)
				}
				if traces[i].Relation != "append" || traces[i].SharedMessages != len(traces[i-1].MessageHashes) {
					t.Fatalf("trace[%d] broke append-only prefix: prev=%+v cur=%+v", i, traces[i-1], traces[i])
				}
			}
		})
	}
}
