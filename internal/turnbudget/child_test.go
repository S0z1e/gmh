package turnbudget

import (
	"errors"
	"math/big"
	"testing"
	"time"
)

func requireChildStop(t *testing.T, err error, reason string) {
	t.Helper()
	var stop *ChildStop
	if !errors.As(err, &stop) || stop.Reason != reason {
		t.Fatalf("stop = %v, want %s", err, reason)
	}
}

func TestChildAllowanceWithDisabledParentCaps(t *testing.T) {
	b := tracker(t, &Policy{
		MaxDurationSeconds: number(0), MaxToolCalls: number(0),
		MaxTokens: number(0), MaxSessionTokens: number(0),
	})
	now := b.State().Started
	child := b.ChildAllowance(now, time.Time{}, false)
	if !child.Deadline().Equal(now.Add(2 * time.Minute)) {
		t.Fatalf("deadline = %v", child.Deadline())
	}
	requireChildStop(t, child.CheckDispatch(now, 33), "child_tool_limit")
	if err := child.CheckDispatch(now, 32); err != nil {
		t.Fatal(err)
	}
	if err := b.RecordAdmittedUsage(child, Usage{Tokens: number(64_000)}); err != nil {
		t.Fatal(err)
	}
	if err := child.CheckUsage(now); err != nil {
		t.Fatalf("exact-cap final answer: %v", err)
	}
	requireChildStop(t, child.CheckDispatch(now, 0), "child_token_limit")
	requireChildStop(t, child.CheckUsage(child.Deadline()), "child_deadline")
	if err := b.CheckRequest(child.Deadline()); err != nil {
		t.Fatalf("child stop reached the parent: %v", err)
	}
}

func TestChildAllowanceUsesExactSessionCost(t *testing.T) {
	b := tracker(t, &Policy{MaxSessionCostUSD: dollars(1)})
	const scale = 1_000_000_000_000_000_000
	if err := b.SeedSessionUsage(0, big.NewRat(scale-2, scale), true, true); err != nil {
		t.Fatal(err)
	}
	// The displayed subtotal rounds to $1. The exact remaining 2e-18
	// dollars still fund one charge each for the child and parent.
	now := b.State().Started
	child := b.ChildAllowance(now, time.Time{}, false)
	if err := child.CheckDispatch(now, 0); err != nil {
		t.Fatal(err)
	}
	charge := Usage{Tokens: number(1), ExactCostUSD: big.NewRat(1, scale)}
	if err := b.RecordAdmittedUsage(child, charge); err != nil {
		t.Fatal(err)
	}
	requireChildStop(t, child.CheckDispatch(now, 0), "child_cost_limit")
	if err := b.CheckRequest(now); err != nil {
		t.Fatal(err)
	}
	if err := b.RecordAdmittedUsage(nil, charge); err != nil {
		t.Fatal(err)
	}
	exhausted(t, b.CheckRequest(now), "session_cost_usd")
}
