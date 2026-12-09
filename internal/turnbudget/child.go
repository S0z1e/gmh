package turnbudget

import (
	"fmt"
	"math/big"
	"time"
)

const (
	childMaxTokens   = 64_000
	childMaxTools    = 32
	childMaxDuration = 2 * time.Minute
)

// ChildAllowance is a read-only view of the serial foreground turn. Its
// ceilings are fixed at delegation. Only the parent tracker books charges.
type ChildAllowance struct {
	parent      *Tracker
	deadline    time.Time
	startTokens int64
	startTools  int64
	startGaps   int
	tokens      int64
	tools       int64
	costCeiling *big.Rat // absolute turn cost, including any session constraint
}

// ChildStop identifies a local stop in the saved delegation result.
type ChildStop struct {
	Reason string
	detail string
}

func (e *ChildStop) Error() string { return "delegated investigation: " + e.detail }

// ChildAllowance snapshots half the remaining capacity under every active
// cap. parentDeadline is the effective deadline of the parent turn context.
func (b *Tracker) ChildAllowance(now, parentDeadline time.Time) *ChildAllowance {
	s, l := b.state, b.state.Limits
	duration := childMaxDuration
	if !parentDeadline.IsZero() {
		duration = min(duration, parentDeadline.Sub(now)/2)
	}
	a := &ChildAllowance{
		parent: b, deadline: now.Add(duration), startTokens: s.ReportedTokens,
		startTools: s.ToolCalls, startGaps: s.UnmeteredAttempts, tokens: childMaxTokens, tools: childMaxTools,
	}
	if l.Tokens > 0 {
		a.tokens = min(a.tokens, (l.Tokens-s.ReportedTokens)/2)
	}
	if l.SessionTokens > 0 {
		a.tokens = min(a.tokens, (l.SessionTokens-s.SessionReportedTokens)/2)
	}
	if l.ToolCalls > 0 {
		a.tools = min(a.tools, (l.ToolCalls-s.ToolCalls)/2)
	}
	// The displayed float subtotals can round to the cap while spend still
	// remains. Derive both shares from the same exact amounts as CheckRequest.
	for _, budget := range []struct{ limit, spent *big.Rat }{
		{&b.costLimit, &b.cost}, {&b.sessionCostLimit, &b.sessionCost},
	} {
		if budget.limit.Sign() == 0 {
			continue
		}
		share := new(big.Rat).Sub(budget.limit, budget.spent)
		share.Quo(share, big.NewRat(2, 1))
		ceiling := share.Add(share, &b.cost)
		if a.costCeiling == nil || ceiling.Cmp(a.costCeiling) < 0 {
			a.costCeiling = ceiling
		}
	}
	return a
}

func (a *ChildAllowance) Deadline() time.Time { return a.deadline }

// CheckUsage permits an exact-cap completed answer. As with the parent,
// provider usage can arrive after dispatch and overshoot the allowance.
func (a *ChildAllowance) CheckUsage(now time.Time) error {
	return a.checkUsage(now, false)
}

func (a *ChildAllowance) checkUsage(now time.Time, dispatch bool) error {
	if !now.Before(a.deadline) {
		return &ChildStop{"child_deadline", "wall-clock deadline reached"}
	}
	if a.parent.state.UnmeteredAttempts > a.startGaps {
		return &ChildStop{"child_usage_unavailable", "provider usage is incomplete for a child attempt"}
	}
	used := a.parent.state.ReportedTokens - a.startTokens
	if used > a.tokens || dispatch && used == a.tokens {
		return &ChildStop{"child_token_limit", fmt.Sprintf("used %d of %d allowed tokens", used, a.tokens)}
	}
	if a.costCeiling != nil {
		if a.parent.state.HasUnenforcedCostCap() {
			return &ChildStop{"child_pricing_unavailable", "cannot reserve parent spending capacity without configured rates"}
		}
		cmp := a.parent.cost.Cmp(a.costCeiling)
		if cmp > 0 || dispatch && cmp == 0 {
			return &ChildStop{"child_cost_limit", "reached the share of remaining spend allocated to the child"}
		}
	}
	return nil
}

// CheckDispatch gates another provider attempt (n == 0) or an entire tool
// batch. A refused batch consumes no slots in the shared tracker.
func (a *ChildAllowance) CheckDispatch(now time.Time, n int64) error {
	if err := a.checkUsage(now, true); err != nil {
		return err
	}
	used := a.parent.state.ToolCalls - a.startTools
	remaining := a.tools - used
	if remaining <= 0 {
		return &ChildStop{"child_tool_limit", fmt.Sprintf("no child tool slots remain (%d of %d used)", used, a.tools)}
	}
	if n > remaining {
		return &ChildStop{"child_tool_limit", fmt.Sprintf("requested %d tool calls with %d child slots remaining", n, remaining)}
	}
	return nil
}
