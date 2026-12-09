package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"minimalharness/internal/agent"
	"minimalharness/internal/app"
	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/tools"
	"minimalharness/internal/turnbudget"
)

func TestOversizedReplayEventPreservesEarlierHistory(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "conn-oversize"
	s.writeEvent(Event{Type: "turn_started", Text: "keep me"})
	huge := Event{Type: "tool_end", Output: strings.Repeat("z", maxReplayEventSize)}
	s.writeEvent(huge)
	s.writeEvent(Event{Type: "agent_settled", Text: "done"})

	out.Reset()
	s.handleQuery(Request{ID: "rep", Type: "replay", AfterSequence: 0})
	var resp struct {
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Data.Truncated || len(resp.Data.SkippedSequences) != 1 {
		t.Fatalf("oversized event was not isolated: %+v", resp.Data)
	}
	if len(resp.Data.Events) != 2 {
		t.Fatalf("earlier and later events = %d, want 2", len(resp.Data.Events))
	}
	var first, last Event
	if err := json.Unmarshal(resp.Data.Events[0], &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(resp.Data.Events[1], &last); err != nil {
		t.Fatal(err)
	}
	if first.Type != "turn_started" || last.Type != "agent_settled" {
		t.Fatalf("history lost around oversized event: %s then %s", first.Type, last.Type)
	}
}

func TestCriticalLifecycleSurvivesDeltaBurst(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "conn-critical"
	origEvents := maxReplayEvents
	maxReplayEvents = 8
	t.Cleanup(func() { maxReplayEvents = origEvents })

	// Non-critical frames land first and fill the cap. Lifecycle events that
	// follow must evict those frames instead of the earlier lifecycle events.
	s.writeEvent(Event{Type: "turn_started", Text: "start"})
	for i := 0; i < 6; i++ {
		s.writeEvent(Event{Type: "text_delta", Text: "d"})
	}
	s.writeEvent(Event{Type: "tool_start", Tool: "delegate"})
	s.writeEvent(Event{Type: "subtask_started", Tool: "delegate", InvocationID: "child"})
	s.writeEvent(Event{Type: "tool_end", Tool: "delegate", Output: "ok"})
	s.writeEvent(Event{Type: "approval_request", ID: "appr-1", Tool: "write"})
	s.writeEvent(Event{Type: "continuation_request", ID: "cont-1", Tool: "read"})
	s.writeEvent(Event{Type: "question_request", ID: "quest-1"})
	s.writeEvent(Event{Type: "agent_settled", Text: "settled"})
	s.writeEvent(Event{Type: "step_usage"})

	out.Reset()
	s.handleQuery(Request{ID: "rep", Type: "replay", AfterSequence: 0})
	var resp struct {
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, raw := range resp.Data.Events {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		got[ev.Type]++
	}
	if len(resp.Data.Events) > maxReplayEvents {
		t.Fatalf("replay retained %d events, cap %d", len(resp.Data.Events), maxReplayEvents)
	}
	for _, typ := range []string{"turn_started", "tool_start", "subtask_started", "tool_end", "approval_request", "agent_settled"} {
		if got[typ] == 0 {
			t.Fatalf("missing critical %s in %+v (events=%d)", typ, got, len(resp.Data.Events))
		}
	}
}

func TestContinuationAndQuestionSurviveDeltaBurst(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "conn-dialogs"
	origEvents := maxReplayEvents
	maxReplayEvents = 4
	t.Cleanup(func() { maxReplayEvents = origEvents })
	for i := 0; i < 4; i++ {
		s.writeEvent(Event{Type: "text_delta", Text: "d"})
	}
	s.writeEvent(Event{Type: "continuation_request", ID: "cont-1", Tool: "read"})
	s.writeEvent(Event{Type: "question_request", ID: "quest-1"})
	out.Reset()
	s.handleQuery(Request{ID: "rep", Type: "replay", AfterSequence: 0})
	var resp struct {
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, raw := range resp.Data.Events {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		got[ev.Type]++
	}
	if got["continuation_request"] != 1 || got["question_request"] != 1 {
		t.Fatalf("dialog events were evicted: %+v", got)
	}
}

func TestDurableReplaySurvivesProcessRestart(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "conn-durable"
	s.writeEvent(Event{Type: "turn_started", Text: "before restart"})
	s.writeEvent(Event{Type: "agent_settled", Text: "persisted"})
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.replayLog = nil

	// A new process has a new connection id and an empty memory buffer. It
	// resumes the previous connection from the session replay file. HOME stays
	// put so both servers share ~/.minimal-harness/sessions.
	home := os.Getenv("HOME")
	next, out := usageRegressionServer(t, false)
	t.Setenv("HOME", home)
	next.app.Store = s.app.Store
	next.connectionID = "conn-new"
	reopened, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	next.replayLog = reopened
	next.replayLogID = s.app.Store.ID
	t.Cleanup(func() { _ = reopened.close() })
	out.Reset()
	done := make(chan struct{})
	go func() {
		next.handleQuery(Request{ID: "resume", Type: "replay", AfterSequence: 0, ConnectionID: "conn-durable", ResumeSession: s.app.Store.ID})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("replay of the open session log blocked on its own lock")
	}
	var resp struct {
		Type  string     `json:"type"`
		Error string     `json:"error"`
		Data  replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Type != "response" || resp.Error != "" {
		t.Fatalf("replay after restart: type=%s err=%s", resp.Type, resp.Error)
	}
	if resp.Data.ConnectionID != "conn-durable" || resp.Data.Session != s.app.Store.ID || len(resp.Data.Events) != 2 || !resp.Data.OutputOpen {
		t.Fatalf("durable page: id=%s session=%s events=%d open=%t", resp.Data.ConnectionID, resp.Data.Session, len(resp.Data.Events), resp.Data.OutputOpen)
	}
}

func TestReplayAfterLosingUnsyncedStreamTail(t *testing.T) {
	synctest.Test(t, testReplayAfterLosingUnsyncedStreamTail)
}

func testReplayAfterLosingUnsyncedStreamTail(t *testing.T) {
	writer, writerOut := usageRegressionServer(t, false)
	writer.connectionID = "stream"
	sessionID := writer.app.Store.ID
	log, err := openReplayLog(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.close() })
	writer.replayLog = log
	writer.replayLogID = sessionID

	var device replaySyncDevice
	log.syncFile = device.syncFile

	type page struct {
		ConnectionID           string  `json:"connection_id"`
		Session                string  `json:"session"`
		Events                 []Event `json:"events"`
		LatestSequence         uint64  `json:"latest_sequence"`
		NextAfterSequence      uint64  `json:"next_after_sequence"`
		HasMore                bool    `json:"has_more"`
		Truncated              bool    `json:"truncated"`
		ReplayLog              string  `json:"replay_log"`
		StreamTailMayBeMissing bool    `json:"stream_tail_may_be_missing"`
	}
	readPage := func(s *Server, out *bytes.Buffer, after uint64) page {
		t.Helper()
		out.Reset()
		s.handleQuery(Request{ID: "page", Type: "replay", ConnectionID: writer.connectionID, ResumeSession: sessionID, AfterSequence: after})
		if out.Len() > maxOutputFrameBytes {
			t.Fatalf("replay frame is %d bytes", out.Len())
		}
		var resp struct {
			Type  string `json:"type"`
			Error string `json:"error"`
			Data  page   `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" {
			t.Fatalf("replay after %d: type=%q error=%q decode=%v", after, resp.Type, resp.Error, err)
		}
		if resp.Data.Truncated || resp.Data.ConnectionID != writer.connectionID || resp.Data.Session != sessionID {
			t.Fatalf("unexpected replay metadata: connection=%q session=%q truncated=%t", resp.Data.ConnectionID, resp.Data.Session, resp.Data.Truncated)
		}
		return resp.Data
	}
	checkEvents := func(p page, after uint64, types ...string) {
		t.Helper()
		if len(p.Events) != len(types) {
			t.Fatalf("after %d: got %d events, want %d", after, len(p.Events), len(types))
		}
		for i, event := range p.Events {
			if event.Sequence <= after || event.Type != types[i] {
				t.Fatalf("got event %q at %d after %d, want %q", event.Type, event.Sequence, after, types[i])
			}
			after = event.Sequence
		}
		if p.NextAfterSequence < after {
			t.Fatalf("next cursor %d is behind sequence %d", p.NextAfterSequence, after)
		}
	}

	large := strings.Repeat("x", 3<<20)
	writer.writeEvent(Event{Type: "turn_started"})
	writer.writeEvent(Event{Type: "text_delta", Text: large})
	writer.writeEvent(Event{Type: "thinking_delta", Text: large})
	writer.writeEvent(Event{Type: "text_delta", Text: large})
	writer.writeEvent(Event{Type: "tool_start"})
	writer.writeEvent(Event{Type: "tool_end"})
	writer.writeEvent(Event{Type: "text_delta", Text: "quiet tail"})
	advanceReplayClock(time.Second - time.Nanosecond)
	if synced, syncs := device.snapshot(); syncs != 3 || synced.Size() >= log.bytes {
		t.Fatalf("before idle deadline: syncs=%d synced=%v appended=%d", syncs, synced, log.bytes)
	}
	advanceReplayClock(time.Nanosecond)
	if synced, syncs := device.snapshot(); syncs != 4 || synced.Size() != log.bytes {
		t.Fatalf("at idle deadline: syncs=%d synced=%v appended=%d", syncs, synced, log.bytes)
	}
	syncedThrough := writer.sequence
	writer.writeEvent(Event{Type: "text_delta", Text: "cached text"})

	first := readPage(writer, writerOut, 0)
	checkEvents(first, 0, "turn_started", "text_delta", "thinking_delta")
	if !first.HasMore || first.StreamTailMayBeMissing {
		t.Fatalf("first live page: more=%t tail warning=%t", first.HasMore, first.StreamTailMayBeMissing)
	}
	writer.writeEvent(Event{Type: "thinking_delta", Text: "cached thinking"})
	seenThrough := writer.sequence
	last := readPage(writer, writerOut, first.NextAfterSequence)
	checkEvents(last, first.NextAfterSequence, "text_delta", "tool_start", "tool_end", "text_delta", "text_delta", "thinking_delta")
	if last.HasMore || last.StreamTailMayBeMissing || last.LatestSequence != seenThrough {
		t.Fatalf("last live page: more=%t tail warning=%t latest=%d", last.HasMore, last.StreamTailMayBeMissing, last.LatestSequence)
	}
	syncErr := errors.New("injected device sync failure")
	device.setError(syncErr)
	advanceReplayClock(replaySyncInterval)
	failed := readPage(writer, writerOut, syncedThrough)
	checkEvents(failed, syncedThrough, "text_delta", "thinking_delta")
	if failed.ReplayLog != replayHealthFailed || failed.StreamTailMayBeMissing || writer.replayLogHealth() != replayHealthFailed {
		t.Fatalf("live health after failed timed sync: log=%q tail warning=%t", failed.ReplayLog, failed.StreamTailMayBeMissing)
	}
	if err := log.close(); !errors.Is(err, syncErr) {
		t.Fatalf("closing dirty log: got %v, want device failure", err)
	}

	home := os.Getenv("HOME")
	reader, readerOut := usageRegressionServer(t, false)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	reader.connectionID = "reconnected"
	cached := readPage(reader, readerOut, syncedThrough)
	checkEvents(cached, syncedThrough, "text_delta", "thinking_delta")
	if cached.HasMore || !cached.StreamTailMayBeMissing || cached.LatestSequence != seenThrough {
		t.Fatalf("process restart: more=%t tail warning=%t latest=%d", cached.HasMore, cached.StreamTailMayBeMissing, cached.LatestSequence)
	}

	synced, _ := device.snapshot()
	if err := os.Truncate(log.path, synced.Size()); err != nil {
		t.Fatal(err)
	}
	first = readPage(reader, readerOut, 0)
	checkEvents(first, 0, "turn_started", "text_delta", "thinking_delta")
	if !first.HasMore || !first.StreamTailMayBeMissing || first.LatestSequence != syncedThrough {
		t.Fatalf("first crash recovery page: more=%t tail warning=%t latest=%d", first.HasMore, first.StreamTailMayBeMissing, first.LatestSequence)
	}
	last = readPage(reader, readerOut, first.NextAfterSequence)
	checkEvents(last, first.NextAfterSequence, "text_delta", "tool_start", "tool_end", "text_delta")
	if last.HasMore || !last.StreamTailMayBeMissing || last.NextAfterSequence != syncedThrough {
		t.Fatalf("last crash recovery page: more=%t tail warning=%t next=%d", last.HasMore, last.StreamTailMayBeMissing, last.NextAfterSequence)
	}
	ahead := readPage(reader, readerOut, seenThrough)
	checkEvents(ahead, seenThrough)
	if ahead.HasMore || !ahead.StreamTailMayBeMissing || ahead.LatestSequence >= seenThrough || ahead.NextAfterSequence != seenThrough {
		t.Fatalf("cursor ahead of recovered tail: more=%t tail warning=%t latest=%d next=%d", ahead.HasMore, ahead.StreamTailMayBeMissing, ahead.LatestSequence, ahead.NextAfterSequence)
	}
}

func TestReplayAfterOutputFailureStaysReadable(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "conn-fail"
	w := newBlockedProtocolWriter()
	s.output = newProtocolOutput(w, func() {
		s.mu.Lock()
		s.outputFailed = true
		s.mu.Unlock()
	})
	s.writeEvent(Event{Type: "turn_started", Text: "still replayable"})
	<-w.started
	s.output.fail(errors.New("stdout closed"))
	select {
	case <-s.output.failed:
	case <-time.After(time.Second):
		t.Fatal("output failure was not recorded")
	}
	if s.output.usable() {
		t.Fatal("failed output still reports usable")
	}
	var buf bytes.Buffer
	s.out = &buf
	s.output = nil
	s.handleQuery(Request{ID: "rep", Type: "replay", AfterSequence: 0})
	var resp struct {
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", buf.String(), err)
	}
	if resp.Data.OutputOpen {
		t.Fatal("replay hid the failed output stream")
	}
	if len(resp.Data.Events) != 1 {
		t.Fatalf("events after output failure: %d", len(resp.Data.Events))
	}
}

func TestDetachPendingApprovalIsNotATimeout(t *testing.T) {
	t.Setenv("HARNESS_RPC_DETACH_GRACE_SECONDS", "0")
	t.Setenv("HARNESS_APPROVAL_TIMEOUT_SECONDS", "300")
	s, _ := usageRegressionServer(t, false)
	s.app.Cfg.SetApprovalMode("suggest")
	s.approvals = map[string]pendingApproval{}
	s.workReady = sync.NewCond(&s.workMu)
	s.approvalTimeout = 300 * time.Second
	s.done = make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := s.ask(agent.ApprovalRequest{ToolName: "write", Arguments: "{}"})
		done <- err
	}()
	deadline := time.After(time.Second)
	for {
		s.approvalsMu.Lock()
		n := len(s.approvals)
		s.approvalsMu.Unlock()
		if n == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("approval was not pending")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	s.detach()
	select {
	case err := <-done:
		if !errors.Is(err, agent.ErrApprovalDetached) {
			t.Fatalf("detach error = %v, want ErrApprovalDetached", err)
		}
		if errors.Is(err, agent.ErrApprovalTimedOut) {
			t.Fatal("detach was reported as an approval timeout")
		}
	case <-time.After(time.Second):
		t.Fatal("detach did not release the pending approval")
	}
}

func TestDetachFailsContinuationAndQuestionWithoutTimeout(t *testing.T) {
	t.Setenv("HARNESS_RPC_DETACH_GRACE_SECONDS", "0")
	s, _ := usageRegressionServer(t, false)
	s.workReady = sync.NewCond(&s.workMu)
	s.done = make(chan struct{})
	s.continuations = map[string]continuationWait{}
	s.questions = map[string]chan questionAnswer{}
	contDone := make(chan error, 1)
	questDone := make(chan error, 1)
	go func() {
		_, err := s.confirmContinuation(agent.ContinuationRequest{ToolName: "read", Context: context.Background()})
		contDone <- err
	}()
	go func() {
		_, err := s.askQuestion(agent.QuestionRequest{Context: context.Background()})
		questDone <- err
	}()
	deadline := time.After(time.Second)
	for {
		s.continuationsMu.Lock()
		cn := len(s.continuations)
		s.continuationsMu.Unlock()
		s.questionsMu.Lock()
		qn := len(s.questions)
		s.questionsMu.Unlock()
		if cn == 1 && qn == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("waiters not pending: continuations=%d questions=%d", cn, qn)
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	s.detach()
	for _, got := range []error{<-contDone, <-questDone} {
		if !errors.Is(got, agent.ErrApprovalDetached) || errors.Is(got, agent.ErrApprovalTimedOut) {
			t.Fatalf("detach error = %v", got)
		}
	}
}

func TestApprovalTimeoutZeroDisablesDeadline(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.app.Cfg.SetApprovalMode("suggest")
	s.approvals = map[string]pendingApproval{}
	s.approvalTimeout = 0
	s.done = make(chan struct{})
	released := make(chan struct{})
	go func() {
		defer close(released)
		_, _ = s.ask(agent.ApprovalRequest{ToolName: "write", Arguments: "{}"})
	}()
	time.Sleep(30 * time.Millisecond)
	select {
	case <-released:
		t.Fatal("explicit zero approval timeout fired")
	default:
	}
	s.failApprovals(agent.ErrApprovalDetached)
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("approval waiter leaked")
	}
}

func TestDefaultApprovalTimeoutExpires(t *testing.T) {
	if os.Getenv("HARNESS_APPROVAL_TIMEOUT_SECONDS") != "" {
		t.Fatal("test environment already sets the approval timeout")
	}
	s, _ := usageRegressionServer(t, false)
	applyApprovalTimeout(s)
	if s.approvalTimeout != 300*time.Second {
		t.Fatalf("default approval timeout = %s, want 300s", s.approvalTimeout)
	}
	s.app.Cfg.SetApprovalMode("suggest")
	s.approvals = map[string]pendingApproval{}
	s.approvalTimeout = 20 * time.Millisecond
	s.done = make(chan struct{})
	_, err := s.ask(agent.ApprovalRequest{ToolName: "write", Arguments: "{}"})
	if !errors.Is(err, agent.ErrApprovalTimedOut) {
		t.Fatalf("timeout error = %v", err)
	}
	if errors.Is(err, agent.ErrApprovalDetached) {
		t.Fatal("timeout was reported as a detach")
	}
}

func TestInvalidApprovalTimeoutEnvWarns(t *testing.T) {
	for _, bad := range []string{"not-a-number", "-5", "9223372037"} {
		t.Run(bad, func(t *testing.T) {
			t.Setenv("HARNESS_APPROVAL_TIMEOUT_SECONDS", bad)
			s, _ := usageRegressionServer(t, false)
			applyApprovalTimeout(s)
			if s.approvalTimeout != 300*time.Second {
				t.Fatalf("approvalTimeout = %s, want fallback 300s", s.approvalTimeout)
			}
			a, runner, _ := setupTestApp(t, "auto", nil)
			d := startDriver(t, a, runner)
			d.waitFor("ready", 5*time.Second)
			notice := d.waitFor("notice", 5*time.Second)
			text, _ := notice["text"].(string)
			if !strings.Contains(text, "HARNESS_APPROVAL_TIMEOUT_SECONDS") || !strings.Contains(text, bad) {
				t.Fatalf("notice text = %q, want warning naming HARNESS_APPROVAL_TIMEOUT_SECONDS and %q", text, bad)
			}
			if status, _ := notice["status"].(string); status != "" {
				t.Fatalf("warning notice status = %q, want empty operational warning", status)
			}
			d.quit(t)
		})
	}
}

func TestSlowReaderTimesOutActiveTurnAfterDetachGrace(t *testing.T) {
	t.Setenv("HARNESS_RPC_DETACH_GRACE_SECONDS", "1")
	t.Setenv("HARNESS_RPC_DETACH_CANCEL", "1")
	s, _ := usageRegressionServer(t, false)
	inR, inW := io.Pipe()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	s.app.Cfg.Client.HTTP.Transport = usageRegressionTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
		return nil, r.Context().Err()
	})
	out := newBlockingWriter()
	done := make(chan error, 1)
	go func() { done <- Run(s.app, s.runner, inR, out) }()
	select {
	case <-out.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("ready was not written")
	}
	out.mu.Lock()
	out.hold = make(chan struct{})
	out.blocked = make(chan struct{})
	out.mu.Unlock()
	if _, err := io.WriteString(inW, "{\"id\":\"p1\",\"type\":\"prompt\",\"message\":\"slow\"}\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}
	select {
	case <-out.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("stdout write did not block")
	}
	select {
	case <-cancelled:
	case <-time.After(8 * time.Second):
		t.Fatal("blocked stdout did not cancel the active turn after the write timeout and detach grace")
	}
	_ = inW.Close()
	out.unblock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not exit")
	}
}

func TestReplayCapCursorTruncatesAtTheUnstoredSequence(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 700
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "capped"
	for range 40 {
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("x", 40)})
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.replayLog = nil
	events, _, capAt, _, known, err := loadReplayLog(s.app.Store.ID, "capped")
	if err != nil {
		t.Fatal(err)
	}
	if !known || capAt != 0 || len(events) == 0 {
		t.Fatalf("rotation dropped the only connection: cap=%d events=%d known=%t", capAt, len(events), known)
	}
	s.connectionID = "reader"
	read := func(after uint64) replayPage {
		t.Helper()
		out.Reset()
		s.handleQuery(Request{ID: "cap", Type: "replay", AfterSequence: after, ConnectionID: "capped", ResumeSession: s.app.Store.ID})
		var resp struct {
			Data replayPage `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data
	}
	first := read(0)
	if !first.Truncated || len(first.Events) == 0 {
		t.Fatalf("a cursor before the rotated prefix should be truncated: %+v", first)
	}
	caughtUp := read(events[len(events)-1].sequence)
	if caughtUp.Truncated || len(caughtUp.Events) != 0 {
		t.Fatalf("cursor at last stored event: %+v", caughtUp)
	}
}

func TestReplayCapStaysClosedAfterReopen(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 800
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "reopen"
	for range 20 {
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("q", 80)})
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	again, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	if again.status() == replayHealthFailed {
		t.Fatal("rotation must not leave the reopened log failed")
	}
	if err := again.appendRotated([]byte(`{"type":"text_delta","sequence":99,"connection_id":"newer","text":"later"}`), true, "newer"); err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	events, _, _, _, known, err := loadReplayLog(s.app.Store.ID, "newer")
	if err != nil || !known || len(events) != 1 {
		t.Fatalf("reopened log did not keep the new connection: events=%d known=%t err=%v", len(events), known, err)
	}
}

func TestInheritedReplayCapTruncatesAnotherConnection(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := "{\"sequence\":1,\"connection_id\":\"early\",\"type\":\"turn_started\"}\n" +
		"{\"sequence\":2,\"connection_id\":\"early\",\"type\":\"agent_settled\"}\n" +
		"{\"sequence\":3,\"connection_id\":\"later\",\"type\":\"replay_capped\"}\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	s.handleQuery(Request{ID: "other", Type: "replay", AfterSequence: 0, ConnectionID: "second", ResumeSession: s.app.Store.ID})
	var unknown struct {
		Type  string `json:"type"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out.Bytes(), &unknown); err != nil {
		t.Fatal(err)
	}
	if unknown.Type != "error" || !strings.Contains(unknown.Error, "unknown connection_id") {
		t.Fatalf("unknown connection on a sealed file: type=%s err=%s body=%s", unknown.Type, unknown.Error, out.Bytes())
	}
	out.Reset()
	s.handleQuery(Request{ID: "early", Type: "replay", AfterSequence: 2, ConnectionID: "early", ResumeSession: s.app.Store.ID})
	var resp struct {
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.Truncated || len(resp.Data.Events) != 0 {
		t.Fatalf("completed connection was marked truncated: %+v", resp.Data)
	}
}

func TestCapMarkerUsesTheRejectedEventSequence(t *testing.T) {
	if got := replayLineSequence([]byte(`{"sequence":10,"type":"text_delta"}`), 12); got != 10 {
		t.Fatalf("sequence = %d", got)
	}
	s, _ := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 500
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "held"
	s.sequence = 12
	if err := log.append([]byte(strings.Repeat("a", 100)), true); err != nil {
		t.Fatal(err)
	}
	rejected := []byte(`{"sequence":10,"connection_id":"held","type":"text_delta","text":"` + strings.Repeat("b", 300) + `"}`)
	s.writeMu.Lock()
	s.writeReplayLocked(rejected, true)
	s.writeMu.Unlock()
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	events, _, capAt, _, known, err := loadReplayLog(s.app.Store.ID, "held")
	if err != nil {
		t.Fatal(err)
	}
	if !known || capAt != 0 || len(events) == 0 {
		t.Fatalf("single connection was sealed instead of kept: cap=%d events=%d known=%t", capAt, len(events), known)
	}
}

func TestReplayLogReadsLinesPastTheReadBuffer(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "wide"
	wide := strings.Repeat("w", 70<<10)
	s.writeEvent(Event{Type: "tool_end", Output: wide})
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	events, _, _, _, _, err := loadReplayLog(s.app.Store.ID, "wide")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("wide event was not replayed: %d", len(events))
	}
}

func TestTornReplayTailDoesNotSwallowTheNextEvent(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepathDir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"sequence":1,"connection_id":"c","type":"turn_started"`), 0600); err != nil {
		t.Fatal(err)
	}
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "c"
	s.sequence = 1
	s.writeEvent(Event{Type: "agent_settled", Text: "after tear"})
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	events, evicted, _, _, _, err := loadReplayLog(s.app.Store.ID, "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || evicted != 0 {
		t.Fatalf("torn tail fused with the next event: events=%d evicted=%d", len(events), evicted)
	}
	var ev Event
	if err := json.Unmarshal(events[0].data, &ev); err != nil || ev.Type != "agent_settled" {
		t.Fatalf("next event = %+v err=%v", ev, err)
	}
}

func filepathDir(path string) string {
	return filepath.Dir(path)
}

func TestReconnectAfterTransportFailureReplaysDurableEvents(t *testing.T) {
	t.Setenv("HARNESS_RPC_DETACH_GRACE_SECONDS", "3")
	t.Setenv("HARNESS_RPC_DETACH_CANCEL", "1")
	s, _ := usageRegressionServer(t, false)
	home := os.Getenv("HOME")
	root := s.app.Root
	sessionID := s.app.Store.ID
	release := make(chan struct{})
	started := make(chan struct{})
	completed := make(chan struct{})
	s.app.Cfg.Client.HTTP.Transport = usageRegressionTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-release:
			close(completed)
			body := "data: {\"choices\":[{\"delta\":{\"content\":\"reconnected\"}}]}\n\ndata: [DONE]\n\n"
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	inR, inW := io.Pipe()
	out := newBlockingWriter()
	done := make(chan error, 1)
	go func() { done <- Run(s.app, s.runner, inR, out) }()
	select {
	case <-out.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("ready was not written")
	}
	out.mu.Lock()
	out.hold = make(chan struct{})
	out.blocked = make(chan struct{})
	out.mu.Unlock()
	if _, err := io.WriteString(inW, "{\"type\":\"prompt\",\"message\":\"survive disconnect\"}\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}
	select {
	case <-out.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("stdout did not block")
	}
	time.Sleep(5500 * time.Millisecond)
	close(release)
	select {
	case <-completed:
	case <-time.After(4 * time.Second):
		t.Fatal("turn did not finish during detach grace")
	}
	_ = inW.Close()
	out.unblock()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, errOutputBackpressure) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not exit")
	}

	t.Setenv("HOME", home)
	store, err := session.Open(sessionID, session.OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	client := &llm.Client{API: "chat", Model: "fake", APIKey: "fake", BaseURL: "https://example.invalid", HTTP: &http.Client{Transport: usageRegressionTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")), Header: http.Header{}}, nil
	})}}
	nextApp := &app.App{Root: root, Store: store, Cfg: &agent.Config{Client: client, Session: store, Exec: &tools.Executor{Root: root}, Mode: "auto"}}
	nextRunner := &app.Runner{App: nextApp, Print: func(string, ...any) {}}
	in2R, in2W := io.Pipe()
	out2R, out2W := io.Pipe()
	defer in2W.Close()
	defer out2R.Close()
	nextDone := make(chan error, 1)
	go func() { nextDone <- Run(nextApp, nextRunner, in2R, out2W) }()
	reader := bufio.NewReader(out2R)
	readyLine, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var ready Event
	if err := json.Unmarshal(readyLine, &ready); err != nil || ready.Type != "ready" || ready.ConnectionID == "" {
		t.Fatalf("ready = %s err=%v", readyLine, err)
	}
	if _, err := io.WriteString(in2W, "{\"id\":\"conns\",\"type\":\"list_connections\"}\n"); err != nil {
		t.Fatal(err)
	}
	var connsLine []byte
	connsDeadline := time.After(2 * time.Second)
	for connsLine == nil {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(line, []byte(`"id":"conns"`)) {
			connsLine = line
			break
		}
		select {
		case <-connsDeadline:
			t.Fatalf("list_connections response did not arrive: %s", line)
		default:
		}
	}
	var connsResp struct {
		Type string `json:"type"`
		Data struct {
			Session     string                    `json:"session"`
			Connections []replayConnectionSummary `json:"connections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(connsLine, &connsResp); err != nil || connsResp.Type != "response" {
		t.Fatalf("list_connections = %s err=%v", connsLine, err)
	}
	var previous string
	var sawCurrent bool
	for _, c := range connsResp.Data.Connections {
		if c.ConnectionID == ready.ConnectionID {
			if !c.Current {
				t.Fatalf("live connection %q not marked current: %+v", ready.ConnectionID, c)
			}
			sawCurrent = true
		} else if c.ConnectionID != "" && previous == "" {
			if c.Current {
				t.Fatalf("previous connection %q marked current: %+v", c.ConnectionID, c)
			}
			previous = c.ConnectionID
		}
	}
	if !sawCurrent || previous == "" {
		t.Fatalf("list_connections missed previous/current connections: %+v", connsResp.Data)
	}
	if _, err := fmt.Fprintf(in2W, "{\"id\":\"again\",\"type\":\"replay\",\"after_sequence\":0,\"connection_id\":%q,\"resume_session\":%q}\n", previous, sessionID); err != nil {
		t.Fatal(err)
	}
	var respLine []byte
	deadline := time.After(2 * time.Second)
	for respLine == nil {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(line, []byte(`"id":"again"`)) {
			respLine = line
			break
		}
		select {
		case <-deadline:
			t.Fatalf("replay response did not arrive: %s", line)
		default:
		}
	}
	var resp struct {
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(respLine, &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, raw := range resp.Data.Events {
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		got[ev.Type]++
	}
	if got["turn_started"] == 0 || got["agent_settled"] == 0 {
		t.Fatalf("reconnect replay lost lifecycle events: %+v", got)
	}
	if !resp.Data.OutputOpen {
		t.Fatal("the new process reported its own stdout as closed")
	}
	_ = in2W.Close()
	select {
	case <-nextDone:
	case <-time.After(3 * time.Second):
		t.Fatal("reconnected server did not exit")
	}
}

func TestSessionSwitchWritesBoundaryInBothLogs(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "switcher"
	s.sequence = 4
	oldID := s.app.Store.ID
	nextStore, err := session.Open("switched", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nextStore.Close() })
	s.app.Store = nextStore
	s.rebindReplayLog()
	if s.replayLog != nil {
		if err := s.replayLog.close(); err != nil {
			t.Fatal(err)
		}
	}
	oldPath, err := replayLogPath(oldID)
	if err != nil {
		t.Fatal(err)
	}
	newPath, err := replayLogPath(nextStore.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldRaw, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	newRaw, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{oldRaw, newRaw} {
		if !bytes.Contains(raw, []byte(`"type":"replay_boundary"`)) {
			t.Fatalf("missing boundary marker in %s", raw)
		}
		if !bytes.Contains(raw, []byte(oldID)) || !bytes.Contains(raw, []byte(nextStore.ID)) {
			t.Fatalf("boundary does not name both sessions: %s", raw)
		}
	}
}

func TestPruneReplayLogsDropsAgedOrphans(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	dir, err := ensureReplayDirectory()
	if err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, s.app.Store.ID+".jsonl")
	if err := os.WriteFile(live, []byte("{\"type\":\"turn_started\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(dir, "orphan-replay.jsonl")
	if err := os.WriteFile(orphan, []byte("{\"type\":\"turn_started\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	deleted, reclaimed, err := pruneReplayLogs(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 || reclaimed == 0 {
		t.Fatalf("deleted=%d reclaimed=%d", deleted, reclaimed)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("aged orphan left: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatal("live session replay log was pruned", err)
	}
}

func TestPruneReplayLogsKeepsASessionPastTheListCap(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	dir, err := ensureReplayDirectory()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 31; i++ {
		id := fmt.Sprintf("listed-%02d", i)
		store, err := session.Open(id, session.OpenOptions{Workspace: s.app.Root})
		if err != nil {
			t.Fatal(err)
		}
		store.Close()
	}
	hidden := filepath.Join(dir, s.app.Store.ID+".jsonl")
	if err := os.WriteFile(hidden, []byte("{\"type\":\"turn_started\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(hidden, old, old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pruneReplayLogs(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hidden); err != nil {
		t.Fatal("a live session past the list cap was pruned", err)
	}
}

type blockingWriter struct {
	mu      sync.Mutex
	ready   chan struct{}
	blocked chan struct{}
	n       int
	hold    chan struct{}
}

func newBlockingWriter() *blockingWriter {
	return &blockingWriter{ready: make(chan struct{}), blocked: make(chan struct{}), hold: make(chan struct{})}
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.n++
	n := w.n
	hold := w.hold
	blocked := w.blocked
	w.mu.Unlock()
	if n == 1 {
		close(w.ready)
		return len(p), nil
	}
	select {
	case <-blocked:
	default:
		close(blocked)
	}
	<-hold
	return len(p), nil
}

func (w *blockingWriter) unblock() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.hold:
	default:
		close(w.hold)
	}
}

func TestReplayRotationKeepsTheLatestConnectionAfterRestart(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 900
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.connectionID = "old-a"
	for range 8 {
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("a", 40)})
	}
	s.connectionID = "old-b"
	for range 8 {
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("b", 40)})
	}
	s.connectionID = "latest"
	s.writeEvent(Event{Type: "turn_started", Text: "still here"})
	s.writeEvent(Event{Type: "agent_settled", Text: "kept"})
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.replayLog = nil

	home := os.Getenv("HOME")
	next, out := usageRegressionServer(t, false)
	t.Setenv("HOME", home)
	next.app.Store = s.app.Store
	next.connectionID = "reader"
	out.Reset()
	next.handleQuery(Request{ID: "latest", Type: "replay", AfterSequence: 0, ConnectionID: "latest", ResumeSession: s.app.Store.ID})
	var resp struct {
		Type  string     `json:"type"`
		Error string     `json:"error"`
		Data  replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Type != "response" || resp.Error != "" || len(resp.Data.Events) == 0 {
		t.Fatalf("latest connection after restart: type=%s err=%s events=%d", resp.Type, resp.Error, len(resp.Data.Events))
	}
	var first Event
	if err := json.Unmarshal(resp.Data.Events[0], &first); err != nil || (first.Type != "turn_started" && first.Type != "agent_settled") {
		t.Fatalf("first retained event: %+v %v", first, err)
	}
}

func TestReplayWriteFailureIsVisibleInGetState(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.close() })
	log.failWrites = 2
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "writer"
	s.writeEvent(Event{Type: "turn_started", Text: "cannot land"})
	out.Reset()
	s.handleQuery(Request{ID: "st", Type: "get_state"})
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data["replay_log"] != replayHealthFailed {
		t.Fatalf("replay_log = %v, want failed", resp.Data["replay_log"])
	}
}

func TestTornLineDoesNotTruncateAnotherConnection(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := ""
	for i := 1; i <= 50; i++ {
		body += fmt.Sprintf("{\"sequence\":%d,\"connection_id\":\"B\",\"type\":\"text_delta\",\"text\":\"ok\"}\n", i)
	}
	body += `{"sequence":51,"connection_id":"C","type":"text_delta","text":"torn`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	s.connectionID = "reader"
	out.Reset()
	s.handleQuery(Request{ID: "b", Type: "replay", AfterSequence: 50, ConnectionID: "B", ResumeSession: s.app.Store.ID})
	var resp struct {
		Type  string     `json:"type"`
		Error string     `json:"error"`
		Data  replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Type != "response" || resp.Data.Truncated || len(resp.Data.Events) != 0 {
		t.Fatalf("caught-up B was truncated by C's torn line: type=%s err=%s truncated=%t events=%d", resp.Type, resp.Error, resp.Data.Truncated, len(resp.Data.Events))
	}
}

func TestDurableReplayDoesNotBlockAbort(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "bulk"
	for i := 0; i < 40; i++ {
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("q", 200)})
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.replayLog = nil
	s.connectionID = "live"

	home := os.Getenv("HOME")
	next, _ := usageRegressionServer(t, false)
	t.Setenv("HOME", home)
	next.app.Store = s.app.Store
	reopened, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	next.replayLog = reopened
	next.replayLogID = s.app.Store.ID
	next.replayHealth = replayHealthOK
	next.connectionID = "live"
	t.Cleanup(func() { _ = reopened.close() })

	started := make(chan struct{})
	release := make(chan struct{})
	old := loadReplayHook
	loadReplayHook = func() {
		close(started)
		<-release
	}
	t.Cleanup(func() { loadReplayHook = old })

	done := make(chan struct{})
	go func() {
		next.handleQuery(Request{ID: "slow", Type: "replay", AfterSequence: 0, ConnectionID: "bulk", ResumeSession: s.app.Store.ID})
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("durable replay did not start")
	}
	aborted := make(chan struct{})
	go func() {
		next.handleAbort(Request{ID: "stop", Type: "abort"})
		close(aborted)
	}()
	select {
	case <-aborted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("abort waited for the durable replay to finish")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("replay did not finish after abort")
	}
}

func TestAbortOnTheSameStreamDoesNotWaitForReplay(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "bulk"
	s.writeEvent(Event{Type: "turn_started", Text: "stored"})
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.connectionID = "live"

	started := make(chan struct{})
	release := make(chan struct{})
	old := loadReplayHook
	loadReplayHook = func() {
		close(started)
		<-release
	}
	t.Cleanup(func() { loadReplayHook = old })

	done := make(chan struct{})
	go func() {
		s.handleLine(fmt.Sprintf("{\"id\":\"slow\",\"type\":\"replay\",\"after_sequence\":0,\"connection_id\":\"bulk\",\"resume_session\":%q}", s.app.Store.ID))
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("durable replay did not start")
	}
	aborted := make(chan struct{})
	go func() {
		s.handleLine(`{"id":"stop","type":"abort"}`)
		close(aborted)
	}()
	select {
	case <-aborted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("abort on the same stream waited for replay")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not finish")
	}
}

func (s *Server) readLoopFrom(in io.Reader) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		s.handleLine(sc.Text())
	}
}

func TestSingleConnectionPastTheBoundKeepsTheNewestEvents(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 500
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "only"
	for i := 0; i < 12; i++ {
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("n", 40)})
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	events, evicted, _, _, known, err := loadReplayLog(s.app.Store.ID, "only")
	if err != nil || !known || len(events) == 0 || evicted == 0 {
		t.Fatalf("newest window: events=%d evicted=%d known=%t err=%v", len(events), evicted, known, err)
	}
	var last Event
	if err := json.Unmarshal(events[len(events)-1].data, &last); err != nil {
		t.Fatal(err)
	}
	if last.Sequence < 12 {
		t.Fatalf("newest sequence = %d, want the last written event", last.Sequence)
	}
}

func TestOversizedLineDoesNotDropTheFollowingRecord(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 400
	t.Cleanup(func() { replayLogByteCap = orig })
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat("h", int(maxOutputFrameBytes)+8)
	body := "{\"sequence\":1,\"connection_id\":\"keep\",\"type\":\"turn_started\"}\n" +
		huge + "\n" +
		"{\"sequence\":2,\"connection_id\":\"keep\",\"type\":\"agent_settled\"}\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	if err := log.appendRotated([]byte(`{"sequence":3,"connection_id":"next","type":"text_delta","text":"after"}`), true, "next"); err != nil && !errors.Is(err, errReplayLogFull) {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"connection_id":"keep"`)) || !bytes.Contains(raw, []byte(`"type":"agent_settled"`)) {
		t.Fatalf("rotation dropped the record after the oversized line: %s", raw)
	}
}

func TestDeferredRecoveryDoesNotEraseTheNewestConnection(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 280
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	newer := `{"sequence":9,"connection_id":"newer","type":"turn_started","text":"` + strings.Repeat("n", 180) + `"}`
	if err := log.appendRotated([]byte(newer), true, "newer"); err != nil {
		t.Fatal(err)
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.connectionID = "older"
	s.replayLog = nil
	s.replayLogID = ""
	s.boundReplayID = "elsewhere"
	boundary := []byte(`{"type":"replay_boundary","sequence":4,"connection_id":"older","from_session":"src","to_session":"` + s.app.Store.ID + `"}`)
	s.queueBoundaryLocked(s.app.Store.ID, boundary)
	s.recoverQueuedLogsLocked()
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"connection_id":"newer"`)) {
		t.Fatalf("recovery erased the newest connection: %s", raw)
	}
	events, _, _, _, known, err := loadReplayLog(s.app.Store.ID, "newer")
	if err != nil || !known || len(events) == 0 {
		t.Fatalf("newest connection after recovery: known=%t events=%d err=%v", known, len(events), err)
	}
	out.Reset()
}

func TestInactiveRenameMovesTheQueuedBoundary(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	other, err := session.Open("queued-old", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Append(llm.Message{Role: "user", Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	old, err := openReplayLog("queued-old")
	if err != nil {
		t.Fatal(err)
	}
	if err := old.close(); err != nil {
		t.Fatal(err)
	}
	boundary := []byte(`{"type":"replay_boundary","sequence":2,"connection_id":"c1","from_session":"queued-old","to_session":"elsewhere"}`)
	s.writeMu.Lock()
	s.queueBoundaryLocked("queued-old", boundary)
	s.writeMu.Unlock()
	s.doControl(Request{ID: "rn", Type: "rename_session", Name: "queued-old", New: "queued-new"})
	oldPath, err := replayLogPath("queued-old")
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(oldPath); !os.IsNotExist(statErr) {
		t.Fatalf("old replay path after rename: %v", statErr)
	}
	s.recoverQueuedLogsLocked()
	if _, statErr := os.Stat(oldPath); !os.IsNotExist(statErr) {
		t.Fatalf("recovery recreated the renamed replay path: %v", statErr)
	}
	newPath, err := replayLogPath("queued-new")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"type":"replay_boundary"`)) {
		t.Fatalf("renamed log missed the queued boundary: %s", raw)
	}
	out.Reset()
}

func TestDeleteClearsAQueuedReplayAndPendingReplaySurvivesAReadError(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	gone, err := session.Open("gone-replay", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.Append(llm.Message{Role: "user", Content: "drop"}); err != nil {
		t.Fatal(err)
	}
	gone.Close()
	log, err := openReplayLog("gone-replay")
	if err != nil {
		t.Fatal(err)
	}
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	s.writeMu.Lock()
	s.queueBoundaryLocked("gone-replay", []byte(`{"type":"replay_boundary","sequence":1,"connection_id":"c-gone"}`))
	s.writeMu.Unlock()
	s.doControl(Request{ID: "del", Type: "delete_session", Session: "gone-replay"})
	path, err := replayLogPath("gone-replay")
	if err != nil {
		t.Fatal(err)
	}
	s.recoverQueuedLogsLocked()
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("recovery recreated a deleted replay log: %v", statErr)
	}

	s.connectionID = "live"
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.noteOmittedForLocked("missing-log", []byte(`{"sequence":7,"connection_id":"pending-conn","type":"text_delta"}`))
	out.Reset()
	s.handleReplay(Request{ID: "rep", Type: "replay", ResumeSession: "missing-log", ConnectionID: "pending-conn", AfterSequence: 0})
	var resp struct {
		Type  string     `json:"type"`
		Error string     `json:"error"`
		Data  replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Type != "response" || resp.Data.ReplayLog != replayHealthFailed || !resp.Data.Truncated {
		t.Fatalf("pending connection page = type %s log %s truncated %t err %s", resp.Type, resp.Data.ReplayLog, resp.Data.Truncated, resp.Error)
	}
	if len(resp.Data.SkippedSequences) != 1 || resp.Data.SkippedSequences[0] != 7 {
		t.Fatalf("skipped = %v, want [7]", resp.Data.SkippedSequences)
	}
}

func TestSlowReaderKeepsCriticalEventsAndTheTurn(t *testing.T) {
	t.Setenv("HARNESS_RPC_DETACH_CANCEL", "0")
	// The burst is larger than the production five-second write budget. Set
	// the override before Run creates the writer, so nothing races the field.
	outputTimeoutOverride.Store(time.Duration(0))
	t.Cleanup(func() { outputTimeoutOverride.Store(time.Duration(0)) })
	s, _ := usageRegressionServer(t, false)
	const deltaCalls = 4
	const deltasPerCall = 2500
	for i := 1; i <= deltaCalls+1; i++ {
		if err := os.WriteFile(filepath.Join(s.app.Root, fmt.Sprintf("burst-%d.txt", i)), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.app.Cfg.Tools = tools.Defs()
	// A turn with no budget encodes the zero time as a huge year and the
	// settled event no longer fits one frame. A named token cap opens the
	// budget at the start, so agent_settled stays a normal lifecycle frame.
	tokens := int64(1000000000)
	s.app.Cfg.TurnBudget = &turnbudget.Policy{MaxTokens: &tokens}
	cancelled := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	// Ten thousand deltas across several model calls. Each call's text is
	// short enough that the following tool_end and the final agent_settled
	// fit one frame. Together the deltas fill the ordinary budget.
	chunk := strings.Repeat("x", 1500)
	s.app.Cfg.MaxSteps = deltaCalls + 3
	s.app.Cfg.Client.HTTP.Transport = usageRegressionTransport(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)

		if err := r.Context().Err(); err != nil {
			once.Do(func() { close(cancelled) })
			return nil, err
		}
		tool := func(id, path string) string {
			args, _ := json.Marshal(fmt.Sprintf(`{"path":%q}`, path))
			return fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":\"read\",\"arguments\":\"\"}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":%s}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n", id, args)
		}
		if n == 1 {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tool("read1", "burst-1.txt")))}, nil
		}
		if int(n) <= deltaCalls+1 {
			var b strings.Builder
			for range deltasPerCall {
				fmt.Fprintf(&b, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", chunk)
			}
			b.WriteString(tool(fmt.Sprintf("read%d", n), fmt.Sprintf("burst-%d.txt", n)))
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(b.String()))}, nil
		}
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n"
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	w := newSlowCaptureWriter()
	inR, inW := io.Pipe()
	defer inW.Close()
	got := make(chan *Server, 1)
	observeRPCServer = func(live *Server) { got <- live }
	t.Cleanup(func() { observeRPCServer = nil })
	done := make(chan error, 1)
	go func() { done <- Run(s.app, s.runner, inR, w) }()
	select {
	case s = <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not start")
	}
	select {
	case <-w.started:
	case <-time.After(2 * time.Second):
		t.Fatal("ready was not written")
	}
	if _, err := io.WriteString(inW, "{\"id\":\"p\",\"type\":\"prompt\",\"message\":\"burst\"}\n"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for !bytes.Contains(bytes.Join(w.frames(), nil), []byte(`"type":"turn_started"`)) {
		select {
		case <-deadline:
			t.Fatal("turn did not start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	// The turn is in flight. Keep consuming, but slower than the producer, so
	// the ordinary budget fills and later deltas are dropped without a write
	// ever blocking long enough to fail the connection.
	w.drip(20 * time.Millisecond)
	settled := time.After(40 * time.Second)
	for {
		s.turnMu.Lock()
		running := s.turnCancel != nil
		s.turnMu.Unlock()
		if !running && calls.Load() >= 2 {
			break
		}
		select {
		case <-cancelled:
			t.Fatal("slow reader cancelled the active turn")
		case <-settled:
			t.Fatal("turn did not finish while the reader was paused")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	if s.output == nil || !s.output.usable() {
		t.Fatalf("dropping deltas failed the connection: %v", s.output.failure())
	}
	// The turn has finished producing. Its agent_settled is queued behind the
	// burst, so keep stdin open until that event is retained, then let the
	// reader drain.
	retained := time.After(5 * time.Second)
	for {
		s.writeMu.Lock()
		var last string
		if n := len(s.eventHistory); n > 0 {
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(s.eventHistory[n-1].data, &head)
			last = head.Type
		}
		s.writeMu.Unlock()
		if last == "agent_settled" {
			break
		}
		select {
		case <-retained:
			t.Fatalf("agent_settled was not retained, last=%s", last)
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	w.drip(0)
	w.unblock()
	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("server did not finish after the reader caught up")
	}
	// finish closes the queue and then drains it. Wait until the settled
	// frame has actually been copied out of Write.
	deadline = time.After(20 * time.Second)
	var joined []byte
	for !bytes.Contains(joined, []byte(`"type":"agent_settled"`)) {
		joined = bytes.Join(w.frames(), nil)
		select {
		case <-deadline:
			var types []string
			seen := map[string]bool{}
			for _, line := range bytes.Split(joined, []byte("\n")) {
				var head struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(line, &head) == nil && head.Type != "" && !seen[head.Type] {
					seen[head.Type] = true
					types = append(types, head.Type)
				}
			}
			s.output.mu.Lock()
			nf, cf, nb, cb, inf := s.output.normalFrames, s.output.criticalFrames, s.output.normalBytes, s.output.criticalBytes, s.output.inflight
			s.output.mu.Unlock()
			var kinds []string
			for _, ev := range s.eventHistory {
				var head struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(ev.data, &head) == nil {
					kinds = append(kinds, head.Type)
				}
			}
			t.Fatalf("agent_settled missing (%d bytes) types=%v normal=%d/%d critical=%d/%d inflight=%d", len(joined), types, nf, nb, cf, cb, inf)
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}
	if !bytes.Contains(joined, []byte(`"type":"tool_end"`)) {
		t.Fatal("tool_end did not reach the slow reader")
	}
	if !bytes.Contains(joined, []byte(`"type":"output_gap"`)) {
		t.Fatal("dropped deltas were not marked with output_gap")
	}
	// The marker is ordered by sequence, not by where its bytes happen to
	// sit in the capture: a gap for a later step follows the first tool_end.
	var gapSeq, endSeq uint64
	for _, line := range bytes.Split(joined, []byte("\n")) {
		var head struct {
			Sequence uint64 `json:"sequence"`
			Type     string `json:"type"`
		}
		if json.Unmarshal(line, &head) != nil {
			continue
		}
		if head.Type == "output_gap" && gapSeq == 0 {
			gapSeq = head.Sequence
		}
		if head.Type == "tool_end" {
			endSeq = head.Sequence
		}
	}
	if gapSeq == 0 || endSeq == 0 || gapSeq > endSeq {
		t.Fatalf("output_gap sequence %d is not before the last tool_end %d", gapSeq, endSeq)
	}
	select {
	case <-cancelled:
		t.Fatal("slow reader cancelled the active turn")
	default:
	}
}

func TestReplayPageDoesNotDetachWhenOutputIsPending(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	var failed atomic.Bool
	s.output = newProtocolOutput(w, func() { failed.Store(true) })
	s.done = make(chan struct{})
	s.workReady = sync.NewCond(&s.workMu)
	w.pause()
	if !s.output.enqueueNormal([]byte("held\n")) {
		t.Fatal("could not fill the writer")
	}
	<-w.started
	// Leave less room than one replay page needs. The page must be refused
	// with an error the client can retry, not by detaching.
	chunk := bytes.Repeat([]byte("p"), 64<<10)
	for s.output.canAdmit(64<<10, false) {
		if !s.output.enqueueNormal(chunk) {
			break
		}
	}
	s.writeEvent(Event{Type: "turn_started", Text: "keep"})
	// The retained event is larger than the bytes a response may still take.
	huge := strings.Repeat("H", 6<<20)
	s.writeEvent(Event{Type: "tool_end", Tool: "read", Output: huge})
	req := Request{ID: "rep", Type: "replay", AfterSequence: 0}
	page := replayPage{ConnectionID: "live", Events: []json.RawMessage{json.RawMessage(s.eventHistory[len(s.eventHistory)-1].data)}, HasMore: false}
	line, err := encodeLine(Response{ID: req.ID, Type: "response", Data: page})
	if err != nil {
		t.Fatal(err)
	}
	if s.output.canAdmit(len(line), true) {
		t.Fatalf("the pending output still has room for the %d byte page", len(line))
	}
	s.handleReplay(req)
	if failed.Load() || !s.output.usable() {
		t.Fatal("replay detached the connection while output was still pending")
	}
	w.unblock()
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}
	joined := bytes.Join(w.frames(), nil)
	if !bytes.Contains(joined, []byte(`"id":"rep"`)) || !bytes.Contains(joined, []byte("replay deferred")) {
		t.Fatalf("replay refusal was not delivered: %s", tailBytes(joined, 500))
	}
}

func tailBytes(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

func TestRefusedDeltaIsNotWrittenToTheReplayLog(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	if !s.output.enqueueNormal([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	chunk := bytes.Repeat([]byte("p"), 64<<10)
	for s.output.canAdmit(2<<20, false) {
		if !s.output.enqueueNormal(chunk) {
			break
		}
	}
	s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("z", 2<<20)})
	if s.gap == nil || s.gap.dropped == 0 {
		t.Fatal("the refused delta was not counted as a gap")
	}
	for _, ev := range s.eventHistory {
		if bytes.Contains(ev.data, []byte("zzzz")) {
			t.Fatal("a delta stdout refused was still stored for replay")
		}
	}
	w.unblock()
	_ = s.output.finish()
}

func TestDisconnectPolicyDoesNotDropSaturatedDeltas(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	var failed atomic.Bool
	s.output = newProtocolOutputWithPolicy(w, func() { failed.Store(true) }, outputPolicyDisconnect)
	s.done = make(chan struct{})
	if !s.output.enqueueNormal([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(64, false) {
		if !s.output.enqueueNormal([]byte("delta\n")) {
			break
		}
	}
	s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("q", 40<<10)})
	if !failed.Load() || s.output.usable() {
		t.Fatal("disconnect policy dropped a saturated delta instead of failing the connection")
	}
	w.unblock()
}

func TestStepDiscardSurvivesAFullDeltaQueue(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	if !s.output.enqueueNormal([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, false) {
		if !s.output.enqueueNormal([]byte("delta\n")) {
			break
		}
	}
	s.writeEvent(Event{Type: "step_discard", Text: "drop the partial reply"})
	if s.output.usable() == false {
		t.Fatal("step_discard failed the connection")
	}
	w.unblock()
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(bytes.Join(w.frames(), nil), []byte(`"type":"step_discard"`)) {
		t.Fatal("step_discard was dropped while deltas filled the ordinary budget")
	}
}

func TestLifecycleEventsStayDurableAfterOutputFails(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	s.output.fail(errors.New("stdout closed"))
	s.writeEvent(Event{Type: "tool_end", Tool: "read", Output: "kept"})
	s.writeEvent(Event{Type: "agent_settled", Text: "done", Reason: "end_turn"})
	var sawEnd, sawSettled bool
	for _, ev := range s.eventHistory {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(ev.data, &head) != nil {
			continue
		}
		if head.Type == "tool_end" {
			sawEnd = true
		}
		if head.Type == "agent_settled" {
			sawSettled = true
		}
	}
	if !sawEnd || !sawSettled {
		t.Fatalf("failed stdout dropped durable lifecycle events: end=%t settled=%t", sawEnd, sawSettled)
	}
}

func TestGapAdmittedAheadOfALargeSettledEvent(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	s.gap = &outputGap{dropped: 10, turn: "t", connection: "live"}
	s.writeEvent(Event{Type: "agent_settled", Text: strings.Repeat("s", 7<<20), Reason: "end_turn"})
	var gapSeq, settledSeq uint64
	for _, ev := range s.eventHistory {
		var head struct {
			Type     string `json:"type"`
			Sequence uint64 `json:"sequence"`
		}
		if json.Unmarshal(ev.data, &head) != nil {
			continue
		}
		if head.Type == "output_gap" {
			gapSeq = head.Sequence
		}
		if head.Type == "agent_settled" {
			settledSeq = head.Sequence
		}
	}
	if gapSeq == 0 || settledSeq == 0 || gapSeq > settledSeq {
		t.Fatalf("gap %d was not retained ahead of agent_settled %d", gapSeq, settledSeq)
	}
	w.unblock()
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}
}

func TestResponseIsNotDroppedForLaterEvents(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	if !s.output.enqueueCritical([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, true) {
		if !s.output.enqueueCritical([]byte("life\n")) {
			break
		}
	}
	s.respond(Request{ID: "rep"}, nil, errors.New("replay deferred"))
	for range 80 {
		s.writeEvent(Event{Type: "turn_started", Text: "later"})
	}
	var kept bool
	for _, frame := range s.heldOut {
		if bytes.Contains(frame.data, []byte(`"id":"rep"`)) {
			kept = true
		}
	}
	if !kept {
		t.Fatal("a later lifecycle event evicted the replay reply")
	}
	w.unblock()
	_ = s.output.finish()
}

func TestOversizedResponseDoesNotBlockTheNextReply(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	huge := strings.Repeat("h", maxOutputFrameBytes)
	s.respond(Request{ID: "big"}, map[string]any{"text": huge}, nil)
	s.respond(Request{ID: "next"}, map[string]any{"ok": true}, nil)
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}
	joined := bytes.Join(w.frames(), nil)
	if !bytes.Contains(joined, []byte(`"id":"next"`)) {
		t.Fatal("the oversized response blocked the next reply")
	}
	if !bytes.Contains(joined, []byte("response exceeds the output frame limit")) {
		t.Fatal("the oversized response was not reported")
	}
}

func TestResponseWaitsForAPendingGapWhenBothFit(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	s.gap = &outputGap{dropped: 4, connection: "live"}
	s.respond(Request{ID: "state"}, map[string]any{"ok": true}, nil)
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}
	joined := bytes.Join(w.frames(), nil)
	gapAt := bytes.Index(joined, []byte(`"type":"output_gap"`))
	replyAt := bytes.Index(joined, []byte(`"id":"state"`))
	if gapAt < 0 || replyAt < 0 || gapAt > replyAt {
		t.Fatalf("response went out before the gap: gap=%d reply=%d", gapAt, replyAt)
	}
}

func TestHoldKeepsTheGapWhenALifecycleFrameNeedsRoom(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.output = newProtocolOutput(io.Discard, nil)
	s.done = make(chan struct{})
	s.writeMu.Lock()
	s.heldOut = []wireFrame{{data: bytes.Repeat([]byte("e"), maxHeldBytes-8)}}
	s.heldBytes = maxHeldBytes - 8
	if !s.holdFrameLocked(wireFrame{data: []byte("{\"type\":\"output_gap\"}\n"), critical: true, gap: true}) {
		s.writeMu.Unlock()
		t.Fatal("gap was not held")
	}
	s.holdFrameLocked(wireFrame{data: bytes.Repeat([]byte("t"), 64), critical: true})
	held := append([]wireFrame(nil), s.heldOut...)
	s.writeMu.Unlock()
	for _, frame := range held {
		if frame.gap {
			return
		}
	}
	t.Fatal("the lifecycle frame evicted the held gap")
}

func TestFullHoldFailsTheConnectionInsteadOfDroppingAReply(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	w := newSlowCaptureWriter()
	w.pause()
	var failed atomic.Bool
	s.output = newProtocolOutput(w, func() { failed.Store(true) })
	s.done = make(chan struct{})
	if !s.output.enqueueCritical([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, true) {
		if !s.output.enqueueCritical([]byte("life\n")) {
			break
		}
	}
	s.writeMu.Lock()
	half := maxHeldBytes / 2
	s.heldOut = []wireFrame{
		{data: bytes.Repeat([]byte("a"), half), reply: true, critical: true},
		{data: bytes.Repeat([]byte("b"), half), reply: true, critical: true},
	}
	s.heldBytes = maxHeldBytes
	s.writeMu.Unlock()
	s.respond(Request{ID: "quit"}, map[string]any{"ok": true}, nil)
	if s.output.usable() || !failed.Load() {
		t.Fatal("a reply that did not fit the hold was dropped while the connection stayed up")
	}
	w.unblock()
	_ = s.output.finish()
}

func TestShutdownReportsAHeldReply(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	if !s.output.enqueueCritical([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, true) {
		if !s.output.enqueueCritical([]byte("life\n")) {
			break
		}
	}
	s.writeMu.Lock()
	s.heldOut = []wireFrame{{data: []byte("{\"id\":\"quit\"}\n"), reply: true, critical: true}}
	old := outputDrainTimeout
	outputDrainTimeout = 30 * time.Millisecond
	err := s.drainHeldLocked()
	outputDrainTimeout = old
	s.writeMu.Unlock()
	if !errors.Is(err, errOutputBackpressure) {
		t.Fatalf("held quit reply was not reported: %v", err)
	}
	w.unblock()
	s.output.timeout = 30 * time.Millisecond
	_ = s.output.finish()
}

func TestDrainReportsHeldLifecycleEvents(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	w := newSlowCaptureWriter()
	w.pause()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	if !s.output.enqueueCritical([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, true) {
		if !s.output.enqueueCritical([]byte("life\n")) {
			break
		}
	}
	s.writeMu.Lock()
	s.heldOut = []wireFrame{
		{data: []byte("{\"type\":\"output_gap\"}\n"), critical: true, gap: true},
		{data: []byte("{\"type\":\"tool_end\"}\n"), critical: true},
	}
	s.heldBytes = len(s.heldOut[0].data) + len(s.heldOut[1].data)
	old := outputDrainTimeout
	outputDrainTimeout = 30 * time.Millisecond
	err := s.drainHeldLocked()
	outputDrainTimeout = old
	s.writeMu.Unlock()
	if !errors.Is(err, errOutputBackpressure) {
		t.Fatalf("held lifecycle frames were not reported: %v", err)
	}
	w.unblock()
	s.output.timeout = 30 * time.Millisecond
	_ = s.output.finish()
}

func TestGapIsNotRecordedTwiceWhenStdoutRefusesIt(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	w.pause()
	var failed atomic.Bool
	s.output = newProtocolOutput(w, func() { failed.Store(true) })
	s.done = make(chan struct{})
	if !s.output.enqueueCritical([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, true) {
		if !s.output.enqueueCritical([]byte("life\n")) {
			break
		}
	}
	s.writeMu.Lock()
	half := maxHeldBytes / 2
	s.heldOut = []wireFrame{
		{data: bytes.Repeat([]byte("a"), half), reply: true, critical: true},
		{data: bytes.Repeat([]byte("b"), half), reply: true, critical: true},
	}
	s.heldBytes = maxHeldBytes
	s.gap = &outputGap{dropped: 3, connection: "live"}
	s.writeMu.Unlock()
	s.writeEvent(Event{Type: "tool_end", Tool: "read", Output: "ok"})
	s.writeEvent(Event{Type: "agent_settled", Text: "done", Reason: "end_turn"})
	gaps := 0
	for _, ev := range s.eventHistory {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(ev.data, &head) == nil && head.Type == "output_gap" {
			gaps++
		}
	}
	if gaps != 1 {
		t.Fatalf("one dropped run was recorded %d times", gaps)
	}
	if !failed.Load() {
		t.Fatal("refusing the gap left the connection up")
	}
	w.unblock()
	_ = s.output.finish()
}

func TestHoldCompactsWithoutRescanningEveryEvent(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	n := maxHeldBytes / 128
	frames := make([]wireFrame, n)
	for i := range frames {
		frames[i] = wireFrame{data: bytes.Repeat([]byte("e"), 128)}
	}
	s.writeMu.Lock()
	s.heldOut = frames
	s.heldBytes = n * 128
	start := time.Now()
	ok := s.holdFrameLocked(wireFrame{data: bytes.Repeat([]byte("r"), 1<<20), reply: true, critical: true})
	elapsed := time.Since(start)
	s.writeMu.Unlock()
	if !ok {
		t.Fatal("reply did not fit after one compaction")
	}
	if elapsed > time.Second {
		t.Fatalf("compaction took %s", elapsed)
	}
}

func TestFullHoldDoesNotDropAgentSettled(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	w := newSlowCaptureWriter()
	w.pause()
	var failed atomic.Bool
	s.output = newProtocolOutput(w, func() { failed.Store(true) })
	s.done = make(chan struct{})
	if !s.output.enqueueCritical([]byte("held\n")) {
		t.Fatal("held")
	}
	<-w.started
	for s.output.canAdmit(32, true) {
		if !s.output.enqueueCritical([]byte("life\n")) {
			break
		}
	}
	half := maxHeldBytes / 2
	s.writeMu.Lock()
	s.heldOut = []wireFrame{
		{data: bytes.Repeat([]byte("a"), half), reply: true, critical: true},
		{data: bytes.Repeat([]byte("b"), half), reply: true, critical: true},
	}
	s.heldBytes = maxHeldBytes
	s.writeMu.Unlock()
	s.writeEvent(Event{Type: "agent_settled", Text: "done", Reason: "end_turn"})
	if s.output.usable() || !failed.Load() {
		t.Fatal("a lifecycle frame that did not fit the hold was dropped")
	}
	w.unblock()
	_ = s.output.finish()
}

func TestHoldDrainIsLinear(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	const n = 65536
	frames := make([]wireFrame, n)
	for i := range frames {
		frames[i] = wireFrame{data: []byte("x")}
	}
	s.out = io.Discard
	s.output = nil
	s.writeMu.Lock()
	s.heldOut = frames
	s.heldBytes = n
	start := time.Now()
	s.flushHeldLocked()
	elapsed := time.Since(start)
	s.writeMu.Unlock()
	if s.heldLen() != 0 {
		t.Fatalf("held left = %d", s.heldLen())
	}
	if elapsed > time.Second {
		t.Fatalf("draining %d frames took %s", n, elapsed)
	}
	if s.heldHead != 0 || s.heldOut != nil {
		t.Fatal("drain left a live prefix instead of retiring the slice")
	}
}

func TestHoldPopAdvancesTheHead(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	first := []byte("first")
	second := []byte("second")
	s.writeMu.Lock()
	s.heldOut = []wireFrame{{data: first}, {data: second}}
	s.heldBytes = len(first) + len(second)
	base := unsafeSliceData(s.heldOut)
	s.popHeldLocked()
	if s.heldHead != 1 || s.heldLen() != 1 || string(s.heldOut[s.heldHead].data) != "second" {
		s.writeMu.Unlock()
		t.Fatalf("head=%d len=%d", s.heldHead, s.heldLen())
	}
	if unsafeSliceData(s.heldOut) != base {
		s.writeMu.Unlock()
		t.Fatal("popping one frame copied the live tail")
	}
	s.writeMu.Unlock()
}

func unsafeSliceData(frames []wireFrame) uintptr {
	if len(frames) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&frames[0]))
}

func TestCompactionKeepsAHeldLifecycleFrame(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	live := []byte(`{"type":"agent_settled"}`)
	// The lifecycle frame is first. The two ordinary frames behind it are what
	// compaction has to drop; if the guard is missing, the lifecycle frame is
	// evicted before those ordinary frames are reached.
	ordinary := (maxHeldBytes - len(live)) / 2
	s.writeMu.Lock()
	s.heldOut = []wireFrame{
		{data: append([]byte(nil), live...), critical: true},
		{data: bytes.Repeat([]byte("o"), ordinary)},
		{data: bytes.Repeat([]byte("p"), maxHeldBytes-len(live)-ordinary)},
	}
	s.heldBytes = maxHeldBytes
	ok := s.holdFrameLocked(wireFrame{data: bytes.Repeat([]byte("n"), 32)})
	var kept bool
	for _, frame := range s.heldOut[s.heldHead:] {
		if frame.critical && bytes.Equal(frame.data, live) {
			kept = true
		}
	}
	s.writeMu.Unlock()
	if !ok {
		t.Fatal("an ordinary frame did not fit after dropping ordinary history")
	}
	if !kept {
		t.Fatal("compaction evicted the held lifecycle frame")
	}
}

func TestNewSessionWritesTheBoundaryIntoTheNewLog(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "switcher"
	s.sequence = 2
	oldID := s.app.Store.ID
	s.doControl(Request{ID: "ns", Type: "new_session"})
	oldPath, err := replayLogPath(oldID)
	if err != nil {
		t.Fatal(err)
	}
	newPath, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldRaw, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	newRaw, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(oldRaw, []byte(`"type":"replay_boundary"`)) || !bytes.Contains(newRaw, []byte(`"type":"replay_boundary"`)) {
		t.Fatalf("new_session boundary missing\nold=%s\nnew=%s", oldRaw, newRaw)
	}
	if !bytes.Contains(newRaw, []byte(`"to_session":"`+s.app.Store.ID+`"`)) {
		t.Fatalf("destination marker has no id: %s", newRaw)
	}
	out.Reset()
}

func TestRejectedResumeDoesNotSealTheActiveLog(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.connectionID = "stay"
	s.doControl(Request{ID: "bad", Type: "resume_session", Session: "missing-session"})
	if s.replayLog == nil || s.replayLogID != s.app.Store.ID {
		t.Fatal("rejected resume closed the active replay log")
	}
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"type":"replay_boundary"`)) {
		t.Fatalf("rejected resume wrote a boundary: %s", raw)
	}
	out.Reset()
}

func TestRenameOfARetainedSessionDoesNotTouchTheActiveLog(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.connectionID = "active"
	retained, err := session.Open("held-session", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { retained.Close() })
	if err := retained.Append(llm.Message{Role: "user", Content: "held"}); err != nil {
		t.Fatal(err)
	}
	s.app.HoldStore(retained)
	heldLog, err := openReplayLog("held-session")
	if err != nil {
		t.Fatal(err)
	}
	if err := heldLog.close(); err != nil {
		t.Fatal(err)
	}
	s.writeMu.Lock()
	s.queueBoundaryLocked("held-session", []byte(`{"type":"replay_boundary","sequence":2,"connection_id":"held","from_session":"earlier","to_session":"held-session"}`))
	s.writeMu.Unlock()
	activeID := s.app.Store.ID
	s.doControl(Request{ID: "rn", Type: "rename_session", Name: "held-session", New: "held-renamed"})
	if s.replayLog == nil || s.replayLogID != activeID {
		t.Fatalf("active replay handle = %v id %q, want the open log for %q", s.replayLog, s.replayLogID, activeID)
	}
	s.writeMu.Lock()
	if len(s.pendingBoundaries["held-session"]) != 0 || len(s.pendingBoundaries["held-renamed"]) != 1 {
		t.Fatalf("queue after rename old=%d new=%d", len(s.pendingBoundaries["held-session"]), len(s.pendingBoundaries["held-renamed"]))
	}
	s.recoverQueuedLogsLocked()
	s.writeMu.Unlock()
	activePath, err := replayLogPath(activeID)
	if err != nil {
		t.Fatal(err)
	}
	activeRaw, err := os.ReadFile(activePath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if bytes.Contains(activeRaw, []byte(`"type":"replay_boundary"`)) {
		t.Fatalf("renaming a retained session wrote into the active log: %s", activeRaw)
	}
	renamedPath, err := replayLogPath("held-renamed")
	if err != nil {
		t.Fatal(err)
	}
	renamedRaw, err := os.ReadFile(renamedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(renamedRaw, []byte(`"type":"replay_boundary"`)) {
		t.Fatalf("retained rename dropped its queued boundary: %s", renamedRaw)
	}
}

func TestThirdCaseSpellingDoesNotSurviveRename(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	other, err := session.Open("mixed-queue", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Append(llm.Message{Role: "user", Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	left, err := os.Stat(filepath.Join(session.Dir(), "mixed-queue.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	alias, aliasErr := os.Stat(filepath.Join(session.Dir(), "Mixed-Queue.jsonl"))
	if aliasErr != nil || !os.SameFile(left, alias) {
		t.Skip("filesystem keeps this spelling distinct")
	}
	s.writeMu.Lock()
	s.queueBoundaryLocked("Mixed-Queue", []byte(`{"type":"replay_boundary","sequence":3,"connection_id":"c3"}`))
	s.writeMu.Unlock()
	s.doControl(Request{ID: "rn", Type: "rename_session", Name: "MIXED-QUEUE", New: "mixed-moved"})
	s.writeMu.Lock()
	leftBehind := len(s.pendingBoundaries["Mixed-Queue"])
	moved := len(s.pendingBoundaries["mixed-moved"])
	s.writeMu.Unlock()
	if leftBehind != 0 || moved != 1 {
		t.Fatalf("third spelling left=%d moved=%d", leftBehind, moved)
	}
}

func TestDestinationBoundaryDoesNotEvictAFittingConnection(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	dest, err := session.Open("dest-fit", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := dest.Append(llm.Message{Role: "user", Content: "stay"}); err != nil {
		t.Fatal(err)
	}
	dest.Close()
	s.connectionID = "switcher"
	s.sequence = 1
	boundary, err := json.Marshal(map[string]any{
		"type": "replay_boundary", "sequence": uint64(2), "connection_id": "switcher",
		"from_session": s.app.Store.ID, "to_session": "dest-fit",
	})
	if err != nil {
		t.Fatal(err)
	}
	prev := []byte(`{"sequence":1,"connection_id":"prev","type":"turn_started","text":"keep"}`)
	orig := replayLogByteCap
	replayLogByteCap = int64(len(prev) + 1 + len(boundary) + 1)
	t.Cleanup(func() { replayLogByteCap = orig })
	dlog, err := openReplayLog("dest-fit")
	if err != nil {
		t.Fatal(err)
	}
	if err := dlog.append(prev, true); err != nil {
		t.Fatal(err)
	}
	if err := dlog.close(); err != nil {
		t.Fatal(err)
	}
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.doControl(Request{ID: "rs", Type: "resume_session", Session: "dest-fit"})
	raw, err := os.ReadFile(mustReplayPath(t, "dest-fit"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"connection_id":"prev"`)) || bytes.Count(raw, []byte(`"type":"replay_boundary"`)) != 1 {
		t.Fatalf("destination replay = %s", raw)
	}
}

func TestExistingRotationMarkerIsNotChargedTwice(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	marker := []byte(`{"connection_id":"only","evicted_through":20,"type":"replay_rotated"}`)
	ev21 := []byte(`{"sequence":21,"connection_id":"only","type":"text_delta","text":"a"}`)
	ev22 := []byte(`{"sequence":22,"connection_id":"only","type":"text_delta","text":"b"}`)
	orig := replayLogByteCap
	replayLogByteCap = int64(len(marker) + 1 + len(ev21) + 1 + len(ev22) + 1)
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	if err := log.append(marker, true); err != nil {
		t.Fatal(err)
	}
	if err := log.append(ev21, true); err != nil {
		t.Fatal(err)
	}
	if err := log.appendRotated(ev22, true, "only"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(mustReplayPath(t, s.app.Store.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"sequence":21`)) || !bytes.Contains(raw, []byte(`"sequence":22`)) {
		t.Fatalf("fitting record was dropped: %s", raw)
	}
}

func TestOneEvictionLeavesTheNextFittingEvent(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	marker, err := replayRotatedMarker("only", 20)
	if err != nil {
		t.Fatal(err)
	}
	replaced, err := replayRotatedMarker("only", 21)
	if err != nil {
		t.Fatal(err)
	}
	line := func(seq int) []byte {
		return []byte(fmt.Sprintf(`{"sequence":%d,"connection_id":"only","type":"text_delta","text":"x"}`, seq))
	}
	ev21, ev22, ev23 := line(21), line(22), line(23)
	orig := replayLogByteCap
	replayLogByteCap = int64(len(replaced) + 1 + len(ev22) + 1 + len(ev23) + 1)
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	for _, row := range [][]byte{marker, ev21, ev22} {
		if err := log.append(row, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.appendRotated(ev23, true, "only"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(mustReplayPath(t, s.app.Store.ID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"evicted_through":21`)) || !bytes.Contains(raw, []byte(`"sequence":22`)) || !bytes.Contains(raw, []byte(`"sequence":23`)) {
		t.Fatalf("one eviction did not leave the fitting window: %s", raw)
	}
	if bytes.Contains(raw, []byte(`"sequence":21`)) || bytes.Contains(raw, []byte(`"evicted_through":22`)) {
		t.Fatalf("rotation dropped a record that still fit: %s", raw)
	}
}

func TestSameSessionResumeRefreshesReportedTurns(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.runner.Turns = 3
	s.refreshState()
	s.doControl(Request{ID: "rs", Type: "resume_session", Session: s.app.Store.ID})
	if s.runner.Turns != 0 {
		t.Fatalf("runner turns = %d, want 0", s.runner.Turns)
	}
	out.Reset()
	s.handleQuery(Request{ID: "st", Type: "get_state"})
	var resp struct {
		Data struct {
			Turns int `json:"turns"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.Turns != 0 {
		t.Fatalf("get_state turns = %d, want 0", resp.Data.Turns)
	}
}

func TestRotationDoesNotReserveAMarkerWhenNothingIsEvicted(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	first := `{"sequence":1,"connection_id":"only","type":"text_delta","text":"one"}`
	second := `{"sequence":2,"connection_id":"only","type":"text_delta","text":"two"}`
	orig := replayLogByteCap
	replayLogByteCap = int64(len(first) + 1 + len(second) + 1)
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer log.close()
	if err := log.appendRotated([]byte(first), true, "only"); err != nil {
		t.Fatal(err)
	}
	if err := log.appendRotated([]byte(second), true, "only"); err != nil {
		t.Fatal(err)
	}
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(`"type":"replay_rotated"`)) || !bytes.Contains(raw, []byte(`"text":"one"`)) || !bytes.Contains(raw, []byte(`"text":"two"`)) {
		t.Fatalf("exact fit invented a gap: %s", raw)
	}
}

func TestNewSessionKeepsOneBoundaryWhenANoticeFollowsTheSeal(t *testing.T) {
	s, out := usageRegressionServer(t, true)
	s.app.Rates.Complete = true
	s.app.Cfg.UsageRates = s.app.Rates
	zero := 0.0
	s.app.Cfg.TurnBudget = &turnbudget.Policy{MaxCostUSD: &zero, MaxSessionCostUSD: &zero}
	if !s.app.RatesReady() {
		t.Fatal("rates are not ready")
	}
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "switcher"
	s.sequence = 4
	s.readySent = true
	oldID := s.app.Store.ID
	s.doControl(Request{ID: "ns", Type: "new_session"})
	oldRaw, err := os.ReadFile(mustReplayPath(t, oldID))
	if err != nil {
		t.Fatal(err)
	}
	newRaw, err := os.ReadFile(mustReplayPath(t, s.app.Store.ID))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(oldRaw, []byte(`"type":"replay_boundary"`)) != 1 || bytes.Count(newRaw, []byte(`"type":"replay_boundary"`)) != 1 {
		t.Fatalf("boundary copies\nold=%s\nnew=%s", oldRaw, newRaw)
	}
	if !bytes.Contains(newRaw, []byte(`"type":"notice"`)) {
		t.Fatalf("destination missed the notice: %s", newRaw)
	}
	if bytes.Contains(oldRaw, []byte(`"type":"replay_omitted"`)) {
		t.Fatalf("old log recorded the new session's notice as an omission: %s", oldRaw)
	}
	out.Reset()
}

func mustReplayPath(t *testing.T, id string) string {
	t.Helper()
	path, err := replayLogPath(id)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOutgoingBoundaryFitsWhenTheLogIsNearTheCap(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	orig := replayLogByteCap
	replayLogByteCap = 360
	t.Cleanup(func() { replayLogByteCap = orig })
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"sequence":1,"connection_id":"switcher","type":"text_delta","text":"` + strings.Repeat("n", 200) + `"}`
	if err := log.appendRotated([]byte(line), true, "switcher"); err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.boundReplayID = s.app.Store.ID
	s.connectionID = "switcher"
	s.sequence = 1
	oldID := s.app.Store.ID
	s.sealReplayBoundary("later")
	path, err := replayLogPath(oldID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"type":"replay_boundary"`)) || !bytes.Contains(raw, []byte(`"connection_id":"switcher"`)) {
		t.Fatalf("near-cap switch dropped the outgoing boundary: %s", raw)
	}
	if len(s.pendingBoundaries[oldID]) != 0 {
		t.Fatal("outgoing boundary stayed queued after the sealed write")
	}
}

func TestDistinctCaseIsNotTheSameReplayQueue(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	for _, id := range []string{"case-old", "CASE-OLD"} {
		other, err := session.Open(id, session.OpenOptions{Workspace: s.app.Root})
		if err != nil {
			t.Fatal(err)
		}
		if err := other.Append(llm.Message{Role: "user", Content: "keep"}); err != nil {
			t.Fatal(err)
		}
		other.Close()
	}
	leftPath := filepath.Join(session.Dir(), "case-old.jsonl")
	rightPath := filepath.Join(session.Dir(), "CASE-OLD.jsonl")
	left, err := os.Stat(leftPath)
	if err != nil {
		t.Fatal(err)
	}
	right, err := os.Stat(rightPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(left, right) {
		t.Skip("filesystem folds case, so these names are one session")
	}
	s.writeMu.Lock()
	s.queueBoundaryLocked("CASE-OLD", []byte(`{"type":"replay_boundary","sequence":2,"connection_id":"other"}`))
	s.writeMu.Unlock()
	s.doControl(Request{ID: "rn", Type: "rename_session", Name: "case-old", New: "case-renamed"})
	s.writeMu.Lock()
	kept := len(s.pendingBoundaries["CASE-OLD"])
	s.writeMu.Unlock()
	if kept != 1 {
		t.Fatalf("distinct session queue = %d, want 1", kept)
	}
}

func TestCaseAliasRenameAndDeleteMoveTheQueue(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	for _, id := range []string{"mixed-queue", "alias-gone"} {
		other, err := session.Open(id, session.OpenOptions{Workspace: s.app.Root})
		if err != nil {
			t.Fatal(err)
		}
		if err := other.Append(llm.Message{Role: "user", Content: "keep"}); err != nil {
			t.Fatal(err)
		}
		other.Close()
	}
	leftPath := filepath.Join(session.Dir(), "mixed-queue.jsonl")
	aliasPath := filepath.Join(session.Dir(), "MIXED-QUEUE.jsonl")
	leftInfo, err := os.Stat(leftPath)
	if err != nil {
		t.Fatal(err)
	}
	alias, aliasErr := os.Stat(aliasPath)
	if aliasErr != nil || !os.SameFile(leftInfo, alias) {
		t.Skip("filesystem keeps case-distinct names, so this is not an alias")
	}
	canonical, err := session.CanonicalSessionID("MIXED-QUEUE")
	if err != nil {
		t.Fatal(err)
	}
	boundary := []byte(`{"type":"replay_boundary","sequence":2,"connection_id":"c1","from_session":"mixed-queue","to_session":"elsewhere"}`)
	s.writeMu.Lock()
	s.queueBoundaryLocked(canonical, boundary)
	s.queueBoundaryLocked("alias-gone", []byte(`{"type":"replay_boundary","sequence":1,"connection_id":"c-gone"}`))
	s.writeMu.Unlock()

	s.doControl(Request{ID: "rn", Type: "rename_session", Name: "MIXED-QUEUE", New: "mixed-renamed"})
	if _, err := os.Stat(filepath.Join(session.Dir(), "mixed-renamed.jsonl")); err != nil {
		t.Fatalf("rename did not land: %v", err)
	}
	if _, err := os.Stat(filepath.Join(session.Dir(), "mixed-queue.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("old transcript still present: %v", err)
	}
	s.writeMu.Lock()
	left := len(s.pendingBoundaries[canonical]) + len(s.pendingBoundaries["mixed-queue"]) + len(s.pendingBoundaries["MIXED-QUEUE"])
	moved := len(s.pendingBoundaries["mixed-renamed"])
	s.writeMu.Unlock()
	if left != 0 || moved != 1 {
		t.Fatalf("case-alias rename left=%d moved=%d", left, moved)
	}

	s.doControl(Request{ID: "del", Type: "delete_session", Session: "ALIAS-GONE"})
	s.writeMu.Lock()
	gone := len(s.pendingBoundaries["alias-gone"]) + len(s.pendingBoundaries["ALIAS-GONE"])
	s.writeMu.Unlock()
	if gone != 0 {
		t.Fatalf("case-alias delete left %d queued boundaries", gone)
	}
}

func TestRecoveryCreatesTheBoundaryForALiveSessionWithoutAReplayFile(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	other, err := session.Open("live-unlogged", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Append(llm.Message{Role: "user", Content: "stay"}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	boundary := []byte(`{"type":"replay_boundary","sequence":3,"connection_id":"c-live","from_session":"live-unlogged","to_session":"next"}`)
	s.queueBoundaryLocked("live-unlogged", boundary)
	s.recoverQueuedLogsLocked()
	path, err := replayLogPath("live-unlogged")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"type":"replay_boundary"`)) {
		t.Fatalf("live session did not receive its boundary: %s", raw)
	}
	if len(s.pendingBoundaries["live-unlogged"]) != 0 {
		t.Fatal("boundary stayed queued after the live session accepted it")
	}
}

func TestListConnectionsDiscoversEarlierAndCrossSessionLogs(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	log, err := openReplayLog(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.replayLog = log
	s.replayLogID = s.app.Store.ID
	s.replayHealth = replayHealthOK
	s.connectionID = "live-conn"
	s.writeEvent(Event{Type: "turn_started", Text: "live"})

	// Create another session with two historical connections in its replay log.
	other, err := session.Open("other-conns", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Append(llm.Message{Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	otherLog, err := openReplayLog("other-conns")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`{"sequence":1,"connection_id":"old-1","type":"turn_started","text":"one"}`,
		`{"sequence":2,"connection_id":"old-1","type":"agent_settled"}`,
		`{"sequence":4,"connection_id":"old-2","type":"turn_started","text":"two"}`,
	} {
		if err := otherLog.append([]byte(line), true); err != nil {
			t.Fatal(err)
		}
	}
	if err := otherLog.close(); err != nil {
		t.Fatal(err)
	}

	// Session with transcript but no replay log yet.
	cliOnly, err := session.Open("cli-only", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	cliOnly.Close()

	// Query live session.
	out.Reset()
	s.handleQuery(Request{ID: "c-live", Type: "list_connections"})
	var liveResp struct {
		Type string `json:"type"`
		Data struct {
			Session     string                    `json:"session"`
			ReplayLog   string                    `json:"replay_log"`
			Connections []replayConnectionSummary `json:"connections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &liveResp); err != nil || liveResp.Type != "response" {
		t.Fatalf("live list_connections = %s err=%v", out.String(), err)
	}
	if len(liveResp.Data.Connections) != 1 || liveResp.Data.Connections[0].ConnectionID != "live-conn" || !liveResp.Data.Connections[0].Current {
		t.Fatalf("unexpected live connections: %+v", liveResp.Data.Connections)
	}

	// Query another session without owning it.
	out.Reset()
	s.handleQuery(Request{ID: "c-other", Type: "list_connections", Session: "other-conns"})
	var otherResp struct {
		Type string `json:"type"`
		Data struct {
			Session     string                    `json:"session"`
			Connections []replayConnectionSummary `json:"connections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &otherResp); err != nil || otherResp.Type != "response" {
		t.Fatalf("other list_connections = %s err=%v", out.String(), err)
	}
	if len(otherResp.Data.Connections) != 2 ||
		otherResp.Data.Connections[0].ConnectionID != "old-1" ||
		otherResp.Data.Connections[0].Current ||
		otherResp.Data.Connections[0].OldestSequence != 1 ||
		otherResp.Data.Connections[0].LatestSequence != 2 ||
		otherResp.Data.Connections[1].ConnectionID != "old-2" ||
		otherResp.Data.Connections[1].LatestSequence != 4 {
		t.Fatalf("unexpected other connections: %+v", otherResp.Data.Connections)
	}

	// Replay an unknown connection id -> error.
	out.Reset()
	s.handleQuery(Request{ID: "bad-conn", Type: "replay", ConnectionID: "missing", ResumeSession: "other-conns"})
	var badResp Response
	if err := json.Unmarshal(out.Bytes(), &badResp); err != nil || badResp.Type != "error" || !strings.Contains(badResp.Error, "unknown connection_id") {
		t.Fatalf("unknown connection_id replay = %s err=%v", out.String(), err)
	}

	// Query a session with no replay log -> empty list.
	out.Reset()
	s.handleQuery(Request{ID: "c-cli", Type: "list_connections", Session: "cli-only"})
	if err := json.Unmarshal(out.Bytes(), &otherResp); err != nil || otherResp.Type != "response" || len(otherResp.Data.Connections) != 0 {
		t.Fatalf("cli-only list_connections = %s err=%v", out.String(), err)
	}

	// Query an unknown session -> error.
	out.Reset()
	s.handleQuery(Request{ID: "c-missing", Type: "list_connections", Session: "does-not-exist"})
	if err := json.Unmarshal(out.Bytes(), &badResp); err != nil || badResp.Type != "error" {
		t.Fatalf("unknown session list_connections = %s err=%v", out.String(), err)
	}
}

func TestReplayCannotFitReturnsSequenceAndSkipHint(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"

	// Emit: small event (seq 1), response gap (seq 2), huge event near
	// maxReplayEventSize (seq 3), small event (seq 4).
	s.writeEvent(Event{Type: "turn_started", Text: "start"})
	s.respond(Request{ID: "gap"}, map[string]any{"ok": true}, nil)
	bigPayload := strings.Repeat("a", maxReplayEventSize-256)
	s.writeEvent(Event{Type: "tool_end", Output: bigPayload})
	if len(s.eventHistory) != 2 {
		t.Fatalf("expected huge event to be retained in history, got %d events", len(s.eventHistory))
	}
	s.writeEvent(Event{Type: "agent_settled", Text: "done"})

	// Use a >4 KiB request id so the response envelope + seq 3 exceeds 8 MiB.
	longID := strings.Repeat("r", 8192)

	// Page 1 from after_sequence=0 returns seq 1 and has_more=true.
	out.Reset()
	s.handleQuery(Request{ID: longID, Type: "replay", AfterSequence: 0})
	var pageResp struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &pageResp); err != nil || pageResp.Type != "response" {
		t.Fatalf("page 1 = %s err=%v", out.String(), err)
	}
	if len(pageResp.Data.Events) != 1 || !pageResp.Data.HasMore || pageResp.Data.NextAfterSequence != 1 {
		t.Fatalf("unexpected page 1: events=%d more=%t next=%d", len(pageResp.Data.Events), pageResp.Data.HasMore, pageResp.Data.NextAfterSequence)
	}

	// Page 2 hits seq 3 (which cannot fit with the >4 KiB envelope) and returns
	// the causing sequence + next_after_sequence so the client can skip it.
	out.Reset()
	s.handleQuery(Request{ID: longID, Type: "replay", AfterSequence: pageResp.Data.NextAfterSequence})
	var errResp struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		Error string `json:"error"`
		Data  struct {
			ConnectionID      string `json:"connection_id"`
			Sequence          uint64 `json:"sequence"`
			NextAfterSequence uint64 `json:"next_after_sequence"`
			HasMore           bool   `json:"has_more"`
			LatestSequence    uint64 `json:"latest_sequence"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
		t.Fatalf("decode cannot-fit error: %v", err)
	}
	if errResp.Type != "error" || !strings.Contains(errResp.Error, "cannot fit") {
		t.Fatalf("expected cannot-fit error, got type=%q err=%q", errResp.Type, errResp.Error)
	}
	if errResp.Data.Sequence != 3 || errResp.Data.NextAfterSequence != 3 || !errResp.Data.HasMore {
		t.Fatalf("unexpected skip hint: %+v", errResp.Data)
	}

	// Page 3 uses next_after_sequence from the error to move past seq 3 and read seq 4.
	out.Reset()
	s.handleQuery(Request{ID: longID, Type: "replay", AfterSequence: errResp.Data.NextAfterSequence})
	if err := json.Unmarshal(out.Bytes(), &pageResp); err != nil || pageResp.Type != "response" {
		t.Fatalf("page 3 = %s err=%v", out.String(), err)
	}
	if pageResp.Data.HasMore || len(pageResp.Data.Events) != 1 {
		t.Fatalf("unexpected page 3: more=%t events=%d", pageResp.Data.HasMore, len(pageResp.Data.Events))
	}
	var settled Event
	if err := json.Unmarshal(pageResp.Data.Events[0], &settled); err != nil || settled.Type != "agent_settled" || settled.Sequence != 4 {
		t.Fatalf("expected settled seq 4 after skip, got %+v err=%v", settled, err)
	}
}

func TestRequestIDAcceptedByDecodePreservesReplaySkipHint(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("a", maxReplayEventSize-256)})

	// An ID constructed with '<' expands 6x when JSON-marshaled; find the longest
	// '<'-filled ID that decodeRequest still accepts.
	low, high := 1, maxOutputFrameBytes/6
	best := 0
	for low <= high {
		mid := (low + high) / 2
		cand := strings.Repeat("<", mid)
		line, err := json.Marshal(map[string]any{"id": cand, "type": "replay", "after_sequence": 0})
		if err != nil {
			t.Fatal(err)
		}
		if _, decErr := decodeRequest(string(line)); decErr == nil {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best == 0 {
		t.Fatal("expected at least one '<' id to be accepted")
	}
	maxID := strings.Repeat("<", best)

	out.Reset()
	s.handleQuery(Request{ID: maxID, Type: "replay", AfterSequence: 0})
	var errResp struct {
		ID    string `json:"id"`
		Type  string `json:"type"`
		Error string `json:"error"`
		Data  struct {
			Sequence          uint64 `json:"sequence"`
			NextAfterSequence uint64 `json:"next_after_sequence"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
		t.Fatalf("decode structured error: %v", err)
	}
	if errResp.Type != "error" || !strings.Contains(errResp.Error, "cannot fit") {
		t.Fatalf("expected cannot-fit error, got type=%q err=%q", errResp.Type, errResp.Error)
	}
	if errResp.ID != maxID {
		t.Fatalf("expected echoed request ID of len %d, got %d", len(maxID), len(errResp.ID))
	}
	if errResp.Data.Sequence != 1 || errResp.Data.NextAfterSequence != 1 {
		t.Fatalf("lost recovery cursor at max accepted ID: %+v", errResp.Data)
	}
}

func TestReplayOversizedEmptyEnvelopeReturnsCannotFitNotDeferred(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "turn_started", Text: "first"})
	// Construct pending_approvals large enough (>8 MiB) that even an empty page
	// cannot fit the output frame limit, with zero unread events.
	s.approvalsMu.Lock()
	if s.approvals == nil {
		s.approvals = map[string]pendingApproval{}
	}
	for i := 0; i < 500_000; i++ {
		s.approvals[fmt.Sprintf("appr-live-%07d", i)] = pendingApproval{}
	}
	s.approvalsMu.Unlock()

	out.Reset()
	s.handleQuery(Request{ID: "oversized-empty", Type: "replay", AfterSequence: 1})
	var errResp Response
	if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if errResp.Type != "error" || !strings.Contains(errResp.Error, "cannot fit") || strings.Contains(errResp.Error, "deferred") {
		t.Fatalf("expected cannot-fit error instead of deferred, got %+v", errResp)
	}
}

func TestListConnectionsPagesLargeRetainedLogAndIncludesCappedBound(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	other, err := session.Open("many-conns", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Append(llm.Message{Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	other.Close()

	path, err := replayLogPath("many-conns")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepathDir(path), 0700); err != nil {
		t.Fatal(err)
	}
	// Write 75,000 connections (~7.5 MiB raw log, well under 64 MiB retention cap,
	// and >8 MiB when serialized as list_connections JSON).
	var buf bytes.Buffer
	const totalConns = 75_000
	for i := 0; i < totalConns; i++ {
		fmt.Fprintf(&buf, "{\"sequence\":1,\"connection_id\":\"conn-xxxxxxxxxxxxxxxx-%06d\",\"type\":\"turn_started\"}\n", i)
	}
	// Add a capped marker for sequence 2 on the last connection to verify capAt
	// updates latest_sequence.
	fmt.Fprintf(&buf, "{\"sequence\":2,\"connection_id\":\"conn-xxxxxxxxxxxxxxxx-%06d\",\"type\":\"replay_capped\"}\n", totalConns-1)
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	var seen []replayConnectionSummary
	cursor := ""
	pages := 0
	for {
		out.Reset()
		s.handleQuery(Request{ID: "lc", Type: "list_connections", Session: "many-conns", AfterConnection: cursor})
		if out.Len() > maxOutputFrameBytes {
			t.Fatalf("list_connections page %d exceeded output frame limit: %d", pages, out.Len())
		}
		var resp struct {
			Type  string              `json:"type"`
			Error string              `json:"error"`
			Data  listConnectionsPage `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" {
			t.Fatalf("page %d failed: type=%q err=%q decode=%v", pages, resp.Type, resp.Error, err)
		}
		pages++
		seen = append(seen, resp.Data.Connections...)
		if !resp.Data.HasMore {
			break
		}
		if resp.Data.NextAfterConnection == "" {
			t.Fatalf("page %d has_more=true without next_after_connection", pages)
		}
		cursor = resp.Data.NextAfterConnection
	}
	if pages < 2 {
		t.Fatalf("expected at least 2 pages for %d connections, got %d", totalConns, pages)
	}
	if len(seen) != totalConns {
		t.Fatalf("enumerated %d connections, want %d", len(seen), totalConns)
	}
	last := seen[len(seen)-1]
	if last.ConnectionID != fmt.Sprintf("conn-xxxxxxxxxxxxxxxx-%06d", totalConns-1) || last.LatestSequence != 2 || !last.Truncated {
		t.Fatalf("capped connection bounds = %+v, want latest_sequence=2 truncated=true", last)
	}
}

func TestReplayPreservesFittingEventWhenTerminalCursorGrows(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	// Seq 1 is an event; seqs 2..10 are responses so latest_sequence is two digits (10).
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("x", maxReplayEventSize-256)})
	for i := 0; i < 9; i++ {
		s.respond(Request{ID: fmt.Sprintf("r%d", i)}, map[string]any{"ok": true}, nil)
	}
	// Find an ID length so the response fits with next_after_sequence=1 (1 digit)
	// and exceeds maxOutputFrameBytes by 1 byte with next_after_sequence=10 (2 digits).
	basePage := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    10,
		OldestSequence:    1,
		NextAfterSequence: 1,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: s.sequence + 1, Data: basePage})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("base page unexpectedly larger than frame cap: %d", len(probe))
	}
	id := strings.Repeat("a", 1+pad)
	if !s.responseDataFitsWire(Request{ID: id}, basePage) {
		t.Fatalf("expected page with next_after_sequence=1 to fit")
	}
	basePage.NextAfterSequence = 10
	if s.responseDataFitsWire(Request{ID: id}, basePage) {
		t.Fatalf("expected page with next_after_sequence=10 to exceed frame limit")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	var p1 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p1); err != nil || p1.Type != "response" {
		t.Fatalf("expected fitting page 1, got %s err=%v", out.String(), err)
	}
	if len(p1.Data.Events) != 1 || !p1.Data.HasMore || p1.Data.NextAfterSequence != 1 {
		t.Fatalf("unexpected page 1: events=%d has_more=%t next=%d", len(p1.Data.Events), p1.Data.HasMore, p1.Data.NextAfterSequence)
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: p1.Data.NextAfterSequence})
	var p2 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p2); err != nil || p2.Type != "response" {
		t.Fatalf("expected page 2, got %s err=%v", out.String(), err)
	}
	if len(p2.Data.Events) != 0 || p2.Data.HasMore || p2.Data.NextAfterSequence != 11 {
		t.Fatalf("unexpected page 2: events=%d has_more=%t next=%d", len(p2.Data.Events), p2.Data.HasMore, p2.Data.NextAfterSequence)
	}
}

func TestReplayPagesOversizedSkippedSequencesWithRetainedEvents(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeMu.Lock()
	for i := uint64(1); i <= 1_200_000; i++ {
		s.skippedSeqs = append(s.skippedSeqs, i)
	}
	s.sequence = 1_200_000
	s.evictedSeq = 1_200_000
	s.writeMu.Unlock()
	s.writeEvent(Event{Type: "agent_settled", Text: "retained"})

	var gotSkipped []uint64
	var gotEvents []Event
	var after uint64
	pages := 0
	for {
		out.Reset()
		s.handleQuery(Request{ID: "skip-page", Type: "replay", AfterSequence: after})
		if out.Len() > maxOutputFrameBytes {
			t.Fatalf("page %d exceeded frame limit: %d", pages, out.Len())
		}
		var resp struct {
			Type  string     `json:"type"`
			Error string     `json:"error"`
			Data  replayPage `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" {
			t.Fatalf("page %d failed: type=%q err=%q decode=%v", pages, resp.Type, resp.Error, err)
		}
		pages++
		gotSkipped = append(gotSkipped, resp.Data.SkippedSequences...)
		for _, raw := range resp.Data.Events {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				t.Fatal(err)
			}
			gotEvents = append(gotEvents, ev)
		}
		if !resp.Data.HasMore {
			break
		}
		if resp.Data.NextAfterSequence <= after {
			t.Fatalf("page %d made no cursor progress: %d -> %d", pages, after, resp.Data.NextAfterSequence)
		}
		after = resp.Data.NextAfterSequence
	}
	if pages < 2 {
		t.Fatalf("expected multiple pages for 1.2M skipped sequences, got %d", pages)
	}
	if len(gotSkipped) != 1_200_000 {
		t.Fatalf("got %d skipped sequences, want 1200000", len(gotSkipped))
	}
	if len(gotEvents) != 1 || gotEvents[0].Type != "agent_settled" || gotEvents[0].Text != "retained" {
		t.Fatalf("lost retained event across oversized skipped metadata: %+v", gotEvents)
	}
}

func TestReplayMarksTruncatedWhenAdvancingOverCappedMarker(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	path, err := replayLogPath(s.app.Store.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepathDir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := "{\"sequence\":1,\"connection_id\":\"cap-conn\",\"type\":\"turn_started\",\"text\":\"one\"}\n" +
		"{\"sequence\":2,\"connection_id\":\"cap-conn\",\"type\":\"replay_capped\"}\n"
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	s.handleQuery(Request{ID: "cap0", Type: "replay", AfterSequence: 0, ConnectionID: "cap-conn", ResumeSession: s.app.Store.ID})
	var resp struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" {
		t.Fatalf("replay = %s err=%v", out.String(), err)
	}
	if resp.Data.NextAfterSequence != 2 || resp.Data.LatestSequence != 2 || resp.Data.HasMore || !resp.Data.Truncated {
		t.Fatalf("expected truncated=true next=2 latest=2 has_more=false when crossing cap at 2, got %+v", resp.Data)
	}
}

func TestReplayMergedPathSizesContinuationCursorAndFlag(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("x", maxReplayEventSize-256)})
	s.writeMu.Lock()
	s.sequence = 10
	s.skippedSeqs = []uint64{10}
	s.evictedSeq = 10
	s.writeMu.Unlock()

	// Size the request ID so event 1 fits with next_after_sequence=1, has_more=true,
	// does NOT fit with skipped_sequences=[10] (entering the merged path), and does
	// NOT fit with next_after_sequence=10, has_more=false.
	contPage := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    10,
		OldestSequence:    1,
		NextAfterSequence: 1,
		Truncated:         true,
		HasMore:           true,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: math.MaxUint64, Data: contPage})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("continuation probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("m", 1+pad)
	if !replayPageFits(Request{ID: id}, contPage) {
		t.Fatal("expected continuation page to fit")
	}
	termPage := contPage
	termPage.HasMore = false
	termPage.NextAfterSequence = 10
	if replayPageFits(Request{ID: id}, termPage) {
		t.Fatal("expected terminal page to exceed frame cap")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	var p1 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p1); err != nil || p1.Type != "response" {
		t.Fatalf("expected merged continuation page 1, got %s err=%v", out.String(), err)
	}
	if len(p1.Data.Events) != 1 || !p1.Data.HasMore || p1.Data.NextAfterSequence != 1 {
		t.Fatalf("unexpected page 1: events=%d has_more=%t next=%d", len(p1.Data.Events), p1.Data.HasMore, p1.Data.NextAfterSequence)
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: p1.Data.NextAfterSequence})
	var p2 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p2); err != nil || p2.Type != "response" {
		t.Fatalf("expected page 2, got %s err=%v", out.String(), err)
	}
	if p2.Data.HasMore || p2.Data.NextAfterSequence != 11 || len(p2.Data.SkippedSequences) != 1 || p2.Data.SkippedSequences[0] != 10 {
		t.Fatalf("unexpected page 2: %+v", p2.Data)
	}
}

func TestReplayCannotFitSetsHasMoreWhenSkipMarkersRemain(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("z", maxReplayEventSize-256)})
	s.writeMu.Lock()
	s.sequence = 10
	s.skippedSeqs = []uint64{10}
	s.evictedSeq = 10
	s.writeMu.Unlock()

	longID := strings.Repeat("k", 8192)
	out.Reset()
	s.handleQuery(Request{ID: longID, Type: "replay", AfterSequence: 0})
	var errResp struct {
		Type  string `json:"type"`
		Error string `json:"error"`
		Data  struct {
			Sequence          uint64 `json:"sequence"`
			NextAfterSequence uint64 `json:"next_after_sequence"`
			HasMore           bool   `json:"has_more"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
		t.Fatalf("decode cannot-fit error: %v", err)
	}
	if errResp.Type != "error" || errResp.Data.Sequence != 1 || errResp.Data.NextAfterSequence != 1 || !errResp.Data.HasMore {
		t.Fatalf("expected cannot-fit with has_more=true for trailing skip marker, got %+v", errResp)
	}

	out.Reset()
	s.handleQuery(Request{ID: longID, Type: "replay", AfterSequence: errResp.Data.NextAfterSequence})
	var p2 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p2); err != nil || p2.Type != "response" {
		t.Fatalf("expected page 2, got %s err=%v", out.String(), err)
	}
	if p2.Data.HasMore || p2.Data.NextAfterSequence != 11 || len(p2.Data.SkippedSequences) != 1 || p2.Data.SkippedSequences[0] != 10 {
		t.Fatalf("unexpected page 2 after skip: %+v", p2.Data)
	}
}

func TestReplayPagesSkipMarkersWhenTerminalFlagCrossesFrameCap(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeMu.Lock()
	skipped := make([]uint64, 3000)
	for i := range skipped {
		skipped[i] = uint64(i + 1)
	}
	s.skippedSeqs = skipped
	s.sequence = 3000
	s.evictedSeq = 3000
	s.writeMu.Unlock()

	contPage := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    3000,
		NextAfterSequence: 3000,
		Truncated:         true,
		HasMore:           true,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		SkippedSequences:  skipped,
		Events:            []json.RawMessage{},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: s.sequence + 1, Data: contPage})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("skip probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("s", 1+pad)
	if !s.responseDataFitsWire(Request{ID: id}, contPage) {
		t.Fatal("expected exact 8 MiB continuation probe to fit")
	}
	termPage := contPage
	termPage.HasMore = false
	if s.responseDataFitsWire(Request{ID: id}, termPage) {
		t.Fatal("expected terminal flag to push 3000 skip markers over frame cap")
	}

	var got []uint64
	var after uint64
	pages := 0
	for {
		out.Reset()
		s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: after})
		if out.Len() > maxOutputFrameBytes {
			t.Fatalf("page %d exceeded frame limit: %d", pages, out.Len())
		}
		var resp struct {
			Type  string     `json:"type"`
			Error string     `json:"error"`
			Data  replayPage `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" {
			t.Fatalf("page %d failed: type=%q err=%q decode=%v", pages, resp.Type, resp.Error, err)
		}
		pages++
		got = append(got, resp.Data.SkippedSequences...)
		if !resp.Data.HasMore {
			break
		}
		if resp.Data.NextAfterSequence <= after {
			t.Fatalf("page %d made no progress: %d -> %d", pages, after, resp.Data.NextAfterSequence)
		}
		after = resp.Data.NextAfterSequence
	}
	if pages != 2 || len(got) != 3000 {
		t.Fatalf("got %d markers across %d pages, want 3000 across 2 pages", len(got), pages)
	}
}

func TestReplayPreservesSingleEventWhenTerminalFlagCrossesFrameCap(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("x", maxReplayEventSize-256)})

	contPage := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    1,
		OldestSequence:    1,
		NextAfterSequence: 1,
		HasMore:           true,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: s.sequence + 1, Data: contPage})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("continuation probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("t", 1+pad)
	if !s.responseDataFitsWire(Request{ID: id}, contPage) {
		t.Fatal("expected exact 8 MiB continuation page to fit")
	}
	termPage := contPage
	termPage.HasMore = false
	if s.responseDataFitsWire(Request{ID: id}, termPage) {
		t.Fatal("expected terminal flag to push event over frame cap")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	var p1 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p1); err != nil || p1.Type != "response" {
		t.Fatalf("expected continuation page 1 preserving event, got %s err=%v", out.String(), err)
	}
	if len(p1.Data.Events) != 1 || !p1.Data.HasMore || p1.Data.NextAfterSequence != 1 {
		t.Fatalf("unexpected page 1: events=%d has_more=%t next=%d", len(p1.Data.Events), p1.Data.HasMore, p1.Data.NextAfterSequence)
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: p1.Data.NextAfterSequence})
	var p2 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p2); err != nil || p2.Type != "response" {
		t.Fatalf("expected page 2, got %s err=%v", out.String(), err)
	}
	if len(p2.Data.Events) != 0 || p2.Data.HasMore || p2.Data.NextAfterSequence != 2 {
		t.Fatalf("unexpected page 2: %+v", p2.Data)
	}
}

func TestReplayUsesMergedPathWhenEventAndSkipMarkerExceedCapByOneByte(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("x", maxReplayEventSize-256)})
	s.writeMu.Lock()
	s.sequence = 10
	s.skippedSeqs = []uint64{10}
	s.evictedSeq = 10
	s.writeMu.Unlock()

	// Size ID so event 1 + skipped_sequences=[10] + has_more=false exceeds
	// maxOutputFrameBytes by exactly 1 byte, while event 1 fits on its own.
	combined := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    10,
		OldestSequence:    1,
		NextAfterSequence: 10,
		Truncated:         true,
		HasMore:           false,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		SkippedSequences:  []uint64{10},
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: s.sequence + 1, Data: combined})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe) + 1
	if pad <= 0 {
		t.Fatalf("combined probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("b", 1+pad)
	if s.responseDataFitsWire(Request{ID: id}, combined) {
		t.Fatal("expected combined page to exceed frame cap by 1 byte")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	var p1 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p1); err != nil || p1.Type != "response" {
		t.Fatalf("expected page 1 preserving event, got %s err=%v", out.String(), err)
	}
	if len(p1.Data.Events) != 1 || !p1.Data.HasMore || p1.Data.NextAfterSequence != 1 {
		t.Fatalf("unexpected page 1: events=%d has_more=%t next=%d", len(p1.Data.Events), p1.Data.HasMore, p1.Data.NextAfterSequence)
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: p1.Data.NextAfterSequence})
	var p2 struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &p2); err != nil || p2.Type != "response" {
		t.Fatalf("expected page 2, got %s err=%v", out.String(), err)
	}
	if p2.Data.HasMore || p2.Data.NextAfterSequence != 11 || len(p2.Data.SkippedSequences) != 1 || p2.Data.SkippedSequences[0] != 10 {
		t.Fatalf("unexpected page 2: %+v", p2.Data)
	}
}

func TestReplaySizesCandidateAgainstActualWireSequence(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("w", maxReplayEventSize-256)})
	if s.sequence != 1 {
		t.Fatalf("expected s.sequence=1 before replay, got %d", s.sequence)
	}

	// Next response will receive wire sequence 2 (1 digit), whereas math.MaxUint64
	// is 20 digits. Size the request ID so the reply with sequence=2 is exact 8 MiB.
	page := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    1,
		OldestSequence:    1,
		NextAfterSequence: 1,
		HasMore:           false,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: 2, Data: page})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("wire-sequence probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("v", 1+pad)
	if responseDataFits(Request{ID: id}, page) {
		t.Fatal("expected math.MaxUint64 probe to exceed frame cap")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	if out.Len() != maxOutputFrameBytes {
		t.Fatalf("expected exact %d-byte wire response, got %d (%s)", maxOutputFrameBytes, out.Len(), out.String()[:min(len(out.String()), 200)])
	}
	var resp struct {
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" || len(resp.Data.Events) != 1 {
		t.Fatalf("expected event 1 to be delivered at exact wire limit, got type=%q events=%d err=%v", resp.Type, len(resp.Data.Events), err)
	}
}

func TestReplaySkipOnlyCannotFitReturnsOffendingMarkerCursor(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	longSession := strings.Repeat("s", 128)
	s.mu.Lock()
	s.state.sessionID = longSession
	s.mu.Unlock()
	s.replayLogID = longSession
	s.writeMu.Lock()
	s.skippedSeqs = []uint64{1, 2}
	s.sequence = 2
	s.evictedSeq = 2
	s.writeMu.Unlock()

	// Accepted request ID just large enough that a minimal page with skip marker 1
	// exceeds maxOutputFrameBytes, while the structured error still fits.
	id := strings.Repeat("q", maxOutputFrameBytes-360)
	if !replayRequestIDFits(id) {
		t.Fatal("expected request id to be accepted by decodeRequest")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	var errResp struct {
		Type  string `json:"type"`
		Error string `json:"error"`
		Data  struct {
			Sequence          uint64 `json:"sequence"`
			NextAfterSequence uint64 `json:"next_after_sequence"`
			HasMore           bool   `json:"has_more"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
		t.Fatalf("decode cannot-fit error: %v", err)
	}
	if errResp.Type != "error" || !strings.Contains(errResp.Error, "cannot fit") {
		t.Fatalf("expected cannot-fit error, got %+v", errResp)
	}
	if errResp.Data.Sequence != 1 || errResp.Data.NextAfterSequence != 1 || !errResp.Data.HasMore {
		t.Fatalf("expected sequence=1 next_after_sequence=1 has_more=true, got %+v", errResp.Data)
	}
}

func TestListConnectionsAndReplayShareCaseAliasLiveSessionIdentity(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	store, err := session.Open("CaseAliasLive", session.OpenOptions{Workspace: s.app.Root})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	leftInfo, err := os.Stat(filepath.Join(session.Dir(), "CaseAliasLive.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, aliasErr := os.Stat(filepath.Join(session.Dir(), "casealiaslive.jsonl"))
	if aliasErr != nil || !os.SameFile(leftInfo, aliasInfo) {
		t.Skip("filesystem keeps case-distinct names, so this is not an alias")
	}

	s.app.Store = store
	s.refreshState()
	s.replayLogID = "CaseAliasLive"
	s.boundReplayID = "CaseAliasLive"
	s.replayHealth = replayHealthFailed
	s.connectionID = "alias-live-conn"
	s.writeEvent(Event{Type: "turn_started", Text: "in-memory"})

	out.Reset()
	s.handleQuery(Request{ID: "lc", Type: "list_connections", Session: "casealiaslive"})
	var lcResp struct {
		Type string              `json:"type"`
		Data listConnectionsPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &lcResp); err != nil || lcResp.Type != "response" {
		t.Fatalf("list_connections via alias = %s err=%v", out.String(), err)
	}
	if len(lcResp.Data.Connections) != 1 || lcResp.Data.Connections[0].ConnectionID != "alias-live-conn" || !lcResp.Data.Connections[0].Current {
		t.Fatalf("unexpected connections via alias: %+v", lcResp.Data.Connections)
	}

	out.Reset()
	s.handleQuery(Request{ID: "rep", Type: "replay", ConnectionID: lcResp.Data.Connections[0].ConnectionID, ResumeSession: "casealiaslive", AfterSequence: 0})
	var repResp struct {
		Type  string     `json:"type"`
		Error string     `json:"error"`
		Data  replayPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &repResp); err != nil || repResp.Type != "response" {
		t.Fatalf("replay via alias = type=%q err=%q raw=%s decode=%v", repResp.Type, repResp.Error, out.String(), err)
	}
	if len(repResp.Data.Events) != 1 {
		t.Fatalf("expected 1 in-memory event via alias, got %d", len(repResp.Data.Events))
	}
}

func TestReplayRetriesSmallerContinuationWhenSequenceGrowsBeforeWrite(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	s.connectionID = "live"
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("r", maxReplayEventSize-256)})
	// Advance s.sequence to 8 so next response wire seq is 9 (1 digit) initially.
	for i := 0; i < 7; i++ {
		s.respond(Request{ID: fmt.Sprintf("pad%d", i)}, map[string]any{"ok": true}, nil)
	}
	if s.sequence != 8 {
		t.Fatalf("expected s.sequence=8, got %d", s.sequence)
	}

	// Size ID so terminal page (latest_sequence=9, has_more=false, next=9) fits
	// at wire sequence 9, while at wire sequence 10 (2 digits) only continuation
	// (has_more=true, next=1, 1 byte shorter) fits.
	termAt9 := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    9,
		OldestSequence:    1,
		NextAfterSequence: 9,
		HasMore:           false,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: 9, Data: termAt9})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("g", 1+pad)

	// Inject one intervening frame after sizing at seq 9 so writeReplayPage sees seq 10.
	injected := false
	origHook := beforeWriteReplayPageHook
	beforeWriteReplayPageHook = func() {
		if !injected {
			injected = true
			s.respond(Request{ID: "intervening"}, map[string]any{"ok": true}, nil)
		}
	}
	t.Cleanup(func() { beforeWriteReplayPageHook = origHook })

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	if len(lines) < 2 {
		t.Fatalf("expected intervening response + replay response, got %d lines: %s", len(lines), out.String())
	}
	var rep struct {
		ID   string     `json:"id"`
		Type string     `json:"type"`
		Data replayPage `json:"data"`
	}
	if err := json.Unmarshal(lines[len(lines)-1], &rep); err != nil || rep.Type != "response" || len(rep.Data.Events) != 1 || !rep.Data.HasMore || rep.Data.NextAfterSequence != 1 {
		t.Fatalf("expected continuation fallback delivering event 1 after sequence growth, got %s err=%v", lines[len(lines)-1], err)
	}
}

func TestReplaySendsExactFitBeforePendingGapWhenGapWouldOverflowFrame(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	w := newSlowCaptureWriter()
	s.output = newProtocolOutput(w, nil)
	s.done = make(chan struct{})
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("p", maxReplayEventSize-256)})
	for i := 0; i < 7; i++ {
		s.respond(Request{ID: fmt.Sprintf("pad%d", i)}, map[string]any{"ok": true}, nil)
	}
	if s.sequence != 8 {
		t.Fatalf("expected s.sequence=8, got %d", s.sequence)
	}

	// Pending gap: reply fits at wire seq 9 (1 digit, exact 8 MiB) while seq 10
	// (2 digits, if gap committed first) would exceed 8 MiB.
	s.writeMu.Lock()
	s.gap = &outputGap{dropped: 5, connection: "live"}
	s.writeMu.Unlock()

	contAt9 := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    8,
		OldestSequence:    1,
		NextAfterSequence: 1,
		HasMore:           true,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: 9, Data: contAt9})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("q", 1+pad)

	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	// Emit a lifecycle event so any pending gap flushes afterward.
	s.writeEvent(Event{Type: "turn_started", Text: "after"})
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}
	var sawReplay, sawGap bool
	for _, f := range w.frames() {
		if bytes.Contains(f, []byte(`"type":"output_gap"`)) {
			sawGap = true
		}
		if bytes.Contains(f, []byte(`"events":[{`)) {
			if len(f) != maxOutputFrameBytes {
				t.Fatalf("expected exact %d-byte replay reply, got %d", maxOutputFrameBytes, len(f))
			}
			if sawGap {
				t.Fatal("gap preceded reply even though committing gap first would overflow frame")
			}
			sawReplay = true
		}
	}
	if !sawReplay || !sawGap {
		t.Fatalf("missing replay (%t) or gap (%t)", sawReplay, sawGap)
	}
}

func TestListConnectionsAcceptsSingleConnectionAtWireSequence(t *testing.T) {
	s, out := usageRegressionServer(t, false)
	longSession := strings.Repeat("s", 128)
	s.mu.Lock()
	s.state.sessionID = longSession
	s.mu.Unlock()
	s.replayLogID = longSession
	s.connectionID = "live-conn"
	s.sequence = 1

	page := listConnectionsPage{
		Session:   longSession,
		ReplayLog: replayHealthFailed,
		Connections: []replayConnectionSummary{{
			ConnectionID:   "live-conn",
			Current:        true,
			OldestSequence: 0,
			LatestSequence: 1,
		}},
		HasMore: false,
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: 2, Data: page})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("probe exceeded frame cap: %d", len(probe))
	}
	// Note: a raw string < 4 MiB with '<' expands 6x in JSON to fill ~8 MiB,
	// matching an accepted request under the 4 MiB input cap.
	rawCount := (1 + pad) / 6
	id := strings.Repeat("<", rawCount) + strings.Repeat("a", (1+pad)-rawCount*6)
	if !requestIDFits(id) {
		t.Fatal("expected request ID to be accepted by decodeRequest")
	}
	if responseDataFits(Request{ID: id}, page) {
		t.Fatal("expected math.MaxUint64 probe to exceed frame cap")
	}

	out.Reset()
	s.handleQuery(Request{ID: id, Type: "list_connections"})
	var resp struct {
		Type  string              `json:"type"`
		Error string              `json:"error"`
		Data  listConnectionsPage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" || len(resp.Data.Connections) != 1 {
		t.Fatalf("expected sole connection to fit at wire sequence 2, got type=%q err=%q conns=%d decode=%v", resp.Type, resp.Error, len(resp.Data.Connections), err)
	}
}

func TestReplayDefersWithCaptureUnderGapAndBackpressure(t *testing.T) {
	s, _ := usageRegressionServer(t, false)
	s.connectionID = "live"
	var mu sync.Mutex
	var frames [][]byte
	hold := make(chan struct{})
	blocked := make(chan struct{})
	var blockOnce sync.Once
	pw := &pausedCaptureWriter{
		onWrite: func(p []byte) {
			blockOnce.Do(func() {
				close(blocked)
				<-hold
			})
			mu.Lock()
			frames = append(frames, append([]byte(nil), p...))
			mu.Unlock()
		},
	}
	s.writeEvent(Event{Type: "tool_end", Output: strings.Repeat("d", maxReplayEventSize-256)})
	for i := 0; i < 7; i++ {
		s.respond(Request{ID: fmt.Sprintf("pad%d", i)}, map[string]any{"ok": true}, nil)
	}
	if s.sequence != 8 {
		t.Fatalf("expected s.sequence=8, got %d", s.sequence)
	}
	s.output = newProtocolOutput(pw, nil)
	s.done = make(chan struct{})

	contAt9 := replayPage{
		ConnectionID:      "live",
		Session:           s.app.Store.ID,
		LatestSequence:    8,
		OldestSequence:    1,
		NextAfterSequence: 1,
		HasMore:           true,
		OutputOpen:        true,
		ReplayLog:         replayHealthFailed,
		Events:            []json.RawMessage{json.RawMessage(s.eventHistory[0].data)},
		PendingApprovals:  []string{},
	}
	probe, err := encodeLine(Response{ID: "x", Type: "response", Sequence: 9, Data: contAt9})
	if err != nil {
		t.Fatal(err)
	}
	pad := maxOutputFrameBytes - len(probe)
	if pad <= 0 {
		t.Fatalf("probe exceeded frame cap: %d", len(probe))
	}
	id := strings.Repeat("z", 1+pad)

	if !s.output.enqueueCritical(bytes.Repeat([]byte("a"), 1024)) {
		t.Fatal("failed to enqueue first frame")
	}
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not block")
	}
	if !s.output.enqueueCritical(bytes.Repeat([]byte("b"), maxCriticalBytes-2048)) {
		t.Fatal("failed to saturate critical reserve")
	}
	s.writeMu.Lock()
	s.gap = &outputGap{dropped: 3, connection: "live"}
	s.writeMu.Unlock()

	s.handleQuery(Request{ID: id, Type: "replay", AfterSequence: 0})
	close(hold)
	s.writeMu.Lock()
	if drainErr := s.drainHeldLocked(); drainErr != nil {
		s.writeMu.Unlock()
		t.Fatal(drainErr)
	}
	s.writeMu.Unlock()
	if err := s.output.finish(); err != nil {
		t.Fatal(err)
	}

	var deferredCount, cannotFitCount int
	mu.Lock()
	for _, f := range frames {
		if bytes.Contains(f, []byte("replay deferred")) {
			deferredCount++
		}
		if bytes.Contains(f, []byte("cannot fit")) {
			cannotFitCount++
		}
	}
	mu.Unlock()
	if deferredCount != 1 || cannotFitCount != 0 {
		t.Fatalf("expected 1 deferred and 0 cannot-fit under backpressure, got deferred=%d cannotFit=%d", deferredCount, cannotFitCount)
	}
}

func TestNonReplayRequestKeepsGenericIDLimit(t *testing.T) {
	id := strings.Repeat("<", 1398070)
	quitLine, err := json.Marshal(map[string]any{"id": id, "type": "quit"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeRequest(string(quitLine)); err != nil {
		t.Fatalf("expected non-replay request to keep generic ID limit, got %v", err)
	}
	replayLine, err := json.Marshal(map[string]any{"id": id, "type": "replay"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeRequest(string(replayLine)); err == nil {
		t.Fatal("expected replay request with oversized escaped ID to be rejected")
	}
}

type pausedCaptureWriter struct {
	onWrite func([]byte)
}

func (w *pausedCaptureWriter) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite(p)
	}
	return len(p), nil
}

func (w *blockingWriter) Close() error { w.unblock(); return nil }
