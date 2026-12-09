package turnbudget

import (
	"fmt"
	"math"
	"math/big"
	"time"
)

const (
	childMaxTokens   = 64_000
	childMaxTools    = 32
	childMaxDuration = 2 * time.Minute
)

// capacity holds nonnegative headroom. A nil dollar amount means no priced cap.
// Values are immutable, including their exact dollar amounts.
type capacity struct {
	tokens, tools int64
	cost          *big.Rat
}

func (c capacity) minus(used capacity) capacity {
	c.tokens = max(0, c.tokens-used.tokens)
	c.tools = max(0, c.tools-used.tools)
	if c.cost != nil && used.cost != nil {
		c.cost = new(big.Rat).Sub(c.cost, used.cost)
		if c.cost.Sign() < 0 {
			c.cost.SetInt64(0)
		}
	}
	return c
}

func (c capacity) halfRoundedUp() capacity {
	c.tokens = c.tokens/2 + c.tokens%2
	c.tools = c.tools/2 + c.tools%2
	if c.cost != nil {
		c.cost = new(big.Rat).Quo(c.cost, big.NewRat(2, 1))
	}
	return c
}

func (b *Tracker) remainingCapacity() capacity {
	s, l := b.state, b.state.Limits
	c := capacity{tokens: math.MaxInt64, tools: math.MaxInt64}
	if l.Tokens > 0 {
		c.tokens = max(0, l.Tokens-s.ReportedTokens)
	}
	if l.SessionTokens > 0 {
		c.tokens = min(c.tokens, max(0, l.SessionTokens-s.SessionReportedTokens))
	}
	if l.ToolCalls > 0 {
		c.tools = max(0, l.ToolCalls-s.ToolCalls)
	}
	if b.costLimit.Sign() > 0 {
		c.cost = new(big.Rat).Sub(&b.costLimit, &b.cost)
	}
	if b.sessionCostLimit.Sign() > 0 {
		left := new(big.Rat).Sub(&b.sessionCostLimit, &b.sessionCost)
		if c.cost == nil || left.Cmp(c.cost) < 0 {
			c.cost = left
		}
	}
	return c
}

// ChildStop identifies a local stop in the saved delegation result.
type ChildStop struct {
	Reason string
	Detail string
}

func (e *ChildStop) Error() string { return "delegated investigation: " + e.Detail }

type ChildAllowance struct {
	parent   *Tracker
	deadline time.Time
	left     capacity
	failure  *ChildStop
}

// ChildAllowance reserves a disjoint share until Release. The first live child
// protects half the remaining turn/session headroom for the parent. Two
// background slots split the child pool; a foreground-only run gets its
// original full child share. The agent serializes admission and settlement.
func (b *Tracker) ChildAllowance(now, parentDeadline time.Time, background bool) *ChildAllowance {
	duration := childMaxDuration
	if !parentDeadline.IsZero() {
		duration = min(duration, parentDeadline.Sub(now)/2)
	}
	if len(b.children) == 0 {
		b.children = make(map[*ChildAllowance]bool)
		b.parentReserve = b.remainingCapacity().halfRoundedUp()
	}
	a := &ChildAllowance{parent: b, deadline: now.Add(duration)}
	a.left = b.availableTo(a)
	if background {
		otherBackground := false
		for _, bg := range b.children {
			otherBackground = otherBackground || bg
		}
		if !otherBackground {
			a.left = a.left.halfRoundedUp()
		}
	}
	a.left.tokens = min(a.left.tokens, childMaxTokens)
	a.left.tools = min(a.left.tools, childMaxTools)
	b.children[a] = background
	return a
}

// availableTo excludes siblings' remaining grants. Only children must also
// leave the unspent parent reserve. A late charge can reduce the backing for
// a grant, so each dispatch checks this against its own local balance.
func (b *Tracker) availableTo(a *ChildAllowance) capacity {
	c := b.remainingCapacity()
	for child := range b.children {
		if child != a {
			c = c.minus(child.left)
		}
	}
	if a != nil {
		c = c.minus(b.parentReserve)
	}
	return c
}

func (a *ChildAllowance) Deadline() time.Time { return a.deadline }
func (a *ChildAllowance) Release()            { delete(a.parent.children, a) }

func (a *ChildAllowance) CheckUsage(now time.Time) error {
	if !now.Before(a.deadline) {
		return &ChildStop{"child_deadline", "wall-clock deadline reached"}
	}
	if a.failure != nil {
		return a.failure
	}
	return nil
}

// A zero count requests a provider attempt; positive counts admit an entire
// tool batch. A final answer may use the last token without a further dispatch.
func (a *ChildAllowance) CheckDispatch(now time.Time, n int64) error {
	if err := a.CheckUsage(now); err != nil {
		return err
	}
	room := a.parent.availableTo(a)
	if min(a.left.tokens, room.tokens) <= 0 {
		return &ChildStop{"child_token_limit", "no unreserved child tokens remain"}
	}
	if a.parent.state.HasUnenforcedCostCap() {
		return &ChildStop{"child_pricing_unavailable", "cannot reserve parent spending capacity without configured rates"}
	}
	if a.left.cost != nil && (a.left.cost.Sign() <= 0 || room.cost.Sign() <= 0) {
		return &ChildStop{"child_cost_limit", "no unreserved child spend remains"}
	}
	slots := min(a.left.tools, room.tools)
	if slots <= 0 || n > slots {
		return &ChildStop{"child_tool_limit", fmt.Sprintf("requested %d tool calls with %d child slots remaining", n, slots)}
	}
	return nil
}

// ParentWaits reports contention only. The usual global gate handles actual
// exhaustion, so it never waits for a child to supply already spent tokens.
func (b *Tracker) ParentWaits(n int64) bool {
	if len(b.children) == 0 {
		return false
	}
	room := b.availableTo(nil)
	if n > 0 {
		return room.tools < n && b.remainingCapacity().tools >= n
	}
	return room.tokens == 0 || (b.state.CostCapEnforced || b.state.SessionCostCapEnforced) && room.cost.Sign() <= 0
}

// RecordAdmittedUsage books the provider attempt exactly once. The local
// allowance consumes only the change accepted by the shared tracker. Sibling
// and parent charges therefore never become this child's usage or gap.
func (b *Tracker) RecordAdmittedUsage(a *ChildAllowance, u Usage) error {
	if len(b.children) == 0 {
		return b.RecordUsage(u)
	}
	before := b.state
	cost := new(big.Rat).Set(&b.cost)
	err := b.RecordUsage(u)
	charge := capacity{tokens: b.state.ReportedTokens - before.ReportedTokens, cost: cost.Sub(&b.cost, cost)}
	if a == nil {
		b.parentReserve = b.parentReserve.minus(charge)
		return err
	}
	switch {
	case b.state.UnmeteredAttempts > before.UnmeteredAttempts:
		a.failure = &ChildStop{"child_usage_unavailable", "provider usage is incomplete for a child attempt"}
	case charge.tokens > a.left.tokens:
		a.failure = &ChildStop{"child_token_limit", "provider usage exceeded the child's remaining token allowance"}
	case a.left.cost != nil && charge.cost.Cmp(a.left.cost) > 0:
		a.failure = &ChildStop{"child_cost_limit", "provider usage exceeded the child's remaining spending allowance"}
	}
	a.left = a.left.minus(charge)
	return err
}

// ReserveAdmittedTools follows CheckDispatch/ParentWaits under the same lock.
func (b *Tracker) ReserveAdmittedTools(a *ChildAllowance, n int64) error {
	if err := b.ReserveTools(n); err != nil {
		return err
	}
	charge := capacity{tools: n}
	if a != nil {
		a.left = a.left.minus(charge)
	} else if len(b.children) != 0 {
		b.parentReserve = b.parentReserve.minus(charge)
	}
	return nil
}
