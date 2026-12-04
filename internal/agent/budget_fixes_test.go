package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

func TestBudgetRetryDistinguishesRejectionFromUnknownUsage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"rate limit", http.StatusTooManyRequests},
		{"gateway error", http.StatusBadGateway},
		{"connection lost", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			c := budgetConfig(t, &turnbudget.Policy{MaxTokens: capInt(10), MaxSessionTokens: capInt(20)})
			store, err := session.Open("budget-retry", session.OpenOptions{Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			c.Session = store
			calls := 0
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if tc.status == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.name))}, nil
				}
				return budgetResponse(budgetSSE("recovered", nil, newInt(5), true)), nil
			})
			history := []llm.Message{{Role: "user", Content: "work"}}
			text, _, runErr := c.Run(t.Context(), history)
			totals, err := store.UsageTotals()
			if err != nil || calls != 2 {
				t.Fatalf("calls=%d, ledger=%+v, errors=%v/%v", calls, totals, runErr, err)
			}
			rejected := tc.status == http.StatusTooManyRequests
			if runErr != nil || text != "recovered" || totals.TokenCountsComplete() != rejected || c.LastTurnBudget.TokensComplete != rejected {
				t.Fatalf("retryable failure spoiled the budget: %q, %+v, %v", text, totals, runErr)
			}
			if rejected && totals.RejectedAttempts != 1 {
				t.Fatalf("expected 1 rejected attempt, got %+v", totals)
			}
			if !rejected && (totals.TransientAttempts != 1 || totals.UnreportedAttempts != 1) {
				t.Fatalf("expected 1 transient attempt, got %+v", totals)
			}
			if _, _, err := c.Run(t.Context(), history); err != nil || c.LastTurnBudget.SessionReportedTokens != 10 || c.LastTurnBudget.BaselineIncomplete == rejected {
				t.Fatalf("next turn did not inherit the session metering evidence: %+v, %v", c.LastTurnBudget, err)
			}
			if rejected {
				return
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := session.Open("budget-retry", session.OpenOptions{Workspace: c.Exec.Root, Existing: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			c.Session = reopened
			c.TurnBudget.StrictMetering = capBool(true)
			_, _, err = c.Run(t.Context(), history)
			var unavailable *turnbudget.Unavailable
			if !errors.As(err, &unavailable) || unavailable.Resource != "session_tokens" || calls != 3 {
				t.Fatalf("strict resume accepted an unknown baseline: calls=%d, err=%v", calls, err)
			}
		})
	}
}

func TestStrictBudgetStopsOnTransientUnknownUsage(t *testing.T) {
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	calls := 0
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("gateway error"))}, nil
	})
	_, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	var unavailable *turnbudget.Unavailable
	if !errors.As(err, &unavailable) || unavailable.Resource != "tokens" || calls != 1 {
		t.Fatalf("strict budget retried without usage evidence: calls=%d, err=%v", calls, err)
	}
}

func fakeBudgetClient(transport stoppedJobTransport) *llm.Client {
	return &llm.Client{BaseURL: "https://example.invalid", API: "chat", Model: "fake", APIKey: "fake", HTTP: &http.Client{Transport: transport}}
}

func budgetResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestManualCompactionAppliesTurnCostAndStrictMetering(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{MaxCostUSD: capUSD(0.05), StrictMetering: capBool(false)})
	c.UsageRates = llm.Rates{InputPerMTok: 1000, OutputPerMTok: 1000, CachedPerMTok: 1000, Configured: true, Complete: true}
	store, err := session.Open("compact-cost", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	calls := 0
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		calls++
		return budgetResponse(budgetSSE("summary", nil, newInt(100), true)), nil
	})
	history := []llm.Message{{Role: "user", Content: "work"}}
	_, _, err = c.Compact(t.Context(), history)
	var exceeded *turnbudget.Exceeded
	if !errors.As(err, &exceeded) || exceeded.Resource != "cost_usd" || calls != 1 || c.LastTurnBudget == nil || !c.LastTurnBudget.CostCapEnforced {
		t.Fatalf("maxCostUSD-only compact was not enforced: calls=%d err=%v state=%+v", calls, err, c.LastTurnBudget)
	}

	c = budgetConfig(t, &turnbudget.Policy{MaxCostUSD: capUSD(1), StrictMetering: capBool(true)})
	store, err = session.Open("compact-strict", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.UsageRates = llm.Rates{}
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Fatal("strict compact dispatched without rates")
		return nil, io.EOF
	})
	_, _, err = c.Compact(t.Context(), history)
	var unavailable *turnbudget.Unavailable
	if !errors.As(err, &unavailable) || unavailable.Resource != "cost_usd" {
		t.Fatalf("strict compact did not stop before a provider attempt: %v", err)
	}
}

func TestManualCompactionHonorsExactSessionCostAfterReopen(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{MaxSessionCostUSD: capUSD(1)})
	c.UsageRates = llm.Rates{InputPerMTok: 1, CachedPerMTok: 1, Configured: true, Complete: true}
	open := func() *session.Store {
		t.Helper()
		store, err := session.Open("budget-compact", session.OpenOptions{Workspace: c.Exec.Root})
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	defer store.Close()
	c.Session = store
	calls := 0
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		calls++
		return budgetResponse(budgetSSE("done", nil, newInt(100000), true)), nil
	})
	history := []llm.Message{{Role: "user", Content: "work"}}
	for i := range 10 {
		if _, _, err := c.Run(t.Context(), history); err != nil {
			t.Fatalf("turn %d: %v", i+1, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	c.Session = open()
	defer c.Session.Close()
	_, _, err := c.Compact(t.Context(), history)
	var exceeded *turnbudget.Exceeded
	if !errors.As(err, &exceeded) || exceeded.Resource != "session_cost_usd" || calls != 10 {
		t.Fatalf("manual compaction bypassed the persisted cap: calls=%d, err=%v", calls, err)
	}
}

func TestBudgetAnthropicCostBudgetWithCacheWriteRates(t *testing.T) {
	response := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100000,\"output_tokens\":0,\"cache_read_input_tokens\":100000,\"cache_creation_input_tokens\":100000}}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"done\"}}\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":100000}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, response)
	}))
	defer srv.Close()
	c := budgetConfig(t, &turnbudget.Policy{MaxCostUSD: capUSD(2.0)})
	c.Client = &llm.Client{BaseURL: srv.URL, API: "anthropic", Model: "claude-sonnet", APIKey: "fake", HTTP: srv.Client()}
	c.UsageRates = llm.Rates{
		InputPerMTok:         3,
		OutputPerMTok:        15,
		CachedPerMTok:        0.3,
		CacheWritePerMTok:    3.75,
		CacheWriteConfigured: true,
		Configured:           true,
		Complete:             true,
		Source:               "config anthropic/claude-sonnet",
	}
	// Expected cost: 0.1*3 + 0.1*0.3 + 0.1*3.75 + 0.1*15 = 2.205 > 2.0
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, _, err := c.Run(context.Background(), []llm.Message{{Role: "user", Content: "work"}})
	requireBudgetStop(t, c, events, err, TerminalBudgetExceeded)
	if !c.LastTurnBudget.CostComplete || c.LastTurnBudget.RecordedCostUSD != 2.205 {
		t.Fatalf("unexpected anthropic cost state: %+v", c.LastTurnBudget)
	}
}

func TestApprovalTimeoutDeniesSingleCallWithoutKillingTurn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c := budgetConfig(t, nil)
	store, err := session.Open("approval-timeout-audit", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Mode = "suggest"
	c.Ask = func(req ApprovalRequest) (bool, error) {
		return false, fmt.Errorf("%w: timed out waiting for user", ErrApprovalTimedOut)
	}
	calls := []llm.ToolCall{budgetCall("a", "write", `{"path":"a.txt","content":"hello"}`)}
	events, bodies, err := runVerification(t, c, budgetSSE("", calls, newInt(5), true), budgetSSE("continued after timeout", nil, newInt(5), true))
	if err != nil || c.LastTerminalReason != TerminalEndTurn || len(bodies) != 2 || countKind(events, EventDone) != 1 {
		t.Fatalf("approval timeout killed turn: reason=%s bodies=%d err=%v", c.LastTerminalReason, len(bodies), err)
	}
	auditBytes, err := os.ReadFile(store.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	var entries []tools.AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(auditBytes)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry tools.AuditEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode audit line %q: %v", line, err)
		}
		if entry.Kind == tools.AuditKindApproval {
			entries = append(entries, entry)
		}
	}
	if len(entries) != 1 {
		t.Fatalf("got %d approval audit entries (%+v), want 1", len(entries), entries)
	}
	entry := entries[0]
	if entry.Decision != tools.AuditDispositionTimedOut || entry.Disposition != tools.AuditDispositionTimedOut || entry.OutcomeSource != tools.AuditSourceTimeout || entry.Approver != tools.AuditSourceTimeout {
		t.Fatalf("unexpected approval timeout audit classification: %+v", entry)
	}
	if entry.Reason != "Approval request timed out before a response arrived." || !strings.Contains(entry.Error, "approval timed out: timed out waiting for user") {
		t.Fatalf("audit missing timeout reason or error: %+v", entry)
	}
	if entry.ToolCallID != "a" || entry.InvocationID == "" {
		t.Fatalf("audit missing correlation IDs: %+v", entry)
	}
}

func TestStrictMeteringNamesTheBlockingArtifact(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{MaxSessionTokens: capInt(100), StrictMetering: capBool(true)})
	store, err := session.Open("strict-gap", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	id := "FIRSTID"
	if err := store.RecordUsage(session.UsageAttempt{ID: id, Request: llm.RequestTrace{ID: id, Usage: &llm.Usage{TotalTokens: 1}, TokensComplete: true}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	store, err = session.Open("strict-gap", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recovery, err := store.UsageRecovery()
	if err != nil || len(recovery.Artifacts) != 1 {
		t.Fatalf("%+v %v", recovery, err)
	}
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Error("strict metering dispatched a provider request")
		return budgetResponse(budgetSSE("nope", nil, newInt(1), true)), nil
	})
	_, _, err = c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	if err == nil || !strings.Contains(err.Error(), recovery.Artifacts[0].Path) || !strings.Contains(err.Error(), "usage-repair") {
		t.Fatalf("strict error did not name the artifact and repair: %v", err)
	}
}

func TestUndispatchedRequestReconcilesAsNotDispatched(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, nil)
	store, err := session.Open("not-sent", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Fatal("provider request left the process")
		return nil, io.EOF
	})
	c.Client.BaseURL = "://bad url"
	if _, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}}); err == nil {
		t.Fatal("expected the request to fail before dispatch")
	}
	report, err := store.ReconcileUsage()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, state := range report.States {
		found = found || state == "not_dispatched"
	}
	if !found || report.RecoveryGap {
		t.Fatalf("not-dispatched attempt was not reconciled: %+v", report)
	}
	totals, err := store.UsageTotals()
	if err != nil || totals.Attempts != 0 || totals.UnreportedAttempts != 0 {
		t.Fatalf("undispatched request was recorded as usage: %+v %v", totals, err)
	}
}

func TestProviderThatNeverReportsUsageStopsAcrossTurns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, nil)
	store, err := session.Open("never-reports", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.MaxLLMAttempts = 1
	calls := 0
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		calls++
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}]}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	history := []llm.Message{{Role: "user", Content: "work"}}
	var lastErr error
	for range turnbudget.MaxConsecutiveUnmetered {
		_, _, lastErr = c.Run(t.Context(), history)
		if lastErr != nil {
			t.Fatalf("attempt %d stopped early: %v", calls, lastErr)
		}
	}
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, _, lastErr = c.Run(t.Context(), history)
	requireBudgetStop(t, c, events, lastErr, TerminalBudgetUnavailable)
	if calls != turnbudget.MaxConsecutiveUnmetered+1 || c.LastTurnBudget == nil || c.LastTurnBudget.ConsecutiveUnmetered != calls {
		t.Fatalf("unbounded provider was not stopped: calls=%d state=%+v err=%v", calls, c.LastTurnBudget, lastErr)
	}
	totals, err := store.UsageTotals()
	if err != nil || totals.UnreportedAttempts != calls || totals.TokenCountsComplete() {
		t.Fatalf("ledger did not keep the unreported attempts: %+v %v", totals, err)
	}
}

func TestUnmeteredStreakSurvivesFailuresAndPartialReports(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, nil)
	store, err := session.Open("streak-survives", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.MaxLLMAttempts = 4
	step := 0
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		step++
		switch step {
		case 2:
			return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("down"))}, nil
		case 3:
			return budgetResponse("data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"prompt_tokens\":2}}\n\ndata: [DONE]\n\n"), nil
		default:
			return budgetResponse("data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}]}\n\ndata: [DONE]\n\n"), nil
		}
	})
	history := []llm.Message{{Role: "user", Content: "work"}}
	for _, want := range []int{1, 2} {
		if _, _, err := c.Run(t.Context(), history); err != nil {
			t.Fatalf("turn streak %d stopped early: %v", want, err)
		}
		if c.LastTurnBudget.ConsecutiveUnmetered != want {
			t.Fatalf("streak=%d want %d", c.LastTurnBudget.ConsecutiveUnmetered, want)
		}
	}
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, _, err = c.Run(t.Context(), history)
	requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)

	priced := budgetConfig(t, &turnbudget.Policy{MaxCostUSD: capUSD(10)})
	priced.UsageRates = llm.Rates{InputPerMTok: 1, OutputPerMTok: 1, CachedPerMTok: 1, Configured: true, Complete: true}
	pricedStore, err := session.Open("price-gap", session.OpenOptions{Workspace: priced.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer pricedStore.Close()
	priced.Session = pricedStore
	priced.MaxLLMAttempts = 1
	priced.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		return budgetResponse("data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"total_tokens\":3}}\n\ndata: [DONE]\n\n"), nil
	})
	for range turnbudget.MaxConsecutiveUnmetered {
		if _, _, err := priced.Run(t.Context(), history); err != nil {
			t.Fatalf("priced gap stopped early: %v", err)
		}
	}
	events = nil
	priced.OnEvent = func(e Event) { events = append(events, e) }
	_, _, err = priced.Run(t.Context(), history)
	requireBudgetStop(t, priced, events, err, TerminalBudgetUnavailable)
}

func TestStrictLegacyHistoryContinuesAfterAcceptingLowerBound(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	store, err := session.Open("legacy-strict", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Append(llm.Message{Role: "user", Content: "before the journal"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = session.Open("legacy-strict", session.OpenOptions{Workspace: c.Exec.Root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	totals, err := store.UsageTotals()
	if err != nil || !totals.LegacyHistory {
		t.Fatalf("expected legacy history: %+v %v", totals, err)
	}
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Fatal("strict mode dispatched before the baseline was accepted")
		return nil, io.EOF
	})
	history := []llm.Message{{Role: "user", Content: "continue"}}
	_, _, err = c.Run(t.Context(), history)
	var unavailable *turnbudget.Unavailable
	if !errors.As(err, &unavailable) || unavailable.Resource != "session_tokens" || !strings.Contains(err.Error(), "--accept-lower-bound") {
		t.Fatalf("strict legacy history did not name the audited way out: %v", err)
	}
	if _, _, err := store.AcceptUsageLowerBound(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		calls++
		return budgetResponse(budgetSSE("continued", nil, newInt(5), true)), nil
	})
	text, _, err := c.Run(t.Context(), history)
	if err != nil || text != "continued" || calls != 1 || c.LastTurnBudget == nil || !c.LastTurnBudget.LowerBound || !c.LastTurnBudget.TokensComplete {
		t.Fatalf("accepted baseline did not let strict mode continue: text=%q calls=%d state=%+v err=%v", text, calls, c.LastTurnBudget, err)
	}
}

func TestMalformedAndMissingUsageAgreeInBothModes(t *testing.T) {
	for _, caps := range []string{"default", "zero"} {
		for _, strict := range []bool{false, true} {
			for _, malformed := range []bool{false, true} {
				name := fmt.Sprintf("caps=%s strict=%t malformed=%t", caps, strict, malformed)
				t.Run(name, func(t *testing.T) {
					t.Setenv("HOME", t.TempDir())
					t.Setenv("USERPROFILE", t.TempDir())
					var policy *turnbudget.Policy
					if caps == "zero" || strict {
						policy = &turnbudget.Policy{StrictMetering: capBool(strict)}
						if caps == "zero" {
							zero := int64(0)
							policy.MaxTokens = &zero
							policy.MaxSessionTokens = &zero
							policy.MaxToolCalls = &zero
							policy.MaxDurationSeconds = &zero
							policy.MaxCostUSD = capUSD(0)
							policy.MaxSessionCostUSD = capUSD(0)
						}
					}
					c := budgetConfig(t, policy)
					c.MaxLLMAttempts = 1
					store, err := session.Open(fmt.Sprintf("evidence-%s-%t-%t", caps, strict, malformed), session.OpenOptions{Workspace: c.Exec.Root})
					if err != nil {
						t.Fatal(err)
					}
					defer store.Close()
					body := func() string {
						if malformed {
							return "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
						}
						return "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}]}\n\ndata: [DONE]\n\n"
					}
					c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
						return budgetResponse(body()), nil
					})
					history := []llm.Message{{Role: "user", Content: "work"}}
					var events []Event
					run := func() (string, error) {
						c.Session = store
						events = nil
						c.OnEvent = func(e Event) { events = append(events, e) }
						text, _, err := c.Run(t.Context(), history)
						return text, err
					}
					text, err := run()
					if strict {
						requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
						return
					}
					if err != nil || text != "kept" {
						t.Fatalf("first incomplete attempt stopped a non-strict turn: text=%q err=%v", text, err)
					}
					if _, err = run(); err != nil {
						t.Fatalf("attempt inside the bound stopped: %v", err)
					}
					_, err = run()
					requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
				})
			}
		}
	}
}

func TestMalformedProviderUsageDoesNotKillAnUncappedTurn(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprint(strict), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			var policy *turnbudget.Policy
			if strict {
				policy = &turnbudget.Policy{MaxTokens: capInt(100), StrictMetering: capBool(true)}
			} else {
				zero := int64(0)
				policy = &turnbudget.Policy{MaxTokens: &zero, MaxSessionTokens: &zero, MaxToolCalls: &zero, MaxDurationSeconds: &zero}
			}
			c := budgetConfig(t, policy)
			store, err := session.Open("bad-usage", session.OpenOptions{Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			c.Session = store
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				usage := `{"prompt_tokens":-1,"completion_tokens":0,"total_tokens":-1}`
				if !strict {
					usage = `{"prompt_tokens":9223372036854775807,"completion_tokens":1,"total_tokens":9223372036854775807}`
				}
				body := "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":" + usage + "}\n\ndata: [DONE]\n\n"
				return budgetResponse(body), nil
			})
			text, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
			totals, totalsErr := store.UsageTotals()
			if totalsErr != nil || totals.InvalidAttempts != 1 {
				t.Fatalf("invalid usage was not quarantined: %+v %v", totals, totalsErr)
			}
			if strict {
				var unavailable *turnbudget.Unavailable
				if !errors.As(err, &unavailable) || c.LastTerminalReason != TerminalBudgetUnavailable {
					t.Fatalf("strict mode accepted malformed usage: %v reason=%s", err, c.LastTerminalReason)
				}
				return
			}
			if err != nil || text != "kept" || c.LastTerminalReason != TerminalEndTurn {
				t.Fatalf("non-strict uncapped turn died on malformed usage: text=%q reason=%s err=%v", text, c.LastTerminalReason, err)
			}
		})
	}
}

func TestDamagedJournalQuarantinePreservesCapsInNonStrictAndStrictMode(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			c := budgetConfig(t, &turnbudget.Policy{MaxSessionTokens: capInt(100), StrictMetering: capBool(strict)})
			store, err := session.Open("quarantine-cap", session.OpenOptions{Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Append(llm.Message{Role: "user", Content: "prior turn"}); err != nil {
				t.Fatal(err)
			}
			for i, id := range []string{"FIRSTID", "SECONDID"} {
				tokens := 40 + i*10
				if err := store.RecordUsage(session.UsageAttempt{
					ID:      id,
					Request: llm.RequestTrace{ID: id, Usage: &llm.Usage{PromptTokens: tokens, TotalTokens: tokens}, TokensComplete: true},
				}); err != nil {
					t.Fatal(err)
				}
			}
			journalPath := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(journalPath, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("broken\n"); err != nil {
				t.Fatal(err)
			}
			f.Close()

			store, err = session.Open("quarantine-cap", session.OpenOptions{Workspace: c.Exec.Root, Existing: true, RepairDamagedUsage: true})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			report, err := store.RepairUsage(session.UsageRepairQuarantine, journalPath)
			if err != nil {
				t.Fatal(err)
			}
			if report.CarryForward == nil || report.CarryForward.Usage.TotalTokens != 90 {
				t.Fatalf("carry-forward lost valid prefix: %+v", report)
			}
			c.Session = store
			history := []llm.Message{{Role: "user", Content: "continue"}}

			if strict {
				c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
					t.Fatal("strict mode dispatched before lower-bound acknowledgment")
					return nil, io.EOF
				})
				_, _, err = c.Run(t.Context(), history)
				var unavailable *turnbudget.Unavailable
				if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), report.CarryForward.QuarantinedFile) || !strings.Contains(err.Error(), "--accept-lower-bound") {
					t.Fatalf("strict error did not name quarantined file and way out: %v", err)
				}
				if _, _, err := store.AcceptUsageLowerBound(); err != nil {
					t.Fatal(err)
				}
			}

			calls := 0
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				calls++
				return budgetResponse(budgetSSE("ok", nil, newInt(15), true)), nil
			})
			var events []Event
			c.OnEvent = func(e Event) { events = append(events, e) }
			_, _, err = c.Run(t.Context(), history)
			requireBudgetStop(t, c, events, err, TerminalBudgetExceeded)
			if calls != 1 || c.LastTurnBudget == nil || c.LastTurnBudget.SessionReportedTokens != 105 || !c.LastTurnBudget.LowerBound || !c.LastTurnBudget.BaselineIncomplete {
				t.Fatalf("carried-forward cap was not enforced with lower-bound semantics: calls=%d state=%+v err=%v", calls, c.LastTurnBudget, err)
			}
			requireBaselineNotice(t, events)
		})
	}
}

func taskOutcomes(t *testing.T, store *session.Store) int {
	t.Helper()
	history, err := session.Load(store.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range history {
		if m.Kind == "task_outcome" && strings.Contains(m.Content, `"outcome":"incomplete"`) && strings.Contains(m.Content, `"reason":"budget_unavailable"`) {
			n++
		}
	}
	return n
}

func requireBaselineNotice(t *testing.T, events []Event) {
	t.Helper()
	n := 0
	for _, ev := range events {
		if ev.Kind == EventNotice && strings.Contains(ev.Text, "metering baseline is incomplete") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("baseline notices=%d events=%+v", n, events)
	}
}

func TestStrictMalformedUsageSavesIncompleteOutcome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{MaxTokens: capInt(100), StrictMetering: capBool(true)})
	store, err := session.Open("strict-malformed", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, _, err = c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
	if taskOutcomes(t, store) != 1 {
		t.Fatal("strict malformed usage did not save an incomplete outcome")
	}
	if !errors.Is(c.persistErr, session.ErrInvalidProviderUsage) {
		t.Fatalf("quarantine was not a sentinel: %v", c.persistErr)
	}
}

func TestCostCapOnlyNegativeTokensStopAsBudgetUnavailable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	// The issue's example leaves strict metering unset, so the first gap is
	// allowed. Strict mode is what stops that same report immediately.
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			c := budgetConfig(t, &turnbudget.Policy{MaxTokens: capInt(0), MaxCostUSD: capUSD(5), StrictMetering: capBool(strict)})
			c.UsageRates = llm.Rates{InputPerMTok: 1, OutputPerMTok: 1, CachedPerMTok: 1, Configured: true, Complete: true}
			c.MaxLLMAttempts = 1
			store, err := session.Open("cost-only-negative", session.OpenOptions{Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			c.Session = store
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				body := "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
				return budgetResponse(body), nil
			})
			history := []llm.Message{{Role: "user", Content: "work"}}
			var events []Event
			run := func() error {
				events = nil
				c.OnEvent = func(e Event) { events = append(events, e) }
				_, _, err := c.Run(t.Context(), history)
				return err
			}
			err = run()
			if strict {
				requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
				if taskOutcomes(t, store) != 1 {
					t.Fatal("strict cost-only negative tokens did not save an incomplete outcome")
				}
				return
			}
			if err != nil {
				t.Fatalf("first non-strict gap stopped: %v", err)
			}
			if err = run(); err != nil {
				t.Fatalf("second non-strict gap stopped: %v", err)
			}
			err = run()
			requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
			if taskOutcomes(t, store) != 1 {
				t.Fatal("third non-strict gap did not save an incomplete outcome")
			}
		})
	}
}

func TestOverflowingTurnUsageIsQuarantine(t *testing.T) {
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	_, cancel, err := c.startBudget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	c.addObservedUsage(&llm.Usage{PromptTokens: math.MaxInt, TotalTokens: math.MaxInt}, llm.Usage{PromptTokens: 1, TotalTokens: 1})
	if !errors.Is(c.persistErr, errInvalidTurnUsage) || !persistErrIsQuarantine(c.persistErr) {
		t.Fatalf("overflowing turn usage was not quarantined: %v", c.persistErr)
	}
}

func TestManualCompactionUsagePolicy(t *testing.T) {
	history := []llm.Message{{Role: "user", Content: "work"}}

	for _, tc := range []struct {
		name           string
		policy         *turnbudget.Policy
		rates          bool
		usedTokens     int
		responseTokens int
		withoutSession bool
		wantTokens     int64
		wantSession    int64
		wantCost       turnbudget.CostCap
		wantSessionUSD turnbudget.CostCap
		wantCalls      int
		unavailable    string
		exceeded       string
	}{
		{
			name: "omitted", wantTokens: turnbudget.DefaultMaxTokens,
			wantSession: turnbudget.DefaultMaxSessionTokens, wantCalls: 1,
		},
		{
			name: "turn cost only with rates", policy: &turnbudget.Policy{MaxCostUSD: capUSD(5)},
			rates: true, wantCost: turnbudget.CostCapEnforced, wantCalls: 1,
		},
		{
			name: "turn cost only without rates", policy: &turnbudget.Policy{MaxCostUSD: capUSD(5)},
			wantTokens: turnbudget.DefaultMaxTokens, wantCost: turnbudget.CostCapUnenforced, wantCalls: 1,
		},
		{
			name: "turn fallback exceeded", policy: &turnbudget.Policy{MaxCostUSD: capUSD(5)},
			responseTokens: int(turnbudget.DefaultMaxTokens) + 1, wantTokens: turnbudget.DefaultMaxTokens,
			wantCost: turnbudget.CostCapUnenforced, wantCalls: 1, exceeded: "tokens",
		},
		{
			name: "session cost only with rates", policy: &turnbudget.Policy{MaxSessionCostUSD: capUSD(5)},
			rates: true, wantSessionUSD: turnbudget.CostCapEnforced, wantCalls: 1,
		},
		{
			name: "session cost only without rates", policy: &turnbudget.Policy{MaxSessionCostUSD: capUSD(5)},
			wantSession: turnbudget.DefaultMaxSessionTokens, wantSessionUSD: turnbudget.CostCapUnenforced, wantCalls: 1,
		},
		{
			name: "session fallback exhausted", policy: &turnbudget.Policy{MaxSessionCostUSD: capUSD(5)},
			usedTokens: int(turnbudget.DefaultMaxSessionTokens), wantSession: turnbudget.DefaultMaxSessionTokens,
			wantSessionUSD: turnbudget.CostCapUnenforced, exceeded: "session_tokens",
		},
		{
			name: "session fallback without a journal", policy: &turnbudget.Policy{MaxSessionCostUSD: capUSD(5)},
			withoutSession: true, wantSession: turnbudget.DefaultMaxSessionTokens,
			wantSessionUSD: turnbudget.CostCapUnenforced, unavailable: "session_cost_usd",
		},
		{
			name:     "explicit zero turn tokens without rates",
			policy:   &turnbudget.Policy{MaxTokens: capInt(0), MaxCostUSD: capUSD(5)},
			wantCost: turnbudget.CostCapUnenforced, unavailable: "cost_usd",
		},
		{
			name:           "explicit zero session tokens without rates",
			policy:         &turnbudget.Policy{MaxSessionTokens: capInt(0), MaxSessionCostUSD: capUSD(5)},
			wantSessionUSD: turnbudget.CostCapUnenforced, unavailable: "session_cost_usd",
		},
		{
			name:   "explicit zero with rates",
			policy: &turnbudget.Policy{MaxTokens: capInt(0), MaxSessionTokens: capInt(0), MaxCostUSD: capUSD(5), MaxSessionCostUSD: capUSD(5)},
			rates:  true, wantCost: turnbudget.CostCapEnforced, wantSessionUSD: turnbudget.CostCapEnforced, wantCalls: 1,
		},
		{
			name: "only turn token cap", policy: &turnbudget.Policy{MaxTokens: capInt(100)},
			wantTokens: 100, wantCalls: 1,
		},
		{
			name: "mixed with rates", policy: &turnbudget.Policy{MaxTokens: capInt(100), MaxCostUSD: capUSD(5)},
			rates: true, wantTokens: 100, wantCost: turnbudget.CostCapEnforced, wantCalls: 1,
		},
		{
			name:       "explicit turn tokens and session fallback",
			policy:     &turnbudget.Policy{MaxTokens: capInt(100), MaxCostUSD: capUSD(5), MaxSessionCostUSD: capUSD(5)},
			wantTokens: 100, wantSession: turnbudget.DefaultMaxSessionTokens,
			wantCost: turnbudget.CostCapUnenforced, wantSessionUSD: turnbudget.CostCapUnenforced, wantCalls: 1,
		},
		{
			name:        "explicit zero with a token cap in the other scope",
			policy:      &turnbudget.Policy{MaxTokens: capInt(0), MaxCostUSD: capUSD(5), MaxSessionTokens: capInt(100)},
			wantSession: 100, wantCost: turnbudget.CostCapUnenforced, wantCalls: 1,
		},
		{
			name: "zero dollar cap", policy: &turnbudget.Policy{MaxCostUSD: capUSD(0)},
			wantCalls: 1,
		},
		{
			name: "strict turn without rates", policy: &turnbudget.Policy{MaxCostUSD: capUSD(5), StrictMetering: capBool(true)},
			unavailable: "cost_usd", wantCost: turnbudget.CostCapUnenforced,
		},
		{
			name:        "strict session without rates despite turn tokens",
			policy:      &turnbudget.Policy{MaxTokens: capInt(100), MaxSessionCostUSD: capUSD(5), StrictMetering: capBool(true)},
			unavailable: "session_cost_usd", wantTokens: 100, wantSessionUSD: turnbudget.CostCapUnenforced,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			c := budgetConfig(t, tc.policy)
			if tc.rates {
				c.UsageRates = llm.Rates{InputPerMTok: 1, OutputPerMTok: 1, CachedPerMTok: 1, Configured: true, Complete: true}
			}
			if !tc.withoutSession {
				store, err := session.Open("compact-policy", session.OpenOptions{Workspace: c.Exec.Root})
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				c.Session = store
			}
			if tc.usedTokens > 0 {
				err := c.Session.RecordUsage(session.UsageAttempt{
					ID: "FIRSTID", Request: llm.RequestTrace{
						ID: "FIRSTID", Usage: &llm.Usage{PromptTokens: tc.usedTokens, TotalTokens: tc.usedTokens}, TokensComplete: true,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				calls++
				return budgetResponse(budgetSSE("summary", nil, newInt(max(tc.responseTokens, 1)), true)), nil
			})
			_, _, err := c.Compact(t.Context(), history)
			switch {
			case tc.unavailable != "":
				var unavailable *turnbudget.Unavailable
				if !errors.As(err, &unavailable) || unavailable.Resource != tc.unavailable {
					t.Errorf("want unavailable for %s, got %v", tc.unavailable, err)
				}
			case tc.exceeded != "":
				var exceeded *turnbudget.Exceeded
				if !errors.As(err, &exceeded) || exceeded.Resource != tc.exceeded {
					t.Errorf("want exceeded for %s, got %v", tc.exceeded, err)
				}
			case err != nil:
				t.Errorf("compact failed: %v", err)
			}
			if calls != tc.wantCalls {
				t.Errorf("sent %d provider requests, want %d", calls, tc.wantCalls)
			}
			if tc.wantCost == "" {
				tc.wantCost = turnbudget.CostCapNone
			}
			if tc.wantSessionUSD == "" {
				tc.wantSessionUSD = turnbudget.CostCapNone
			}
			state := c.LastTurnBudget
			if state == nil || state.Limits.Tokens != tc.wantTokens || state.Limits.SessionTokens != tc.wantSession ||
				state.Limits.Duration != 0 || state.CostCap != tc.wantCost || state.SessionCostCap != tc.wantSessionUSD {
				t.Errorf("budget = %+v, want turn %d/%s and session %d/%s", state, tc.wantTokens, tc.wantCost, tc.wantSession, tc.wantSessionUSD)
			}
		})
	}
}

func TestManualCompactionCountsPersistedTokenGapsWhenRatesAreUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tokensMissing bool
	}{
		{name: "complete tokens without prices"},
		{name: "missing tokens and prices", tokensMissing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", t.TempDir())
			c := budgetConfig(t, &turnbudget.Policy{MaxSessionCostUSD: capUSD(5)})
			store, err := session.Open("compact-resumed", session.OpenOptions{Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			for i := range turnbudget.MaxConsecutiveUnmetered {
				id := fmt.Sprintf("ATTEMPT%d", i)
				trace := llm.RequestTrace{ID: id, Outcome: "complete"}
				if !tc.tokensMissing {
					trace.Usage = &llm.Usage{PromptTokens: 10, TotalTokens: 10}
					trace.TokensComplete = true
				}
				if err := store.RecordUsage(session.UsageAttempt{ID: id, Request: trace}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			resumed, err := session.Open("compact-resumed", session.OpenOptions{Workspace: c.Exec.Root, Existing: true})
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			c.Session = resumed
			calls := 0
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				calls++
				var tokens *int
				if !tc.tokensMissing {
					tokens = newInt(1)
				}
				return budgetResponse(budgetSSE("summary", nil, tokens, true)), nil
			})
			_, _, err = c.Compact(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
			if tc.tokensMissing {
				var unavailable *turnbudget.Unavailable
				if !errors.As(err, &unavailable) || unavailable.Resource != "tokens" {
					t.Errorf("want unavailable for tokens, got %v", err)
				}
			} else if err != nil {
				t.Errorf("complete token reports should allow compaction: %v", err)
			}
			state := c.LastTurnBudget
			if calls != 1 || state == nil || state.SessionCostCap != turnbudget.CostCapUnenforced || state.SessionCostComplete {
				t.Errorf("calls = %d, budget = %+v", calls, state)
			} else if !tc.tokensMissing && (state.ConsecutiveUnmetered != 0 || state.UnmeteredAttempts != 0 || state.SessionReportedTokens != 21) {
				t.Errorf("complete token usage should count toward the session cap without a metering gap: %+v", state)
			}
		})
	}
}

func TestBaselineWarningReachesThePrintPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{MaxSessionTokens: capInt(100)})
	store, err := session.Open("baseline-print", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsage(session.UsageAttempt{
		ID:      "FIRSTID",
		Request: llm.RequestTrace{ID: "FIRSTID", Usage: &llm.Usage{PromptTokens: 10, TotalTokens: 10}, TokensComplete: true},
	}); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(journalPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	store, err = session.Open("baseline-print", session.OpenOptions{Workspace: c.Exec.Root, Existing: true, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.RepairUsage(session.UsageRepairQuarantine, journalPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AcceptUsageLowerBound(); err != nil {
		t.Fatal(err)
	}
	c.Session = store
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, cancel, err := c.startBudget(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	requireBaselineNotice(t, events)
}

func TestOutcomeWriteFailureReplacesQuarantine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{MaxTokens: capInt(100), StrictMetering: capBool(true)})
	store, err := session.Open("outcome-write-fails", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	orig := storeAppend
	storeAppend = func(s *session.Store, m llm.Message) error {
		if m.Kind == "task_outcome" {
			return os.ErrPermission
		}
		return orig(s, m)
	}
	defer func() { storeAppend = orig }()
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, _, err = c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	if persistErrIsQuarantine(c.persistErr) || !errors.Is(err, os.ErrPermission) || c.LastTerminalReason != TerminalError {
		t.Fatalf("storage failure stayed a quarantine: reason=%s persist=%v err=%v", c.LastTerminalReason, c.persistErr, err)
	}
	if taskOutcomes(t, store) != 0 {
		t.Fatal("a failed outcome append was reported as saved")
	}
	requireBudgetStop(t, c, events, err, TerminalError)
}

func TestJournalQuarantineOfAggregateOverflowStopsStrict(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	store, err := session.Open("aggregate-overflow", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.RecordUsage(session.UsageAttempt{
		ID:      "SEEDED",
		Request: llm.RequestTrace{ID: "SEEDED", Usage: &llm.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2, ReasoningTokens: math.MaxInt}, TokensComplete: true, PriceCountsComplete: true},
	}); err != nil {
		t.Fatal(err)
	}
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"kept\"}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2,\"completion_tokens_details\":{\"reasoning_tokens\":1}}}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	_, _, err = c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	requireBudgetStop(t, c, events, err, TerminalBudgetUnavailable)
	if taskOutcomes(t, store) != 1 || c.LastTurnBudget.ReportedTokens != 0 {
		t.Fatalf("journal quarantine was counted or not saved: tokens=%d outcomes=%d", c.LastTurnBudget.ReportedTokens, taskOutcomes(t, store))
	}
}

func TestCompactJournalWriteFailureOutranksBudgetStop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	// Strict plus a negative report makes the tracker stop too. The storage
	// error still has to be the result, or reverting the precedence looks green.
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	store, err := session.Open("compact-journal-fails", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"summary\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	c.CompactHistory = func(ctx context.Context, history []llm.Message) (string, llm.Usage, error) {
		return c.Summarize(ctx, history, nil)
	}
	session.SetUsageAppendFault(func() error {
		return os.ErrClosed
	})
	defer session.SetUsageAppendFault(nil)
	_, _, err = c.Compact(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	var unavailable *turnbudget.Unavailable
	if !errors.Is(err, os.ErrClosed) || errors.As(err, &unavailable) {
		t.Fatalf("compaction hid the journal write failure: %v", err)
	}
}

func TestCompactQuarantineClearsTheCallbackMarker(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	store, err := session.Open("compact-quarantine-marker", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	root := c.Exec.Root
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"summary\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	c.CompactHistory = func(ctx context.Context, history []llm.Message) (string, llm.Usage, error) {
		return c.Summarize(ctx, history, nil)
	}
	_, _, err = c.Compact(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	var unavailable *turnbudget.Unavailable
	if !errors.As(err, &unavailable) {
		t.Fatalf("strict compact did not stop on the quarantined report: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open("compact-quarantine-marker", session.OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.RecoveryGap || totals.InvalidAttempts != 1 {
		t.Fatalf("callback marker survived quarantine: %+v %v", totals, err)
	}
}

func TestCompactMarkerCleanupFailureReplacesQuarantine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	c := budgetConfig(t, &turnbudget.Policy{StrictMetering: capBool(true)})
	store, err := session.Open("compact-marker-cleanup", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"summary\"}}],\"usage\":{\"prompt_tokens\":-1,\"completion_tokens\":0,\"total_tokens\":-1}}\n\ndata: [DONE]\n\n"
		return budgetResponse(body), nil
	})
	c.CompactHistory = func(ctx context.Context, history []llm.Message) (string, llm.Usage, error) {
		text, usage, err := c.Summarize(ctx, history, nil)
		// The report is quarantined. Removing the wrapper marker is the
		// only write left, so a read-only journal directory fails that.
		if chmodErr := os.Chmod(filepath.Dir(filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")), 0500); chmodErr != nil {
			return "", llm.Usage{}, chmodErr
		}
		return text, usage, err
	}
	defer os.Chmod(filepath.Dir(filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")), 0700)
	_, _, err = c.Compact(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
	var unavailable *turnbudget.Unavailable
	if err == nil || !strings.Contains(err.Error(), "permission denied") || errors.As(err, &unavailable) || persistErrIsQuarantine(c.persistErr) {
		t.Fatalf("marker cleanup failure stayed a budget stop: %v persist=%v", err, c.persistErr)
	}
}
