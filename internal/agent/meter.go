package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/tools"
)

const notExecutedKind = "not_executed"

func (c *Config) addObservedUsage(dst *llm.Usage, u llm.Usage) {
	if dst == nil || !u.Valid() {
		return
	}
	if dst.CanAdd(u) {
		dst.Add(u)
	}
}

func (c *Config) noteStorageErr(err error) {
	if err == nil || c.persistErr != nil {
		return
	}
	c.persistErr = err
}

func (c *Config) notePersistErr(err error) {
	c.noteStorageErr(err)
}

func (c *Config) requestContext(ctx context.Context, operation string, attempt int, spent *llm.Usage) context.Context {
	if c.worker != nil {
		op := "Subtask " + operation
		ctx = llm.WithRequestStart(ctx, func(tr llm.RequestTrace) error {
			reply := c.worker.call(investigationRequest{Kind: "begin", ID: tr.ID, Operation: op, Attempt: attempt})
			if reply.StorageError != "" {
				c.noteStorageErr(fmt.Errorf("%s", reply.StorageError))
				return c.persistErr
			}
			return reply.err()
		})
		ctx = llm.WithRequestAbort(ctx, func(id string) {
			c.worker.call(investigationRequest{Kind: "undispatched", ID: id})
		})
	}
	return llm.WithRequestObserver(ctx, func(tr llm.RequestTrace) {
		if tr.Usage != nil && tr.Usage.Valid() {
			c.addObservedUsage(spent, *tr.Usage)
		}
		if c.worker != nil {
			op := "Subtask " + operation
			reply := c.worker.call(investigationRequest{Kind: "usage", ID: tr.ID, Operation: op, Attempt: attempt, Trace: &tr})
			if reply.StorageError != "" {
				c.noteStorageErr(fmt.Errorf("%s", reply.StorageError))
			}
		}
		if c.TraceRequests {
			if c.Session != nil && c.worker == nil {
				if raw, err := json.Marshal(tr); err == nil {
					_ = c.Session.Audit(tools.AuditEntry{
						TS:       time.Now(),
						Kind:     "llm_request",
						Tool:     operation,
						Args:     string(raw),
						ExitCode: -1,
					})
				}
			}
			c.emit(Event{
				Kind:      EventLLMRequest,
				Operation: operation,
				Attempt:   attempt,
				Request:   &tr,
			})
		}
	})
}

func (c *Config) rejectSkippedTools(calls []llm.ToolCall, err error, startedInvocation ...string) []llm.Message {
	var results []llm.Message
	for i, tc := range calls {
		obs := fmt.Sprintf("Not executed: %v", err)
		invocation := ""
		if i == 0 && len(startedInvocation) > 0 {
			invocation = startedInvocation[0]
		} else {
			c.emit(Event{Kind: EventToolStart, ToolName: tc.Function.Name, ToolArgs: tc.Function.Arguments, ToolCallID: tc.ID})
		}
		c.emit(Event{Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, InvocationID: invocation, ToolOutput: obs, ToolErr: err})
		result := llm.Message{Role: "tool", Kind: notExecutedKind, ToolCallID: tc.ID, InvocationID: invocation, ToolError: true, Content: obs}
		results = append(results, result)
		c.persist(result)
	}
	return results
}
