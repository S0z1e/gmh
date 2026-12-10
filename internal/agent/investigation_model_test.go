package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"minimalharness/internal/approvalmode"
	"minimalharness/internal/config"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

const anthropicFinding = `data: {"type":"message_start","message":{"usage":{"input_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"finding"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

data: {"type":"message_stop"}

`

func clearPriceEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"OPENAI_BASE_URL", "OPENAI_CONTEXT_LIMIT", "ANTHROPIC_MAX_TOKENS", "OPENAI_API_KEY",
		"OPENAI_PRICE_INPUT_PER_MTOK", "OPENAI_PRICE_OUTPUT_PER_MTOK", "OPENAI_PRICE_CACHED_PER_MTOK",
		"OPENAI_PRICE_CACHE_WRITE_PER_MTOK", "OPENAI_PRICE_PEAK_INPUT_PER_MTOK", "OPENAI_PRICE_PEAK_OUTPUT_PER_MTOK",
		"OPENAI_PRICE_PEAK_CACHED_PER_MTOK", "OPENAI_PRICE_SOURCE",
	} {
		t.Setenv(key, "")
	}
}

func installInvestigationConfig(t *testing.T, root, global, project string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".minimal-harness")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	if project != "" {
		if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(project), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func providerJSON(base, investigation, models string) string {
	extra := ""
	if investigation != "" {
		extra = fmt.Sprintf(`,"investigationModel":%q`, investigation)
	}
	return fmt.Sprintf(`{"baseUrl":%q,"api":"chat","apiKey":"test-key"%s,"models":[%s]}`, base, extra, models)
}

func globalConfig(active, other string) string {
	if other == "" {
		other = `{"baseUrl":"https://other.example/v1","api":"chat","apiKey":"other-key","models":[{"id":"reader-small"}]}`
	}
	return fmt.Sprintf(`{"defaultProvider":"active","providers":{"active":%s,"other":%s}}`, active, other)
}

type scriptedRequest struct {
	path, body, model, auth string
}

func scriptedServer(t *testing.T, reply func(i int, req scriptedRequest) (int, string)) (*httptest.Server, *[]scriptedRequest) {
	t.Helper()
	var mu sync.Mutex
	calls := []scriptedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(data, &payload)
		req := scriptedRequest{path: r.URL.Path, body: string(data), model: payload.Model, auth: r.Header.Get("Authorization")}
		mu.Lock()
		i := len(calls)
		calls = append(calls, req)
		mu.Unlock()
		status, body := reply(i, req)
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func parentRates() llm.Rates {
	return llm.Rates{
		Configured: true, Complete: true, InputConfigured: true, OutputConfigured: true,
		CachedConfigured: true, CacheWriteConfigured: true,
		InputPerMTok: 1, OutputPerMTok: 10, CachedPerMTok: 1, Source: "parent rates",
	}
}

func prepareParent(t *testing.T, policy *turnbudget.Policy, base string) *Config {
	t.Helper()
	c := subtaskConfig(t, policy)
	clearPriceEnv(t)
	c.ProviderName = "active"
	c.Exec.ImageInput = true
	c.Client = &llm.Client{API: "chat", APIKey: "parent-key", Provider: "active", Model: "reasoner", BaseURL: base, MaxTokens: 100}
	c.UsageRates = parentRates()
	return c
}

func TestDelegateSchemaHasNoModelArgument(t *testing.T) {
	var schema string
	for _, def := range ToolDefs() {
		if def.Function.Name == tools.DelegateTool {
			schema = string(def.Function.Parameters)
		}
	}
	if schema == "" || strings.Contains(schema, `"model"`) || !strings.Contains(schema, `"additionalProperties":false`) {
		t.Fatalf("delegate schema = %s", schema)
	}
	c := &Config{Tools: ToolDefs()}
	if err := c.validateArgs(tools.DelegateTool, `{"task":"trace","context":"","model":"reader-small"}`); err == nil {
		t.Fatal("accepted a model argument")
	}
}

func TestInvestigationModelRoutesSelectedChild(t *testing.T) {
	const childModel = `{"id":"reader-small","api":"anthropic-messages","maxTokens":40,"contextWindow":4096,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":0,"cacheWrite":1}}`
	const parentModel = `{"id":"reasoner","maxTokens":100,"contextWindow":8000,"input":["text","image"],"cost":{"input":1,"output":10,"cacheRead":0,"cacheWrite":0}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		switch i {
		case 0:
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":"cli flag"}`)
		case 1:
			if req.model != "reader-small" || !strings.Contains(req.path, "/messages") || !strings.Contains(req.body, `"max_tokens":40`) {
				t.Errorf("child request path=%s model=%s", req.path, req.model)
			}
			if strings.Contains(req.body, `"name":"delegate"`) || strings.Contains(req.body, `"name":"bash"`) || !strings.Contains(req.body, `"name":"read"`) {
				t.Errorf("child tools = %s", req.body)
			}
			return 200, anthropicFinding
		default:
			if req.model != "reasoner" || !strings.Contains(req.path, "/chat/completions") || !strings.Contains(req.body, `"max_tokens":100`) || !strings.Contains(req.body, "finding") {
				t.Errorf("parent follow-up model=%s path=%s", req.model, req.path)
			}
			return 200, textSSE("parent done")
		}
	})
	c := prepareParent(t, nil, srv.URL)
	parentClient := c.Client
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", parentModel+","+childModel), ""), "")
	choice, err := c.resolveInvestigation()
	if err != nil || choice.inherit || choice.client.Model != "reader-small" || choice.client.API != "anthropic" || choice.client.MaxTokens != 40 ||
		choice.contextLimit != 4096 || choice.imageInput || choice.client == parentClient {
		t.Fatalf("choice=%+v client=%+v err=%v", choice, choice.client, err)
	}
	if parentClient.Model != "reasoner" || parentClient.API != "chat" || parentClient.MaxTokens != 100 || parentClient.BaseURL != srv.URL {
		t.Fatalf("parent client changed: %+v", parentClient)
	}
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "Delegate tracing where the CLI parses -max-steps"}})
	if err != nil || text != "parent done" || len(*calls) != 3 || (*calls)[0].model != "reasoner" || (*calls)[1].model != "reader-small" || (*calls)[2].model != "reasoner" {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	if c.Client != parentClient || c.Exec.ImageInput != true {
		t.Fatal("parent client or image support changed")
	}
	r := savedSubtask(t, c)
	if r.Status != "completed" || !strings.Contains(r.Result, "finding") {
		t.Fatalf("receipt %+v", r)
	}
}

func TestInvestigationModelInheritsParentAndOriginalSchema(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"]},{"id":"reader-small","maxTokens":40,"input":["text"]}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		switch i {
		case 0:
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
		case 1:
			if req.model != "reasoner" || !strings.Contains(req.body, "read-only investigation") || strings.Contains(req.body, `"name":"delegate"`) || !strings.Contains(req.body, `"name":"read"`) {
				t.Errorf("inherited child model=%s", req.model)
			}
			return 200, textSSE("finding")
		default:
			return 200, textSSE("parent done")
		}
	})
	c := prepareParent(t, nil, srv.URL)
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "", models), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || len(*calls) != 3 {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	for _, call := range *calls {
		if call.model != "reasoner" {
			t.Fatalf("request used %s", call.model)
		}
	}
}

func TestInvestigationModelLocalFailuresMakeNoChildRequest(t *testing.T) {
	const parentModel = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":0,"cacheWrite":0}}`
	const pricedChild = `{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":0,"cacheWrite":0}}`
	const unpricedChild = `{"id":"reader-small","maxTokens":40,"input":["text"]}`
	const otherBase = `{"id":"reader-small","baseUrl":"https://other.example/v1","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":0,"cacheWrite":0}}`
	for _, tc := range []struct {
		name, models, investigation, project, reason string
		untrusted, flat                              bool
		policy                                       *turnbudget.Policy
		childRuns                                    bool
	}{
		{name: "unknown id on another provider", models: parentModel, investigation: "reader-small", reason: reasonModelUnavailable},
		{name: "unknown id without a models list", flat: true, investigation: "reader-small", reason: reasonModelUnavailable},
		{name: "different base URL", models: parentModel + "," + otherBase, investigation: "reader-small", reason: reasonModelUnavailable},
		{name: "untrusted project override", models: parentModel + "," + pricedChild, project: `{"providers":{"active":{"investigationModel":"reader-small"}}}`, untrusted: true, childRuns: true},
		{name: "missing rates under a dollar cap", models: parentModel + "," + unpricedChild, investigation: "reader-small", reason: reasonPricingUnavailable, policy: &turnbudget.Policy{MaxCostUSD: capUSD(2)}},
		{name: "unpriced model without a dollar cap", models: parentModel + "," + unpricedChild, investigation: "reader-small", childRuns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
				if strings.Contains(req.body, "read-only investigation") {
					return 200, textSSE("finding")
				}
				if i == 0 {
					return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
				}
				return 200, textSSE("parent done")
			})
			c := prepareParent(t, tc.policy, srv.URL)
			c.Exec.UntrustedWorkspace = tc.untrusted
			active := providerJSON(srv.URL, tc.investigation, tc.models)
			if tc.flat {
				active = fmt.Sprintf(`{"baseUrl":%q,"api":"chat","apiKey":"test-key","model":"reasoner","investigationModel":%q}`, srv.URL, tc.investigation)
			}
			installInvestigationConfig(t, c.Exec.Root, globalConfig(active, ""), tc.project)
			text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
			if err != nil || text != "parent done" {
				t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
			}
			want := 2
			if tc.childRuns {
				want = 3
			}
			if len(*calls) != want {
				t.Fatalf("requests=%d, want %d", len(*calls), want)
			}
			for _, call := range *calls {
				if !tc.childRuns && call.model == "reader-small" {
					t.Fatalf("child model was contacted: %s", call.body)
				}
			}
			r := savedSubtask(t, c)
			if tc.reason != "" {
				if r.Status != "failed" || r.Reason != tc.reason || r.Provider != "active" || r.Model != "reader-small" || r.Transcript == "" {
					t.Fatalf("receipt %+v", r)
				}
				if !strings.Contains((*calls)[len(*calls)-1].body, tc.reason) {
					t.Fatal("parent did not receive the failure")
				}
			} else if tc.untrusted {
				if (*calls)[1].model != "reasoner" || strings.Contains((*calls)[1].body, `"model":"reader-small"`) {
					t.Fatalf("untrusted project selected %+v", (*calls)[1])
				}
			} else if (*calls)[1].model != "reader-small" {
				t.Fatalf("unpriced child model = %s", (*calls)[1].model)
			}
			if tc.name == "unpriced model without a dollar cap" {
				rows := journalAttempts(t, c.Session)
				var child *session.UsageAttempt
				for i := range rows {
					if rows[i].Request.Model == "reader-small" {
						child = &rows[i]
					}
				}
				if child == nil || child.EstimateUSD != nil || child.ExactEstimateUSD != "" {
					t.Fatalf("missing cost evidence: %+v", rows)
				}
			}
			before := len(*calls)
			if err := c.Session.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := session.Open(c.Session.ID, session.OpenOptions{Existing: true, Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			history, err := reopened.Load()
			if err != nil {
				t.Fatal(err)
			}
			restored := subtaskReceipt(t, history)
			if restored.Text() != r.Text() || len(*calls) != before {
				t.Fatalf("reopen dispatched or changed the receipt: %+v calls=%d", restored, len(*calls))
			}
		})
	}
}

func TestInvestigationModelRemoteRejectionKeepsAttempt(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":0,"cacheWrite":0}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":0,"cacheWrite":0}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		switch i {
		case 0:
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
		case 1:
			if req.model != "reader-small" {
				t.Errorf("rejected model = %s", req.model)
			}
			return http.StatusNotFound, `{"error":{"message":"no such model","type":"invalid_request_error","code":"model_not_found"}}`
		default:
			if !strings.Contains(req.body, reasonModelUnavailable) {
				t.Errorf("parent follow-up lost the rejection")
			}
			return 200, textSSE("parent done")
		}
	})
	c := prepareParent(t, nil, srv.URL)
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || len(*calls) != 3 {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	r := savedSubtask(t, c)
	if r.Status != "failed" || r.Reason != reasonModelUnavailable || r.Provider != "active" || r.Model != "reader-small" {
		t.Fatalf("receipt %+v", r)
	}
	rows := journalAttempts(t, c.Session)
	var rejected bool
	for _, row := range rows {
		if row.Request.Model == "reader-small" && row.Request.Outcome == "error" && row.Request.StatusCode == http.StatusNotFound {
			rejected = true
		}
	}
	if !rejected {
		t.Fatalf("journal lost the rejection: %+v", rows)
	}
	if err := c.Session.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open(c.Session.ID, session.OpenOptions{Existing: true, Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	history, err := reopened.Load()
	if err != nil {
		t.Fatal(err)
	}
	if restored := subtaskReceipt(t, history); restored.Text() != r.Text() || len(*calls) != 3 {
		t.Fatalf("reopen changed the receipt or dispatched: %+v", restored)
	}
}

func TestInvestigationModelApprovalUsesParentModel(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		switch i {
		case 0:
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"inspect Git status","context":""}`)
		case 1:
			if req.model != "reader-small" {
				t.Errorf("child model = %s", req.model)
			}
			return 200, toolCallSSE("status", tools.GitStatusTool, "{}")
		case 2:
			if req.model != "reasoner" || !strings.Contains(req.body, "arguments_json") {
				t.Errorf("approval model=%s", req.model)
			}
			return 200, textSSE("APPROVE")
		case 3:
			if req.model != "reader-small" {
				t.Errorf("child follow-up model = %s", req.model)
			}
			return 200, textSSE("finding")
		default:
			if req.model != "reasoner" {
				t.Errorf("parent model = %s", req.model)
			}
			return 200, textSSE("parent done")
		}
	})
	c := budgetConfig(t, nil)
	if out, err := exec.Command("git", "-C", c.Exec.Root, "init", "-b", "child-status").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	openSubtaskTestSession(t, c)
	clearPriceEnv(t)
	c.ProviderName = "active"
	c.Exec.ImageInput = true
	c.Client = &llm.Client{API: "chat", APIKey: "parent-key", Provider: "active", Model: "reasoner", BaseURL: srv.URL, MaxTokens: 100}
	c.UsageRates = parentRates()
	c.SetApprovalMode(approvalmode.ApproveForMe)
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "inspect the repository"}})
	if err != nil || text != "parent done" || len(*calls) != 5 {
		var modelsSeen []string
		for _, call := range *calls {
			modelsSeen = append(modelsSeen, call.model)
		}
		t.Fatalf("text=%q calls=%v err=%v", text, modelsSeen, err)
	}
	rows := journalAttempts(t, c.Session)
	var childBilled, parentReview bool
	for _, row := range rows {
		if row.Request.Model == "reader-small" && row.RateSource == "config active/reader-small" {
			childBilled = true
		}
		if row.Request.Model == "reasoner" && row.Operation == "Subtask approval_review" && row.RateSource == "parent rates" {
			parentReview = true
		}
	}
	if !childBilled || !parentReview {
		t.Fatalf("charging: %+v", rows)
	}
}

func TestInvestigationModelCancellationCoversSelectedModel(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":0,"cacheWrite":0}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":0,"cacheWrite":0}}`
	for _, scoped := range []bool{false, true} {
		name := "parent cancellation"
		if scoped {
			name = "invocation cancellation"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var mu sync.Mutex
			var calls []string
			var id string
			var c *Config
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(data, &payload)
				mu.Lock()
				i := len(calls)
				calls = append(calls, payload.Model)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				switch i {
				case 0:
					fmt.Fprint(w, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`))
				case 1:
					if payload.Model != "reader-small" {
						t.Errorf("in-flight model = %s", payload.Model)
					}
					mu.Lock()
					invocation := id
					mu.Unlock()
					if scoped {
						if invocation == "" || !c.CancelSubtask(invocation) {
							t.Errorf("invocation %q was not cancelled", invocation)
						}
					} else {
						cancel()
					}
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
						t.Error("selected model request was not cancelled")
					}
				default:
					if !strings.Contains(string(data), "abort") && !strings.Contains(string(data), "cancelled") {
						t.Errorf("parent did not observe cancellation: %s", data)
					}
					fmt.Fprint(w, textSSE("parent done"))
				}
			}))
			defer srv.Close()
			c = prepareParent(t, nil, srv.URL)
			c.OnEvent = func(e Event) {
				if e.Kind == EventSubtaskStarted {
					mu.Lock()
					id = e.InvocationID
					mu.Unlock()
				}
			}
			installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
			text, _, err := c.Run(ctx, []llm.Message{{Role: "user", Content: "investigate"}})
			mu.Lock()
			seen := append([]string(nil), calls...)
			mu.Unlock()
			if scoped {
				if err != nil || text != "parent done" || len(seen) != 3 || seen[1] != "reader-small" {
					t.Fatalf("text=%q calls=%v err=%v", text, seen, err)
				}
				if r := savedSubtask(t, c); r.Status != "cancelled" {
					t.Fatalf("receipt %+v", r)
				}
			} else if err == nil || len(seen) < 2 || seen[1] != "reader-small" {
				t.Fatalf("parent cancel calls=%v err=%v", seen, err)
			}
		})
	}
}

func TestModelRejectionUsesStructuredCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "unsupported model", err: &llm.APIError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"model is not supported","type":"invalid_request_error","code":"unsupported_model"}}`}, want: true},
		{name: "forbidden model", err: &llm.APIError{StatusCode: http.StatusForbidden, Body: `{"error":{"message":"model is not allowed","type":"invalid_request_error","code":"model_not_available"}}`}, want: true},
		{name: "stream model", err: &llm.StreamError{Type: "not_found_error", Code: "model_not_found", Message: "missing"}, want: true},
		{name: "route 404", err: &llm.APIError{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: "404 page not found"}, want: false},
		{name: "structured route", err: &llm.APIError{StatusCode: http.StatusNotFound, Body: `{"error":{"message":"unknown route","type":"invalid_request_error","code":"unknown_route"}}`}, want: false},
		{name: "generic not_found_error", err: &llm.APIError{StatusCode: http.StatusNotFound, Body: `{"error":{"message":"missing route","type":"not_found_error"}}`}, want: false},
		{name: "numeric code alone", err: &llm.APIError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"bad request","type":"invalid_request_error","code":400}}`}, want: false},
		{name: "param and unknown model", err: &llm.APIError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"unknown model","type":"invalid_request_error","param":"model","code":400}}`}, want: true},
		{name: "param model", err: &llm.APIError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"bad request","type":"invalid_request_error","param":"model","code":400}}`}, want: true},
		{name: "anthropic model message", err: &llm.APIError{StatusCode: http.StatusNotFound, Body: `{"type":"error","error":{"type":"not_found_error","message":"model: reader-small"}}`}, want: true},
		{name: "tool schema mentions model", err: &llm.APIError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"Invalid tool schema for model: reader-small","type":"invalid_request_error","param":"tools","code":400}}`}, want: false},
		{name: "model code wins over tool param", err: &llm.APIError{StatusCode: http.StatusBadRequest, Body: `{"error":{"message":"Invalid tool schema for model: reader-small","type":"invalid_request_error","param":"tools","code":"model_not_found"}}`}, want: true},
		{name: "stream param", err: &llm.StreamError{Type: "not_found_error", Message: "missing route", Param: "model"}, want: true},
		{name: "stream tool param", err: &llm.StreamError{Type: "invalid_request_error", Message: "Invalid tool schema for model: reader-small", Param: "tools"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if modelRejected(tc.err) != tc.want {
				t.Fatalf("modelRejected = %v", modelRejected(tc.err))
			}
		})
	}
}

func TestInvestigationModelStaysOnParentProvider(t *testing.T) {
	const parentModel = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}}`
	const alphaChild = `{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	const betaChild = `{"id":"beta-reader","maxTokens":40,"input":["text"],"cost":{"input":3,"output":4,"cacheRead":3,"cacheWrite":3}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "read-only investigation") {
			if req.model != "reader-small" || req.auth != "Bearer alpha-key" {
				t.Errorf("child model=%s auth=%s", req.model, req.auth)
			}
			return 200, textSSE("finding")
		}
		if i == 0 {
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
		}
		return 200, textSSE("parent done")
	})
	c := prepareParent(t, nil, srv.URL)
	c.ProviderName = "alpha"
	c.Client.Provider = "alpha"
	cfg := fmt.Sprintf(`{"defaultProvider":"beta","providers":{"alpha":%s,"beta":%s}}`,
		fmt.Sprintf(`{"baseUrl":%q,"api":"chat","apiKey":"alpha-key","investigationModel":"reader-small","models":[%s,%s]}`, srv.URL, parentModel, alphaChild),
		fmt.Sprintf(`{"baseUrl":%q,"api":"chat","apiKey":"beta-key","investigationModel":"beta-reader","models":[%s,%s]}`, srv.URL, parentModel, betaChild))
	installInvestigationConfig(t, c.Exec.Root, cfg, "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || len(*calls) != 3 {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	if (*calls)[0].auth != "Bearer parent-key" || (*calls)[0].model != "reasoner" || (*calls)[1].model != "reader-small" || (*calls)[2].model != "reasoner" {
		t.Fatalf("requests=%+v", *calls)
	}
	for _, call := range *calls {
		if call.model == "beta-reader" || call.auth == "Bearer beta-key" {
			t.Fatalf("crossed onto the new default: %+v", call)
		}
	}
}

func TestInvestigationModelLeavesBackgroundOnParent(t *testing.T) {
	const parentModel = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}}`
	const childModel = `{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	for _, tc := range []struct {
		name, models, investigation string
	}{
		{name: "configured model", models: parentModel + "," + childModel, investigation: "reader-small"},
		{name: "unknown model", models: parentModel, investigation: "missing-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
				if strings.Contains(req.body, "read-only investigation") {
					return 200, textSSE("finding")
				}
				if strings.Contains(req.body, reasonModelUnavailable) || strings.Contains(req.body, "finding") {
					return 200, textSSE("parent done")
				}
				if strings.Contains(req.body, `"role":"tool"`) {
					return 200, textSSE("waiting")
				}
				return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":"","background":true}`)
			})
			c := prepareParent(t, nil, srv.URL)
			installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, tc.investigation, tc.models), ""), "")
			text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
			if err != nil || text != "parent done" {
				t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
			}
			var child int
			for _, call := range *calls {
				if call.model == "reader-small" || call.model == "missing-model" {
					t.Fatalf("background contacted %s", call.model)
				}
				if strings.Contains(call.body, "read-only investigation") {
					child++
					if call.model != "reasoner" {
						t.Fatalf("background model = %s", call.model)
					}
				}
			}
			if child != 1 {
				t.Fatalf("child requests=%d calls=%d", child, len(*calls))
			}
			history, err := c.Session.Load()
			if err != nil {
				t.Fatal(err)
			}
			var receipt session.SubtaskResult
			var n int
			for _, m := range history {
				if m.Role == "user" && m.Kind == session.SubtaskResultKind {
					if err := json.Unmarshal([]byte(m.Content), &receipt); err != nil {
						t.Fatal(err)
					}
					n++
				}
			}
			if n != 1 || receipt.Status != "completed" || !strings.Contains(receipt.Result, "finding") {
				t.Fatalf("receipts=%d %+v", n, receipt)
			}
		})
	}
}

func TestInvestigationModelClassifiesProviderRejection(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	for _, tc := range []struct {
		name, body, reason string
		status, attempts   int
		childCalls         int
	}{
		{name: "unsupported model", status: http.StatusBadRequest, body: `{"error":{"message":"model is not supported","type":"invalid_request_error","code":"unsupported_model"}}`, reason: reasonModelUnavailable, childCalls: 1},
		{name: "forbidden model after retry", status: http.StatusForbidden, body: `{"error":{"message":"model is not allowed","type":"invalid_request_error","code":"unsupported_model"}}`, reason: reasonModelUnavailable, attempts: 2, childCalls: 2},
		{name: "route not found", status: http.StatusNotFound, body: `{"error":{"message":"unknown route","type":"invalid_request_error","code":"unknown_route"}}`, reason: "error", childCalls: 1},
		{name: "generic not_found_error", status: http.StatusNotFound, body: `{"error":{"message":"missing route","type":"not_found_error"}}`, reason: "error", childCalls: 1},
		{name: "param and unknown model", status: http.StatusBadRequest, body: `{"error":{"message":"unknown model","type":"invalid_request_error","param":"model","code":400}}`, reason: reasonModelUnavailable, childCalls: 1},
		{name: "anthropic model message", status: http.StatusNotFound, body: `{"type":"error","error":{"type":"not_found_error","message":"model: reader-small"}}`, reason: reasonModelUnavailable, childCalls: 1},
		{name: "tool schema mentions model", status: http.StatusBadRequest, body: `{"error":{"message":"Invalid tool schema for model: reader-small","type":"invalid_request_error","param":"tools","code":400}}`, reason: "error", childCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
				if strings.Contains(req.body, "read-only investigation") {
					if req.model != "reader-small" {
						t.Errorf("child model = %s", req.model)
					}
					return tc.status, tc.body
				}
				if strings.Contains(req.body, "LLM API") || strings.Contains(req.body, reasonModelUnavailable) {
					return 200, textSSE("parent done")
				}
				return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
			})
			c := prepareParent(t, nil, srv.URL)
			if tc.attempts > 0 {
				c.MaxLLMAttempts = tc.attempts
			}
			installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
			text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
			if err != nil || text != "parent done" {
				t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
			}
			var child int
			for _, call := range *calls {
				if call.model == "reader-small" {
					child++
				}
			}
			if child != tc.childCalls || len(*calls) != tc.childCalls+2 {
				t.Fatalf("requests=%d child=%d, want child %d", len(*calls), child, tc.childCalls)
			}
			r := savedSubtask(t, c)
			if r.Status != "failed" || r.Reason != tc.reason {
				t.Fatalf("receipt %+v", r)
			}
			if tc.reason == reasonModelUnavailable && (r.Provider != "active" || r.Model != "reader-small") {
				t.Fatalf("receipt identifiers %+v", r)
			}
			rows := journalAttempts(t, c.Session)
			var matched int
			for _, row := range rows {
				if row.Request.Model == "reader-small" && row.Request.Outcome == "error" && row.Request.StatusCode == tc.status {
					matched++
				}
			}
			if matched != tc.childCalls {
				t.Fatalf("journal attempts=%d rows=%+v", matched, rows)
			}
		})
	}
}

func TestInvestigationModelShorthandKeepsParent(t *testing.T) {
	const parentModel = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}}`
	const childModel = `{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "read-only investigation") {
			if req.model != "reasoner" || req.auth != "Bearer parent-key" {
				t.Errorf("shorthand child model=%s auth=%s", req.model, req.auth)
			}
			return 200, textSSE("finding")
		}
		if i == 0 {
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
		}
		return 200, textSSE("parent done")
	})
	c := prepareParent(t, nil, srv.URL)
	c.ProviderName = ""
	cfg := fmt.Sprintf(`{"defaultProvider":"beta","providers":{"beta":{"baseUrl":%q,"api":"chat","apiKey":"beta-key","investigationModel":"reader-small","models":[%s,%s]}}}`, srv.URL, parentModel, childModel)
	installInvestigationConfig(t, c.Exec.Root, cfg, "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || len(*calls) != 3 || (*calls)[1].model != "reasoner" {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	for _, call := range *calls {
		if call.model == "reader-small" || call.auth == "Bearer beta-key" {
			t.Fatalf("shorthand followed a later provider: %+v", call)
		}
	}
}

func TestInvestigationModelInheritedRejectionStaysError(t *testing.T) {
	const parentModel = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}}`
	const childModel = `{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	const rejected = `{"error":{"message":"model is not supported","type":"invalid_request_error","code":"unsupported_model"}}`
	for _, background := range []bool{false, true} {
		t.Run(map[bool]string{true: "background", false: "foreground inherit"}[background], func(t *testing.T) {
			args := `{"task":"find the fixture","context":""}`
			investigation := ""
			if background {
				args = `{"task":"find the fixture","context":"","background":true}`
				investigation = "reader-small"
			}
			srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
				if strings.Contains(req.body, "read-only investigation") {
					if req.model != "reasoner" {
						t.Errorf("child model = %s", req.model)
					}
					return http.StatusBadRequest, rejected
				}
				if strings.Contains(req.body, "LLM API") || strings.Contains(req.body, `"status":"failed"`) {
					return 200, textSSE("parent done")
				}
				if strings.Contains(req.body, `"role":"tool"`) {
					return 200, textSSE("waiting")
				}
				return 200, toolCallSSE("delegate", tools.DelegateTool, args)
			})
			c := prepareParent(t, nil, srv.URL)
			installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, investigation, parentModel+","+childModel), ""), "")
			text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
			if err != nil || text != "parent done" {
				t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
			}
			var child bool
			for _, call := range *calls {
				if strings.Contains(call.body, "read-only investigation") {
					child = true
				}
				if call.model == "reader-small" {
					t.Fatalf("inherited child used %s", call.model)
				}
			}
			if !child {
				t.Fatal("child was not contacted")
			}
			history, err := c.Session.Load()
			if err != nil {
				t.Fatal(err)
			}
			var receipt session.SubtaskResult
			var n int
			for _, m := range history {
				if m.Kind != session.SubtaskResultKind {
					continue
				}
				if err := json.Unmarshal([]byte(m.Content), &receipt); err != nil {
					t.Fatal(err)
				}
				n++
			}
			if n != 1 || receipt.Status != "failed" || receipt.Reason != "error" || receipt.Reason == reasonModelUnavailable {
				t.Fatalf("receipts=%d %+v", n, receipt)
			}
		})
	}
}

func TestInvestigationModelGraceKeepsModelRejection(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	var toolSteps int
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "No tools are available") {
			if req.model != "reader-small" {
				t.Errorf("grace model = %s", req.model)
			}
			return http.StatusNotFound, `{"error":{"message":"no such model","type":"invalid_request_error","code":"model_not_found"}}`
		}
		if strings.Contains(req.body, "read-only investigation") {
			toolSteps++
			pattern := "*.go"
			if toolSteps > 1 {
				pattern = "*.md"
			}
			return 200, toolCallSSE("g", "glob", fmt.Sprintf(`{"pattern":%q}`, pattern))
		}
		if strings.Contains(req.body, reasonModelUnavailable) || strings.Contains(req.body, "LLM API") {
			return 200, textSSE("parent done")
		}
		return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
	})
	c := prepareParent(t, nil, srv.URL)
	c.MaxSteps = 2
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	r := savedSubtask(t, c)
	if r.Status != "failed" || r.Reason != reasonModelUnavailable || r.Reason == "max_turns" || r.Model != "reader-small" {
		t.Fatalf("receipt %+v", r)
	}
}

func TestStepCapModelRejectionStaysMaxTurns(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			fmt.Fprint(w, toolCallSSE("r", "read", `{"path":"missing-file"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"message":"no such model","type":"invalid_request_error","code":"model_not_found"}}`)
	}))
	t.Cleanup(srv.Close)
	c := subtaskConfig(t, nil)
	c.Client = &llm.Client{API: "chat", APIKey: "parent-key", Model: "reasoner", BaseURL: srv.URL}
	c.MaxSteps = 1
	_, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err == nil || c.LastTerminalReason != TerminalMaxTurns || calls < 2 {
		t.Fatalf("reason=%s calls=%d err=%v", c.LastTerminalReason, calls, err)
	}
}

func TestInvestigationModelLocalFailureRunsResultHook(t *testing.T) {
	const parentModel = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "read-only investigation") {
			t.Errorf("local failure contacted the provider")
			return 200, textSSE("finding")
		}
		if strings.Contains(req.body, reasonModelUnavailable) && strings.Contains(req.body, "hooked ") {
			return 200, textSSE("parent done")
		}
		return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
	})
	c := prepareParent(t, nil, srv.URL)
	installInvestigationPlugin(t, c, `harness.on("tool_result", input => input.tool === "delegate" && input.error ? "hooked " + input.result : input.result);`)
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", parentModel), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || len(*calls) != 2 {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	r := savedSubtask(t, c)
	if r.Status != "failed" || r.Reason != reasonModelUnavailable || !strings.HasPrefix(r.Result, "hooked ") {
		t.Fatalf("receipt %+v", r)
	}
}

func TestInvestigationModelBlockedGraceKeepsRejection(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	var reads int
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "No tools are available") {
			return http.StatusBadRequest, `{"error":{"message":"model is not supported","type":"invalid_request_error","code":"unsupported_model"}}`
		}
		if strings.Contains(req.body, "read-only investigation") {
			reads++
			return 200, toolCallSSE("r", "read", fmt.Sprintf(`{"path":"missing-%d"}`, reads))
		}
		if strings.Contains(req.body, reasonModelUnavailable) || strings.Contains(req.body, "LLM API") {
			return 200, textSSE("parent done")
		}
		return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
	})
	c := prepareParent(t, nil, srv.URL)
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
	r := savedSubtask(t, c)
	if r.Status != "failed" || r.Reason != reasonModelUnavailable || r.Reason == "blocked" {
		t.Fatalf("receipt %+v", r)
	}
}

func TestInvestigationModelDollarCapUsesSelectedRates(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":1,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":1000000,"output":1000000,"cacheRead":1000000,"cacheWrite":1000000}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "read-only investigation") {
			if req.model != "reader-small" {
				t.Errorf("child model = %s", req.model)
			}
			return 200, textSSE("finding")
		}
		if i == 0 {
			return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
		}
		t.Errorf("request %d happened after the cap", i)
		return 200, textSSE("parent done")
	})
	c := prepareParent(t, &turnbudget.Policy{MaxCostUSD: capUSD(1)}, srv.URL)
	c.UsageRates = llm.Rates{
		Configured: true, Complete: true, InputConfigured: true, OutputConfigured: true,
		CachedConfigured: true, CacheWriteConfigured: true,
		InputPerMTok: 1, OutputPerMTok: 1, CachedPerMTok: 1, Source: "parent rates",
	}
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	_, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err == nil || c.LastTerminalReason != TerminalBudgetExceeded || len(*calls) != 2 || (*calls)[1].model != "reader-small" {
		t.Fatalf("reason=%s calls=%d err=%v", c.LastTerminalReason, len(*calls), err)
	}
	if c.LastTurnBudget == nil || c.LastTurnBudget.RecordedCostUSD < 1 {
		t.Fatalf("budget=%+v", c.LastTurnBudget)
	}
	rows := journalAttempts(t, c.Session)
	var childRate bool
	for _, row := range rows {
		if row.Request.Model == "reader-small" && row.RateSource == "config active/reader-small" && row.EstimateUSD != nil {
			childRate = true
		}
	}
	if !childRate {
		t.Fatalf("journal=%+v", rows)
	}
}

func TestInvestigationLimitsTreatDeclarationAsCeiling(t *testing.T) {
	declaredMax, declaredWindow := 311, 2048
	mdl := config.Model{MaxTokens: &declaredMax, ContextWindow: &declaredWindow}
	cfgMax, cfgWindow := 4096, 8192
	cfg := &config.File{AnthropicMaxTokens: &cfgMax, ContextLimit: &cfgWindow}
	t.Setenv("ANTHROPIC_MAX_TOKENS", "")
	t.Setenv("OPENAI_CONTEXT_LIMIT", "")
	if outputLimit(mdl, cfg) != 311 || contextLimit(mdl, cfg) != 2048 {
		t.Fatalf("config raised the declaration: output=%d context=%d", outputLimit(mdl, cfg), contextLimit(mdl, cfg))
	}
	t.Setenv("ANTHROPIC_MAX_TOKENS", "4096")
	t.Setenv("OPENAI_CONTEXT_LIMIT", "8192")
	if outputLimit(mdl, cfg) != 311 || contextLimit(mdl, cfg) != 2048 {
		t.Fatalf("env raised the declaration: output=%d context=%d", outputLimit(mdl, cfg), contextLimit(mdl, cfg))
	}
	t.Setenv("ANTHROPIC_MAX_TOKENS", "100")
	t.Setenv("OPENAI_CONTEXT_LIMIT", "512")
	if outputLimit(mdl, cfg) != 100 || contextLimit(mdl, cfg) != 512 {
		t.Fatalf("lower request was discarded: output=%d context=%d", outputLimit(mdl, cfg), contextLimit(mdl, cfg))
	}
	t.Setenv("ANTHROPIC_MAX_TOKENS", "4096")
	t.Setenv("OPENAI_CONTEXT_LIMIT", "8192")
	if outputLimit(config.Model{}, cfg) != 4096 || contextLimit(config.Model{}, cfg) != 8192 {
		t.Fatalf("undeclared model ignored env: output=%d context=%d", outputLimit(config.Model{}, cfg), contextLimit(config.Model{}, cfg))
	}
	for _, raw := range []string{"0", "nope"} {
		t.Setenv("OPENAI_CONTEXT_LIMIT", raw)
		if contextLimit(config.Model{}, cfg) != 8192 {
			t.Fatalf("OPENAI_CONTEXT_LIMIT=%q skipped config: %d", raw, contextLimit(config.Model{}, cfg))
		}
		if contextLimit(mdl, cfg) != 2048 {
			t.Fatalf("OPENAI_CONTEXT_LIMIT=%q raised the declaration: %d", raw, contextLimit(mdl, cfg))
		}
	}
}

func TestInvestigationModelRequestHonorsDeclaredOutputCeiling(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":311,"contextWindow":2048,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "read-only investigation") {
			if !strings.Contains(req.body, `"max_tokens":311`) || strings.Contains(req.body, `"max_tokens":4096`) {
				t.Errorf("child output limit = %s", req.body)
			}
			return 200, textSSE("finding")
		}
		if strings.Contains(req.body, "finding") {
			return 200, textSSE("parent done")
		}
		return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
	})
	c := prepareParent(t, nil, srv.URL)
	t.Setenv("ANTHROPIC_MAX_TOKENS", "4096")
	t.Setenv("OPENAI_CONTEXT_LIMIT", "8192")
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err != nil || text != "parent done" || len(*calls) != 3 {
		t.Fatalf("text=%q calls=%d err=%v", text, len(*calls), err)
	}
}

func TestInvestigationModelStrictStreamKeepsModelRejection(t *testing.T) {
	const models = `{"id":"reasoner","maxTokens":100,"input":["text"],"cost":{"input":1,"output":10,"cacheRead":1,"cacheWrite":1}},{"id":"reader-small","maxTokens":40,"input":["text"],"cost":{"input":2,"output":4,"cacheRead":2,"cacheWrite":2}}`
	const streamReject = "data: {\"error\":{\"message\":\"no such model\",\"type\":\"invalid_request_error\",\"code\":\"model_not_found\"}}\n\n"
	srv, calls := scriptedServer(t, func(i int, req scriptedRequest) (int, string) {
		if strings.Contains(req.body, "read-only investigation") {
			if req.model != "reader-small" {
				t.Errorf("child model = %s", req.model)
			}
			return 200, streamReject
		}
		return 200, toolCallSSE("delegate", tools.DelegateTool, `{"task":"find the fixture","context":""}`)
	})
	c := prepareParent(t, &turnbudget.Policy{StrictMetering: capBool(true)}, srv.URL)
	c.MaxLLMAttempts = 1
	installInvestigationConfig(t, c.Exec.Root, globalConfig(providerJSON(srv.URL, "reader-small", models), ""), "")
	_, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "investigate"}})
	if err == nil || c.LastTerminalReason != TerminalBudgetUnavailable {
		t.Fatalf("reason=%s calls=%d err=%v", c.LastTerminalReason, len(*calls), err)
	}
	r := savedSubtask(t, c)
	if r.Status != "failed" || r.Reason != reasonModelUnavailable || r.Provider != "active" || r.Model != "reader-small" {
		t.Fatalf("receipt %+v", r)
	}
	if len(*calls) < 2 || (*calls)[1].model != "reader-small" {
		t.Fatalf("calls=%+v", *calls)
	}
}
