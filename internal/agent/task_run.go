package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"nook/internal/approvalmode"
	"nook/internal/failureguard"
	"nook/internal/hooks"
	"nook/internal/llm"
	"nook/internal/session"
	"nook/internal/tools"
)

// taskRun holds the mutable per-turn state for one (*Config).runTask execution.
type taskRun struct {
	c              *Config
	ctx            context.Context
	reviewIntent   approvalIntent
	guidance       *guidanceTurn
	msgs           []llm.Message
	pending        []pendingJob
	total          llm.Usage
	lastText       string
	stopBlocks     int
	warnOnDoomLoop bool
}

type toolCallAction int

const (
	toolProceed toolCallAction = iota
	toolSkipNext
	toolBreakBatch
	toolAbortTurn
)

type toolExecOutcome struct {
	res               tools.ToolResult
	job               *tools.Job
	humanAnswer       *string
	subtaskPersistErr error
	background        *delegation
	err               error
}

func (t *taskRun) fail(reason TerminalReason, err error) (string, llm.Usage, error) {
	t.c.LastTerminalReason = reason
	t.c.emit(Event{Kind: EventError, Err: err, Text: t.lastText, Usage: t.total, TerminalReason: reason})
	return t.lastText, t.total, err
}

func (t *taskRun) failWithOutcome(reason TerminalReason, outcome TaskOutcome, err error) (string, llm.Usage, error) {
	t.c.LastTerminalReason = reason
	t.c.emit(Event{Kind: EventError, Err: err, Text: t.lastText, Usage: t.total, TerminalReason: reason, TaskOutcome: outcome})
	return t.lastText, t.total, err
}

func (t *taskRun) abortIfCancelled(skipped []llm.ToolCall, startedInv ...string) error {
	err := t.ctx.Err()
	if err == nil {
		return nil
	}
	if len(skipped) > 0 {
		t.c.rejectSkippedTools(skipped, err, startedInv...)
	}
	_, _, _ = t.fail(TerminalAbort, err)
	return err
}

func (t *taskRun) recordInvalidArgs(tc llm.ToolCall, keyArgs string, kind failureguard.Kind, err error) {
	t.msgs = t.c.invalidArgs(t.msgs, tc, err)
	t.c.progressFailure(CanonicalToolKey(tc.Function.Name, keyArgs), kind)
	recordLastError(&t.c.progress.lastErrors, err.Error())
}

func (t *taskRun) receiveSteering(finishing bool, remainingCalls []llm.ToolCall, startedInvocation ...string) bool {
	if t.c.ReceiveSteering == nil || t.ctx.Err() != nil {
		return false
	}
	received := false
	t.c.ReceiveSteering(finishing, func(text string) bool {
		if t.ctx.Err() != nil {
			return false
		}
		if len(remainingCalls) > 0 {
			results := t.c.rejectSkippedTools(remainingCalls, errors.New("the user updated the task before these calls ran"), startedInvocation...)
			t.msgs = append(t.msgs, results...)
			remainingCalls = nil
		}
		msg := llm.Message{Role: "user", Kind: "steering", Content: text}
		t.c.persist(msg)
		if t.c.persistErr != nil {
			return false
		}
		t.msgs = append(t.msgs, msg)
		t.reviewIntent.Updates = append(t.reviewIntent.Updates, text)
		received = true
		return true
	})
	return received
}

func (t *taskRun) finishBlocked() (string, llm.Usage, error) {
	blocked := fmt.Errorf("task blocked: %d tool attempts failed without proven state or result progress", t.c.maxFailedFixAttempts())
	if t.ctx.Err() == nil {
		graceText, graceUsage, graceErr := t.c.graceCall(t.ctx, t.msgs, blockedGracePrompt(blocked, t.c.progress.lastErrors), t.guidance)
		t.c.addObservedUsage(&t.total, graceUsage)
		if graceErr == nil {
			t.lastText = graceText
		} else if t.c.selectedModelRejection(graceErr) {
			return t.fail(TerminalError, graceErr)
		}
	}
	if err := t.ctx.Err(); err != nil {
		return t.fail(TerminalAbort, err)
	}
	return t.fail(TerminalBlocked, blocked)
}

// drainIfBlocked drains pending jobs when the consecutive failure limit has
// been reached so async completions can either clear the block or settle before
// reporting TerminalBlocked. Returns (true, err) when the turn must terminate.
func (t *taskRun) drainIfBlocked(recollect bool) (bool, error) {
	if t.c.progress.failures < t.c.maxFailedFixAttempts() {
		return false, nil
	}
	if len(t.pending) > 0 {
		var err error
		t.msgs, err = t.c.drainPending(t.ctx, t.msgs, t.pending)
		if recollect {
			t.msgs, t.pending = t.c.collectFinishedJobs(t.msgs, nil)
		} else {
			remaining := t.pending[:0]
			for _, p := range t.pending {
				if !p.job.Delivered() {
					remaining = append(remaining, p)
				}
			}
			t.pending = remaining
		}
		if t.c.persistErr != nil {
			return true, t.c.persistErr
		}
		if err == nil {
			err = t.ctx.Err()
		}
		if err != nil {
			_, _, _ = t.fail(TerminalAbort, err)
			return true, err
		}
	}
	if t.c.progress.failures >= t.c.maxFailedFixAttempts() && t.ctx.Err() == nil {
		_, _, err := t.finishBlocked()
		return true, err
	}
	return false, nil
}

func (t *taskRun) maybeCompact() error {
	if t.c.ContextLimit <= 0 || !t.c.needsCompact(t.msgs) {
		return nil
	}
	var prepare *checkpointPreparation
	if t.guidance != nil {
		prepare = &checkpointPreparation{guidance: t.guidance}
	}
	compacted, usage, err := t.c.compactInLoop(t.ctx, t.msgs, prepare)
	t.c.addObservedUsage(&t.total, usage)
	t.c.emit(Event{Kind: EventStepUsage, Usage: usage})
	if err != nil {
		reason := TerminalError
		if t.ctx.Err() != nil {
			reason = TerminalAbort
		} else {
			t.lastText = stoppedReport(t.lastText, err)
		}
		_, _, _ = t.fail(reason, err)
		return err
	}
	t.msgs = compacted
	if t.c.needsCompact(t.msgs) {
		err := fmt.Errorf("context still exceeds the budget after compaction; reduce the task, system prompt or tool definitions, or select a larger context window")
		_, _, _ = t.fail(TerminalError, err)
		return err
	}
	return nil
}

// settleNoToolCalls handles a model response without tool calls.
// Returns (finished, breakToStepCap, err).
func (t *taskRun) settleNoToolCalls(assistant llm.Message, canContinue, collectedAfterResponse bool) (bool, bool, error) {
	if t.c.background != nil && t.c.background.pending > 0 {
		if !canContinue {
			return false, true, nil
		}
		select {
		case done := <-t.c.background.done:
			t.msgs = t.c.deliverSubtask(t.msgs, done)
			return false, false, nil
		case <-t.ctx.Done():
			_, _, err := t.fail(TerminalAbort, t.ctx.Err())
			return true, false, err
		}
	}
	if collectedAfterResponse {
		if stopped, err := t.drainIfBlocked(true); stopped {
			return true, false, err
		}
		followup := llm.Message{Role: "user", Kind: "job", Content: "A background job completed while the preceding answer was generated. Reconsider that answer using the saved outcome above."}
		t.msgs = append(t.msgs, followup)
		t.c.persist(followup)
		return t.c.persistErr != nil, false, t.c.persistErr
	}
	if len(t.pending) > 0 {
		var err error
		t.msgs, err = t.c.drainPending(t.ctx, t.msgs, t.pending)
		t.pending = nil
		if t.c.persistErr != nil {
			return true, false, t.c.persistErr
		}
		if err != nil {
			_, _, _ = t.fail(TerminalAbort, err)
			return true, false, err
		}
		if t.c.progress.failures >= t.c.maxFailedFixAttempts() {
			_, _, err := t.finishBlocked()
			return true, false, err
		}
		return false, false, nil
	}

	if t.c.progress.failures >= t.c.maxFailedFixAttempts() && t.ctx.Err() == nil {
		_, _, err := t.finishBlocked()
		return true, false, err
	}
	if assistant.Refusal != "" || assistant.FinishReason == "refusal" || assistant.FinishReason == "content_filter" || strings.TrimSpace(t.lastText) == "" {
		message := "model returned an empty answer without tool calls"
		if assistant.Refusal != "" || assistant.FinishReason == "refusal" || assistant.FinishReason == "content_filter" {
			message = "model refused the request"
			if assistant.Refusal != "" {
				message += ": " + assistant.Refusal
			}
		}
		_, _, err := t.fail(TerminalError, fmt.Errorf("%s", message))
		return true, false, err
	}

	if vetoed, err := t.checkStopHooks(); err != nil {
		return true, false, err
	} else if vetoed {
		return false, false, nil
	}

	outcome, missing := t.c.verificationGate(t.ctx)
	if err := t.ctx.Err(); err != nil {
		_, _, _ = t.fail(TerminalAbort, err)
		return true, false, err
	}
	if missing != "" {
		if t.c.verifier.feedback >= maxVerificationFeedback {
			err := fmt.Errorf("required verification failed: %s", missing)
			t.c.persist(llm.Message{Role: "user", Kind: "task_outcome", Content: "[harness task outcome]\nVerification failed: " + missing})
			_, _, _ = t.failWithOutcome(TerminalVerificationFailed, OutcomeVerificationFailed, err)
			return true, false, err
		}
		t.c.verifier.feedback++
		msg := llm.Message{Role: "user", Kind: "verification", Content: "[harness required verification]\n" + missing}
		t.msgs = append(t.msgs, msg)
		t.c.persist(msg)
		t.c.emit(Event{Kind: EventStopBlocked, Text: missing})
		return false, false, nil
	}
	if canContinue && t.receiveSteering(true, nil) {
		return false, false, nil
	}
	if t.c.persistErr != nil {
		return true, false, t.c.persistErr
	}
	t.c.LastTerminalReason = TerminalEndTurn
	t.c.emit(Event{Kind: EventDone, Text: t.lastText, Usage: t.total, TerminalReason: TerminalEndTurn, TaskOutcome: outcome})
	return true, false, nil
}

func (t *taskRun) checkStopHooks() (bool, error) {
	if t.ctx.Err() != nil || t.c.Exec == nil || (t.c.Exec.Plugins == nil && t.c.Exec.Hooks == nil) {
		return false, nil
	}
	t.c.verificationTouch(t.ctx)
	sessionID := ""
	if t.c.Session != nil {
		sessionID = t.c.Session.ID
	}
	reason := ""
	if t.c.Exec.Plugins != nil {
		reason = t.c.Exec.Plugins.RunStopHooks(t.ctx, sessionID, t.lastText)
	}
	if reason == "" && t.c.Exec.Hooks != nil {
		if _, err := t.c.Exec.Hooks.Run(t.ctx, hooks.Payload{
			Event: hooks.EventStop, SessionID: sessionID, Output: t.lastText, Workspace: t.c.Exec.Root,
		}); err != nil {
			reason = err.Error()
		}
	}
	if reason == "" {
		return false, nil
	}
	if t.stopBlocks >= MaxStopBlocks {
		err := fmt.Errorf("stop hook veto cap reached (%d); task incomplete: %s", MaxStopBlocks, reason)
		t.c.persist(llm.Message{Role: "user", Kind: "task_outcome", Content: "[harness task outcome]\nTask incomplete: the stop hook veto limit was reached. Outstanding issue: " + reason})
		_, _, _ = t.fail(TerminalStopCap, err)
		return false, err
	}
	t.stopBlocks++
	t.c.emit(Event{Kind: EventStopBlocked, Text: reason})
	blockMsg := llm.Message{Role: "user", Kind: "hook", Content: "A stop hook blocked the turn from ending: " + reason + " Address it before finishing, then answer again."}
	t.msgs = append(t.msgs, blockMsg)
	if t.c.Session != nil {
		t.c.persist(blockMsg)
	}
	return true, nil
}

// waitPendingStop settles a batch without execution if a background job is still
// finalizing from a previous stop request. Returns (handled, finished, err).
func (t *taskRun) waitPendingStop(calls []llm.ToolCall) (bool, bool, error) {
	if t.c.Exec == nil {
		return false, false, nil
	}
	target := pendingStopTarget(t.c.Exec.Jobs())
	if target == nil {
		return false, false, nil
	}
	t.msgs = append(t.msgs, t.c.rejectSkippedTools(calls, fmt.Errorf("background job %s is still finalizing; reconsider these calls after its outcome is recorded", target.ID))...)
	if t.c.persistErr != nil {
		return true, true, t.c.persistErr
	}
	t.c.emit(Event{Kind: EventBackgroundWait, Text: target.ID})
	stopWait := min(t.c.drainTimeout(), 5*time.Second)
	timer := time.NewTimer(stopWait)
	var waitErr error
	select {
	case <-target.Done():
	case <-timer.C:
		waitErr = fmt.Errorf("background job %s is still finalizing after %s; resume after its outcome is available", target.ID, stopWait)
	case <-t.ctx.Done():
		waitErr = t.ctx.Err()
	}
	timer.Stop()
	t.msgs, t.pending = t.c.collectFinishedJobs(t.msgs, t.pending)
	if t.c.persistErr != nil {
		return true, true, t.c.persistErr
	}
	if t.ctx.Err() != nil {
		waitErr = t.ctx.Err()
	} else if target.Delivered() {
		waitErr = nil
	}
	if waitErr != nil {
		reason := TerminalError
		if t.ctx.Err() != nil {
			reason = TerminalAbort
		}
		t.lastText = "Task incomplete: " + waitErr.Error()
		t.c.persist(llm.Message{Role: "user", Kind: "task_outcome", Content: t.lastText})
		_, _, _ = t.fail(reason, waitErr)
		return true, true, waitErr
	}
	if stopped, err := t.drainIfBlocked(true); stopped {
		return true, true, err
	}
	return true, false, nil
}

func (t *taskRun) executeToolCall(assistant *llm.Message, assistantIdx, i int, offeredGuidance map[llm.GuidanceCursor]bool, canContinue bool) (toolCallAction, error) {
	if canContinue && t.receiveSteering(false, assistant.ToolCalls[i:]) {
		return toolBreakBatch, nil
	}
	tc := &assistant.ToolCalls[i]
	if t.c.persistErr != nil {
		return toolAbortTurn, t.c.persistErr
	}
	if err := t.abortIfCancelled(nil); err != nil {
		return toolAbortTurn, err
	}

	inv := llm.ToolInvocation{ID: rand.Text(), CallIndex: i, ToolCallID: tc.ID, ToolName: tc.Function.Name, OriginalArguments: tc.Function.Arguments}
	recordInvocation := func(args string) error {
		inv.Arguments = args
		if t.c.Session != nil {
			if err := t.c.Session.RecordInvocation(inv); err != nil {
				t.c.persistErr = fmt.Errorf("save tool invocation: %w", err)
				return t.c.persistErr
			}
		}
		t.msgs[assistantIdx].ToolInvocations = append(t.msgs[assistantIdx].ToolInvocations, inv)
		return nil
	}
	startTool := func(args string) {
		t.c.emit(Event{Kind: EventToolStart, ToolName: tc.Function.Name, ToolArgs: args, ToolCallID: tc.ID, InvocationID: inv.ID})
	}

	argsJSON := tc.Function.Arguments
	if !toolOffered(t.c.Tools, tc.Function.Name) {
		inv.ID = ""
		t.c.progressFailure(CanonicalToolKey(tc.Function.Name, argsJSON), failureguard.PolicyDenied)
		recordLastError(&t.c.progress.lastErrors, "tool not offered: "+tc.Function.Name)
		obs := fmt.Sprintf("Tool %s is not available in this turn. Do not retry this tool call; explain and propose an alternative.", tc.Function.Name)
		startTool(argsJSON)
		t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourcePolicy, "tool not offered in this turn", obs, fmt.Errorf("tool %s not offered in this turn", tc.Function.Name))
		return toolSkipNext, nil
	}
	if tc.Function.Name == tools.ToolCallTool {
		if err := t.c.validateArgs(tools.ToolCallTool, argsJSON); err != nil {
			t.recordInvalidArgs(*tc, argsJSON, failureguard.InvalidInput, err)
			return toolSkipNext, nil
		}
		targetName, targetArgs, err := unwrapToolCallProxy(argsJSON)
		if err != nil {
			t.recordInvalidArgs(*tc, argsJSON, failureguard.InvalidInput, err)
			return toolSkipNext, nil
		}
		if !toolOffered(t.c.DeferredTools, targetName) && !toolOffered(t.c.Tools, targetName) {
			inv.ID = ""
			t.c.progressFailure(CanonicalToolKey(targetName, targetArgs), failureguard.PolicyDenied)
			recordLastError(&t.c.progress.lastErrors, "tool not offered: "+targetName)
			obs := fmt.Sprintf("Deferred tool %s is not available in this turn. Use tool_search to find available tools.", targetName)
			startTool(argsJSON)
			t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourcePolicy, "deferred tool not offered in this turn", obs, fmt.Errorf("deferred tool %s not offered in this turn", targetName))
			return toolSkipNext, nil
		}
		unwrapped := *tc
		unwrapped.Function.Name = targetName
		unwrapped.Function.Arguments = targetArgs
		tc = &unwrapped
		argsJSON = targetArgs
		inv.ToolName = targetName
		inv.OriginalArguments = targetArgs
	}
	if !ToolAllowedInMode(t.c.ActiveToolMode(), tc.Function.Name) {
		inv.ID = ""
		t.c.progressFailure(CanonicalToolKey(tc.Function.Name, argsJSON), failureguard.PolicyDenied)
		recordLastError(&t.c.progress.lastErrors, "plan mode denied: "+tc.Function.Name)
		obs := fmt.Sprintf("Tool %s is not available in plan mode (read-only). Do not retry this tool call; stay read-only or ask the user to switch to default mode.", tc.Function.Name)
		startTool(argsJSON)
		t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourcePolicy, "tool not allowed in plan mode", obs, fmt.Errorf("tool %s not allowed in plan mode", tc.Function.Name))
		return toolSkipNext, nil
	}
	if tc.Function.Name == tools.DelegateTool && t.c.ActiveToolMode() == ToolModePlan && isWritableDelegateArgs(argsJSON) {
		inv.ID = ""
		t.c.progressFailure(CanonicalToolKey(tc.Function.Name, argsJSON), failureguard.PolicyDenied)
		recordLastError(&t.c.progress.lastErrors, "plan mode denied: writable delegate")
		obs := "Writable delegation is not available in plan mode (read-only). Do not retry with writable=true; use read-only delegation or ask the user to switch to default mode."
		startTool(argsJSON)
		t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourcePolicy, "writable delegation not allowed in plan mode", obs, errors.New("writable delegation is not available in read-only mode"))
		return toolSkipNext, nil
	}
	if err := t.c.validateArgs(tc.Function.Name, argsJSON); err != nil {
		t.recordInvalidArgs(*tc, argsJSON, failureguard.InvalidInput, err)
		return toolSkipNext, nil
	}

	t.c.verificationTouch(t.ctx)
	if t.c.Exec != nil && t.c.Exec.Plugins != nil {
		newArgs, deny := t.c.Exec.Plugins.RunToolCallHooks(t.ctx, tc.Function.Name, argsJSON)
		if deny != "" {
			inv.ID = ""
			t.c.progressFailure(CanonicalToolKey(tc.Function.Name, argsJSON), failureguard.PolicyDenied)
			recordLastError(&t.c.progress.lastErrors, "plugin denied tool call")
			obs := "Denied by plugin " + deny + ". Do not retry this tool call; explain and propose an alternative."
			startTool(argsJSON)
			t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourcePlugin, deny, obs, fmt.Errorf("denied by plugin %s", deny))
			return toolSkipNext, nil
		}
		if newArgs != argsJSON {
			inv.Rewrites = append(inv.Rewrites, llm.ArgumentRewrite{Source: "plugin_hook", Arguments: newArgs})
		}
		argsJSON = newArgs
		tc.Function.Arguments = argsJSON
		t.msgs[assistantIdx].ToolCalls[i].Function.Arguments = argsJSON
	}
	if err := t.c.validateArgs(tc.Function.Name, argsJSON); err != nil {
		t.recordInvalidArgs(*tc, argsJSON, failureguard.InvalidInput, err)
		return toolSkipNext, nil
	}
	if bound := t.c.verificationArguments(tc.Function.Name, argsJSON); bound != argsJSON {
		inv.Rewrites = append(inv.Rewrites, llm.ArgumentRewrite{Source: "verification_cwd", Arguments: bound})
		argsJSON = bound
		tc.Function.Arguments = bound
		t.msgs[assistantIdx].ToolCalls[i].Function.Arguments = bound
	}

	argsJSON, action, err := t.handleContinuation(tc, argsJSON, &inv, assistant.ToolCalls[i:], recordInvocation, startTool)
	if action != toolProceed {
		return action, err
	}
	if err := t.c.validateArgs(tc.Function.Name, argsJSON); err != nil {
		t.recordInvalidArgs(*tc, argsJSON, failureguard.InvalidInput, err)
		return toolSkipNext, nil
	}
	if tc.Function.Name == tools.DelegateTool && t.c.ActiveToolMode() == ToolModePlan && isWritableDelegateArgs(argsJSON) {
		inv.ID = ""
		t.c.progressFailure(CanonicalToolKey(tc.Function.Name, argsJSON), failureguard.PolicyDenied)
		recordLastError(&t.c.progress.lastErrors, "plan mode denied: writable delegate")
		obs := "Writable delegation is not available in plan mode (read-only). Do not retry with writable=true; use read-only delegation or ask the user to switch to default mode."
		startTool(argsJSON)
		t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourcePolicy, "writable delegation not allowed in plan mode", obs, errors.New("writable delegation is not available in read-only mode"))
		return toolSkipNext, nil
	}

	guardArgs := argsJSON
	mode := t.c.ApprovalMode()
	var bashDir *tools.BashDirectory
	if tc.Function.Name == "bash" && mode == approvalmode.ApproveForMe && !t.c.DenyInsteadOfPrompt {
		argsJSON, bashDir, err = t.c.bindBashReview(guardArgs)
		if err != nil {
			t.recordInvalidArgs(*tc, guardArgs, failureguard.Environment, err)
			return toolSkipNext, nil
		}
		if argsJSON != guardArgs {
			inv.Rewrites = append(inv.Rewrites, llm.ArgumentRewrite{Source: "approval_cwd", Arguments: argsJSON})
		}
	}
	tc.Function.Arguments = argsJSON
	t.msgs[assistantIdx].ToolCalls[i].Function.Arguments = argsJSON

	var mutation *tools.Mutation
	if tc.Function.Name == "write" || tc.Function.Name == "edit" {
		var target struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal([]byte(argsJSON), &target)
		mutation, err = t.c.Exec.PrepareMutation(target.Path)
		if err != nil {
			t.recordInvalidArgs(*tc, argsJSON, failureguard.Environment, err)
			return toolSkipNext, nil
		}
		inv.TargetPath = mutation.TargetPath
	}
	closeMutation := func() {
		if mutation != nil {
			_ = mutation.Close()
			mutation = nil
		}
	}
	defer closeMutation()

	if mutation != nil && t.guidance != nil {
		if update, gerr := t.guidance.forMutation(t.ctx, mutation); update != nil || gerr != nil {
			closeMutation()
			t.msgs = t.c.deferForGuidance(t.msgs, assistant.ToolCalls[i:], "", update, gerr)
			return toolBreakBatch, nil
		}
	}
	if err := recordInvocation(argsJSON); err != nil {
		return toolAbortTurn, err
	}
	startTool(argsJSON)

	callKey := CanonicalToolKey(tc.Function.Name, argsJSON)
	decision := t.c.progressAdmit(callKey)
	if err := t.abortIfCancelled(assistant.ToolCalls[i:], inv.ID); err != nil {
		return toolAbortTurn, err
	}
	if decision.Denied {
		obs := RepeatedFailureDeniedMessage(tc.Function.Name, decision.Failures)
		t.msgs = t.c.recordDeniedTool(t.msgs, *tc, inv.ID, tools.AuditSourceProgressGuard, "repeated tool failure denied", obs, ErrRepeatedToolFailureDenied)
		t.c.progress.failures++
		recordLastError(&t.c.progress.lastErrors, obs)
		return toolSkipNext, nil
	}

	if action, err := t.handleApproval(mode, tc, inv, mutation, callKey, assistant.ToolCalls[i:]); action != toolProceed {
		return action, err
	}
	if err := t.abortIfCancelled(assistant.ToolCalls[i:], inv.ID); err != nil {
		return toolAbortTurn, err
	}
	if mutation != nil && t.guidance != nil {
		if update, gerr := t.guidance.forMutation(t.ctx, mutation); update != nil || gerr != nil {
			closeMutation()
			t.msgs = t.c.deferForGuidance(t.msgs, assistant.ToolCalls[i:], inv.ID, update, gerr)
			return toolBreakBatch, nil
		}
	}

	toolCtx := tools.WithFailureKey(tools.WithInvocation(t.ctx, inv.ID, tc.ID), callKey)
	if tc.Function.Name == tools.GuidanceTool {
		toolCtx = tools.WithGuidanceOffers(toolCtx, func(cursor llm.GuidanceCursor) bool { return offeredGuidance[cursor] })
	}
	if mutation != nil {
		toolCtx = tools.WithMutation(toolCtx, mutation)
	}
	if bashDir != nil {
		toolCtx = tools.WithBashDirectory(toolCtx, bashDir)
	}
	attempt := t.c.verificationStart(toolCtx, tc.Function.Name, argsJSON)
	if attempt != nil {
		attempt.invocationID, attempt.toolCallID = inv.ID, tc.ID
	}
	if err := t.abortIfCancelled(assistant.ToolCalls[i:], inv.ID); err != nil {
		return toolAbortTurn, err
	}
	steered := canContinue && t.receiveSteering(false, assistant.ToolCalls[i:], inv.ID)
	if t.c.persistErr != nil {
		return toolAbortTurn, t.c.persistErr
	}
	if steered {
		return toolBreakBatch, nil
	}

	outcome, aborted, abortErr := t.dispatchTool(toolCtx, tc, argsJSON, inv, attempt)
	closeMutation()
	if aborted {
		return toolAbortTurn, abortErr
	}
	return t.recordToolOutcome(tc, argsJSON, guardArgs, callKey, inv, attempt, outcome, assistant.ToolCalls[i+1:])
}

func (t *taskRun) handleContinuation(tc *llm.ToolCall, argsJSON string, inv *llm.ToolInvocation, remaining []llm.ToolCall, recordInvocation func(string) error, startTool func(string)) (string, toolCallAction, error) {
	useArgs, allowed, contSource, contErr := t.c.checkRepeatedCall(t.ctx, tc.Function.Name, argsJSON)
	if errors.Is(contErr, ErrApprovalDetached) {
		t.c.rejectSkippedTools(remaining, contErr)
		_, _, _ = t.fail(TerminalAbort, contErr)
		return argsJSON, toolAbortTurn, contErr
	}
	if err := t.abortIfCancelled(remaining); err != nil {
		return argsJSON, toolAbortTurn, err
	}
	if errors.Is(contErr, ErrApprovalTimedOut) || (!allowed && contErr == nil) {
		timedOut := errors.Is(contErr, ErrApprovalTimedOut)
		if err := recordInvocation(argsJSON); err != nil {
			return argsJSON, toolAbortTurn, err
		}
		threshold := t.c.DoomLoop().Threshold()
		obs := RepeatedToolCallMessage(tc.Function.Name, threshold)
		toolErr := ErrRepeatedToolCallDenied
		auditEntry := tools.AuditEntry{
			ToolCallID: tc.ID, InvocationID: inv.ID, TS: time.Now(),
			Kind: tools.AuditKindContinuation, Tool: tc.Function.Name,
			Args:     truncate(tc.Function.Arguments, 500),
			Decision: tools.AuditDispositionDenied, Disposition: tools.AuditDispositionDenied,
			OutcomeSource: contSource, Approver: contSource,
			ExitCode: -1, Error: "repeated tool call denied",
		}
		if timedOut {
			obs = ContinuationTimedOutMessage(tc.Function.Name, threshold)
			toolErr = contErr
			auditEntry.Decision = tools.AuditDispositionTimedOut
			auditEntry.Disposition = tools.AuditDispositionTimedOut
			auditEntry.OutcomeSource = tools.AuditSourceTimeout
			auditEntry.Approver = tools.AuditSourceTimeout
			auditEntry.Reason = "continuation prompt timed out"
			auditEntry.Error = contErr.Error()
		}
		if t.c.Session != nil {
			_ = t.c.Session.Audit(auditEntry)
		}
		startTool(argsJSON)
		t.c.emit(Event{Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, InvocationID: inv.ID, ToolOutput: obs, ToolErr: toolErr})
		t.msgs = append(t.msgs, llm.Message{Role: "tool", Kind: notExecutedKind, Content: obs, ToolCallID: tc.ID, InvocationID: inv.ID, ToolError: true})
		if t.c.Session != nil {
			t.c.persist(t.msgs[len(t.msgs)-1])
		}
		if !timedOut && t.warnOnDoomLoop && t.ctx.Err() == nil {
			t.warnOnDoomLoop = false
			t.c.DoomLoop().clearStreak()
			return argsJSON, toolSkipNext, nil
		}
		reason := TerminalRepeatedToolCallDenied
		termErr := fmt.Errorf("%w: %s repeated %d times with identical input", ErrRepeatedToolCallDenied, tc.Function.Name, threshold)
		if timedOut {
			reason = TerminalContinuationTimedOut
			termErr = fmt.Errorf("%s repeated %d times with identical input: %w", tc.Function.Name, threshold, contErr)
		}
		if len(remaining) > 1 {
			t.c.rejectSkippedTools(remaining[1:], toolErr)
		}
		if len(t.pending) > 0 {
			_, _ = t.c.drainPending(t.ctx, t.msgs, t.pending)
		}
		_, _, _ = t.fail(reason, termErr)
		return argsJSON, toolAbortTurn, termErr
	}
	if contErr != nil {
		t.c.rejectSkippedTools(remaining, contErr)
		_, _, _ = t.fail(TerminalError, contErr)
		return argsJSON, toolAbortTurn, contErr
	}
	if useArgs != argsJSON {
		inv.Rewrites = append(inv.Rewrites, llm.ArgumentRewrite{Source: "continuation", Arguments: useArgs})
	}
	return useArgs, toolProceed, nil
}

func (t *taskRun) handleApproval(mode string, tc *llm.ToolCall, inv llm.ToolInvocation, mutation *tools.Mutation, callKey string, remaining []llm.ToolCall) (toolCallAction, error) {
	req := ApprovalRequest{
		ToolName: tc.Function.Name, Arguments: tc.Function.Arguments,
		ToolCallID: tc.ID, InvocationID: inv.ID, StepID: t.c.stepID,
		TargetPath: inv.TargetPath, Protected: mutation != nil && mutation.Protected,
	}
	if !t.c.ApprovalRequired(mode, req) {
		return toolProceed, nil
	}
	ok, approver, approvalNote, err := t.c.approve(t.ctx, mode, req, t.reviewIntent, &t.total)
	timedOut := errors.Is(err, ErrApprovalTimedOut)
	if t.c.Session != nil {
		entry := tools.AuditEntry{
			ToolCallID: tc.ID, InvocationID: inv.ID, TS: time.Now(),
			Kind: tools.AuditKindApproval, Tool: req.ToolName,
			Args: truncate(req.Arguments, 500), ExitCode: -1,
			Approver: approver, Reason: approvalNote,
		}
		switch {
		case timedOut:
			entry.Decision, entry.Disposition, entry.OutcomeSource, entry.Error = tools.AuditDispositionTimedOut, tools.AuditDispositionTimedOut, tools.AuditSourceTimeout, err.Error()
		case err != nil:
			entry.Disposition, entry.OutcomeSource, entry.Error = tools.AuditDispositionErrored, approvalErrorSource(approver, err), err.Error()
		case ok:
			entry.Decision, entry.Disposition, entry.OutcomeSource = tools.AuditDispositionApproved, tools.AuditDispositionApproved, approver
		default:
			entry.Decision, entry.Disposition, entry.OutcomeSource = tools.AuditDispositionDenied, tools.AuditDispositionDenied, approver
		}
		_ = t.c.Session.Audit(entry)
	}
	if t.c.worker != nil && !ok && err == nil && approver == tools.AuditSourcePolicy {
		err = fmt.Errorf("%w: %s", errSubtaskApprovalUnavailable, approvalNote)
	}
	if err != nil && !timedOut {
		t.c.rejectSkippedTools(remaining, err, inv.ID)
		reason := TerminalError
		if errors.Is(err, ErrApprovalDetached) || t.ctx.Err() != nil {
			reason = TerminalAbort
		}
		_, _, _ = t.fail(reason, err)
		return toolAbortTurn, err
	}
	if !ok {
		t.c.progressFailure(callKey, failureguard.PolicyDenied)
		obs := "User denied this tool call. Do not retry it; explain and propose an alternative."
		if approvalNote != "" {
			obs = approvalNote + " Do not retry this tool call; explain and propose an alternative."
		}
		recordLastError(&t.c.progress.lastErrors, obs)
		toolErr := fmt.Errorf("tool call denied by %s", approver)
		if timedOut {
			toolErr = err
		}
		t.c.emit(Event{Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, InvocationID: inv.ID, ToolOutput: obs, ToolErr: toolErr})
		t.msgs = append(t.msgs, llm.Message{Role: "tool", Kind: notExecutedKind, Content: obs, ToolCallID: tc.ID, InvocationID: inv.ID, ToolError: true})
		if t.c.Session != nil {
			t.c.persist(t.msgs[len(t.msgs)-1])
		}
		return toolSkipNext, nil
	}
	return toolProceed, nil
}

func (t *taskRun) dispatchTool(toolCtx context.Context, tc *llm.ToolCall, argsJSON string, inv llm.ToolInvocation, attempt *verificationAttempt) (toolExecOutcome, bool, error) {
	var o toolExecOutcome
	switch tc.Function.Name {
	case tools.ToolSearchTool:
		o.res, o.err = t.c.searchDeferredTools(argsJSON)
	case tools.DelegateTool:
		o.res, o.background, o.subtaskPersistErr, o.err = t.c.delegate(toolCtx, inv, t.reviewIntent, &t.total)
	case "ask_user":
		o.res.Text, o.humanAnswer, o.err = t.c.askUser(t.ctx, argsJSON)
		if errors.Is(o.err, ErrApprovalDetached) || t.ctx.Err() != nil {
			err := o.err
			if err == nil {
				err = t.ctx.Err()
			}
			_, _, _ = t.fail(TerminalAbort, err)
			return o, true, err
		}
		if o.humanAnswer != nil {
			t.reviewIntent.Answers = append(t.reviewIntent.Answers, json.RawMessage(*o.humanAnswer))
		}
	case "bash":
		if attempt != nil && attempt.foreground {
			o.res, o.err = t.c.Exec.Dispatch(toolCtx, "bash", argsJSON)
		} else {
			o.res, o.job, o.err = t.c.execBash(toolCtx, *tc)
		}
		if o.job != nil {
			t.pending = append(t.pending, pendingJob{callID: tc.ID, job: o.job})
		}
	default:
		o.res, o.err = t.c.Exec.Dispatch(toolCtx, tc.Function.Name, argsJSON)
	}
	return o, false, nil
}

func (t *taskRun) deliverStoppedJobs(deliveries []jobDelivery, beforeInvID string) {
	for _, d := range deliveries {
		delivery := pendingStopCompletion(t.msgs, d.job, d.result, d.output)
		if delivery.Observation.BeforeInvocationID == "" {
			delivery.Observation.BeforeInvocationID = beforeInvID
		}
		t.msgs = append(t.msgs, delivery)
		t.c.persist(delivery)
		if t.c.persistErr != nil {
			return
		}
		d.job.MarkDelivered()
		t.pending = slices.DeleteFunc(t.pending, func(p pendingJob) bool { return p.job == d.job })
		t.c.emit(backgroundDoneEvent(d.job, d.result, d.output, d.result.Err))
	}
}

func (t *taskRun) recordToolOutcome(tc *llm.ToolCall, argsJSON, guardArgs, callKey string, inv llm.ToolInvocation, attempt *verificationAttempt, o toolExecOutcome, tailCalls []llm.ToolCall) (toolCallAction, error) {
	res, err := o.res, o.err
	var bashArgs tools.BashArgs
	isStop := tc.Function.Name == "bash" && json.Unmarshal([]byte(argsJSON), &bashArgs) == nil && bashArgs.KillJobID != ""
	var stopped *tools.Job
	if target := res.StoppedJob; target != nil && !target.Delivered() {
		stopped = target
		if outcome, done := target.Result(); done {
			res.Text = fmt.Sprintf("Stopped background job %s (exit %d).", target.ID, outcome.ExitCode)
			res.ExitCode = &outcome.ExitCode
		} else if target.Status() == tools.JobRunning {
			if !slices.ContainsFunc(t.pending, func(p pendingJob) bool { return p.job == target }) {
				t.pending = append(t.pending, pendingJob{callID: target.ToolCallID, job: target})
			}
			err = fmt.Errorf("stop requested for %s; completion is not confirmed yet", target.ID)
			res.Status = tools.ResultDeferred
		}
	}
	notExecuted := res.Status == tools.ResultNotExecuted
	var obs string
	if err != nil {
		if res.Status != tools.ResultDeferred && !notExecuted {
			res.Status = tools.ResultError
		}
		obs = fmt.Sprintf("Error: %v\nOutput:\n%s", err, res.Text)
	} else {
		obs = res.Text
		if res.Status == "" {
			res.Status = tools.ResultSuccess
		}
	}
	childReceipt := tc.Function.Name == tools.DelegateTool && res.OutputFile != ""
	if !childReceipt && tc.Function.Name != tools.GuidanceTool && t.c.Exec != nil && t.c.Exec.Plugins != nil {
		obs = t.c.Exec.Plugins.RunToolResultHooks(t.ctx, tc.Function.Name, argsJSON, obs, err)
	}
	if isStop {
		obs = capText(obs, 1024)
	}

	if o.job == nil {
		guardKey := callKey
		if guardArgs != argsJSON {
			guardKey = CanonicalToolKey(tc.Function.Name, guardArgs)
		}
		t.c.DoomLoop().Observe(guardKey, obs)
		if t.ctx.Err() == nil {
			if err != nil && res.Status != tools.ResultDeferred {
				failures := t.c.progressFailure(callKey, failureKind(err, attempt != nil))
				if failures >= FailureWarnAfter {
					obs += "\n" + FailureNote(tc.Function.Name, failures)
				}
				recordLastError(&t.c.progress.lastErrors, obs)
			} else if err == nil {
				t.c.progressSuccess(callKey, tc.Function.Name)
			}
		}
	}

	observation := executionObservation(tc.Function.Name, argsJSON, callKey, res.Text, res.OutputFile, err, o.job)
	observation.Answer = o.humanAnswer
	endEvent := Event{
		Kind: EventToolEnd, ToolName: tc.Function.Name, ToolCallID: tc.ID, InvocationID: inv.ID,
		ToolOutput: obs, ToolErr: err, ToolDetail: res.Detail, ToolCount: res.Count,
		ToolTruncated: res.Truncated, ToolCountLowerBound: res.CountLowerBound,
		ToolStatus: res.Status, ToolExitCode: res.ExitCode, ToolOutputFile: res.OutputFile,
	}
	if !isStop && !childReceipt {
		t.c.emit(endEvent)
	}
	var deliveries []jobDelivery
	if stopped != nil {
		deliveries = t.c.stoppedJobDeliveries()
	}
	result := llm.Message{Role: "tool", Content: obs, ToolCallID: tc.ID, InvocationID: inv.ID, ToolError: err != nil, Observation: observation}
	if o.background != nil {
		result.Kind = session.SubtaskStartedKind
	} else if childReceipt {
		result.Kind = session.SubtaskResultKind
	}
	if notExecuted {
		result.Kind = notExecutedKind
		observation.Failure = nil
	}
	if isStop && res.Status == tools.ResultDeferred {
		result.Kind = stopPendingKind
		observation.Failure = nil
		observation.PendingStop = &llm.JobIdentity{ID: stopped.ID, Started: stopped.Started}
	}
	if res.Guidance != nil && err == nil {
		attachGuidanceDelivery(&result, *res.Guidance)
		if t.guidance != nil {
			t.guidance.unread = res.Guidance
		}
	}
	t.msgs = append(t.msgs, result)
	t.deliverStoppedJobs(deliveries, inv.ID)
	t.c.persist(result)
	if t.c.persistErr != nil {
		if o.background != nil {
			if o.background.wt != nil {
				o.background.wt.keep = false
				o.background.wt.cleanup()
			}
			t.c.noteStorageErr(o.background.store.Close())
		}
		return toolAbortTurn, t.c.persistErr
	}
	if o.background != nil {
		t.c.startBackground(o.background)
	}
	if isStop || childReceipt {
		t.c.emit(endEvent)
	}
	if o.subtaskPersistErr != nil {
		t.c.notePersistErr(o.subtaskPersistErr)
		return toolAbortTurn, o.subtaskPersistErr
	}
	if abort := t.ctx.Err(); childReceipt && abort != nil {
		t.c.rejectSkippedTools(tailCalls, abort)
		_, _, _ = t.fail(TerminalAbort, abort)
		return toolAbortTurn, abort
	}
	if isStop {
		t.deliverStoppedJobs(t.c.stoppedJobDeliveries(), inv.ID)
		if t.c.persistErr != nil {
			return toolAbortTurn, t.c.persistErr
		}
	}
	for _, evidence := range t.c.verificationFinish(t.ctx, attempt, res, err) {
		t.msgs = append(t.msgs, evidence)
		t.c.persist(evidence)
	}
	if err == nil && len(res.Images) > 0 {
		imgMsg := llm.Message{Role: "user", Kind: "image", Content: llm.ImageText(res.Images), Images: res.Images}
		t.msgs = append(t.msgs, imgMsg)
		if t.c.Session != nil {
			t.c.persist(imgMsg)
		}
	}
	if stopped != nil && !stopped.Delivered() {
		t.msgs = append(t.msgs, t.c.rejectSkippedTools(tailCalls, fmt.Errorf("background job %s is still finalizing; reconsider these calls after its outcome is recorded", stopped.ID))...)
		if t.c.persistErr != nil {
			return toolAbortTurn, t.c.persistErr
		}
		return toolBreakBatch, nil
	}
	return toolProceed, nil
}

func (t *taskRun) finishStepCap(steps int) (string, llm.Usage, error) {
	t.msgs = t.c.settleBackgroundSubtasks(t.msgs)
	if len(t.pending) > 0 {
		t.msgs, _ = t.c.drainPending(t.ctx, t.msgs, t.pending)
	}
	if t.c.persistErr != nil {
		return t.lastText, t.total, t.c.persistErr
	}
	if err := t.ctx.Err(); err != nil {
		return t.fail(TerminalAbort, err)
	}
	if t.ctx.Err() == nil {
		graceText, graceUsage, graceErr := t.c.graceCall(t.ctx, t.msgs, "You have reached the step limit. Give your best final answer now, summarising what was done and what remains unfinished. Do not call any more tools.", t.guidance)
		t.c.addObservedUsage(&t.total, graceUsage)
		if graceErr == nil {
			t.lastText = graceText
		} else if t.c.selectedModelRejection(graceErr) {
			return t.fail(TerminalError, graceErr)
		}
	}
	capped := fmt.Errorf("step cap reached (%d); the task was not finished", steps)
	return t.fail(TerminalMaxTurns, capped)
}
