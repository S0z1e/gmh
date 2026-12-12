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
)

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
	c := subtaskConfig(t)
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
