package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
)

// Accounting runs even when request diagnostics are disabled. Persist exactly
// the observed attempt before another request or tool action can begin.
func (c *Config) recordAttempt(operation string, attempt int, trace llm.RequestTrace) {
	c.usageAttempts++
	invalid := trace.Usage != nil && !trace.Usage.Valid()
	if !trace.RejectedBeforeInference() {
		failed := trace.Outcome != "complete" || trace.TransientFailure() || trace.StatusCode == http.StatusTooManyRequests || trace.StatusCode == http.StatusForbidden
		c.recordBudgetUsage(trace.Usage, trace.StartedAt, trace.TokensComplete, trace.PriceCountsComplete, failed)
	}
	if c.Session == nil {
		return
	}
	record := session.UsageAttempt{ID: trace.ID, Operation: operation, Attempt: attempt, Request: trace}
	if trace.Usage != nil && !invalid && trace.PriceCountsComplete && trace.Usage.TotalTokens == trace.Usage.PromptTokens+trace.Usage.CompletionTokens && c.UsageRates.Configured {
		if amount, known := c.UsageRates.BudgetCost(*trace.Usage, trace.StartedAt); known {
			estimate, _ := amount.Float64()
			if !math.IsNaN(estimate) && !math.IsInf(estimate, 0) && estimate >= 0 {
				record.EstimateUSD, record.RateSource = &estimate, c.UsageRates.Source
				record.ExactEstimateUSD = amount.RatString()
			}
		}
	}
	if err := c.Session.RecordUsage(record); err != nil && c.persistErr == nil {
		if errors.Is(err, session.ErrInvalidProviderUsage) && !c.invalidUsageStopsTurn() {
			fmt.Fprintf(os.Stderr, "warning: provider usage was invalid and was recorded as unknown; the turn continues because no active cap requires complete evidence\n")
		} else {
			c.persistErr = fmt.Errorf("save provider usage: %w", err)
		}
	}
}

// invalidUsageStopsTurn reports whether a malformed provider report ends
// the turn. Missing and malformed usage share one rule: strict mode stops
// immediately, and non-strict mode stops once consecutive incomplete
// attempts pass the bound. The tracker is what enforces that bound, so a
// single quarantined report does not end a non-strict turn by itself.
func (c *Config) invalidUsageStopsTurn() bool {
	if c.resources == nil || c.resources.tracker == nil {
		return true
	}
	return c.resources.tracker.State().Limits.StrictMetering
}

func isQuarantinedProviderUsage(err error) bool {
	return errors.Is(err, session.ErrInvalidProviderUsage)
}

func persistErrIsQuarantine(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return isQuarantinedProviderUsage(err) || strings.Contains(text, session.ErrInvalidProviderUsage.Error()) || strings.Contains(text, "invalid or overflowing provider usage") || strings.Contains(text, "invalid provider usage counters")
}

// usageGateError is a persistence failure before any provider request.
// Summarize returns it so a compaction callback does not invent usage.
type usageGateError struct{ error }

func (e *usageGateError) Unwrap() error { return e.error }

func (c *Config) notePersistErr(err error) {
	if err == nil {
		return
	}
	if c.persistErr == nil {
		c.persistErr = err
		return
	}
	c.persistErr = errors.Join(c.persistErr, err)
}

func usageGateFrom(err error) *usageGateError {
	var gate *usageGateError
	if errors.As(err, &gate) {
		return gate
	}
	return nil
}

// Preserve a valid measured subtotal if provider counters exceed the range of
// a turn aggregate. The ledger separately records the attempt's coverage gap.
func (c *Config) addObservedUsage(total *llm.Usage, usage llm.Usage) {
	if total.CanAdd(usage) {
		total.Add(usage)
		return
	}
	if c.persistErr == nil && c.invalidUsageStopsTurn() {
		c.persistErr = fmt.Errorf("invalid or overflowing turn usage")
	}
}

func (c *Config) requestContext(ctx context.Context, operation string, attempt int, spent *llm.Usage) context.Context {
	requestCtx := llm.WithRequestObserver(ctx, func(trace llm.RequestTrace) {
		if trace.Usage != nil && trace.Usage.Valid() && spent.CanAdd(*trace.Usage) {
			spent.Add(*trace.Usage)
		} else if trace.Usage != nil && !trace.Usage.Valid() && c.persistErr == nil && c.invalidUsageStopsTurn() {
			c.persistErr = fmt.Errorf("invalid or overflowing provider usage")
		}
		c.recordAttempt(operation, attempt, trace)
		if c.TraceRequests {
			c.emit(Event{Kind: EventLLMRequest, Request: &trace, Operation: operation, Attempt: attempt})
			if c.Session != nil {
				_ = c.Session.Audit(struct {
					Kind      string           `json:"kind"`
					Operation string           `json:"operation"`
					Attempt   int              `json:"attempt"`
					Request   llm.RequestTrace `json:"request"`
				}{"llm_request", operation, attempt, trace})
			}
		}
	})
	requestCtx = llm.WithRequestStart(requestCtx, func(trace llm.RequestTrace) error {
		if c.Session == nil {
			return nil
		}
		if err := c.Session.BeginUsageAttempt(trace.ID); err != nil {
			// Typed so Summarize can tell a pre-dispatch gate failure from a
			// callback that ran and simply reported no usage.
			c.persistErr = &usageGateError{fmt.Errorf("save pending provider usage attempt: %w", err)}
			return c.persistErr
		}
		return nil
	})
	// A gate failure happens before HTTP. Record that explicitly so the marker
	// can later be reconciled as not-dispatched instead of unknown usage.
	// Suppression still drops the attempt before the completed-attempt observer.
	// A failure before the marker exists leaves no note: there is nothing to reconcile.
	requestCtx = llm.WithRequestAbort(requestCtx, func(id string) {
		if c.Session == nil || id == "" {
			return
		}
		var marker *session.ErrPendingUsageMarker
		if c.persistErr != nil && !errors.As(c.persistErr, &marker) {
			return
		}
		if err := c.Session.MarkUsageNotDispatched(id); err != nil {
			c.notePersistErr(fmt.Errorf("record not-dispatched provider usage: %w", err))
		}
	})
	return requestCtx
}
