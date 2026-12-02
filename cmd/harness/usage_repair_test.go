package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minimalharness/internal/llm"
	"minimalharness/internal/session"
)

func TestUsageRepairQuarantinesDamagedJournalAndMatchesRealState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("repair", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(llm.Message{Role: "user", Content: "prior turn"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"FIRSTID", "SECONDID"} {
		if err := store.RecordUsage(session.UsageAttempt{ID: id, Request: llm.RequestTrace{ID: id, TokensComplete: true, Usage: &llm.Usage{TotalTokens: 10}}}); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	if err := store.Close(); err != nil {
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

	args := []string{"--session", "repair", "--root", root, "--quarantine", path}
	var stdout, stderr bytes.Buffer
	if err := usageRepair(args, &stdout, &stderr); err != nil {
		t.Fatalf("repair: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "recovery gap cleared") {
		t.Fatalf("CLI printed recovery gap cleared while strict metering remained blocked: %s", out)
	}
	if !strings.Contains(out, "carried forward 2 attempt(s), 20 tokens") || !strings.Contains(out, "strict metering still blocked") || !strings.Contains(out, "--accept-lower-bound") {
		t.Fatalf("unexpected CLI output: %s", out)
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair(args, &stdout, &stderr); !errors.Is(err, session.ErrUsageHealthy) {
		t.Fatalf("healthy replacement journal was quarantined without --allow-healthy: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair(append(args, "--allow-healthy"), &stdout, &stderr); err != nil {
		t.Fatalf("override quarantine failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "healthy override audited") || strings.Contains(stdout.String(), "recovery gap cleared") {
		t.Fatalf("unexpected override stdout: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "repair", "--root", root, "--accept-lower-bound"}, &stdout, &stderr); err != nil {
		t.Fatalf("accept-lower-bound failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "persisted lower-bound usage baseline ready") || strings.Contains(stdout.String(), "strict metering unblocked") || strings.Contains(stdout.String(), "recovery gap cleared") {
		t.Fatalf("stdout=%s", stdout.String())
	}
}

func TestUsageRepairBackupQuarantineIsIdempotent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("repair-bak", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	cost := 0.01
	if err := store.RecordUsage(session.UsageAttempt{
		ID:               "FIRSTID",
		EstimateUSD:      &cost,
		ExactEstimateUSD: "1/100",
		Request:          llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, PriceCountsComplete: true, Usage: &llm.Usage{TotalTokens: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	store, err = session.Open("repair-bak", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := store.UsageRecovery()
	if err != nil || len(recovery.Artifacts) != 1 {
		t.Fatalf("%+v %v", recovery, err)
	}
	bakPath := recovery.Artifacts[0].Path
	store.Close()

	args := []string{"--session", "repair-bak", "--root", root, "--quarantine", bakPath}
	var stdout, stderr bytes.Buffer
	if err := usageRepair(args, &stdout, &stderr); err != nil {
		t.Fatalf("repair: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "quarantined "+bakPath) {
		t.Fatalf("first repair did not report quarantine: %s", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if err := usageRepair(args, &stdout, &stderr); err != nil {
		t.Fatalf("second repair: %v\n%s", err, stderr.String())
	}
	secondOut := stdout.String()
	if strings.Contains(secondOut, "quarantined ") {
		t.Fatalf("second repair falsely reported quarantine: %s", secondOut)
	}
	if !strings.Contains(secondOut, "already absent") || !strings.Contains(secondOut, "recovery gap cleared") {
		t.Fatalf("stdout=%s", secondOut)
	}
}

func TestUsageRepairDoesNotClearWhenUnpricedAttemptsBlockCostCaps(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("repair-unpriced", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsage(session.UsageAttempt{ID: "FIRSTID", Request: llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, Usage: &llm.Usage{TotalTokens: 1}}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	store, err = session.Open("repair-unpriced", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := store.UsageRecovery()
	if err != nil || len(recovery.Artifacts) != 1 {
		t.Fatalf("%+v %v", recovery, err)
	}
	bakPath := recovery.Artifacts[0].Path
	store.Close()

	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "repair-unpriced", "--root", root, "--quarantine", bakPath}, &stdout, &stderr); err != nil {
		t.Fatalf("repair: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "recovery gap cleared") || !strings.Contains(out, "strict metering still blocked for cost caps") {
		t.Fatalf("CLI claimed cleared while unpriced attempt remained: %s", out)
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "repair-unpriced", "--root", root, "--accept-lower-bound"}, &stdout, &stderr); err != nil {
		t.Fatalf("accept-lower-bound: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "persisted lower-bound usage baseline ready") || strings.Contains(stdout.String(), "strict metering unblocked") || strings.Contains(stdout.String(), "recovery gap cleared") {
		t.Fatalf("stdout=%s", stdout.String())
	}
}

func TestUsageRepairNeverExistedPathFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("missing-artifact", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsage(session.UsageAttempt{ID: "FIRSTID", Request: llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, Usage: &llm.Usage{TotalTokens: 1}}}); err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Join(session.Dir(), store.OutputID())
	store.Close()

	for _, missing := range []string{
		filepath.Join(familyDir, "usage-pending-TYPOID"),
		filepath.Join(familyDir, "usage.jsonl-torn-TYPOID.bak"),
	} {
		var stdout, stderr bytes.Buffer
		err := usageRepair([]string{"--session", "missing-artifact", "--root", root, "--quarantine", missing}, &stdout, &stderr)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing artifact %s returned %v, want os.ErrNotExist", missing, err)
		}
		if strings.Contains(stdout.String(), "quarantined") {
			t.Fatalf("printed quarantined for nonexistent artifact: %s", stdout.String())
		}
	}
}

func TestUsageRepairListOnHealthyGapAndDamagedJournals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()

	// 1. Healthy journal: --list reports healthy without mutating or requiring writer lock.
	store, err := session.Open("list-healthy", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	cost := 0.01
	if err := store.RecordUsage(session.UsageAttempt{
		ID:               "FIRSTID",
		EstimateUSD:      &cost,
		ExactEstimateUSD: "1/100",
		Request:          llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, PriceCountsComplete: true, Usage: &llm.Usage{TotalTokens: 12}},
	}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "list-healthy", "--root", root, "--list"}, &stdout, &stderr); err != nil {
		t.Fatalf("list healthy while open failed: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "recovery_gap=false") || !strings.Contains(out, "blocking artifacts: none") || !strings.Contains(out, "status: healthy") {
		t.Fatalf("unexpected healthy --list output: %s", out)
	}
	store.Close()

	// 2. Gap journal (pending marker + torn backup): --list names artifacts and leaves files untouched.
	gapStore, err := session.Open("list-gap", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := gapStore.RecordUsage(session.UsageAttempt{ID: "COMMITTEDID", Request: llm.RequestTrace{ID: "COMMITTEDID", TokensComplete: true, Usage: &llm.Usage{TotalTokens: 5}}}); err != nil {
		t.Fatal(err)
	}
	gapFamily := filepath.Join(session.Dir(), gapStore.OutputID())
	pendingPath := filepath.Join(gapFamily, "usage-pending-UNKNOWNID")
	if err := os.WriteFile(pendingPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(gapFamily, "usage.jsonl-torn-BACKUPID.bak")
	if err := os.WriteFile(backupPath, []byte("torn"), 0600); err != nil {
		t.Fatal(err)
	}
	gapStore.Close()

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "list-gap", "--root", root, "--list"}, &stdout, &stderr); err != nil {
		t.Fatalf("list gap failed: %v\n%s", err, stderr.String())
	}
	out = stdout.String()
	if !strings.Contains(out, "recovery_gap=true") || !strings.Contains(out, pendingPath) || !strings.Contains(out, "pending_marker") || !strings.Contains(out, backupPath) || !strings.Contains(out, "recovery_backup") {
		t.Fatalf("unexpected gap --list output: %s", out)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("read-only --list removed pending marker: %v", err)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("read-only --list removed backup: %v", err)
	}

	// 3. Damaged journal (including 70 KiB valid JSON line): --list works and names damaged_journal without modifying it.
	dmgStore, err := session.Open("list-damaged", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	dmgPath := filepath.Join(session.Dir(), dmgStore.OutputID(), "usage.jsonl")
	dmgStore.Close()
	if err := os.MkdirAll(filepath.Dir(dmgPath), 0700); err != nil {
		t.Fatal(err)
	}
	oversized := `{"version":1,"id":"BIGID","operation":"` + strings.Repeat("a", 70*1024) + `","request":{"id":"BIGID"}}` + "\n"
	if err := os.WriteFile(dmgPath, []byte(oversized), 0600); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(dmgPath)
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "list-damaged", "--root", root, "--list"}, &stdout, &stderr); err != nil {
		t.Fatalf("list damaged failed: %v\n%s", err, stderr.String())
	}
	out = stdout.String()
	if !strings.Contains(out, "recovery_gap=true") || !strings.Contains(out, dmgPath) || !strings.Contains(out, "damaged_journal") || !strings.Contains(out, "--quarantine") {
		t.Fatalf("unexpected damaged --list output: %s", out)
	}
	afterBytes, err := os.ReadFile(dmgPath)
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("--list modified damaged journal")
	}
}

func TestUsageRepairReconcileCommandClearsCommittedAndNotDispatched(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("reconcile-cli", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	cost := 0.01
	if err := store.RecordUsage(session.UsageAttempt{
		ID:               "FIRSTID",
		EstimateUSD:      &cost,
		ExactEstimateUSD: "1/100",
		Request:          llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, PriceCountsComplete: true, Usage: &llm.Usage{TotalTokens: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginUsageAttempt("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkUsageNotDispatched("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Join(session.Dir(), store.OutputID())
	committedMarker := filepath.Join(familyDir, "usage-pending-FIRSTID")
	if err := os.WriteFile(committedMarker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	store.Close()

	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "reconcile-cli", "--root", root, "--reconcile"}, &stdout, &stderr); err != nil {
		t.Fatalf("reconcile failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "reconciled") || !strings.Contains(stdout.String(), "recovery gap cleared") {
		t.Fatalf("unexpected reconcile stdout: %s", stdout.String())
	}
	if _, err := os.Stat(committedMarker); !os.IsNotExist(err) {
		t.Fatalf("committed marker survived reconcile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(familyDir, "usage-reconcile", "NOTSENTID.json")); !os.IsNotExist(err) {
		t.Fatalf("not-dispatched note survived reconcile: %v", err)
	}
}

func TestUsageStatusRejectsMutatingFlagsAndListFalse(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("status-readonly", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	cost := 0.01
	if err := store.RecordUsage(session.UsageAttempt{
		ID:               "FIRSTID",
		EstimateUSD:      &cost,
		ExactEstimateUSD: "1/100",
		Request:          llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, PriceCountsComplete: true, Usage: &llm.Usage{TotalTokens: 4}},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	store.Close()

	for _, args := range [][]string{
		{"--session", "status-readonly", "--root", root, "--list=false"},
		{"--session", "status-readonly", "--root", root, "--reconcile"},
		{"--session", "status-readonly", "--root", root, "--quarantine", path},
		{"--session", "status-readonly", "--root", root, "--accept-lower-bound"},
	} {
		var stdout, stderr bytes.Buffer
		if err := usageStatus(args, &stdout, &stderr); err == nil {
			t.Fatalf("usageStatus(%v) succeeded, want read-only refusal", args)
		}
	}

	var stdout, stderr bytes.Buffer
	if err := usageStatus([]string{"--session", "status-readonly", "--root", root}, &stdout, &stderr); err != nil {
		t.Fatalf("usageStatus failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "status: healthy") {
		t.Fatalf("unexpected usageStatus output: %s", stdout.String())
	}
}

func TestUsageRepairListTornTailDirectsToReconcileAndBackup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("torn-list", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	cost := 0.01
	if err := store.RecordUsage(session.UsageAttempt{
		ID:               "FIRSTID",
		EstimateUSD:      &cost,
		ExactEstimateUSD: "1/100",
		Request:          llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, PriceCountsComplete: true, Usage: &llm.Usage{TotalTokens: 5}},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	store.Close()

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"version":1,"id":"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "torn-list", "--root", root, "--list"}, &stdout, &stderr); err != nil {
		t.Fatalf("list torn tail failed: %v\n%s", err, stderr.String())
	}
	listOut := stdout.String()
	if !strings.Contains(listOut, "torn_tail") || !strings.Contains(listOut, "--reconcile") || strings.Contains(listOut, "--quarantine <artifact>") {
		t.Fatalf("torn tail --list did not direct to --reconcile: %s", listOut)
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "torn-list", "--root", root, "--reconcile"}, &stdout, &stderr); err != nil {
		t.Fatalf("reconcile torn tail failed: %v\n%s", err, stderr.String())
	}
	recOut := stdout.String()
	if !strings.Contains(recOut, "recovery_backup") {
		t.Fatalf("reconcile did not list extracted recovery_backup: %s", recOut)
	}
	var bakPath string
	for _, line := range strings.Split(recOut, "\n") {
		if strings.Contains(line, "\trecovery_backup\t") {
			bakPath = strings.SplitN(line, "\t", 2)[0]
		}
	}
	if bakPath == "" {
		t.Fatalf("could not extract backup path from %s", recOut)
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "torn-list", "--root", root, "--quarantine", bakPath}, &stdout, &stderr); err != nil {
		t.Fatalf("quarantine backup failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "quarantined "+bakPath) || !strings.Contains(stdout.String(), "recovery gap cleared") {
		t.Fatalf("unexpected quarantine output: %s", stdout.String())
	}
}

func TestMissingMarkerEvidenceDistinguishesJournalOnlyFromAutoReconciled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("marker-evidence", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsage(session.UsageAttempt{
		ID:      "JOURNALONLY",
		Request: llm.RequestTrace{ID: "JOURNALONLY", TokensComplete: true, Usage: &llm.Usage{TotalTokens: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginUsageAttempt("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkUsageNotDispatched("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Join(session.Dir(), store.OutputID())
	store.Close()

	// Reopen automatically clears NOTSENTID marker + note and records durable audit evidence.
	reopened, err := session.Open("marker-evidence", session.OpenOptions{Workspace: root, Existing: true})
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()

	// Journal-only ID without marker history must fail with os.ErrNotExist.
	var stdout, stderr bytes.Buffer
	err = usageRepair([]string{"--session", "marker-evidence", "--root", root, "--quarantine", filepath.Join(familyDir, "usage-pending-JOURNALONLY")}, &stdout, &stderr)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal-only marker returned %v, want os.ErrNotExist", err)
	}

	// Real not-dispatched marker that was auto-reconciled on open must report already absent.
	stdout.Reset()
	stderr.Reset()
	err = usageRepair([]string{"--session", "marker-evidence", "--root", root, "--quarantine", filepath.Join(familyDir, "usage-pending-NOTSENTID")}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("auto-reconciled marker failed: %v\n%s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), "quarantined") || !strings.Contains(stdout.String(), "already absent") {
		t.Fatalf("unexpected output for auto-reconciled marker: %s", stdout.String())
	}
}

func TestInvalidQuarantinePlanNotLabeledResumableInList(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("bad-plan-list", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Join(session.Dir(), store.OutputID())
	store.Close()

	if err := os.MkdirAll(familyDir, 0700); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(familyDir, "usage-quarantine-pending.json")
	if err := os.WriteFile(planPath, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "bad-plan-list", "--root", root, "--list"}, &stdout, &stderr); err != nil {
		t.Fatalf("--list failed on corrupt plan: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "invalid_quarantine_plan") || !strings.Contains(out, planPath) {
		t.Fatalf("missing invalid_quarantine_plan in --list output: %s", out)
	}
	if strings.Contains(out, "resumes and finalizes") {
		t.Fatalf("--list falsely claimed corrupt plan can be resumed: %s", out)
	}
}

func TestOversizedUnterminatedLineListRepairCommandSucceeds(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	store, err := session.Open("oversized-unterm-cli", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordUsage(session.UsageAttempt{
		ID:      "FIRSTID",
		Request: llm.RequestTrace{ID: "FIRSTID", TokensComplete: true, Usage: &llm.Usage{TotalTokens: 10}},
	}); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(session.Dir(), store.OutputID(), "usage.jsonl")
	store.Close()

	f, err := os.OpenFile(journalPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", 70*1024)); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "oversized-unterm-cli", "--root", root, "--list"}, &stdout, &stderr); err != nil {
		t.Fatalf("--list failed: %v\n%s", err, stderr.String())
	}
	listOut := stdout.String()
	if !strings.Contains(listOut, "damaged_journal") || !strings.Contains(listOut, "--quarantine <artifact>") {
		t.Fatalf("unexpected --list output for 70 KiB unterminated line: %s", listOut)
	}
	var artifact string
	for _, line := range strings.Split(listOut, "\n") {
		if strings.Contains(line, "\tdamaged_journal\t") {
			artifact = strings.SplitN(line, "\t", 2)[0]
		}
	}
	if artifact != journalPath {
		t.Fatalf("extracted artifact=%q, want %q", artifact, journalPath)
	}

	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "oversized-unterm-cli", "--root", root, "--quarantine", artifact}, &stdout, &stderr); err != nil {
		t.Fatalf("quarantine emitted by --list failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "quarantined "+artifact) || !strings.Contains(stdout.String(), "carried forward 1 attempt(s), 10 tokens") {
		t.Fatalf("unexpected quarantine output: %s", stdout.String())
	}
}

func TestSiblingAuditSessionDoesNotBlockExplicitReconcile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	sibling, err := session.Open("sibling-audit", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	sibling.Close()

	store, err := session.Open("sibling", session.OpenOptions{Workspace: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BeginUsageAttempt("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkUsageNotDispatched("NOTSENTID"); err != nil {
		t.Fatal(err)
	}
	familyDir := filepath.Join(session.Dir(), store.OutputID())
	store.Close()

	var stdout, stderr bytes.Buffer
	if err := usageRepair([]string{"--session", "sibling", "--root", root, "--reconcile"}, &stdout, &stderr); err != nil {
		t.Fatalf("--reconcile blocked by sibling-audit session: %v\n%s", err, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if err := usageRepair([]string{"--session", "sibling", "--root", root, "--quarantine", filepath.Join(familyDir, "usage-pending-NOTSENTID")}, &stdout, &stderr); err != nil {
		t.Fatalf("idempotent quarantine after sibling reconcile failed: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "already absent") {
		t.Fatalf("expected already absent, got: %s", stdout.String())
	}
}
