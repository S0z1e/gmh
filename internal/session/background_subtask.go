package session

import (
	"encoding/json"
	"fmt"
	"slices"

	"minimalharness/internal/llm"
)

// SubtaskStartedKind is the tool reply that commits a background launch.
// Its eventual result is a turn-internal user message, so subsequent
// assistant batches never acquire a second reply to the original tool call.
const SubtaskStartedKind = "subtask_started"

func (r SubtaskResult) BackgroundDelivery() llm.Message {
	return llm.Message{
		Role: "user", Kind: SubtaskResultKind, InvocationID: r.InvocationID,
		Content: r.Text(), Observation: &llm.ToolObservation{
			Tool: "delegate", OutputFile: r.Transcript, Recovery: r.Status == "interrupted",
		},
	}
}

// Track the launch independently of assistant batches and compaction. A
// checkpoint may omit the launching call while its child is still running.
type pendingBackgroundSubtasks []llm.Message

func (p *pendingBackgroundSubtasks) observe(m llm.Message) {
	switch {
	case m.Role == clearMarkerRole:
		*p = nil
	case m.Role == "tool" && m.Kind == SubtaskStartedKind:
		*p = append(*p, m)
	case m.Role == "user" && m.Kind == SubtaskResultKind:
		*p = slices.DeleteFunc(*p, func(start llm.Message) bool {
			return start.InvocationID == m.InvocationID
		})
	}
}

// Called under the session and output-family writer leases. Appending one
// receipt at a time also makes a partial recovery safe to retry.
func (s *Store) recoverBackgroundSubtasks(pending pendingBackgroundSubtasks) error {
	for _, start := range pending {
		if start.InvocationID == "" || start.Observation == nil || start.Observation.OutputFile == "" {
			return fmt.Errorf("background subtask launch is missing its identity or transcript")
		}
		report := SubtaskResult{InvocationID: start.InvocationID, Transcript: start.Observation.OutputFile, Status: "interrupted"}
		final, err := s.finalizedSubtask(start.InvocationID, report.Transcript)
		if err != nil {
			return err
		}
		if final != nil {
			report = *final
		}
		delivery := report.BackgroundDelivery()
		delivery.Observation.Recovery = true
		data, err := json.Marshal(delivery)
		if err != nil {
			return err
		}
		if err := s.writeRecord(delivery.Role, data); err != nil {
			return err
		}
	}
	return nil
}
