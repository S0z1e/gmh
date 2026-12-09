package rpc

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"minimalharness/internal/session"
	"minimalharness/internal/turnbudget"
)

func TestRPCLifetimeCostAfterResume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repair bool
		accept bool
	}{
		{name: "healthy"},
		{name: "quarantined", repair: true},
		{name: "accepted lower bound", repair: true, accept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := usageRegressionServer(t, true)
			s.runTurn(Request{Message: "first priced turn"})
			id := s.app.Store.ID
			path := filepath.Join(filepath.Dir(s.app.Store.OutputDir()), "usage.jsonl")
			if err := s.app.Store.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.repair {
				quarantineUsageJournal(t, id, s.app.Root, path, tc.accept)
			}
			store, err := session.Open(id, session.OpenOptions{Workspace: s.app.Root})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			s.app.Store, s.app.Cfg.Session = store, store
			if tc.accept {
				limit, strict := 1.0, true
				s.app.Cfg.TurnBudget = &turnbudget.Policy{MaxSessionCostUSD: &limit, StrictMetering: &strict}
			}
			d := startDriver(t, s.app, s.runner)
			d.waitFor("ready", 5*time.Second)
			defer d.quit(t)

			checkLifetime := func(frame map[string]any, key string, subtotal float64) {
				t.Helper()
				cost, present := frame[key]
				if tc.repair && present || !tc.repair && cost != subtotal {
					t.Errorf("%s = %v (present %t), repaired = %t, recorded subtotal = %v", key, cost, present, tc.repair, subtotal)
				}
				metering, _ := frame["metering"].(map[string]any)
				if metering["estimate_usd"] != subtotal || metering["recovery_gap"] != false ||
					(metering["lower_bound"] == true) != tc.repair || (metering["lower_bound_accepted"] == true) != tc.accept {
					t.Errorf("unexpected metering for %s: %v", key, metering)
				}
			}
			before := d.query(t, "before", "usage", nil)
			checkLifetime(before, "cost_usd", 0.02)
			if before["current_run_cost_usd"] != 0.0 {
				t.Errorf("current-run cost on reopen = %v, want 0", before["current_run_cost_usd"])
			}

			d.send(map[string]any{"id": "next", "type": "prompt", "message": "second priced turn"})
			d.waitForResponse("next", 5*time.Second)
			settled := d.waitFor("agent_settled", 5*time.Second)
			checkLifetime(settled, "session_cost_usd", 0.04)
			if settled["cost_usd"] != 0.02 || settled["current_run_cost_usd"] != 0.02 {
				t.Errorf("settled turn cost = %v, current-run cost = %v, want 0.02 each", settled["cost_usd"], settled["current_run_cost_usd"])
			}
			after := d.query(t, "after", "usage", nil)
			checkLifetime(after, "cost_usd", 0.04)
			if after["current_run_cost_usd"] != 0.02 {
				t.Errorf("current-run cost after turn = %v, want 0.02", after["current_run_cost_usd"])
			}
		})
	}
}

func quarantineUsageJournal(t *testing.T, id, root, path string, accept bool) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := session.Open(id, session.OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.RepairUsage(session.UsageRepairQuarantine, path); err != nil {
		t.Fatal(err)
	}
	if accept {
		if _, _, err := store.AcceptUsageLowerBound(); err != nil {
			t.Fatal(err)
		}
	}
}
