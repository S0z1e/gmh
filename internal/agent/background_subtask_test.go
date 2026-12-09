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
