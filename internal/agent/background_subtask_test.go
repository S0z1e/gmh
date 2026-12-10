package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/turnbudget"
)

func TestBackgroundChildrenCompeteForLastAllowance(t *testing.T) {
	for _, sessionCap := range []bool{false, true} {
		t.Run(map[bool]string{true: "session", false: "turn"}[sessionCap], func(t *testing.T) {
			limit := int64(4)
			policy := &turnbudget.Policy{MaxTokens: &limit}
			if sessionCap {
				policy = &turnbudget.Policy{MaxSessionTokens: &limit}
			}
			c := subtaskConfig(t, policy)
			parentAdvanced := make(chan struct{})
			var parents, children atomic.Int32
			var finalSeen atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Messages []llm.Message }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, m := range req.Messages {
					if m.Role == "user" && strings.HasPrefix(m.Content, "candidate ") {
						children.Add(1)
						select {
						case <-parentAdvanced:
							fmt.Fprint(w, budgetSSE("one paid finding", nil, newInt(1), true))
						case <-r.Context().Done():
						}
						return
					}
				}
				switch parents.Add(1) {
				case 1:
					calls := []llm.ToolCall{
						budgetCall("a", "delegate", `{"task":"candidate a","context":"","background":true}`),
						budgetCall("b", "delegate", `{"task":"candidate b","context":"","background":true}`),
					}
					fmt.Fprint(w, budgetSSE("", calls, newInt(1), true))
					return
				case 2:
					close(parentAdvanced)
				}
				var found, refused bool
				for _, m := range req.Messages {
					if m.Role == "user" {
						found = found || strings.Contains(m.Content, "one paid finding")
						refused = refused || strings.Contains(m.Content, "child_token_limit")
					}
				}
				tokens := 0
				if found && refused {
					finalSeen.Store(true)
					tokens = 2 // the last two tokens belong to the parent
				}
				fmt.Fprint(w, budgetSSE("parent answer", nil, &tokens, true))
			}))
			defer srv.Close()
			c.Client = &llm.Client{API: "chat", APIKey: "fake", Model: "fake", BaseURL: srv.URL}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			answer, used, err := c.Run(ctx, []llm.Message{{Role: "user", Kind: "task", Content: "investigate"}})
			if err != nil || answer != "parent answer" || !finalSeen.Load() || children.Load() != 1 || used.TotalTokens != 4 {
				t.Fatalf("answer=%q child HTTP calls=%d usage=%+v error=%v", answer, children.Load(), used, err)
			}
			totals, err := c.Session.UsageTotals()
			if err != nil || totals.Attempts != int(parents.Load()+1) || totals.Usage.TotalTokens != 4 || c.LastTurnBudget.ReportedTokens != 4 {
				t.Fatalf("ledger=%+v budget=%+v err=%v", totals, c.LastTurnBudget, err)
			}
		})
	}
}

func TestSubtaskCancellationRacesSettlementByID(t *testing.T) {
	c := &Config{}
	deadline := time.Now().Add(time.Minute)
	other := c.activeSubtasks.start(t.Context(), SubtaskStatus{InvocationID: "other", Background: true}, deadline)
	defer c.activeSubtasks.finish("other")
	for i := range 100 {
		id := fmt.Sprint(i)
		c.activeSubtasks.start(t.Context(), SubtaskStatus{InvocationID: id, Background: true}, deadline)
		start := make(chan struct{})
		stopped := make(chan bool, 1)
		go func() {
			<-start
			stopped <- c.CancelSubtask(id)
		}()
		close(start)
		err := c.activeSubtasks.finish(id)
		if accepted := <-stopped; accepted != (err == context.Canceled) {
			t.Fatalf("cancelled=%v, selected outcome=%v", accepted, err)
		}
		c.activeSubtasks.remove(id)
		if c.CancelSubtask(id) || other.Err() != nil {
			t.Fatal("a settled ID affected a sibling")
		}
	}
}

func TestStepCapSettlesBackgroundChildBeforeGraceAnswer(t *testing.T) {
	c := subtaskConfig(t, nil)
	c.MaxSteps = 2
	started := make(chan struct{})
	var parentCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, m := range req.Messages {
			if m.Role == "user" && m.Content == "slow child" {
				close(started)
				<-r.Context().Done()
				return
			}
		}
		switch parentCalls.Add(1) {
		case 1:
			call := budgetCall("bg", "delegate", `{"task":"slow child","context":"","background":true}`)
			fmt.Fprint(w, budgetSSE("", []llm.ToolCall{call}, newInt(1), true))
		case 2:
			select {
			case <-started:
				fmt.Fprint(w, textSSE("candidate answer"))
			case <-r.Context().Done():
			}
		case 3:
			for _, m := range req.Messages {
				if m.Role == "user" && strings.Contains(m.Content, `"status":"cancelled"`) {
					fmt.Fprint(w, textSSE("child was cancelled at the step cap"))
					return
				}
			}
			t.Error("grace request did not include the child's cancellation receipt")
			fmt.Fprint(w, textSSE("missing receipt"))
		default:
			t.Error("unexpected provider request")
		}
	}))
	defer srv.Close()
	c.Client = &llm.Client{API: "chat", APIKey: "fake", Model: "fake", BaseURL: srv.URL}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	answer, _, err := c.Run(ctx, []llm.Message{{Role: "user", Kind: "task", Content: "investigate"}})
	if err == nil || c.LastTerminalReason != TerminalMaxTurns || answer != "child was cancelled at the step cap" || len(c.Subtasks()) != 0 {
		t.Fatalf("answer=%q, reason=%s, live=%v, err=%v", answer, c.LastTerminalReason, c.Subtasks(), err)
	}
}

func TestBackgroundReceiptPublishedDuringUsageQuarantine(t *testing.T) {
	c := subtaskConfig(t, nil)
	c.background = &backgroundSubtasks{pending: 1}
	c.persistErr = errInvalidProviderUsage
	var events []Event
	c.OnEvent = func(e Event) { events = append(events, e) }
	report := session.SubtaskResult{InvocationID: "child", Transcript: "child.jsonl", Status: "completed", Result: "found"}
	msgs := c.deliverSubtask(nil, subtaskCompletion{finalized: true, callID: "call", report: report})
	history, err := c.Session.Load()
	if err != nil || len(history) != 1 || history[0].Content != report.Text() || len(msgs) != 1 || msgs[0].Content != history[0].Content {
		t.Fatalf("receipt not delivered: history=%v, messages=%v err=%v", history, msgs, err)
	}
	if c.persistErr != errInvalidProviderUsage || len(events) != 1 || events[0].Kind != EventSubtaskDone || events[0].InvocationID != report.InvocationID {
		t.Fatalf("quarantine=%v events=%v", c.persistErr, events)
	}
}
