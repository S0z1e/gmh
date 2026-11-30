package app

import (
	"fmt"

	"minimalharness/internal/llm"
	"minimalharness/internal/turnbudget"
)

// RefreshUsage restores lifetime totals without changing the cost of past
// attempts when models/rates change. Run totals start at writer acquisition.
func (r *Runner) RefreshUsage() error {
	if r.App == nil || r.App.Store == nil {
		return nil
	}
	totals, err := r.App.Store.UsageTotals()
	if err != nil {
		r.MeteringAvailable = false
		r.runAccountingIncomplete = true
		return fmt.Errorf("load usage: %w", err)
	}
	if r.usageStore != r.App.Store || r.runAccountingIncomplete {
		r.usageStore = r.App.Store
		r.RunUsage, r.RunCost = llm.Usage{}, 0
		r.runBaseline = totals
		r.runAccountingIncomplete = false
	}
	r.MeteringAvailable = !r.runAccountingIncomplete
	r.SessionMetering = totals
	r.SessionUsage, r.SessionCost = totals.Usage, totals.EstimateUSD
	if r.runAccountingIncomplete {
		return fmt.Errorf("usage accounting is incomplete for the current run")
	}
	return nil
}

func (r *Runner) accountRun(usage llm.Usage, previousCost float64) float64 {
	if err := r.RefreshUsage(); err != nil {
		r.LastErr = err
		r.Print("[error] %v", err)
	}
	cost := r.SessionCost - previousCost
	if r.RunUsage.CanAdd(usage) {
		r.RunUsage.Add(usage)
	} else {
		r.runAccountingIncomplete = true
		r.MeteringAvailable = false
		r.LastErr = fmt.Errorf("current-run usage is invalid or exceeds the accounting range")
		r.Print("[error] %v", r.LastErr)
	}
	r.RunCost += cost
	return cost
}

func (r *Runner) usageCoverage() string {
	t := r.SessionMetering
	return fmt.Sprintf("attempts=%d unreported=%d partial=%d invalid=%d priced=%d legacy_history=%t recovery_gap=%t lower_bound=%t", t.Attempts, t.UnreportedAttempts, t.PartialAttempts, t.InvalidAttempts, t.PricedAttempts, t.LegacyHistory, t.RecoveryGap, t.LowerBound)
}

func (r *Runner) sessionCostLine() string {
	if note := r.unenforcedCostNote(); note != "" {
		return r.withCostCap(note)
	}
	if r.SessionMetering.PricedAttempts == 0 {
		return r.withCostCap("fee: " + r.App.Cfg.Client.ProviderName() + " price unverified")
	}
	if r.SessionMetering.UnpricedAttempts() != 0 || r.SessionMetering.LegacyHistory || r.SessionMetering.RecoveryGap || r.SessionMetering.LowerBound {
		return r.withCostCap(fmt.Sprintf("est. recorded subtotal: ~$%.4f (pricing incomplete; provider price unverified)", r.SessionCost))
	}
	return r.withCostCap(fmt.Sprintf("est. cost: ~$%.4f (rates: recorded attempt schedules; provider price unverified)", r.SessionCost))
}

// A nil cost means at least one attempt in this run could not be priced.
// An empty run and explicitly configured free rates both have a known zero.
func (r *Runner) CurrentRunCost() *float64 {
	if !r.MeteringAvailable || (r.SessionMetering.RecoveryGap && !r.runBaseline.RecoveryGap) || (r.SessionMetering.LowerBound && !r.runBaseline.LowerBound) {
		return nil
	}
	if r.SessionMetering.UnpricedAttempts() != r.runBaseline.UnpricedAttempts() {
		return nil
	}
	cost := r.RunCost
	return &cost
}
func (r *Runner) runCostLine() string {
	if note := r.unenforcedCostNote(); note != "" {
		return r.withCostCap(note)
	}
	if r.CurrentRunCost() == nil {
		return r.withCostCap("fee: provider price unverified (current-run pricing incomplete)")
	}
	return r.withCostCap(r.costLine(r.RunCost))
}

// costCapLabels is the distinct dollar-cap state. It stays after the
// one-time notice has been shown, including across resume.
func (r *Runner) costCapLabels() string {
	if r.App == nil || r.App.Cfg == nil {
		return ""
	}
	state := r.currentCostCap()
	if state == nil {
		return ""
	}
	turn, session := state.CostCap, state.SessionCostCap
	if turn == "" {
		turn = turnbudget.CostCapNone
	}
	if session == "" {
		session = turnbudget.CostCapNone
	}
	return fmt.Sprintf("cost cap: %s; session cost cap: %s", turn, session)
}

// currentCostCap is the label for the rates available now. A stored turn
// snapshot is relabeled so a later model switch cannot keep a stale state.
func (r *Runner) currentCostCap() *turnbudget.State {
	if r.App == nil || r.App.Cfg == nil {
		return nil
	}
	rates := r.App.RatesReady()
	if state := r.App.Cfg.LastTurnBudget; state != nil {
		current := state.WithCurrentRates(rates)
		return &current
	}
	limits, err := r.App.Cfg.TurnBudget.Resolve()
	if err != nil {
		return nil
	}
	current := turnbudget.Label(limits, rates)
	return &current
}

func (r *Runner) withCostCap(line string) string {
	label := r.costCapLabels()
	if label == "" {
		return line
	}
	if line == "" {
		return label
	}
	return line + " | " + label
}

// unenforcedCostNote says an active dollar cap was not priced. A recorded
// subtotal must not be presented as if that cap was enforced.
func (r *Runner) unenforcedCostNote() string {
	state := r.currentCostCap()
	if state == nil || !state.HasUnenforcedCostCap() {
		return ""
	}
	reason := state.CostCapUnenforcedReason
	if reason == "" {
		reason = "recorded cost is a lower bound"
	}
	return "cost cap not enforced: " + reason
}

func (r *Runner) SessionUsageComplete() bool {
	return r.MeteringAvailable && r.SessionMetering.TokenCountsComplete()
}
func (r *Runner) sessionUsageLine() string {
	if !r.MeteringAvailable {
		return "unavailable (accounting error)"
	}
	if !r.SessionMetering.TokenCountsComplete() {
		return fmt.Sprintf("%s (recorded subtotal; usage incomplete: %s)", r.SessionUsage, r.usageCoverage())
	}
	return r.SessionUsage.String()
}

// RunUsageComplete measures only attempts since this writer was acquired.
// Historical gaps stay visible on lifetime totals without tainting a new run.
func (r *Runner) RunUsageComplete() bool {
	t, b := r.SessionMetering, r.runBaseline
	return r.MeteringAvailable && t.UnreportedAttempts == b.UnreportedAttempts && t.PartialAttempts == b.PartialAttempts && t.InvalidAttempts == b.InvalidAttempts && (!t.RecoveryGap || b.RecoveryGap) && (!t.LegacyHistory || b.LegacyHistory) && (!t.LowerBound || b.LowerBound)
}
func (r *Runner) runUsageLine() string {
	if !r.MeteringAvailable {
		return "unavailable (accounting error)"
	}
	if !r.RunUsageComplete() {
		return fmt.Sprintf("%s (recorded subtotal; current-run usage incomplete)", r.RunUsage)
	}
	return r.RunUsage.String()
}
