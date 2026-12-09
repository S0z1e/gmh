package agent

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
)

// The two background slots are independent of the existing foreground call.
const maxBackgroundSubtasks = 2

type SubtaskStatus struct {
	InvocationID string `json:"invocation_id"`
	ToolCallID   string `json:"tool_call_id"`
	Transcript   string `json:"transcript"`
	Background   bool   `json:"background"`
	Status       string `json:"status"`
}

type liveSubtask struct {
	SubtaskStatus
	ctx    context.Context
	cancel context.CancelFunc
}

type activeSubtasks struct {
	mu   sync.Mutex
	byID map[string]*liveSubtask
}

func (s *activeSubtasks) start(parent context.Context, status SubtaskStatus, deadline time.Time) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]*liveSubtask)
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	status.Status = "running"
	s.byID[status.InvocationID] = &liveSubtask{status, ctx, cancel}
	return ctx
}

// finish and CancelSubtask choose the winner of a cancellation/result race
// under the same lock. Keep the ID visible until its receipt is published.
func (s *activeSubtasks) finish(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	child := s.byID[id]
	err := child.ctx.Err()
	child.cancel()
	child.cancel = nil
	child.Status = "settling"
	return err
}

func (s *activeSubtasks) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
}

// CancelSubtask affects only the named investigation. A settled ID cannot
// cancel another child, even if the provider reuses its tool-call ID.
func (c *Config) CancelSubtask(id string) bool {
	s := &c.activeSubtasks
	s.mu.Lock()
	defer s.mu.Unlock()
	child := s.byID[id]
	if child == nil || child.cancel == nil || child.ctx.Err() != nil {
		return false
	}
	child.Status = "cancelling"
	child.cancel()
	return true
}

func (c *Config) Subtasks() []SubtaskStatus {
	s := &c.activeSubtasks
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SubtaskStatus, 0, len(s.byID))
	for _, child := range s.byID {
		out = append(out, child.SubtaskStatus)
	}
	slices.SortFunc(out, func(a, b SubtaskStatus) int { return cmp.Compare(a.InvocationID, b.InvocationID) })
	return out
}

type subtaskCompletion struct {
	finalized bool
	callID    string
	report    session.SubtaskResult
	usage     llm.Usage
	err       error // parent storage/accounting failure
}

type backgroundSubtasks struct {
	// Only child workers send here. The parent alone owns pending, usage,
	// its conversation, and the order of receipts relative to checkpoints.
	done    chan subtaskCompletion
	pending int
	usage   llm.Usage
}

func (c *Config) startBackground(d *delegation) {
	if c.background == nil {
		c.background = &backgroundSubtasks{done: make(chan subtaskCompletion, maxBackgroundSubtasks)}
	}
	b := c.background
	b.pending++
	d.start(true)
	go func() { b.done <- d.run() }()
}

func (c *Config) deliverSubtask(msgs []llm.Message, done subtaskCompletion) []llm.Message {
	b := c.background
	b.pending--
	c.addObservedUsage(&b.usage, done.usage)
	defer c.activeSubtasks.remove(done.report.InvocationID)
	if !done.finalized {
		c.noteStorageErr(done.err)
		return msgs
	}
	m := done.report.BackgroundDelivery()
	c.persist(m)
	if c.persistErr == nil {
		c.emit(Event{Kind: EventSubtaskDone, Text: done.report.Status, ToolName: tools.DelegateTool, ToolCallID: done.callID,
			InvocationID: done.report.InvocationID, ToolOutput: m.Content, ToolOutputFile: done.report.Transcript,
			ToolTruncated: done.report.Truncated})
		msgs = append(msgs, m)
	}
	c.notePersistErr(done.err)
	return msgs
}

func (c *Config) collectBackgroundSubtasks(msgs []llm.Message) []llm.Message {
	for c.background != nil && c.background.pending > 0 {
		select {
		case done := <-c.background.done:
			msgs = c.deliverSubtask(msgs, done)
		default:
			return msgs
		}
	}
	return msgs
}

// Every exit from the turn joins the workers before its budget, session or
// callbacks can be reused. A normal final answer first waits for findings in
// the model loop. On abort, failure or a step cap, cancel the remaining work.
func (c *Config) settleBackgroundSubtasks(msgs []llm.Message) []llm.Message {
	if c.background == nil || c.background.pending == 0 {
		return msgs
	}
	for _, child := range c.Subtasks() {
		if child.Background {
			c.CancelSubtask(child.InvocationID)
		}
	}
	for c.background.pending > 0 {
		msgs = c.deliverSubtask(msgs, <-c.background.done)
	}
	return msgs
}
