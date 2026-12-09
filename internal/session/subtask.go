package session

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"minimalharness/internal/llm"
)

const SubtaskResultKind = "subtask_result"
const subtaskStartRole = "__subtask_started__"
const subtaskDir = "subtasks"

// NewSubtask creates a foreground transcript in the parent's stable output
// family. The parent owns the writer lease and the lifetime of the attachment.
func (s *Store) NewSubtask() (*Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.file == nil {
		return nil, os.ErrClosed
	}
	unlock, err := lockManagement()
	if err != nil {
		return nil, err
	}
	defer unlock()
	family, path, err := s.openUsageFamilyRootLocked(true)
	if err != nil {
		return nil, err
	}
	defer family.Close()
	dir, err := openSessionChildDirRoot(family, subtaskDir, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err := syncRootDirectory(family); err != nil {
		return nil, err
	}
	id := "subtask-" + rand.Text()
	name := id + ".jsonl"
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(json.NewEncoder(f).Encode(s.header), f.Sync(), syncRootDirectory(dir)); err != nil {
		return nil, errors.Join(err, f.Close(), dir.Remove(name))
	}
	return &Store{ID: id, Path: filepath.Join(path, subtaskDir, name), file: f, header: s.header}, nil
}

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
