package session

import (
	"encoding/json"

	"minimalharness/internal/llm"
)

const SubtaskResultKind = "subtask_result"
const subtaskStartRole = "__subtask_started__"

type SubtaskResult struct {
	Status     string `json:"status"`
	Transcript string `json:"transcript"`
	Reason     string `json:"reason,omitempty"`
	Result     string `json:"result,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
}

func (r SubtaskResult) Text() string {
	data, _ := json.Marshal(r) // only strings and a bool
	return string(data)
}

// RecordSubtaskStart commits the reference before the child's first request.
func (s *Store) RecordSubtaskStart(inv llm.ToolInvocation, transcript string) error {
	return s.Append(llm.Message{
		Role: subtaskStartRole, ToolCallID: inv.ToolCallID, InvocationID: inv.ID, Content: transcript,
	})
}

func unsettledSubtask(start llm.Message, interrupted bool) llm.Message {
	state := "pending"
	if interrupted {
		state = "interrupted"
	}
	report := SubtaskResult{Status: state, Transcript: start.Content}
	return llm.Message{
		Role: "tool", Kind: SubtaskResultKind, ToolCallID: start.ToolCallID, InvocationID: start.InvocationID,
		Content: report.Text(), ToolError: interrupted,
		Observation: &llm.ToolObservation{Tool: "delegate", OutputFile: start.Content, Recovery: interrupted},
	}
}

// A child runs in the foreground of one assistant batch. Only an open call in
// the last batch can still accept a result when the writer lease is acquired.
type pendingSubtask struct{ start llm.Message }

func (p *pendingSubtask) observe(_ []byte, m llm.Message) {
	switch {
	case m.Role == subtaskStartRole:
		p.start = m
	case p.start.Role != "" && (m.Role == "assistant" || IsTurnStart(m) || m.Role == compactMarkerRole ||
		m.Role == clearMarkerRole || m.Role == "tool" && m.InvocationID == p.start.InvocationID):
		p.start = llm.Message{}
	}
}
