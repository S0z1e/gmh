package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minimalharness/internal/approvalmode"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

func pricingInvestigation(t *testing.T, parent *Config) (context.Context, *Config) {
	t.Helper()
	ctx, cancel, err := parent.startBudget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	store, err := parent.Session.NewSubtask()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Exercise the worker/supervisor accounting protocol with two injectable
	// issuing clients. The HTTP fixtures can then change rates mid-attempt.
	reader, writer := io.Pipe()
	replies := make(chan investigationReply)
	peer := &investigationPeer{reviewer: parent.Client, out: json.NewEncoder(writer), replies: replies}
	child := &Config{worker: peer, Session: store, Exec: parent.Exec, Tools: investigationTools(parent.Tools)}
	child.resources = &turnResources{turnMeter: &turnMeter{parent: ctx}}
	host := investigationHost{parent: parent, model: child, accounting: Config{Session: parent.Session, resources: parent.resources}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		dec := json.NewDecoder(reader)
		for {
			var req investigationRequest
			if err := dec.Decode(&req); err != nil {
				return
			}
			r, err := host.handle(ctx, req)
			if err != nil {
				t.Error(err)
			}
			replies <- r
		}
	}()
	t.Cleanup(func() {
		_ = writer.Close()
		<-done
		_ = reader.Close()
	})
	return ctx, child
}

func journalAttempts(t *testing.T, s *session.Store) []session.UsageAttempt {
	t.Helper()
	f, err := os.Open(filepath.Join(session.Dir(), s.OutputID(), "usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var attempts []session.UsageAttempt
	dec := json.NewDecoder(f)
	for {
		var line struct{ Record session.UsageAttempt }
		if err := dec.Decode(&line); err == io.EOF {
			return attempts
		} else if err != nil {
			t.Fatal(err)
		}
		if line.Record.ID != "" {
			attempts = append(attempts, line.Record)
		}
	}
}

func checkPricingAdmission(t *testing.T, err error, atCap bool, resource string) {
	t.Helper()
	if atCap {
		var exceeded *turnbudget.Exceeded
		if !errors.As(err, &exceeded) || exceeded.Resource != resource {
			t.Fatalf("next request: got %v, want %s exhausted", err, resource)
		}
	} else if err != nil {
		t.Fatalf("next request: %v", err)
	}
}

func TestInvestigationAttemptPricesSurviveResume(t *testing.T) {
	const chat = `data: {"choices":[{"delta":{"content":"parent"}}],"usage":{"prompt_tokens":0,"completion_tokens":1000}}

data: [DONE]

`
	const anthropic = `data: {"type":"message_start","message":{"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"finding"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1000}}

data: {"type":"message_stop"}

`
	for _, tc := range []struct {
		name             string
		cacheWritePriced bool
		wantCost         float64
		wantExact        string
	}{
		{"at the dollar cap", true, .011, "11/1000"},
		{"unpriced child without a dollar cap", false, .010, "1/100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &turnbudget.Policy{MaxSessionTokens: capInt(0), StrictMetering: capBool(true)}
			if tc.cacheWritePriced {
				policy.MaxCostUSD, policy.MaxSessionCostUSD = capUSD(.011), capUSD(.011)
			}
			parent := subtaskConfig(t, policy)
			parent.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) { return budgetResponse(chat), nil })
			parent.Client.Provider, parent.Client.Model = "parent-provider", "reasoner"
			parent.UsageRates = llm.Rates{Configured: true, Complete: true, OutputPerMTok: 10, Source: "parent rates"}
			ctx, child := pricingInvestigation(t, parent)
			child.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) { return budgetResponse(anthropic), nil })
			child.Client.Provider, child.Client.Model, child.Client.API = "child-provider", "reader", "anthropic"
			child.UsageRates = llm.Rates{Configured: true, Complete: true, OutputPerMTok: 1, CacheWriteConfigured: tc.cacheWritePriced, Source: "child rates"}
			task := []llm.Message{{Role: "user", Content: "inspect"}}
			if _, err := parent.streamVisibleStep(ctx, task, nil); err != nil {
				t.Fatal(err)
			}
			if result, err := child.streamVisibleStep(ctx, task, nil); err != nil || result.spent.CompletionTokens != 1000 {
				t.Fatalf("child spent=%+v err=%v", result.spent, err)
			}
			state := parent.resources.tracker.State()
			if state.ReportedTokens != 2000 || state.SessionReportedTokens != 2000 || !state.TokensComplete || !state.SessionTokensComplete ||
				state.RecordedCostUSD != tc.wantCost || state.SessionRecordedCostUSD != tc.wantCost || state.CostComplete != tc.cacheWritePriced || state.SessionCostComplete != tc.cacheWritePriced {
				t.Fatalf("shared meter: %+v", state)
			}
			checkPricingAdmission(t, parent.budgetRequest(), tc.cacheWritePriced, "cost_usd")
			rows := journalAttempts(t, parent.Session)
			if len(rows) != 2 || rows[0].Request.Provider != "parent-provider" || rows[0].Request.Model != "reasoner" || rows[0].Request.API != "chat" ||
				rows[0].RateSource != "parent rates" || rows[0].ExactEstimateUSD != "1/100" || rows[1].Request.Provider != "child-provider" || rows[1].Request.Model != "reader" || rows[1].Request.API != "anthropic" {
				t.Fatalf("parent journal: %+v", rows)
			}
			if tc.cacheWritePriced && (rows[1].RateSource != "child rates" || rows[1].ExactEstimateUSD != "1/1000") ||
				!tc.cacheWritePriced && (rows[1].EstimateUSD != nil || rows[1].ExactEstimateUSD != "") {
				t.Fatalf("child estimate: %+v", rows[1])
			}
			if err := parent.Session.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := session.Open(parent.Session.ID, session.OpenOptions{Existing: true, Workspace: parent.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			parent.Session, parent.UsageRates.OutputPerMTok = reopened, 500
			_, cancel, err := parent.startBudget(t.Context())
			defer cancel()
			if err != nil {
				t.Fatal(err)
			}
			totals, err := reopened.UsageTotals()
			resumed := parent.resources.tracker.State()
			if err != nil || totals.Attempts != 2 || totals.Usage.TotalTokens != 2000 || totals.ExactCost().RatString() != tc.wantExact || totals.CostComplete() != tc.cacheWritePriced ||
				resumed.ReportedTokens != 0 || resumed.SessionReportedTokens != 2000 || resumed.SessionRecordedCostUSD != tc.wantCost || resumed.SessionCostComplete != totals.CostComplete() {
				t.Fatalf("resumed meter=%+v journal=%+v err=%v", resumed, totals, err)
			}
			checkPricingAdmission(t, parent.budgetRequest(), tc.cacheWritePriced, "session_cost_usd")
		})
	}
}

func TestInvestigationRetryReviewAndFinalAttemptPricing(t *testing.T) {
	parent := subtaskConfig(t, nil)
	parent.Mode = approvalmode.ApproveForMe
	parent.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) { return budgetResponse(textSSE("DENY")), nil })
	parent.Client.Model = "reviewer"
	parent.UsageRates = llm.Rates{Configured: true, Complete: true, OutputPerMTok: 10}
	ctx, child := pricingInvestigation(t, parent)
	child.MaxSteps, child.MaxLLMAttempts = 1, 2
	child.UsageRates = llm.Rates{Configured: true, Complete: true, Tiers: []llm.RateTier{{InputTokensAbove: 0, OutputPerMTok: 1}}}
	calls := 0
	child.Client = fakeBudgetClient(func(r *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			// The in-flight request keeps its original tier. The retry picks up
			// the changed tier and both attempts retain their reported usage.
			child.UsageRates.Tiers[0].OutputPerMTok = 2
			return budgetResponse(strings.TrimSuffix(textSSE("partial"), "data: [DONE]\n\n")), nil
		case 2:
			return budgetResponse(verificationTool(tools.GitStatusTool, map[string]string{})), nil
		default:
			var req subtaskRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Tools) != 0 {
				t.Errorf("expected a tool-free final request, tools=%v err=%v", req.Tools, err)
			}
			return budgetResponse(textSSE("finding")), nil
		}
	})
	child.Client.Model = "reader"
	answer, spent, err := child.Run(ctx, []llm.Message{{Role: "user", Content: "inspect the repository"}})
	if err == nil || child.LastTerminalReason != TerminalMaxTurns || answer != "finding" || spent.TotalTokens != 84 || calls != 3 {
		t.Fatalf("child answer=%q reason=%s tokens=%d calls=%d err=%v", answer, child.LastTerminalReason, spent.TotalTokens, calls, err)
	}
	rows := journalAttempts(t, parent.Session)
	want := []struct {
		model   string
		attempt int
		micros  int64
	}{{"reader", 1, 3}, {"reader", 2, 10}, {"reviewer", 1, 30}, {"reader", 1, 6}}
	if len(rows) != len(want) {
		t.Fatalf("journal has %d attempts, want %d", len(rows), len(want))
	}
	for i, w := range want {
		if rows[i].Request.Model != w.model || rows[i].Attempt != w.attempt || rows[i].ExactEstimateUSD != big.NewRat(w.micros, 1_000_000).RatString() {
			t.Errorf("attempt %d: %+v", i, rows[i])
		}
	}
	if state := parent.resources.tracker.State(); state.RecordedCostUSD != .000049 || state.ReportedTokens != 84 || !state.CostComplete {
		t.Fatalf("shared meter: %+v", state)
	}
}
