package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
)

// RatesReady reports whether the configured schedule covers this model's API.
func (c *Config) RatesReady() bool {
	return c.UsageRates.BudgetReady() && (c.Client == nil || c.Client.Mode() != "anthropic" || c.UsageRates.CacheWriteConfigured)
}

// Snapshot the issuing model's effective schedule before dispatch. Stream
// callbacks can change configuration while the request is in flight.
func (c *Config) ratesForAttempt() llm.Rates {
	if !c.RatesReady() {
		return llm.Rates{}
	}
	rates := c.UsageRates
	rates.Tiers = slices.Clone(rates.Tiers)
	return rates
}

// priceAttempt attaches the journal estimate and returns the same exact
// amount for budget enforcement. Missing price evidence leaves both unknown.
func priceAttempt(record *session.UsageAttempt, rates llm.Rates) *big.Rat {
	trace := record.Request
	u := trace.Usage
	if u == nil || !rates.Configured || !trace.PriceCountsComplete || u.TotalTokens != u.PromptTokens+u.CompletionTokens {
		return nil
	}
	amount, known := rates.BudgetCost(*u, trace.StartedAt)
	if !known {
		return nil
	}
	estimate, _ := amount.Float64()
	if math.IsInf(estimate, 0) || amount.Sign() < 0 {
		return nil
	}
	record.EstimateUSD, record.ExactEstimateUSD, record.RateSource = &estimate, amount.RatString(), rates.Source
	return amount
}

// Accounting runs even when request diagnostics are disabled. Persist exactly
// the observed attempt before another request or tool action can begin.
func (c *Config) recordAttempt(operation string, attempt int, trace llm.RequestTrace, rates llm.Rates) {
	if c.resources != nil {
		c.resources.recordMu.Lock()
		defer c.resources.recordMu.Unlock()
	}
	c.usageAttempts++
	if c.worker != nil {
		c.worker.meter(c, investigationRequest{Kind: "usage", Operation: operation, Attempt: attempt, Trace: &trace})
		return
	}
	record := session.UsageAttempt{ID: trace.ID, Operation: operation, Attempt: attempt, Request: trace}
	cost := priceAttempt(&record, rates)
	var err error
	if store := c.Session; store != nil {
		err = store.RecordUsage(record)
	}
	quarantined := false
	if errors.Is(err, session.ErrInvalidProviderUsage) {
		// The journal kept the attempt and dropped its counters. The tracker
		// must see that gap instead of the counters it dropped, and must not
		// also count the wire report: one attempt is one gap.
		trace.Usage = nil
		trace.TokensComplete = false
		trace.PriceCountsComplete = false
		cost = nil
		err = nil
		quarantined = true
		if !c.invalidUsageStopsTurn() {
			c.emit(Event{Kind: EventNotice, Text: "provider usage was invalid and was recorded as unknown"})
		}
	}
	if !trace.RejectedBeforeInference() {
		c.recordBudgetUsage(trace, cost)
	}
	if err != nil {
		c.noteStorageErr(fmt.Errorf("save provider usage: %w", err))
	} else if quarantined && c.persistErr == nil && c.meteringGapStopsTurn() {
		// Only a report the journal quarantined gets the sentinel. A missing
		// report is the tracker's gap and must not look like a storage error.
		// Strict mode stops on it; non-strict mode only once the bound is crossed.
		c.persistErr = errInvalidProviderUsage
	}
}

// meteringGapStopsTurn reports whether this incomplete report ends the turn.
// Strict mode stops on the report itself. Non-strict mode stops only when the
// tracker has already recorded the gap and refused another attempt.
func (c *Config) meteringGapStopsTurn() bool {
	if c.invalidUsageStopsTurn() {
		return true
	}
	r := c.resources
	return r != nil && r.meterFailure() != nil
}

// invalidUsageStopsTurn reports whether a malformed provider report ends
// the turn. Missing and malformed usage share one rule: strict mode stops
// immediately, and non-strict mode stops once consecutive incomplete
// attempts pass the bound. The tracker is what enforces that bound, so a
// single quarantined report does not end a non-strict turn by itself.
func (c *Config) invalidUsageStopsTurn() bool {
	if c.worker != nil {
		return c.worker.strict
	}
	if c.resources == nil || c.resources.tracker == nil {
		return true
	}
	return c.resources.budgetState().Limits.StrictMetering
}

// errInvalidTurnUsage is an overflow while folding a valid provider report
// into the turn's running total. It is quarantined usage, not a journal
// failure: the ledger already recorded the attempt's coverage gap.
var errInvalidTurnUsage = errors.New("invalid or overflowing turn usage")

// errInvalidProviderUsage is a provider report the journal quarantined, or
// whose counters cannot be added to the turn total. Wrapping the session
// sentinel lets errors.Is classify it without matching error text.
var errInvalidProviderUsage = fmt.Errorf("invalid or overflowing provider usage: %w", session.ErrInvalidProviderUsage)

// persistErrIsQuarantine reports a metering gap that must not hide a budget
// stop or block its task outcome. A joined storage error is not one: errors.Is
// would still see the sentinel inside it.
func persistErrIsQuarantine(err error) bool {
	if err == nil {
		return false
	}
	var joined *joinedPersistErr
	if errors.As(err, &joined) {
		return false
	}
	return errors.Is(err, session.ErrInvalidProviderUsage) || errors.Is(err, errInvalidTurnUsage)
}

// joinedPersistErr keeps a storage failure distinct from a usage quarantine
// that was already latched. errors.Join would still match the sentinel.
type joinedPersistErr struct{ error }

func (e *joinedPersistErr) Unwrap() error { return e.error }

// usageGateError is a persistence failure before any provider request.
// Summarize returns it so a compaction callback does not invent usage.
type usageGateError struct{ error }

func (e *usageGateError) Unwrap() error { return e.error }

func (c *Config) notePersistErr(err error) {
	if err == nil || c.persistErr != nil {
		return
	}
	c.persistErr = err
}

// noteStorageErr records a journal or transcript failure. A pure metering
// sentinel is replaced: the storage error is what the turn must report, and
// errors.Is on a joined error would still look like a quarantine.
func (c *Config) noteStorageErr(err error) {
	if err == nil {
		return
	}
	if c.persistErr == nil || persistErrIsQuarantine(c.persistErr) {
		c.persistErr = err
		return
	}
	c.persistErr = &joinedPersistErr{errors.Join(c.persistErr, err)}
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
		c.persistErr = errInvalidTurnUsage
	}
}

func (c *Config) requestContext(ctx context.Context, operation string, attempt int, spent *llm.Usage, rates llm.Rates) context.Context {
	requiredSlots := int64(1)
	if c.worker != nil {
		if operation == "approval_review" {
			requiredSlots = 0 // the tool batch already holds its slot
		}
		operation = "Subtask " + operation
	}
	requestCtx := llm.WithRequestObserver(ctx, func(trace llm.RequestTrace) {
		if trace.Usage != nil && trace.Usage.Valid() && spent.CanAdd(*trace.Usage) {
			spent.Add(*trace.Usage)
		}
		// Record first. A wire-invalid report is quarantined there, and a
		// journal failure must not be dropped because a sentinel was set first.
		c.recordAttempt(operation, attempt, trace, rates)
		if trace.Usage != nil && !trace.Usage.Valid() && persistErrIsQuarantine(c.persistErr) && c.invalidUsageStopsTurn() && !errors.Is(c.persistErr, session.ErrInvalidProviderUsage) {
			c.persistErr = errInvalidProviderUsage
		}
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
		if c.worker != nil {
			return c.worker.meter(c, investigationRequest{Kind: "begin", ID: trace.ID, Count: requiredSlots, Operation: operation})
		}
		return c.beginAttempt(trace.ID)
	})
	// A gate failure happens before HTTP. Record that explicitly so the marker
	// can later be reconciled as not-dispatched instead of unknown usage.
	// Suppression still drops the attempt before the completed-attempt observer.
	// A failure before the marker exists leaves no note: there is nothing to reconcile.
	requestCtx = llm.WithRequestAbort(requestCtx, func(id string) {
		if c.worker != nil {
			c.worker.meter(c, investigationRequest{Kind: "undispatched", ID: id})
			return
		}
		c.abortAttempt(id)
	})
	return requestCtx
}

func (c *Config) beginAttempt(id string) error {
	if store := c.Session; store != nil {
		if err := store.BeginUsageAttempt(id); err != nil {
			c.persistErr = &usageGateError{fmt.Errorf("save pending provider usage attempt: %w", err)}
			return c.persistErr
		}
	}
	return nil
}

func (c *Config) abortAttempt(id string) {
	store := c.Session
	if store == nil || id == "" {
		return
	}
	var marker *session.ErrPendingUsageMarker
	if c.persistErr != nil && !errors.As(c.persistErr, &marker) {
		return
	}
	if err := store.MarkUsageNotDispatched(id); err != nil {
		c.notePersistErr(fmt.Errorf("record not-dispatched provider usage: %w", err))
	}
}
