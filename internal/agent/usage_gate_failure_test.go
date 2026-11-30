package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
	"minimalharness/internal/turnbudget"
)

func TestPersistenceGateFailureReconcilesNotDispatched(t *testing.T) {
	points := []string{"sync", "close", "dirsync"}
	paths := []string{"turn", "compaction"}
	for _, point := range points {
		for _, path := range paths {
			t.Run(path+"/"+point, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				c := budgetConfig(t, nil)
				store, err := session.Open("gate-fail", session.OpenOptions{Workspace: c.Exec.Root})
				if err != nil {
					t.Fatal(err)
				}
				c.Session = store
				c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
					t.Fatal("provider request left the process")
					return nil, io.EOF
				})
				var undo func()
				undo = session.SetUsageBeginFaultForTest(func(got string) error {
					if got != point {
						return nil
					}
					undo()
					return fmt.Errorf("injected usage begin failure at %s", point)
				})
				t.Cleanup(undo)
				history := []llm.Message{{Role: "user", Content: "work"}}
				var runErr error
				switch path {
				case "turn":
					_, _, runErr = c.Run(t.Context(), history)
				case "compaction":
					c.ContextLimit = 100
					c.CompactHistory = func(context.Context, []llm.Message) (string, llm.Usage, error) {
						t.Fatal("compaction callback ran after the persistence gate failed")
						return "", llm.Usage{}, nil
					}
					_, _, runErr = c.compactMessages(t.Context(), []llm.Message{{Role: "user", Content: strings.Repeat("task ", 1000)}}, true)
				default:
					t.Fatalf("unknown path %s", path)
				}
				if runErr == nil || !strings.Contains(runErr.Error(), "injected usage begin failure") {
					t.Fatalf("gate failure was not reported: %v", runErr)
				}
				if c.usageAttempts != 0 {
					t.Fatalf("suppressed attempt was recorded as usage: %d", c.usageAttempts)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := session.Open("gate-fail", session.OpenOptions{Workspace: c.Exec.Root, Existing: true})
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				report, err := reopened.ReconcileUsage()
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, state := range report.States {
					found = found || state == "not_dispatched"
				}
				if !found || report.RecoveryGap {
					t.Fatalf("gate failure was not reconciled as not-dispatched: %+v", report)
				}
				totals, err := reopened.UsageTotals()
				if err != nil || totals.RecoveryGap || totals.Attempts != 0 || totals.UnreportedAttempts != 0 {
					t.Fatalf("reopen treated the marker as unknown usage: %+v %v", totals, err)
				}
			})
		}
	}
}

func TestPersistenceGateFailureBeforeMarkerLeavesNoEvidence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c := budgetConfig(t, nil)
	store, err := session.Open("gate-early", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Fatal("provider request left the process")
		return nil, io.EOF
	})
	var undo func()
	undo = session.SetUsageBeginFaultForTest(func(got string) error {
		if got != "create" {
			return nil
		}
		undo()
		return fmt.Errorf("injected usage begin failure at create")
	})
	t.Cleanup(undo)
	if _, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}}); err == nil || !strings.Contains(err.Error(), "injected usage begin failure") {
		t.Fatalf("early gate failure was not reported: %v", err)
	}
	report, err := store.ReconcileUsage()
	if err != nil || report.RecoveryGap || len(report.States) != 0 {
		t.Fatalf("failure before the marker left evidence: %+v %v", report, err)
	}
}

func TestNotDispatchedWriteErrorIsReported(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c := budgetConfig(t, nil)
	store, err := session.Open("note-fail", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c.Session = store
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Fatal("provider request left the process")
		return nil, io.EOF
	})
	c.Client.BaseURL = "://bad url"
	blocker := filepath.Join(session.Dir(), store.OutputID(), "usage-reconcile")
	if err := os.MkdirAll(filepath.Dir(blocker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Run(t.Context(), []llm.Message{{Role: "user", Content: "work"}}); err == nil || !strings.Contains(err.Error(), "record not-dispatched") {
		t.Fatalf("not-dispatched write error was discarded: %v", err)
	}
}

func TestInnerCompactionGateFailureLeavesNoUnknownUsage(t *testing.T) {
	for _, point := range []string{"create", "sync", "close", "dirsync"} {
		t.Run(point, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			c := budgetConfig(t, &turnbudget.Policy{MaxSessionTokens: capInt(100), StrictMetering: capBool(true)})
			store, err := session.Open("inner-gate", session.OpenOptions{Workspace: c.Exec.Root})
			if err != nil {
				t.Fatal(err)
			}
			c.Session = store
			c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
				t.Fatal("provider request left the process")
				return nil, io.EOF
			})
			c.CompactHistory = func(ctx context.Context, history []llm.Message) (string, llm.Usage, error) {
				var undo func()
				undo = session.SetUsageBeginFaultForTest(func(got string) error {
					if got != point {
						return nil
					}
					undo()
					return fmt.Errorf("injected usage begin failure at %s", point)
				})
				t.Cleanup(undo)
				return c.Summarize(ctx, history, nil)
			}
			_, _, runErr := c.Compact(t.Context(), []llm.Message{{Role: "user", Content: "work"}})
			if runErr == nil || !strings.Contains(runErr.Error(), "injected usage begin failure") {
				t.Fatalf("inner gate failure was not reported: %v", runErr)
			}
			var gate *usageGateError
			if !errors.As(runErr, &gate) {
				t.Fatalf("pre-dispatch gate error did not survive compaction: %v", runErr)
			}
			if strings.Contains(runErr.Error(), "unreported") || strings.Contains(runErr.Error(), "lower bound") {
				t.Fatalf("strict metering replaced the gate error: %v", runErr)
			}
			if c.usageAttempts != 0 {
				t.Fatalf("suppressed inner attempt was recorded: %d", c.usageAttempts)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := session.Open("inner-gate", session.OpenOptions{Workspace: c.Exec.Root, Existing: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			totals, err := reopened.UsageTotals()
			if err != nil || totals.RecoveryGap || totals.Attempts != 0 || totals.UnreportedAttempts != 0 || !totals.TokenCountsComplete() {
				t.Fatalf("inner gate failure left unknown usage: %+v %v", totals, err)
			}
			c.Session = reopened
			_, cancel, err := c.startBudget(t.Context())
			if err != nil {
				t.Fatalf("strict budget did not start after a pre-dispatch gate failure: %v", err)
			}
			cancel()
		})
	}
}

func TestAutomaticCompactionGateAfterDeadlineLeavesNoUnknownUsage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	c := budgetConfig(t, &turnbudget.Policy{MaxDurationSeconds: capInt(2), MaxSessionTokens: capInt(100), StrictMetering: capBool(true)})
	store, err := session.Open("deadline-gate", session.OpenOptions{Workspace: c.Exec.Root})
	if err != nil {
		t.Fatal(err)
	}
	c.Session = store
	c.ContextLimit = 10000
	c.LastPromptTokens = 8000
	c.Client = fakeBudgetClient(func(*http.Request) (*http.Response, error) {
		t.Fatal("provider request left the process")
		return nil, io.EOF
	})
	c.CompactHistory = func(ctx context.Context, history []llm.Message) (string, llm.Usage, error) {
		var undo func()
		undo = session.SetUsageBeginFaultForTest(func(got string) error {
			if got != "sync" {
				return nil
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
			undo()
			return fmt.Errorf("injected usage begin failure at sync")
		})
		t.Cleanup(undo)
		return c.Summarize(ctx, history, nil)
	}
	history := []llm.Message{{Role: "user", Content: "work"}}
	_, _, runErr := c.Run(t.Context(), history)
	if runErr == nil || !strings.Contains(runErr.Error(), "injected usage begin failure") {
		t.Fatalf("deadline replaced the gate error: %v", runErr)
	}
	var gate *usageGateError
	if !errors.As(runErr, &gate) {
		t.Fatalf("pre-dispatch gate error did not survive the deadline: %v", runErr)
	}
	if c.usageAttempts != 0 {
		t.Fatalf("deadline recorded a synthetic compaction attempt: %d", c.usageAttempts)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := session.Open("deadline-gate", session.OpenOptions{Workspace: c.Exec.Root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.RecoveryGap || totals.Attempts != 0 || totals.UnreportedAttempts != 0 || !totals.TokenCountsComplete() {
		t.Fatalf("deadline left unknown usage: %+v %v", totals, err)
	}
	c.Session = reopened
	_, cancel, err := c.startBudget(t.Context())
	if err != nil {
		t.Fatalf("strict budget did not start after a pre-dispatch gate failure: %v", err)
	}
	cancel()
}
