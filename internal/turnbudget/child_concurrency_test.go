package turnbudget

import (
	"errors"
	"math/big"
	"testing"
	"time"
)

func TestChildSharesAndParentReserve(t *testing.T) {
	now := time.Now()
	tokens, slots, dollars := int64(8), int64(8), 1.0
	b, err := New(&Policy{MaxTokens: &tokens, MaxToolCalls: &slots, MaxSessionCostUSD: &dollars}, now, true)
	if err != nil {
		t.Fatal(err)
	}
	slow := b.ChildAllowance(now, time.Time{}, true)
	fast := b.ChildAllowance(now, time.Time{}, true)
	for _, a := range []*ChildAllowance{slow, fast} {
		if err := a.CheckDispatch(now, 2); err != nil {
			t.Fatal(err)
		}
		if err := a.CheckDispatch(now, 3); err == nil {
			t.Fatal("one child could use a sibling's tool slot")
		}
	}
	charge := func(a *ChildAllowance, used int64, numerator int64, denominator int64) {
		t.Helper()
		if err := b.RecordAdmittedUsage(a, Usage{Tokens: &used, ExactCostUSD: big.NewRat(numerator, denominator)}); err != nil {
			t.Fatal(err)
		}
	}
	charge(nil, 4, 1, 2)
	if !b.ParentWaits(0) || !b.ParentWaits(5) || b.ParentWaits(4) {
		t.Fatal("parent admission ignored outstanding commitments")
	}
	charge(fast, 1, 1, 4)
	var local *ChildStop
	if err := fast.CheckDispatch(now, 0); !errors.As(err, &local) || local.Reason != "child_cost_limit" {
		t.Fatalf("fast child's exact cost cap: %v", err)
	}
	if err := slow.CheckDispatch(now, 0); err != nil {
		t.Fatalf("sibling inherited the fast child's charge: %v", err)
	}
	fast.Release()
	if !b.ParentWaits(0) {
		t.Fatal("parent could spend the slow child's remaining dollar share")
	}
	slow.Release()
	if b.ParentWaits(0) || b.ParentWaits(5) {
		t.Fatal("releasing the last child did not return its unused reservation")
	}
	charge(nil, 3, 1, 4)
	if s := b.State(); s.ReportedTokens != 8 || s.SessionRecordedCostUSD != 1 {
		t.Fatalf("unexpected actual usage: %+v", s)
	}
}
