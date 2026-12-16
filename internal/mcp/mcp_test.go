package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nook/internal/mcp"
	"nook/internal/tools"
)

// TestHelperMCPStdioServer acts as a real subprocess stdio MCP server when
// invoked with NOOK_TEST_MCP_STDIO=1.
func TestHelperMCPStdioServer(t *testing.T) {
	if os.Getenv("NOOK_TEST_MCP_STDIO") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // notification
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"serverInfo":      map[string]any{"name": "mock-stdio", "version": "1.0"},
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})
		case "tools/list":
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if pagesRaw := os.Getenv("MCP_TOOLS_PAGES_JSON"); pagesRaw != "" {
				var pages map[string]json.RawMessage
				if err := json.Unmarshal([]byte(pagesRaw), &pages); err == nil {
					if result, ok := pages[p.Cursor]; ok {
						_ = enc.Encode(map[string]any{
							"jsonrpc": "2.0",
							"id":      req.ID,
							"result":  result,
						})
						continue
					}
				}
			}
			if p.Cursor == "" {
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        "echo",
							"description": "Echo text back",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"text": map[string]any{"type": "string"},
								},
								"required": []string{"text"},
							},
						}},
						"nextCursor": "page-2",
					},
				})
			} else {
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        "fail_tool",
							"description": "Always returns isError",
						}},
					},
				})
			}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "echo":
				if marker := os.Getenv("MCP_CRASH_ONCE_MARKER"); marker != "" {
					if _, err := os.Stat(marker); os.IsNotExist(err) {
						_ = os.WriteFile(marker, []byte("crashed"), 0o600)
						os.Exit(1)
					}
				}
				prefix := os.Getenv("ECHO_PREFIX")
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{
							{"type": "text", "text": prefix + fmt.Sprint(p.Arguments["text"])},
						},
					},
				})
			case "fail_tool":
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]any{
							{"type": "text", "text": "boom from stdio"},
						},
					},
				})
			}
		}
	}
	os.Exit(0)
}

func TestMCPStdioAndHTTPManagerEndToEnd(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "secret-token")

	var deleteCalled atomic.Bool
	var sawSessionID atomic.Bool
	var sawAuthHeader atomic.Bool
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer secret-token" {
			sawAuthHeader.Store(true)
		}
		if r.Method == http.MethodDelete {
			if r.Header.Get("Mcp-Session-Id") == "sess-42" {
				deleteCalled.Store(true)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Header.Get("Mcp-Session-Id") == "sess-42" {
			sawSessionID.Store(true)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-42")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})
		case "tools/list":
			// Return Streamable HTTP SSE response to verify SSE framing!
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "sum",
						"description": "Add a and b",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"a": map[string]any{"type": "number"},
								"b": map[string]any{"type": "number"},
							},
						},
					}},
				},
			})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		case "tools/call":
			var p struct {
				Name      string             `json:"name"`
				Arguments map[string]float64 `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("%.0f", p.Arguments["a"]+p.Arguments["b"])},
					},
				},
			})
		}
	}))
	defer httpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mgr := mcp.Connect(ctx, map[string]mcp.ServerConfig{
		"local": {
			Command: os.Args[0],
			Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
			Env: map[string]string{
				"NOOK_TEST_MCP_STDIO": "1",
				"ECHO_PREFIX":         "hi:",
			},
		},
		"remote": {
			URL: httpSrv.URL,
			Headers: map[string]string{
				"Authorization": "Bearer $MCP_AUTH_TOKEN",
			},
		},
		"skipped": {
			Command:  "/nonexistent/should-not-run",
			Disabled: true,
		},
	}, t.TempDir())

	if errs := mgr.Errors(); len(errs) != 0 {
		t.Fatalf("unexpected mcp connect errors: %v", errs)
	}

	defs := mgr.ToolDefs()
	if len(defs) != 3 {
		t.Fatalf("discovered %d tools, want 3 (echo, fail_tool, sum): %+v", len(defs), defs)
	}

	// Dispatch through tools.Executor end-to-end!
	exec := &tools.Executor{Root: t.TempDir(), MCP: mgr}

	res, err := exec.Dispatch(ctx, "mcp__local__echo", `{"text":"world"}`)
	if err != nil || res.Text != "hi:world" {
		t.Fatalf("mcp__local__echo = (%q, %v), want (\"hi:world\", nil)", res.Text, err)
	}

	_, err = exec.Dispatch(ctx, "mcp__local__fail_tool", `{}`)
	if err == nil || !strings.Contains(err.Error(), "boom from stdio") {
		t.Fatalf("mcp__local__fail_tool err = %v, want boom from stdio", err)
	}

	res, err = exec.Dispatch(ctx, "mcp__remote__sum", `{"a":19,"b":23}`)
	if err != nil || res.Text != "42" {
		t.Fatalf("mcp__remote__sum = (%q, %v), want (\"42\", nil)", res.Text, err)
	}

	if !sawAuthHeader.Load() {
		t.Fatal("HTTP transport did not expand Authorization header")
	}
	if !sawSessionID.Load() {
		t.Fatal("HTTP transport did not send Mcp-Session-Id after initialize")
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close() = %v", err)
	}
	if !deleteCalled.Load() {
		t.Fatal("HTTP transport did not send DELETE on Close()")
	}
}

func TestMCPStdioAutoReconnectOnCrash(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := t.TempDir() + "/crashed-once"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mgr := mcp.Connect(ctx, map[string]mcp.ServerConfig{
		"flaky": {
			Command: exe,
			Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
			Env: map[string]string{
				"NOOK_TEST_MCP_STDIO":   "1",
				"ECHO_PREFIX":           "restarted:",
				"MCP_CRASH_ONCE_MARKER": marker,
			},
			TimeoutSeconds: 10,
		},
	}, t.TempDir())
	defer mgr.Close()

	if errs := mgr.Errors(); len(errs) != 0 {
		t.Fatalf("unexpected connect errors: %v", errs)
	}

	// First call crashes the server; Manager must reconnect and succeed transparently.
	out, err := mgr.Call(ctx, "mcp__flaky__echo", `{"text":"alive"}`)
	if err != nil || out != "restarted:alive" {
		t.Fatalf("Call after crash = (%q, %v), want (\"restarted:alive\", nil)", out, err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("expected crash marker to prove server actually crashed once: %v", statErr)
	}
	// Subsequent call on the reconnected client also succeeds.
	out, err = mgr.Call(ctx, "mcp__flaky__echo", `{"text":"again"}`)
	if err != nil || out != "restarted:again" {
		t.Fatalf("second Call = (%q, %v), want (\"restarted:again\", nil)", out, err)
	}
}

func TestMCPManagerDeterministicToolOrderingAndSchemas(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Run A: server "alpha" returns tools in order [zebra, middle] on page 1 and [alpha] on page 2,
	// with inputSchema keys in unsorted order; server "beta" returns [zeta, beta].
	alphaPagesA := `{
		"": {
			"tools": [
				{
					"name": "zebra",
					"description": "Zebra tool",
					"inputSchema": {
						"type": "object",
						"required": ["z", "a"],
						"properties": {
							"z": {"description": "last", "type": "string"},
							"a": {"type": "object", "properties": {"b": {"type": "number"}, "a": {"type": "boolean"}}}
						}
					}
				},
				{
					"name": "middle",
					"description": "Middle tool",
					"inputSchema": {"type": "object", "properties": {}}
				}
			],
			"nextCursor": "p2"
		},
		"p2": {
			"tools": [
				{
					"name": "alpha",
					"description": "Alpha tool"
				}
			]
		}
	}`
	betaPagesA := `{
		"": {
			"tools": [
				{"name": "zeta", "description": "Zeta tool", "inputSchema": {"type": "object", "properties": {"y": {"type": "string"}, "x": {"type": "integer"}}}},
				{"name": "beta", "description": "Beta tool", "inputSchema": null}
			]
		}
	}`

	// Run B: exact same tools returned in completely different orders, pagination splits,
	// and raw JSON inputSchema key orders.
	alphaPagesB := `{
		"": {
			"tools": [
				{
					"name": "alpha",
					"description": "Alpha tool",
					"inputSchema": null
				}
			],
			"nextCursor": "p2"
		},
		"p2": {
			"tools": [
				{
					"name": "middle",
					"description": "Middle tool",
					"inputSchema": {"properties": {}, "type": "object"}
				},
				{
					"name": "zebra",
					"description": "Zebra tool",
					"inputSchema": {
						"properties": {
							"a": {"properties": {"a": {"type": "boolean"}, "b": {"type": "number"}}, "type": "object"},
							"z": {"type": "string", "description": "last"}
						},
						"required": ["z", "a"],
						"type": "object"
					}
				}
			]
		}
	}`
	betaPagesB := `{
		"": {
			"tools": [
				{"name": "beta", "description": "Beta tool"},
				{"name": "zeta", "description": "Zeta tool", "inputSchema": {"properties": {"x": {"type": "integer"}, "y": {"type": "string"}}, "type": "object"}}
			]
		}
	}`

	connectRun := func(alphaPages, betaPages string) *mcp.Manager {
		mgr := mcp.Connect(ctx, map[string]mcp.ServerConfig{
			"beta": {
				Command: exe,
				Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
				Env: map[string]string{
					"NOOK_TEST_MCP_STDIO":  "1",
					"MCP_TOOLS_PAGES_JSON": betaPages,
				},
			},
			"alpha": {
				Command: exe,
				Args:    []string{"-test.run=^TestHelperMCPStdioServer$"},
				Env: map[string]string{
					"NOOK_TEST_MCP_STDIO":  "1",
					"MCP_TOOLS_PAGES_JSON": alphaPages,
				},
			},
		}, t.TempDir())
		if errs := mgr.Errors(); len(errs) != 0 {
			mgr.Close()
			t.Fatalf("unexpected connect errors: %v", errs)
		}
		return mgr
	}

	mgrA := connectRun(alphaPagesA, betaPagesA)
	defer mgrA.Close()
	mgrB := connectRun(alphaPagesB, betaPagesB)
	defer mgrB.Close()

	defsA := mgrA.ToolDefs()
	defsB := mgrB.ToolDefs()

	wantOrder := []string{
		"mcp__alpha__alpha",
		"mcp__alpha__middle",
		"mcp__alpha__zebra",
		"mcp__beta__beta",
		"mcp__beta__zeta",
	}
	if len(defsA) != len(wantOrder) {
		t.Fatalf("len(defsA) = %d, want %d: %+v", len(defsA), len(wantOrder), defsA)
	}
	for i, want := range wantOrder {
		if defsA[i].Function.Name != want {
			t.Fatalf("defsA[%d].Name = %q, want %q", i, defsA[i].Function.Name, want)
		}
	}

	wireA, err := json.Marshal(defsA)
	if err != nil {
		t.Fatalf("marshal defsA: %v", err)
	}
	wireB, err := json.Marshal(defsB)
	if err != nil {
		t.Fatalf("marshal defsB: %v", err)
	}
	if !bytes.Equal(wireA, wireB) {
		t.Fatalf("ToolDefs wire JSON differs across runs:\n--- A ---\n%s\n--- B ---\n%s", wireA, wireB)
	}

	// Verify nested schema parameters for mcp__alpha__zebra are canonicalized with sorted keys.
	wantZebraSchema := `{"properties":{"a":{"properties":{"a":{"type":"boolean"},"b":{"type":"number"}},"type":"object"},"z":{"description":"last","type":"string"}},"required":["z","a"],"type":"object"}`
	if got := string(defsA[2].Function.Parameters); got != wantZebraSchema {
		t.Fatalf("zebra schema not canonical:\ngot:  %s\nwant: %s", got, wantZebraSchema)
	}
}
