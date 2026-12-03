package session

import (
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minimalharness/internal/llm"
)

func writeTestPrivateJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}

func usageAttempt(id string, tokens int) UsageAttempt {
	return UsageAttempt{ID: id, Request: llm.RequestTrace{ID: id, TokensComplete: true, Usage: &llm.Usage{PromptTokens: tokens, TotalTokens: tokens}}}
}

func TestCommittedMarkerClearedOnReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "COMMITTEDID"
	if err := s.BeginUsageAttempt(id); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt(id, 2)); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+id)
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	totals, err := s.UsageTotals()
	if err != nil || totals.RecoveryGap || !totals.TokenCountsComplete() || totals.Attempts != 1 {
		t.Fatalf("%+v %v", totals, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("committed marker survived reopen: %v", err)
	}
}

func TestUnmatchedMarkerReconcilesWithoutDeletingEvidence(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	unknown := "UNKNOWNMARKER"
	notSent := "NOTDISPATCHED"
	if err := s.BeginUsageAttempt(unknown); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginUsageAttempt(notSent); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched(notSent); err != nil {
		t.Fatal(err)
	}
	report, err := s.ReconcileUsage()
	if err != nil {
		t.Fatal(err)
	}
	if report.States[unknown] != usageStateUnknown || report.States[notSent] != usageStateNotDispatched {
		t.Fatalf("states=%v", report.States)
	}
	marker := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+unknown)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("unknown marker deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+notSent)); !os.IsNotExist(err) {
		t.Fatalf("not-dispatched marker still present: %v", err)
	}
	again, err := s.ReconcileUsage()
	if err != nil || again.States[unknown] != usageStateUnknown || again.RecoveryGap != report.RecoveryGap {
		t.Fatalf("reconcile was not idempotent: %+v %v", again, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("second reconcile deleted evidence: %v", err)
	}
	s.Close()
}

func TestTornTailBackupQuarantineClearsRecoveryGap(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("torn", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("ONEATTEMPT", 1)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s, err = Open("torn", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := s.UsageRecovery()
	if err != nil || !recovery.RecoveryGap || len(recovery.Artifacts) != 1 || recovery.Artifacts[0].Kind != "recovery_backup" {
		t.Fatalf("%+v %v", recovery, err)
	}
	report, err := s.RepairUsage(UsageRepairQuarantine, recovery.Artifacts[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if report.RecoveryGap || len(report.Artifacts) != 0 {
		t.Fatalf("quarantine left a gap: %+v", report)
	}
	totals, err := s.UsageTotals()
	if err != nil || totals.RecoveryGap || totals.Attempts != 1 {
		t.Fatalf("%+v %v", totals, err)
	}
	quarantined, err := os.ReadDir(filepath.Join(filepath.Dir(path), usageQuarantineDir))
	if err != nil || len(quarantined) != 1 {
		t.Fatalf("backup evidence not retained: %v %v", quarantined, err)
	}
	s.Close()
}

func TestMiddleRecordDeletionIsDetected(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("chain", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"FIRSTID", "MIDDLEID", "LASTID"} {
		if err := s.RecordUsage(usageAttempt(id, 1)); err != nil {
			t.Fatal(err)
		}
	}
	path := s.usagePathLocked()
	s.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("lines=%d", len(lines))
	}
	kept := strings.Join([]string{lines[0], lines[1], lines[3]}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(kept), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err = Open("chain", OpenOptions{Workspace: root}); err == nil {
		s.Close()
		t.Fatal("deleted middle record was accepted")
	}
}

func TestUsageJournalChainSurvivesReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("chain", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("SECONDID", 1)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records int
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["chain"]; ok {
			records++
		}
	}
	if records != 2 {
		t.Fatalf("chained records=%d", records)
	}
	s, err = Open("chain", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	totals, err := s.UsageTotals()
	if err != nil || totals.Attempts != 2 || totals.RecoveryGap {
		t.Fatalf("%+v %v", totals, err)
	}
}

func TestAppendFailureRecoversWriterWithoutDroppingEvidence(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("recover", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RecordUsage(usageAttempt("FIRSTID", 3)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	second := "SECONDID"
	s, err = Open("recover", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BeginUsageAttempt(second); err != nil {
		t.Fatal(err)
	}
	usageAppendFault = func() error { return os.ErrPermission }
	defer func() { usageAppendFault = nil }()
	defer s.Close()
	if err := s.RecordUsage(usageAttempt(second, 1)); err == nil {
		t.Fatal("append succeeded while the write fault was installed")
	}
	if _, err := s.UsageTotals(); err == nil {
		t.Fatal("the failed turn still published complete accounting")
	}
	usageAppendFault = nil
	if err := s.RecordUsage(usageAttempt(second, 1)); err != nil {
		t.Fatal(err)
	}
	totals, err := s.UsageTotals()
	if err != nil || totals.Attempts != 2 || totals.Usage.TotalTokens != 4 || totals.RecoveryGap {
		recovery, _ := s.UsageRecovery()
		t.Fatalf("%+v %v artifacts=%+v", totals, err, recovery.Artifacts)
	}
	marker := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+second)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("committed marker survived recovery: %v", err)
	}
}

func TestReconcileReportsCommittedState(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "COMMITTEDID"
	if err := s.RecordUsage(usageAttempt(id, 1)); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+id)
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	report, err := s.ReconcileUsage()
	if err != nil {
		t.Fatal(err)
	}
	if report.States[id] != usageStateCommitted {
		t.Fatalf("states=%v", report.States)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("committed marker still present: %v", err)
	}
}

func TestNotDispatchedMarkerClearsOnReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "NOTDISPATCHED"
	if err := s.BeginUsageAttempt(id); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched(id); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open("reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	totals, err := s.UsageTotals()
	if err != nil || totals.RecoveryGap || totals.Attempts != 0 {
		t.Fatalf("%+v %v", totals, err)
	}
	marker := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+id)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("not-dispatched marker survived reopen: %v", err)
	}
	if totals.LegacyHistory || !totals.TokenCountsComplete() {
		t.Fatalf("empty journal looked like legacy history: %+v", totals)
	}
	report, err := s.ReconcileUsage()
	if err != nil || report.States[id] != usageStateNotDispatched || report.RecoveryGap {
		t.Fatalf("%+v %v", report, err)
	}
}

func TestDamagedJournalNamesArtifactAndQuarantinesIdempotently(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("damaged", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 1)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := Open("damaged", OpenOptions{Workspace: root}); err == nil || !errors.Is(err, ErrUsageDamaged) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "usage-repair") {
		t.Fatalf("damage error did not name the journal and repair: %v", err)
	}
	s, err = Open("damaged", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	report, err := s.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if report.RecoveryGap || report.CarryForward == nil || report.CarryForward.Attempts != 1 || report.CarryForward.Usage.TotalTokens != 1 || !report.CarryForward.LowerBound {
		t.Fatalf("unexpected quarantine report: %+v", report)
	}
	totals, err := s.UsageTotals()
	if err != nil || totals.Attempts != 1 || totals.Usage.TotalTokens != 1 || !totals.LowerBound || totals.TokenCountsComplete() || totals.QuarantinedFile == "" {
		t.Fatalf("totals after quarantine=%+v err=%v", totals, err)
	}
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); !errors.Is(err, ErrUsageHealthy) {
		t.Fatalf("healthy replacement journal was quarantined without override: %v", err)
	}
}

func TestTornTailBackupQuarantineIsIdempotent(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("torn-idem", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("ONEATTEMPT", 1)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s, err = Open("torn-idem", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	recovery, err := s.UsageRecovery()
	if err != nil || len(recovery.Artifacts) != 1 {
		t.Fatalf("%+v %v", recovery, err)
	}
	report, err := s.RepairUsage(UsageRepairQuarantine, recovery.Artifacts[0].Path)
	if err != nil || report.RecoveryGap {
		t.Fatalf("first backup quarantine=%+v err=%v", report, err)
	}
	again, err := s.RepairUsage(UsageRepairQuarantine, recovery.Artifacts[0].Path)
	if err != nil || again.RecoveryGap {
		t.Fatalf("second backup quarantine was not idempotent: %+v %v", again, err)
	}
}

func TestDamagedJournalQuarantineCarriesForwardValidPrefixAndSurvivesReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("carry", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: "user", Content: "prior turn"}); err != nil {
		t.Fatal(err)
	}
	cost1 := 0.25
	a1 := usageAttempt("FIRSTID", 40)
	a1.EstimateUSD = &cost1
	a1.ExactEstimateUSD = "1/4"
	cost2 := 0.15
	a2 := usageAttempt("SECONDID", 60)
	a2.EstimateUSD = &cost2
	a2.ExactEstimateUSD = "3/20"
	for _, a := range []UsageAttempt{a1, a2} {
		if err := s.RecordUsage(a); err != nil {
			t.Fatal(err)
		}
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("carry", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	report, err := s.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if report.CarryForward == nil || report.CarryForward.Attempts != 2 || report.CarryForward.Usage.TotalTokens != 100 || !report.CarryForward.LowerBound {
		t.Fatalf("unexpected carry-forward: %+v", report.CarryForward)
	}
	if _, err := os.Stat(report.CarryForward.QuarantinedFile); err != nil {
		t.Fatalf("quarantined file missing: %v", err)
	}
	totals, err := s.UsageTotals()
	if err != nil || totals.Attempts != 2 || totals.Usage.TotalTokens != 100 || totals.EstimateUSD != 0.4 || totals.ExactCost().RatString() != "2/5" || !totals.LowerBound || totals.LegacyHistory || totals.TokenCountsComplete() {
		t.Fatalf("totals=%+v exact=%s err=%v", totals, totals.ExactCost().RatString(), err)
	}

	cost3 := 0.10
	a3 := usageAttempt("THIRDID", 25)
	a3.EstimateUSD = &cost3
	a3.ExactEstimateUSD = "1/10"
	if err := s.RecordUsage(a3); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open("carry", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	totals, err = s.UsageTotals()
	if err != nil || totals.Attempts != 3 || totals.Usage.TotalTokens != 125 || totals.ExactCost().RatString() != "1/2" || !totals.LowerBound {
		t.Fatalf("reopened totals=%+v exact=%s err=%v", totals, totals.ExactCost().RatString(), err)
	}
	recovery, err := s.UsageRecovery()
	if err != nil || recovery.ChainSequences != 1 {
		t.Fatalf("expected new journal chain to restart cleanly at 1: %+v %v", recovery, err)
	}
}

func TestHealthyJournalQuarantineRefusedWithoutOverrideAndAuditedWithOverride(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("healthy-q", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	cost := 0.5
	a := usageAttempt("FIRSTID", 50)
	a.EstimateUSD = &cost
	a.ExactEstimateUSD = "1/2"
	if err := s.RecordUsage(a); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); !errors.Is(err, ErrUsageHealthy) {
		t.Fatalf("healthy journal quarantine was not refused: %v", err)
	}
	report, err := s.RepairUsageWithOptions(UsageRepairQuarantine, path, UsageRepairOptions{ForceHealthy: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.HealthyOverride || report.CarryForward == nil || report.CarryForward.LowerBound || report.CarryForward.Attempts != 1 || report.CarryForward.Usage.TotalTokens != 50 {
		t.Fatalf("unexpected override report: %+v", report)
	}
	totals, err := s.UsageTotals()
	if err != nil || totals.Attempts != 1 || totals.Usage.TotalTokens != 50 || totals.ExactCost().RatString() != "1/2" || !totals.TokenCountsComplete() {
		t.Fatalf("totals=%+v err=%v", totals, err)
	}
	auditData, err := os.ReadFile(s.AuditPath())
	if err != nil || !strings.Contains(string(auditData), `"healthy_override":true`) {
		t.Fatalf("healthy override was not audited: %s %v", string(auditData), err)
	}
	s.Close()
}

func TestAcceptUsageLowerBoundIsAuditedAndBlocksNewGaps(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("ack", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 30)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("ack", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); err != nil {
		t.Fatal(err)
	}
	totals, changed, err := s.AcceptUsageLowerBound()
	if err != nil || !changed || !totals.LowerBoundTokensAccepted() || !totals.LowerBoundCostAccepted() || totals.TokenCountsComplete() {
		t.Fatalf("accept=%+v changed=%t err=%v", totals, changed, err)
	}
	if err := s.RecordUsage(usageAttempt("SECONDID", 10)); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open("ack", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	totals, err = s.UsageTotals()
	if err != nil || !totals.LowerBoundTokensAccepted() || totals.Usage.TotalTokens != 40 {
		t.Fatalf("reopened=%+v err=%v", totals, err)
	}
	if err := s.RecordUsage(UsageAttempt{ID: "UNREPORTED", Request: llm.RequestTrace{ID: "UNREPORTED"}}); err != nil {
		t.Fatal(err)
	}
	totals, err = s.UsageTotals()
	if err != nil || totals.LowerBoundTokensAccepted() {
		t.Fatalf("new unreported attempt did not invalidate lower-bound acceptance: %+v %v", totals, err)
	}
	auditData, err := os.ReadFile(s.AuditPath())
	if err != nil || !strings.Contains(string(auditData), `"accept_lower_bound"`) {
		t.Fatalf("lower-bound acknowledgment was not audited: %s %v", string(auditData), err)
	}
}

func TestInterruptedQuarantineRecoversStagedHeaderOnReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("interrupted", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 45)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("interrupted", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{})
	if err != nil || !staged {
		s.mu.Unlock()
		t.Fatalf("stage=%t err=%v", staged, err)
	}
	if err := os.MkdirAll(filepath.Dir(plan.Dest), 0700); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	// Simulate crash right after moving usage.jsonl to quarantine and before
	// moving stagedHeader into place.
	if err := os.Rename(plan.Source, plan.Dest); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.Close()

	reopened, err := Open("interrupted", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatalf("reopen failed after interrupted quarantine: %v", err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.Attempts != 1 || totals.Usage.TotalTokens != 45 || !totals.LowerBound || totals.QuarantinedFile != plan.Dest {
		t.Fatalf("interrupted quarantine lost baseline: %+v %v", totals, err)
	}
	if _, err := os.Stat(reopened.quarantinePlanPathLocked()); !os.IsNotExist(err) {
		t.Fatalf("pending plan was not cleaned up: %v", err)
	}
}

func TestHealthyOverrideAuditFailureRetainsRecoverableEvidence(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("audit-fail", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 25)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	auditPath := s.AuditPath()
	s.Close()
	_ = os.Remove(auditPath)
	if err := os.MkdirAll(auditPath, 0700); err != nil {
		t.Fatal(err)
	}

	s, err = Open("audit-fail", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairUsageWithOptions(UsageRepairQuarantine, path, UsageRepairOptions{ForceHealthy: true}); err == nil {
		t.Fatal("expected audit write failure to fail override quarantine")
	}
	planPath := s.quarantinePlanPathLocked()
	if _, err := os.Stat(planPath); err != nil {
		t.Fatalf("pending quarantine plan missing after audit failure: %v", err)
	}
	s.Close()

	if err := os.RemoveAll(auditPath); err != nil {
		t.Fatal(err)
	}
	s, err = Open("audit-fail", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	report, err := s.RepairUsageWithOptions(UsageRepairQuarantine, path, UsageRepairOptions{ForceHealthy: true})
	if err != nil {
		t.Fatalf("retry after restoring audit path failed: %v", err)
	}
	if !report.HealthyOverride || report.CarryForward == nil || report.CarryForward.Usage.TotalTokens != 25 {
		t.Fatalf("unexpected retry report: %+v", report)
	}
	quarantinedEntries, err := os.ReadDir(s.quarantinePathLocked())
	if err != nil || len(quarantinedEntries) != 1 {
		t.Fatalf("retry created duplicate quarantine artifacts: entries=%d err=%v", len(quarantinedEntries), err)
	}
	wantQuarantined := filepath.Join(s.quarantinePathLocked(), quarantinedEntries[0].Name())
	if report.CarryForward.QuarantinedFile != wantQuarantined {
		t.Fatalf("carry-forward pointed at %s, want %s", report.CarryForward.QuarantinedFile, wantQuarantined)
	}
	auditData, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(auditData), `"healthy_override":true`) {
		t.Fatalf("healthy override audit missing after recovery: %s %v", string(auditData), err)
	}
}

func TestInterruptedQuarantineRebuildsMissingStagedHeaderFromPlan(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("missing-staged", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 25)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("missing-staged", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{})
	if err != nil || !staged {
		s.mu.Unlock()
		t.Fatalf("stage=%t err=%v", staged, err)
	}
	if err := os.MkdirAll(filepath.Dir(plan.Dest), 0700); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	if err := os.Rename(plan.Source, plan.Dest); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	// Remove staged header so neither live journal nor staged header exists.
	if err := os.Remove(plan.StagedHeader); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.Close()

	reopened, err := Open("missing-staged", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatalf("reopen failed with missing staged header: %v", err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.Attempts != 1 || totals.Usage.TotalTokens != 25 || !totals.LowerBound || totals.QuarantinedFile != plan.Dest {
		t.Fatalf("rebuilt header lost baseline: %+v %v", totals, err)
	}
}

func TestPendingQuarantinePlanRejectsOutsidePaths(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open("bad-plan", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	planPath := s.quarantinePlanPathLocked()
	usageDir := filepath.Dir(s.usagePathLocked())
	s.Close()
	if err := os.MkdirAll(usageDir, 0700); err != nil {
		t.Fatal(err)
	}
	badPlan := pendingUsageQuarantine{
		Version:      1,
		Artifact:     outsideFile,
		Source:       outsideFile,
		Dest:         filepath.Join(usageDir, usageQuarantineDir, "stolen-victim.txt"),
		StagedHeader: outsideFile,
	}
	if err := writeTestPrivateJSON(planPath, badPlan); err != nil {
		t.Fatal(err)
	}
	if _, err := Open("bad-plan", OpenOptions{Workspace: root}); err == nil {
		t.Fatal("malformed quarantine plan with outside path was accepted")
	}
	data, err := os.ReadFile(outsideFile)
	if err != nil || string(data) != "keep" {
		t.Fatalf("outside file was modified: %q %v", string(data), err)
	}
}

func TestInterruptedQuarantineRebuildsTruncatedReplacementHeader(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("trunc-repl", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 25)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("trunc-repl", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{})
	if err != nil || !staged {
		s.mu.Unlock()
		t.Fatalf("stage=%t err=%v", staged, err)
	}
	if err := s.executeQuarantineMovesLocked(plan); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	// Truncate the installed replacement before closing, simulating lost content.
	if err := os.Truncate(path, 0); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.Close()

	reopened, err := Open("trunc-repl", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatalf("reopen failed after truncated replacement: %v", err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.Attempts != 1 || totals.Usage.TotalTokens != 25 || !totals.LowerBound || totals.QuarantinedFile != plan.Dest {
		t.Fatalf("truncated replacement reset baseline: %+v %v", totals, err)
	}
}

func TestQuarantineRejectsSymlinkedQuarantineDirectory(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	outsideDir := t.TempDir()
	s, err := Open("sym-q", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	qDir := s.quarantinePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Symlink(outsideDir, qDir); err != nil {
		t.Skipf("symlink not permitted: %v", err)
	}

	s, err = Open("sym-q", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); err == nil {
		t.Fatal("quarantine accepted symlinked usage-quarantine directory")
	}
	entries, err := os.ReadDir(outsideDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("quarantine wrote into symlink target: entries=%v err=%v", entries, err)
	}
}

func TestAcceptUsageLowerBoundAuditFailureRemainsRetryable(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("ack-audit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 30)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	auditPath := s.AuditPath()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("ack-audit", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); err != nil {
		t.Fatal(err)
	}
	s.Close()
	_ = os.Remove(auditPath)
	if err := os.MkdirAll(auditPath, 0700); err != nil {
		t.Fatal(err)
	}

	s, err = Open("ack-audit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptUsageLowerBound(); err == nil {
		t.Fatal("expected AcceptUsageLowerBound to fail when audit sidecar is unwritable")
	}
	s.Close()

	if err := os.RemoveAll(auditPath); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open("ack-audit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.LowerBoundTokensAccepted() {
		t.Fatalf("failed audit still activated lower-bound acceptance: %+v %v", totals, err)
	}
	totals, changed, err := reopened.AcceptUsageLowerBound()
	if err != nil || !changed || !totals.LowerBoundTokensAccepted() {
		t.Fatalf("retry after audit fix failed: %+v changed=%t err=%v", totals, changed, err)
	}
	auditData, err := os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(auditData), `"accept_lower_bound"`) {
		t.Fatalf("audit entry missing after retry: %s %v", string(auditData), err)
	}
}

func TestRecoveryRejectsInstalledHeaderMissingLegacyHistoryFlag(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("legacy-check", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Append(llm.Message{Role: "user", Content: "pre-metering history"}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Reopen without usage.jsonl so LegacyHistory=true is recorded in the new journal.
	s, err = Open("legacy-check", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 20)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{ForceHealthy: true})
	if err != nil || !staged || !plan.LegacyHistory {
		s.mu.Unlock()
		t.Fatalf("stage=%t legacy=%t err=%v", staged, plan.LegacyHistory, err)
	}
	if err := s.executeQuarantineMovesLocked(plan); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	// Replace installed header with LegacyHistory=false.
	if err := writeTestPrivateJSON(path, UsageAttempt{Version: 1, LegacyHistory: false, CarryForward: plan.CarryForward}); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.Close()

	if _, err := Open("legacy-check", OpenOptions{Workspace: root}); err == nil || !strings.Contains(err.Error(), usageQuarantinePlanFile) {
		t.Fatalf("expected error naming plan when LegacyHistory mismatched, got: %v", err)
	}
}

func TestQuarantinePlanExcludesCommittedAttemptsWithoutPendingMarkers(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("bounded-plan", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		id := string(rune('A'+i%26)) + "ATTEMPT" + string(rune('0'+i%10))
		if err := s.RecordUsage(usageAttempt(id, 1)); err != nil {
			t.Fatal(err)
		}
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("bounded-plan", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{})
	s.mu.Unlock()
	if err != nil || !staged {
		t.Fatalf("stage=%t err=%v", staged, err)
	}
	if len(plan.CommittedIDs) != 0 {
		t.Fatalf("expected no committed IDs in plan without pending markers, got %d", len(plan.CommittedIDs))
	}
}

func TestAcceptUsageLowerBoundAppendFailureRecordsIntentOnly(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("ack-intent", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 30)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	auditPath := s.AuditPath()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("ack-intent", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); err != nil {
		t.Fatal(err)
	}
	SetUsageAppendFault(func() error { return os.ErrPermission })
	if _, _, err := s.AcceptUsageLowerBound(); err == nil {
		SetUsageAppendFault(nil)
		t.Fatal("expected AcceptUsageLowerBound to fail when journal append fails")
	}
	SetUsageAppendFault(nil)
	s.Close()

	auditData, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	auditStr := string(auditData)
	if !strings.Contains(auditStr, `"accept_lower_bound_intent"`) || strings.Contains(auditStr, `"accept_lower_bound"`) || strings.Contains(auditStr, `"lower_bound_accepted":true`) {
		t.Fatalf("unexpected audit after failed append: %s", auditStr)
	}

	reopened, err := Open("ack-intent", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.LowerBoundTokensAccepted() {
		t.Fatalf("failed append activated lower-bound acceptance: %+v %v", totals, err)
	}
	totals, changed, err := reopened.AcceptUsageLowerBound()
	if err != nil || !changed || !totals.LowerBoundTokensAccepted() {
		t.Fatalf("retry after failed append failed: %+v changed=%t err=%v", totals, changed, err)
	}
	auditData, err = os.ReadFile(auditPath)
	if err != nil || !strings.Contains(string(auditData), `"action":"accept_lower_bound"`) {
		t.Fatalf("committed audit missing after retry: %s %v", string(auditData), err)
	}
}

func TestAcceptUsageLowerBoundCommittedAuditBackfillAcrossReopen(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("ack-backfill", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 30)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	auditPath := s.AuditPath()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("ack-backfill", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptUsageLowerBound(); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Simulate crash after journal ack landed and after intent audit landed,
	// before the committed accept_lower_bound audit line was persisted.
	auditData, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimRight(string(auditData), "\n"), "\n") {
		if strings.Contains(line, `"action":"accept_lower_bound"`) {
			continue
		}
		kept = append(kept, line)
	}
	if err := os.WriteFile(auditPath, []byte(strings.Join(kept, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open("ack-backfill", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, changed, err := reopened.AcceptUsageLowerBound()
	if err != nil || !changed || !totals.LowerBoundTokensAccepted() {
		t.Fatalf("backfill retry failed: %+v changed=%t err=%v", totals, changed, err)
	}
	auditAfter, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(strings.TrimRight(string(auditAfter), "\n"), "\n") {
		var rec struct {
			Action    string              `json:"action"`
			AttemptID string              `json:"attempt_id"`
			Report    UsageReconciliation `json:"report"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Action == "accept_lower_bound" {
			found = rec.Report.LowerBoundAccepted && rec.AttemptID != ""
		}
	}
	if !found {
		t.Fatalf("backfilled committed audit missing lower_bound_accepted=true: %s", string(auditAfter))
	}
}

func TestOversizedDamagedRecordRetainsValidPrefix(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("oversized", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 30)); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("SECONDID", 40)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", 70*1024) + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, err := Open("oversized", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		t.Fatalf("expected ErrUsageDamaged on oversized line, got: %v", err)
	}
	s, err = Open("oversized", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	report, err := s.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if report.CarryForward == nil || report.CarryForward.Attempts != 2 || report.CarryForward.Usage.TotalTokens != 70 {
		t.Fatalf("oversized line discarded valid prefix: %+v", report)
	}
}

func TestCarryForwardPreservesExactRationalOver2048Bytes(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("exact-rat", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	// Each denominator is >1024 digits and coprime, so each attempt's
	// ExactEstimateUSD is < 2048 bytes while their sum exceeds 2048 bytes.
	d1 := new(big.Int).Exp(big.NewInt(10), big.NewInt(1050), nil)
	d1.Add(d1, big.NewInt(1))
	d2 := new(big.Int).Exp(big.NewInt(10), big.NewInt(1050), nil)
	d2.Add(d2, big.NewInt(3))
	r1 := new(big.Rat).SetFrac(big.NewInt(1), d1)
	r2 := new(big.Rat).SetFrac(big.NewInt(1), d2)
	wantSum := new(big.Rat).Add(r1, r2)
	if len(wantSum.RatString()) <= 2048 {
		t.Fatalf("test setup sum too short: %d", len(wantSum.RatString()))
	}
	for i, r := range []*big.Rat{r1, r2} {
		id := []string{"FIRSTID", "SECONDID"}[i]
		f, _ := r.Float64()
		a := usageAttempt(id, 10)
		a.EstimateUSD = &f
		a.ExactEstimateUSD = r.RatString()
		if err := s.RecordUsage(a); err != nil {
			t.Fatal(err)
		}
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("exact-rat", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairUsage(UsageRepairQuarantine, path); err != nil {
		t.Fatal(err)
	}
	s.Close()

	reopened, err := Open("exact-rat", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || totals.ExactCost().Cmp(wantSum) != 0 {
		t.Fatalf("carry-forward lost exact rational precision: got=%s want=%s err=%v", totals.ExactCost().RatString(), wantSum.RatString(), err)
	}
}

func TestQuarantineKeepsATornBackupBlocking(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("both", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 1)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	backup := path + "-torn-BACKUPID.bak"
	if err := os.WriteFile(backup, []byte("torn"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	s.Close()
	s, err = Open("both", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	report, err := s.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Path != backup {
		t.Fatalf("torn backup disappeared: %+v", report)
	}
	if len(report.Quarantined) != 1 || report.Quarantined[0] != path {
		t.Fatalf("quarantine was not audited: %+v", report.Quarantined)
	}
}

func TestOversizedValidJSONLineReportsDamagedJournalAndOpensWithRepair(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("oversized-json", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 15)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	oversized := `{"version":1,"id":"SECONDID","operation":"` + strings.Repeat("x", 70*1024) + `","request":{"id":"SECONDID"}}` + "\n"
	if _, err := f.WriteString(oversized); err != nil {
		t.Fatal(err)
	}
	f.Close()

	_, openErr := Open("oversized-json", OpenOptions{Workspace: root})
	if openErr == nil || !errors.Is(openErr, ErrUsageDamaged) || !strings.Contains(openErr.Error(), "damaged_journal") || !strings.Contains(openErr.Error(), path) || !strings.Contains(openErr.Error(), "usage-repair") {
		t.Fatalf("unexpected error on 70 KiB line: %v", openErr)
	}
	repaired, err := Open("oversized-json", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatalf("Open with RepairDamagedUsage failed: %v", err)
	}
	defer repaired.Close()
	recovery, err := repaired.UsageRecovery()
	if err != nil || !recovery.RecoveryGap || len(recovery.Artifacts) != 1 || recovery.Artifacts[0].Kind != "damaged_journal" || recovery.Artifacts[0].Path != path {
		t.Fatalf("UsageRecovery did not return structured report for 70 KiB damaged journal: %+v %v", recovery, err)
	}
	reconciled, err := repaired.ReconcileUsage()
	if err != nil || !reconciled.RecoveryGap || len(reconciled.Artifacts) != 1 || reconciled.Artifacts[0].Kind != "damaged_journal" || reconciled.Artifacts[0].Path != path {
		t.Fatalf("ReconcileUsage did not return structured report for 70 KiB damaged journal: %+v %v", reconciled, err)
	}
}

func TestWriterChecksSealedRecordLimitBeforeAppending(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("sealed-limit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	// Just under 64 KiB unsealed so sealUsageRecord pushes the final line over 64 KiB.
	attempt := usageAttempt("TOOLONGID", 10)
	attempt.Operation = strings.Repeat("a", (64<<10)-150)
	if err := s.RecordUsage(attempt); err == nil {
		t.Fatal("writer accepted a record whose sealed form exceeds 64 KiB")
	}
	s.Close()

	reopened, err := Open("sealed-limit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatalf("journal became unreadable after rejected oversized append: %v", err)
	}
	reopened.Close()
}

func TestUsageRecoveryDetectsPostLoadJournalDamageWithoutStaleCache(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("post-load-damage", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RecordUsage(usageAttempt("FIRSTID", 5)); err != nil {
		t.Fatal(err)
	}
	healthy, err := s.UsageRecovery()
	if err != nil || healthy.RecoveryGap || len(healthy.Artifacts) != 0 {
		t.Fatalf("expected healthy recovery before damage: %+v %v", healthy, err)
	}
	path := s.usagePathLocked()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	damaged, err := s.UsageRecovery()
	if err != nil || !damaged.RecoveryGap || len(damaged.Artifacts) != 1 || damaged.Artifacts[0].Kind != "damaged_journal" || damaged.Artifacts[0].Path != path {
		t.Fatalf("UsageRecovery returned stale or missing damage report: %+v %v", damaged, err)
	}
	// Ensure read-only UsageRecovery did not create any pending marker.
	s.mu.Lock()
	pending, pErr := s.pendingUsageIDsLocked()
	s.mu.Unlock()
	if pErr != nil || len(pending) != 0 {
		t.Fatalf("UsageRecovery created spurious pending markers: %+v %v", pending, pErr)
	}
}

func TestNotDispatchedNoteIsRemovedAfterReconciliation(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("note-cleanup", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "NOTSENTID"
	if err := s.BeginUsageAttempt(id); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched(id); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(filepath.Dir(s.usagePathLocked()), usageReconcileDir, id+".json")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("note not written: %v", err)
	}
	report, err := s.ReconcileUsage()
	if err != nil || report.States[id] != usageStateNotDispatched || report.RecoveryGap {
		t.Fatalf("reconcile failed: %+v %v", report, err)
	}
	if _, err := os.Stat(notePath); !os.IsNotExist(err) {
		t.Fatalf("not-dispatched note was not removed after reconcile: %v", err)
	}
	s.Close()

	reopened, err := Open("note-cleanup", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	again, err := reopened.ReconcileUsage()
	if err != nil || len(again.States) != 0 || again.RecoveryGap {
		t.Fatalf("reconciled note was re-reported after reopen: %+v %v", again, err)
	}
}

func TestMarkUsageNotDispatchedRejectsSymlinkedReconcileDirectory(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	outsideDir := t.TempDir()
	s, err := Open("sym-reconcile", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	familyDir := filepath.Dir(s.usagePathLocked())
	if err := os.MkdirAll(familyDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(familyDir, usageReconcileDir)); err != nil {
		t.Skipf("symlink not permitted: %v", err)
	}
	if err := s.MarkUsageNotDispatched("SYMLINKID"); err == nil {
		t.Fatal("MarkUsageNotDispatched wrote through symlinked usage-reconcile directory")
	}
	entries, err := os.ReadDir(outsideDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("note write escaped into symlink target: entries=%v err=%v", entries, err)
	}
}

func TestInspectAndRetryInterruptedQuarantinePlan(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("interrupted-inspect", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 45)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	s, err = Open("interrupted-inspect", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{})
	if err != nil || !staged {
		s.mu.Unlock()
		t.Fatalf("stage=%t err=%v", staged, err)
	}
	if err := os.MkdirAll(filepath.Dir(plan.Dest), 0700); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	if err := os.Rename(plan.Source, plan.Dest); err != nil {
		s.mu.Unlock()
		t.Fatal(err)
	}
	s.mu.Unlock()
	s.Close()

	// Read-only inspection must surface the interrupted quarantine plan and preserved carry-forward totals.
	report, totals, err := InspectUsageRecovery("interrupted-inspect", root)
	if err != nil {
		t.Fatal(err)
	}
	if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "pending_quarantine_plan" {
		t.Fatalf("InspectUsageRecovery missed interrupted plan: %+v", report)
	}
	if totals.Attempts != 1 || totals.Usage.TotalTokens != 45 {
		t.Fatalf("InspectUsageRecovery lost carry-forward totals: %+v", totals)
	}

	// Reopen + RepairUsage finishes the prior plan and marks RecoveredPriorPlan=true.
	reopened, err := Open("interrupted-inspect", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	retried, err := reopened.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if !retried.RecoveredPriorPlan {
		t.Fatalf("expected RecoveredPriorPlan=true when finishing prior plan: %+v", retried)
	}
}

func TestLiveTornTailStaysBlockingInReconcileUsage(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("live-torn", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rec, err := s.UsageRecovery()
	if err != nil || !rec.RecoveryGap || len(rec.Artifacts) != 1 || rec.Artifacts[0].Kind != "torn_tail" {
		t.Fatalf("UsageRecovery missed live torn tail: %+v %v", rec, err)
	}
	reconciled, err := s.ReconcileUsage()
	if err != nil || !reconciled.RecoveryGap || len(reconciled.Artifacts) != 1 || reconciled.Artifacts[0].Kind != "torn_tail" {
		t.Fatalf("ReconcileUsage cleared RecoveryGap while torn tail remained: %+v %v", reconciled, err)
	}
	if !s.usageTotals.RecoveryGap {
		t.Fatal("cached usageTotals.RecoveryGap was cleared while torn tail remained")
	}
}

func TestOversizedUnterminatedLineReportsDamagedJournal(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
	}{
		{name: "raw", line: strings.Repeat("x", 70*1024)},
		{name: "json", line: `{"version":1,"id":"SECONDID","operation":"` + strings.Repeat("x", 70*1024) + `","request":{"id":"SECONDID"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			root := t.TempDir()
			s, err := Open("oversized-noterm", OpenOptions{Workspace: root})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.RecordUsage(usageAttempt("FIRSTID", 5)); err != nil {
				t.Fatal(err)
			}
			path := s.usagePathLocked()
			s.Close()
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tc.line); err != nil {
				t.Fatal(err)
			}
			f.Close()

			report, _, err := InspectUsageRecovery("oversized-noterm", root)
			if err != nil || !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "damaged_journal" || report.Artifacts[0].Path != path {
				t.Fatalf("InspectUsageRecovery misclassified unterminated 70 KiB line: %+v %v", report, err)
			}
		})
	}
}

func TestSiblingAuditSessionDoesNotBlockReopenWithNotDispatchedMarker(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	sibling, err := Open("review-audit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	sibling.Close()

	s, err := Open("review", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BeginUsageAttempt("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+"NOTSENTID")
	notePath := filepath.Join(filepath.Dir(s.usagePathLocked()), usageReconcileDir, "NOTSENTID.json")
	s.Close()

	reopened, err := Open("review", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatalf("reopen blocked by sibling review-audit session: %v", err)
	}
	defer reopened.Close()
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("marker survived reopen: %v", err)
	}
	if _, err := os.Stat(notePath); !os.IsNotExist(err) {
		t.Fatalf("note survived reopen: %v", err)
	}
	reopened.mu.Lock()
	handled, hErr := reopened.artifactPreviouslyHandledLocked(markerPath, filepath.Base(markerPath))
	reopened.mu.Unlock()
	if hErr != nil || !handled {
		t.Fatalf("durable marker history missing after reopen: handled=%t err=%v", handled, hErr)
	}
}

func TestInspectClassifiesRollbackAndMismatchedReplacementPlans(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("plan-states", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 20)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// 1. Pre-move interruption (source exists, dest does not): classified as rollback.
	s, err = Open("plan-states", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	plan, _, staged, err := s.stageQuarantineLocked(path, UsageRepairOptions{})
	s.mu.Unlock()
	if err != nil || !staged {
		t.Fatalf("stage=%t err=%v", staged, err)
	}
	s.Close()

	rbReport, _, err := InspectUsageRecovery("plan-states", root)
	if err != nil {
		t.Fatal(err)
	}
	var rbFound bool
	for _, a := range rbReport.Artifacts {
		if a.Kind == "pending_quarantine_rollback" {
			rbFound = true
		}
	}
	if !rbFound {
		t.Fatalf("expected pending_quarantine_rollback in %+v", rbReport.Artifacts)
	}

	// 2. Post-move with mismatched nonempty replacement journal: classified as invalid_quarantine_plan.
	if err := os.MkdirAll(filepath.Dir(plan.Dest), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(plan.Source, plan.Dest); err != nil {
		t.Fatal(err)
	}
	if err := writeTestPrivateJSON(path, UsageAttempt{Version: 1, LegacyHistory: !plan.LegacyHistory, CarryForward: plan.CarryForward}); err != nil {
		t.Fatal(err)
	}
	invReport, _, err := InspectUsageRecovery("plan-states", root)
	if err != nil {
		t.Fatal(err)
	}
	var invFound bool
	for _, a := range invReport.Artifacts {
		if a.Kind == "invalid_quarantine_plan" {
			invFound = true
		}
	}
	if !invFound {
		t.Fatalf("expected invalid_quarantine_plan for mismatched nonempty replacement: %+v", invReport.Artifacts)
	}
}

func TestReconcileUsageHistoryWriteFailurePreservesMarkerAndNote(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("hist-fail", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "FAILHIST"
	if err := s.BeginUsageAttempt(id); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched(id); err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Dir(s.usagePathLocked())
	markerPath := filepath.Join(familyDir, usagePendingPrefix+id)
	notePath := filepath.Join(familyDir, usageReconcileDir, id+".json")
	histBlocker := filepath.Join(familyDir, usageReconcileHistoryFile)
	if err := os.MkdirAll(histBlocker, 0700); err != nil {
		t.Fatal(err)
	}

	if _, err := s.ReconcileUsage(); err == nil {
		t.Fatal("ReconcileUsage succeeded when history file was blocked")
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("pending marker was unlinked before history write succeeded: %v", err)
	}
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("not-dispatched note was unlinked before history write succeeded: %v", err)
	}
	s.Close()

	if err := os.RemoveAll(histBlocker); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open("hist-fail", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, markerPath); err != nil {
		t.Fatalf("retry after removing history blocker failed: %v", err)
	}
}

func TestReconcileUsageRecoversInterruptedHistoryTail(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("hist-tail", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "NOTSENTTAIL"
	if err := s.BeginUsageAttempt(id); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched(id); err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Dir(s.usagePathLocked())
	markerPath := filepath.Join(familyDir, usagePendingPrefix+id)
	histPath := filepath.Join(familyDir, usageReconcileHistoryFile)
	if err := os.WriteFile(histPath, []byte(`{"kind":"usage_reconciliation","partial"`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcileUsage(); err != nil {
		t.Fatalf("ReconcileUsage failed on torn history tail: %v", err)
	}
	s.Close()

	reopened, err := Open("hist-tail", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, markerPath); err != nil {
		t.Fatalf("quarantine retry after interrupted history tail failed: %v", err)
	}
}

func TestReconcileUsageHistoryRemainsReadableWithManyPendingArtifacts(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("many-pending", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Dir(s.usagePathLocked())
	if err := os.MkdirAll(familyDir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9000; i++ {
		name := usagePendingPrefix + string([]byte{
			'M',
			'A' + byte((i/17576)%26),
			'A' + byte((i/676)%26),
			'A' + byte((i/26)%26),
			'A' + byte(i%26),
		})
		if err := os.WriteFile(filepath.Join(familyDir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	notSent := "NOTSENTMANY"
	if err := s.BeginUsageAttempt(notSent); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched(notSent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcileUsage(); err != nil {
		t.Fatalf("ReconcileUsage failed with 9,000 pending artifacts: %v", err)
	}
	s.Close()

	reopened, err := Open("many-pending", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	markerPath := filepath.Join(familyDir, usagePendingPrefix+notSent)
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, markerPath); err != nil {
		t.Fatalf("reconciled marker hidden by large report: %v", err)
	}
}

func TestQuarantineFinalizesWhenSiblingOwnsAuditPath(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	sibling, err := Open("review-history-audit", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	sibling.Close()

	s, err := Open("review-history", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 35)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	repairStore, err := Open("review-history", OpenOptions{Workspace: root, Existing: true, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	report, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatalf("quarantine failed when sibling owned audit path: %v", err)
	}
	if len(report.Quarantined) != 1 || report.CarryForward == nil || report.CarryForward.Usage.TotalTokens != 35 {
		t.Fatalf("unexpected quarantine report: %+v", report)
	}
	repairStore.Close()

	reopened, err := Open("review-history", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, path); !errors.Is(err, ErrUsageHealthy) {
		t.Fatalf("expected healthy replacement after quarantine finalization, got: %v", err)
	}
}

func TestUnknownMarkerRemovedExternallyFailsWithErrNotExist(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("unknown-gone", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	id := "UNKNOWNID"
	if err := s.BeginUsageAttempt(id); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+id)
	if _, err := s.ReconcileUsage(); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open("unknown-gone", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("externally removed unknown marker returned %v, want os.ErrNotExist", err)
	}
}

func TestLegacyHistoryFormatAndLargeLinesStillMatchCompactRecords(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("legacy-hist", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Dir(s.usagePathLocked())
	if err := os.MkdirAll(familyDir, 0700); err != nil {
		t.Fatal(err)
	}
	histPath := filepath.Join(familyDir, usageReconcileHistoryFile)
	legacyReport := UsageReconciliation{
		SessionID: "legacy-hist",
		Cleared:   []string{"OLDNOTSENT"},
		States:    map[string]string{"OLDNOTSENT": usageStateNotDispatched, "OLDUNKNOWN": usageStateUnknown},
		Artifacts: []UsageArtifact{{Path: filepath.Join(familyDir, usagePendingPrefix+"OLDUNKNOWN"), Kind: "pending_marker", Reason: strings.Repeat("r", 70*1024)}},
	}
	legacyBytes, err := json.Marshal(struct {
		Kind   string              `json:"kind"`
		Action string              `json:"action"`
		Report UsageReconciliation `json:"report"`
	}{"usage_reconciliation", usageRepairClearMarker, legacyReport})
	if err != nil {
		t.Fatal(err)
	}
	// Seed an interior malformed line followed by a 70 KiB round-4 legacy line.
	seeded := append([]byte(`{"corrupt"`+"\n"), append(legacyBytes, '\n')...)
	if err := os.WriteFile(histPath, seeded, 0600); err != nil {
		t.Fatal(err)
	}

	if err := s.BeginUsageAttempt("NEWNOTSENT"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsageNotDispatched("NEWNOTSENT"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcileUsage(); err != nil {
		t.Fatalf("ReconcileUsage failed: %v", err)
	}
	s.Close()

	reopened, err := Open("legacy-hist", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	for _, id := range []string{"OLDNOTSENT", "NEWNOTSENT"} {
		if _, err := reopened.RepairUsage(UsageRepairQuarantine, filepath.Join(familyDir, usagePendingPrefix+id)); err != nil {
			t.Fatalf("reconciled marker %s lost after legacy/interior-damaged history: %v", id, err)
		}
	}
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, filepath.Join(familyDir, usagePendingPrefix+"OLDUNKNOWN")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy unknown marker returned %v, want os.ErrNotExist", err)
	}
}

func TestQuarantineWithCommittedMarkerAnd16kPendingMarkersRemainsIdempotent(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("quarantine-16k", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	familyDir := filepath.Dir(path)
	s.Close()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("broken\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	committedMarker := filepath.Join(familyDir, usagePendingPrefix+"FIRSTID")
	if err := os.WriteFile(committedMarker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16000; i++ {
		name := usagePendingPrefix + string([]byte{
			'M',
			'A' + byte((i/17576)%26),
			'A' + byte((i/676)%26),
			'A' + byte((i/26)%26),
			'A' + byte(i%26),
		})
		if err := os.WriteFile(filepath.Join(familyDir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}

	repairStore, err := Open("quarantine-16k", OpenOptions{Workspace: root, Existing: true, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repairStore.RepairUsage(UsageRepairQuarantine, path); err != nil {
		t.Fatalf("quarantine failed: %v", err)
	}
	repairStore.Close()

	reopened, err := Open("quarantine-16k", OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.RepairUsage(UsageRepairQuarantine, committedMarker); err != nil {
		t.Fatalf("committed marker cleared during quarantine was hidden by 16k audit record: %v", err)
	}
}

func TestOldUnchainedJournalGainsChainProtectionOnAppend(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("legacy-chain", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	familyDir := filepath.Dir(path)
	s.Close()

	if err := os.MkdirAll(familyDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacyLines := []UsageAttempt{
		{Version: 1},
		usageAttempt("OLDONE", 10),
		usageAttempt("OLDTWO", 20),
	}
	var legacyData []byte
	for _, rec := range legacyLines {
		rec.Version = 1
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		legacyData = append(legacyData, append(b, '\n')...)
	}
	if err := os.WriteFile(path, legacyData, 0600); err != nil {
		t.Fatal(err)
	}

	s, err = Open("legacy-chain", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"NEWONE", "NEWTWO", "NEWTHREE"} {
		if err := s.RecordUsage(usageAttempt(id, 5)); err != nil {
			t.Fatal(err)
		}
	}
	totals, err := s.UsageTotals()
	if err != nil || totals.Attempts != 5 || totals.Usage.TotalTokens != 45 {
		t.Fatalf("totals=%+v err=%v", totals, err)
	}
	recovery, err := s.UsageRecovery()
	if err != nil || recovery.ChainSequences != 3 {
		t.Fatalf("expected 3 chained sequences after appending to unchained journal: %+v %v", recovery, err)
	}
	s.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("lines=%d", len(lines))
	}
	for i, line := range lines {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatal(err)
		}
		_, hasChain := raw["chain"]
		if i < 3 && hasChain {
			t.Fatalf("legacy prefix line %d unexpectedly gained chain", i)
		}
		if i >= 3 && !hasChain {
			t.Fatalf("appended line %d was not sealed", i)
		}
	}

	// Deleting a middle chained record in the appended suffix must be detected.
	middleDeleted := strings.Join([]string{lines[0], lines[1], lines[2], lines[3], lines[5]}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(middleDeleted), 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open("legacy-chain", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("deleted middle chained record was not rejected: %v", err)
	}

	// Truncating the last chained record must also be detected.
	tailTruncated := strings.Join(lines[:5], "\n") + "\n"
	if err := os.WriteFile(path, []byte(tailTruncated), 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open("legacy-chain", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("truncated tail record on upgraded journal was not rejected: %v", err)
	}
}

func TestTailTruncationAndReplacementAreDetected(t *testing.T) {
	t.Run("truncate_last_record_and_repair", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("tail-trunc", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"FIRSTID", "SECONDID"} {
			if err := s.RecordUsage(usageAttempt(id, 15)); err != nil {
				t.Fatal(err)
			}
		}
		path := s.usagePathLocked()
		s.Close()

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		if err := os.WriteFile(path, []byte(strings.Join(lines[:2], "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		inspectReport, _, err := InspectUsageRecovery("tail-trunc", root)
		if err != nil {
			t.Fatal(err)
		}
		if !inspectReport.RecoveryGap || len(inspectReport.Artifacts) != 1 || inspectReport.Artifacts[0].Kind != "damaged_journal" {
			t.Fatalf("InspectUsageRecovery missed truncated tail: %+v", inspectReport)
		}
		if reopened, err := Open("tail-trunc", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("tail truncation was accepted on reopen: %v", err)
		}

		repairStore, err := Open("tail-trunc", OpenOptions{Workspace: root, RepairDamagedUsage: true})
		if err != nil {
			t.Fatal(err)
		}
		report, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
		if err != nil {
			t.Fatal(err)
		}
		if report.RecoveryGap || report.CarryForward == nil || report.CarryForward.Usage.TotalTokens != 0 || !report.CarryForward.LowerBound {
			t.Fatalf("unexpected quarantine carry-forward: %+v", report)
		}
		if err := repairStore.RecordUsage(usageAttempt("THIRDID", 10)); err != nil {
			t.Fatal(err)
		}
		repairStore.Close()

		reopened, err := Open("tail-trunc", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		totals, err := reopened.UsageTotals()
		if err != nil || totals.Usage.TotalTokens != 10 || !totals.LowerBound {
			t.Fatalf("reopened totals=%+v err=%v", totals, err)
		}
	})

	t.Run("truncate_single_record_to_header", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("tail-single", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
			t.Fatal(err)
		}
		path := s.usagePathLocked()
		s.Close()

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		if err := os.WriteFile(path, []byte(lines[0]+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if reopened, err := Open("tail-single", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("header-only truncation was accepted on reopen: %v", err)
		}
	})

	t.Run("replace_tail_with_forged_same_length_chain", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("tail-forge", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"FIRSTID", "SECONDID"} {
			if err := s.RecordUsage(usageAttempt(id, 20)); err != nil {
				t.Fatal(err)
			}
		}
		path := s.usagePathLocked()
		s.Close()

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		prevDigest := hashUsageRecord([]byte(lines[1] + "\n"))
		forgedAttempt, err := json.Marshal(usageAttempt("FORGEDID", 1))
		if err != nil {
			t.Fatal(err)
		}
		forgedSealed, _, err := sealUsageRecord(forgedAttempt, 2, prevDigest)
		if err != nil {
			t.Fatal(err)
		}
		replaced := strings.Join([]string{lines[0], lines[1], string(forgedSealed)}, "\n") + "\n"
		if err := os.WriteFile(path, []byte(replaced), 0600); err != nil {
			t.Fatal(err)
		}
		if reopened, err := Open("tail-forge", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("forged tail replacement was accepted on reopen: %v", err)
		}
	})

	t.Run("cold_truncate_to_zero", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("tail-zero", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
			t.Fatal(err)
		}
		path := s.usagePathLocked()
		s.Close()

		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		report, _, err := InspectUsageRecovery("tail-zero", root)
		if err != nil {
			t.Fatal(err)
		}
		if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "damaged_journal" {
			t.Fatalf("InspectUsageRecovery missed zero truncation: %+v", report)
		}
		if reopened, err := Open("tail-zero", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("zero-byte truncation was accepted on reopen: %v", err)
		}
	})

	t.Run("cold_truncate_to_zero_with_unrelated_not_dispatched_marker", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("tail-zero-nd", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginUsageAttempt("NOTSENTID"); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkUsageNotDispatched("NOTSENTID"); err != nil {
			t.Fatal(err)
		}
		path := s.usagePathLocked()
		s.Close()

		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		report, _, err := InspectUsageRecovery("tail-zero-nd", root)
		if err != nil {
			t.Fatal(err)
		}
		if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "damaged_journal" {
			t.Fatalf("InspectUsageRecovery missed zero truncation with not-dispatched marker: %+v", report)
		}
		if reopened, err := Open("tail-zero-nd", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
			if reopened != nil {
				reopened.Close()
			}
			t.Fatalf("zero-byte truncation with not-dispatched marker was accepted on reopen: %v", err)
		}
		repairStore, err := Open("tail-zero-nd", OpenOptions{Workspace: root, RepairDamagedUsage: true})
		if err != nil {
			t.Fatal(err)
		}
		defer repairStore.Close()
		recReport, err := repairStore.ReconcileUsage()
		if err != nil {
			t.Fatal(err)
		}
		if !recReport.RecoveryGap || len(recReport.Artifacts) != 1 || recReport.Artifacts[0].Kind != "damaged_journal" {
			t.Fatalf("ReconcileUsage missed zero truncation: %+v", recReport)
		}
	})

	t.Run("cold_delete_journal_with_unrelated_pending_marker_and_repair", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("tail-del", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginUsageAttempt("NOTSENTID"); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkUsageNotDispatched("NOTSENTID"); err != nil {
			t.Fatal(err)
		}
		path := s.usagePathLocked()
		tipPath := s.usageChainPathLocked()
		s.Close()

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		report, _, err := InspectUsageRecovery("tail-del", root)
		if err != nil {
			t.Fatal(err)
		}
		if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "missing_journal" || report.Artifacts[0].Path != tipPath {
			t.Fatalf("InspectUsageRecovery missed deleted journal: %+v", report)
		}
		reopened, err := Open("tail-del", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		// Normal writes and pre-dispatch marker creation must remain blocked while usage.jsonl is missing
		// so neither usage.jsonl is recreated nor usage-chain.json can be overwritten.
		if err := reopened.BeginUsageAttempt("PREOPENED"); err == nil {
			reopened.Close()
			t.Fatal("BeginUsageAttempt recreated missing usage journal before repair")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			reopened.Close()
			t.Fatalf("blocked BeginUsageAttempt created %s: %v", path, err)
		}
		reopened.Close()

		reopened, err = Open("tail-del", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := reopened.RecordUsage(usageAttempt("UNREPAIRED", 5)); err == nil {
			reopened.Close()
			t.Fatal("RecordUsage recreated missing usage journal before repair")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			reopened.Close()
			t.Fatalf("blocked write created %s: %v", path, err)
		}
		reopened.Close()

		reopened, err = Open("tail-del", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		// Reconciling the unrelated not-dispatched marker must NOT clear RecoveryGap while usage.jsonl is missing.
		recReport, err := reopened.ReconcileUsage()
		if err != nil {
			reopened.Close()
			t.Fatal(err)
		}
		if !recReport.RecoveryGap || len(recReport.Artifacts) != 1 || recReport.Artifacts[0].Kind != "missing_journal" {
			reopened.Close()
			t.Fatalf("ReconcileUsage cleared missing_journal gap: %+v", recReport)
		}
		totals, err := reopened.UsageTotals()
		if err != nil || !totals.RecoveryGap || totals.TokenCountsComplete() {
			reopened.Close()
			t.Fatalf("reopen after cold deletion lost recovery gap: %+v %v", totals, err)
		}
		// Quarantining the missing-journal sidecar installs a lower-bound replacement and converges.
		qReport, err := reopened.RepairUsage(UsageRepairQuarantine, tipPath)
		if err != nil {
			reopened.Close()
			t.Fatal(err)
		}
		if qReport.RecoveryGap || qReport.CarryForward == nil || !qReport.CarryForward.LowerBound {
			reopened.Close()
			t.Fatalf("missing-journal repair did not clear gap with lower bound: %+v", qReport)
		}
		// Retrying the same quarantine path is idempotent and stays clean.
		retryReport, err := reopened.RepairUsage(UsageRepairQuarantine, tipPath)
		if err != nil {
			reopened.Close()
			t.Fatal(err)
		}
		if retryReport.RecoveryGap || len(retryReport.Quarantined) != 0 {
			reopened.Close()
			t.Fatalf("missing-journal repair retry did not converge: %+v", retryReport)
		}
		reopened.Close()

		reopened2, err := Open("tail-del", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		defer reopened2.Close()
		totals2, err := reopened2.UsageTotals()
		if err != nil || totals2.RecoveryGap || !totals2.LowerBound || totals2.TokenCountsComplete() {
			t.Fatalf("post-repair reopen state mismatch: %+v %v", totals2, err)
		}
	})
}

func TestUsageHeaderTamperingIsDetected(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("header-tamper", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	tamperedHeader, err := json.Marshal(UsageAttempt{
		Version:       1,
		LegacyHistory: true,
		CarryForward: &UsageCarryForward{
			QuarantinedFile: "forged.jsonl",
			Usage:           llm.Usage{PromptTokens: 99, TotalTokens: 99},
			Attempts:        1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	lines[0] = string(tamperedHeader)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	report, _, err := InspectUsageRecovery("header-tamper", root)
	if err != nil {
		t.Fatal(err)
	}
	if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "damaged_journal" {
		t.Fatalf("InspectUsageRecovery missed header tampering: %+v", report)
	}
	if reopened, err := Open("header-tamper", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("tampered header was accepted on reopen: %v", err)
	}

	// Even with an unrelated pending marker present, a nonempty damaged journal
	// (such as a header checksum mismatch) must still fail reopen with ErrUsageDamaged.
	unrelatedMarker := filepath.Join(filepath.Dir(path), usagePendingPrefix+"UNRELATED")
	if err := os.WriteFile(unrelatedMarker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open("header-tamper", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("tampered header with pending marker was accepted on reopen: %v", err)
	}
	_ = os.Remove(unrelatedMarker)

	// Quarantine must exclude the mismatched 99-token header from carry-forward.
	repairStore, err := Open("header-tamper", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer repairStore.Close()
	qReport, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if qReport.CarryForward == nil || qReport.CarryForward.Usage.TotalTokens != 0 || !qReport.CarryForward.LowerBound {
		t.Fatalf("carry-forward included unverified mismatched header data: %+v", qReport.CarryForward)
	}
}

func TestQuarantineExcludesChecksumMismatchingChainRecords(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("forged-cf", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"FIRSTID", "SECONDID"} {
		if err := s.RecordUsage(usageAttempt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	path := s.usagePathLocked()
	s.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	forged1Raw, err := json.Marshal(usageAttempt("FORGED1", 500))
	if err != nil {
		t.Fatal(err)
	}
	forged1, digest1, err := sealUsageRecord(forged1Raw, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	forged2Raw, err := json.Marshal(usageAttempt("FORGED2", 600))
	if err != nil {
		t.Fatal(err)
	}
	forged2, _, err := sealUsageRecord(forged2Raw, 2, digest1)
	if err != nil {
		t.Fatal(err)
	}
	replaced := strings.Join([]string{lines[0], string(forged1), string(forged2)}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(replaced), 0600); err != nil {
		t.Fatal(err)
	}

	repairStore, err := Open("forged-cf", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer repairStore.Close()
	qReport, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if qReport.CarryForward == nil || qReport.CarryForward.Usage.TotalTokens != 0 || !qReport.CarryForward.LowerBound {
		t.Fatalf("carry-forward included forged chain records: %+v", qReport.CarryForward)
	}
}

func TestQuarantineExcludesShorterUnverifiedReplacementAndPendingResolution(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("shorter-repl", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"FIRSTID", "SECONDID"} {
		if err := s.RecordUsage(usageAttempt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.BeginUsageAttempt("UNVERIFIEDID"); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()

	// Replace usage.jsonl with a shorter valid chain (sequence 1 only) carrying
	// 500 tokens and the pending attempt ID, ending before tip sequence 2.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	foreignRaw, err := json.Marshal(usageAttempt("UNVERIFIEDID", 500))
	if err != nil {
		t.Fatal(err)
	}
	foreignSealed, _, err := sealUsageRecord(foreignRaw, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join([]string{lines[0], string(foreignSealed)}, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	repairStore, err := Open("shorter-repl", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer repairStore.Close()
	qReport, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if qReport.CarryForward == nil || qReport.CarryForward.Usage.TotalTokens != 0 || !qReport.CarryForward.LowerBound {
		t.Fatalf("carry-forward included unverified shorter replacement tokens: %+v", qReport.CarryForward)
	}
	if !qReport.RecoveryGap || qReport.States["UNVERIFIEDID"] != usageStateUnknown {
		t.Fatalf("unverified shorter replacement falsely resolved pending marker: %+v", qReport)
	}
}

func TestQuarantineOversizedRecordAppliesTipVerification(t *testing.T) {
	t.Run("unverified_shorter_prefix_before_oversized_line_excluded", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("oversized-unverified", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"FIRSTID", "SECONDID"} {
			if err := s.RecordUsage(usageAttempt(id, 10)); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.BeginUsageAttempt("UNVERIFIEDID"); err != nil {
			t.Fatal(err)
		}
		path := s.usagePathLocked()
		s.Close()

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		foreignRaw, err := json.Marshal(usageAttempt("UNVERIFIEDID", 500))
		if err != nil {
			t.Fatal(err)
		}
		foreignSealed, _, err := sealUsageRecord(foreignRaw, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		oversized := strings.Repeat("x", (64<<10)+100) + "\n"
		content := strings.Join([]string{lines[0], string(foreignSealed)}, "\n") + "\n" + oversized
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}

		repairStore, err := Open("oversized-unverified", OpenOptions{Workspace: root, RepairDamagedUsage: true})
		if err != nil {
			t.Fatal(err)
		}
		defer repairStore.Close()
		qReport, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
		if err != nil {
			t.Fatal(err)
		}
		if qReport.CarryForward == nil || qReport.CarryForward.Usage.TotalTokens != 0 || !qReport.CarryForward.LowerBound {
			t.Fatalf("carry-forward included unverified prefix before oversized line: %+v", qReport.CarryForward)
		}
		if !qReport.RecoveryGap || qReport.States["UNVERIFIEDID"] != usageStateUnknown {
			t.Fatalf("unverified prefix before oversized line falsely resolved pending marker: %+v", qReport)
		}
	})

	t.Run("verified_prefix_before_oversized_line_preserved", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		root := t.TempDir()
		s, err := Open("oversized-verified", OpenOptions{Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
			t.Fatal(err)
		}
		path := s.usagePathLocked()
		s.Close()

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(strings.Repeat("x", (64<<10)+100) + "\n"); err != nil {
			f.Close()
			t.Fatal(err)
		}
		f.Close()

		repairStore, err := Open("oversized-verified", OpenOptions{Workspace: root, RepairDamagedUsage: true})
		if err != nil {
			t.Fatal(err)
		}
		defer repairStore.Close()
		qReport, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
		if err != nil {
			t.Fatal(err)
		}
		if qReport.CarryForward == nil || qReport.CarryForward.Usage.TotalTokens != 10 || !qReport.CarryForward.LowerBound {
			t.Fatalf("verified prefix before oversized line was lost: %+v", qReport.CarryForward)
		}
	})
}

func TestUsageChainTipRecoversAfterInterruptedSidecarUpdate(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("tip-advance", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	tipPath := filepath.Join(filepath.Dir(path), usageChainStateFile)
	tip1, err := os.ReadFile(tipPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("SECONDID", 20)); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Rewind sidecar to sequence 1 to simulate a crash right after syncing
	// record 2 to usage.jsonl and before updating usage-chain.json.
	if err := os.WriteFile(tipPath, tip1, 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open("tip-advance", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatalf("interrupted sidecar update caused reopen failure: %v", err)
	}
	totals, err := reopened.UsageTotals()
	if err != nil || totals.Attempts != 2 || totals.Usage.TotalTokens != 30 {
		t.Fatalf("totals=%+v err=%v", totals, err)
	}
	reopened.Close()

	// Sidecar should now have caught up to sequence 2, so truncating record 2 is detected.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if err := os.WriteFile(path, []byte(strings.Join(lines[:2], "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open("tip-advance", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("truncation after sidecar catch-up was not detected: %v", err)
	}

	// Corrupting usage-chain.json itself triggers ErrUsageDamaged and is repairable.
	if err := os.WriteFile(tipPath, []byte(`{"version":99}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open("tip-advance", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("corrupt usage-chain.json was accepted: %v", err)
	}
	repairStore, err := Open("tip-advance", OpenOptions{Workspace: root, RepairDamagedUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	defer repairStore.Close()
	report, err := repairStore.RepairUsage(UsageRepairQuarantine, path)
	if err != nil {
		t.Fatal(err)
	}
	if report.CarryForward == nil || report.CarryForward.Usage.TotalTokens != 30 {
		t.Fatalf("unexpected repair report after corrupt sidecar: %+v", report)
	}
}

func TestMidHeaderTruncationReportedAsDamagedJournal(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("mid-header", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	s.Close()

	if err := os.WriteFile(path, []byte(`{"ve`), 0600); err != nil {
		t.Fatal(err)
	}
	report, _, err := InspectUsageRecovery("mid-header", root)
	if err != nil {
		t.Fatal(err)
	}
	if !report.RecoveryGap || len(report.Artifacts) != 1 || report.Artifacts[0].Kind != "damaged_journal" {
		t.Fatalf("mid-header truncation was not reported as damaged_journal: %+v", report)
	}
	if reopened, err := Open("mid-header", OpenOptions{Workspace: root}); !errors.Is(err, ErrUsageDamaged) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("mid-header truncation was accepted on reopen: %v", err)
	}
}

func TestFailedTipCatchUpRetainsCommittedPendingMarker(t *testing.T) {
	setTestHome(t, t.TempDir())
	root := t.TempDir()
	s, err := Open("tip-catchup-marker", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("FIRSTID", 10)); err != nil {
		t.Fatal(err)
	}
	path := s.usagePathLocked()
	familyDir := filepath.Dir(path)
	tipPath := filepath.Join(familyDir, usageChainStateFile)
	tip1, err := os.ReadFile(tipPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(usageAttempt("SECONDID", 20)); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Simulate crash after syncing sequence 2 to usage.jsonl and before clearing
	// its pending marker or advancing usage-chain.json.
	marker := filepath.Join(familyDir, usagePendingPrefix+"SECONDID")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tipPath, tip1, 0600); err != nil {
		t.Fatal(err)
	}
	tipErr := errors.New("injected tip write failure")
	usageChainTipWriteFault = func() error { return tipErr }
	t.Cleanup(func() { usageChainTipWriteFault = nil })

	if reopened, err := Open("tip-catchup-marker", OpenOptions{Workspace: root}); !errors.Is(err, tipErr) {
		if reopened != nil {
			reopened.Close()
		}
		t.Fatalf("expected injected tip write failure, got: %v", err)
	}
	usageChainTipWriteFault = nil
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("committed marker was deleted despite failed tip catch-up: %v", err)
	}

	// If sequence 2 is now truncated, the surviving pending marker keeps RecoveryGap=true.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if err := os.WriteFile(path, []byte(strings.Join(lines[:2], "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open("tip-catchup-marker", OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	totals, err := reopened.UsageTotals()
	if err != nil || !totals.RecoveryGap || totals.TokenCountsComplete() {
		t.Fatalf("lost recovery gap after failed catch-up and sequence 2 truncation: %+v %v", totals, err)
	}
}
