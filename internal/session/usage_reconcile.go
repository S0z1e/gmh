package session

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"minimalharness/internal/workspace"
)

const (
	usageReconcileDir         = "usage-reconcile"
	usageReconcileHistoryFile = "usage-reconciled.jsonl"
	usageQuarantineDir        = "usage-quarantine"
	usageQuarantinePlanFile   = "usage-quarantine-pending.json"
	maxQuarantinePlanBytes    = 4 << 20
	usageStateCommitted       = "committed"
	usageStateNotDispatched   = "not_dispatched"
	usageStateUnknown         = "unknown"
	usageRepairQuarantine     = "quarantine"
	usageRepairClearMarker    = "clear_marker"
	UsageRepairQuarantine     = usageRepairQuarantine
)

// UsageArtifact is one durable file that still blocks complete metering.
type UsageArtifact struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// UsageRepairOptions configures RepairUsageWithOptions.
type UsageRepairOptions struct {
	// ForceHealthy overrides the refusal to quarantine a usage journal that
	// loads cleanly. Overrides are audited.
	ForceHealthy bool
}

// UsageReconciliation is the audited result of matching pending markers to the
// journal. Committed means the attempt is in the ledger. NotDispatched means
// the marker was created and removed before any provider request. Unknown means
// the marker may still represent real usage and must not be deleted.
type UsageReconciliation struct {
	SessionID          string             `json:"session_id"`
	RecordedAt         time.Time          `json:"recorded_at"`
	States             map[string]string  `json:"states"`
	Cleared            []string           `json:"cleared,omitempty"`
	Quarantined        []string           `json:"quarantined,omitempty"`
	Artifacts          []UsageArtifact    `json:"artifacts,omitempty"`
	RecoveryGap        bool               `json:"recovery_gap"`
	ChainSequences     int64              `json:"chain_sequences"`
	CarryForward       *UsageCarryForward `json:"carry_forward,omitempty"`
	HealthyOverride    bool               `json:"healthy_override,omitempty"`
	LowerBoundAccepted bool               `json:"lower_bound_accepted,omitempty"`
	RecoveredPriorPlan bool               `json:"-"`
}

func (s *Store) quarantinePathLocked() string {
	return filepath.Join(filepath.Dir(s.usagePathLocked()), usageQuarantineDir)
}

// InspectUsageRecovery returns the current reconciliation report and recorded
// totals for an existing session without acquiring a writer lease or modifying
// any files on disk. It works on healthy, gap, and damaged journals.
func InspectUsageRecovery(id, root string) (UsageReconciliation, UsageTotals, error) {
	if err := ValidateSessionID(id); err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	canonical, err := canonicalSessionID(id)
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	id = canonical
	identity, err := workspace.Identify(root)
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	repo := repositoryIdentity(identity.Path)
	path := filepath.Join(Dir(), id+".jsonl")
	header, err := readArtifactHeader(path)
	if os.IsNotExist(err) {
		return UsageReconciliation{}, UsageTotals{}, fmt.Errorf("unknown session %q", id)
	}
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	if err := checkBinding(header, identity, repo); err != nil {
		return UsageReconciliation{}, UsageTotals{}, fmt.Errorf("session %q: %w", id, err)
	}
	s := &Store{ID: id, Path: path, header: header}
	return s.inspectUsageRecoveryLocked(false)
}

// UsageRecovery identifies every persistent artifact that keeps RecoveryGap set.
// It inspects live disk state without mutating artifacts and returns a
// structured report even when the usage journal is damaged.
func (s *Store) UsageRecovery() (UsageReconciliation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return UsageReconciliation{}, os.ErrClosed
	}
	report, _, err := s.inspectUsageRecoveryLocked(true)
	if err != nil {
		return UsageReconciliation{}, err
	}
	return report, nil
}

func (s *Store) missingUsageJournalArtifactLocked() (UsageArtifact, bool, error) {
	planAssess, planErr := s.readPendingQuarantinePlanReadOnlyLocked()
	if planErr == nil && planAssess.exists && planAssess.resumable && planAssess.plan.CarryForward != nil {
		return UsageArtifact{}, false, nil
	}
	tip, tipExists, tipErr := s.readUsageChainTipLocked()
	if tipErr != nil && !errors.Is(tipErr, errInvalidUsageChainState) {
		return UsageArtifact{}, false, tipErr
	}
	if errors.Is(tipErr, errInvalidUsageChainState) || (tipExists && (tip.Sequence > 0 || tip.HeaderDigest != "")) {
		return UsageArtifact{
			Path:   s.usageChainPathLocked(),
			Kind:   "missing_journal",
			Reason: "usage journal missing while usage-chain.json records prior chain state",
		}, true, nil
	}
	return UsageArtifact{}, false, nil
}

func (s *Store) inspectUsageRecoveryLocked(includeSessionMemory bool) (UsageReconciliation, UsageTotals, error) {
	planAssess, planErr := s.readPendingQuarantinePlanReadOnlyLocked()
	skipChainTip := planErr == nil && planAssess.exists && planAssess.resumable && planAssess.plan.CarryForward != nil
	journal, exists, err := s.readUsageJournalWithOptionsLocked(skipChainTip)
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	if !exists {
		hasMessages, msgErr := s.transcriptHasMessagesLocked()
		if msgErr != nil && !os.IsNotExist(msgErr) {
			return UsageReconciliation{}, UsageTotals{}, msgErr
		}
		journal.totals.LegacyHistory = hasMessages
	}
	if skipChainTip && !exists {
		journal.totals.LegacyHistory = journal.totals.LegacyHistory || planAssess.plan.LegacyHistory
		if journal.carryForward == nil {
			journal.carryForward = planAssess.plan.CarryForward
			_ = journal.totals.addCarryForward(planAssess.plan.CarryForward)
		}
	}
	pending, err := s.pendingUsageIDsLocked()
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	backups, err := recoveryBackups(s.usagePathLocked())
	if os.IsNotExist(err) {
		backups, err = nil, nil
	}
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	var missingArt UsageArtifact
	var hasMissing bool
	if !exists {
		missingArt, hasMissing, err = s.missingUsageJournalArtifactLocked()
		if err != nil {
			return UsageReconciliation{}, UsageTotals{}, err
		}
	} else if !skipChainTip && len(pending) == 0 && !journal.damaged && !journal.recoverableTornTail && !journal.hasHeader && !journal.hasNonHeader {
		tip, tipExists, tipErr := s.readUsageChainTipLocked()
		if tipErr != nil && !errors.Is(tipErr, errInvalidUsageChainState) {
			return UsageReconciliation{}, UsageTotals{}, tipErr
		}
		if tipExists && (tip.Sequence > 0 || tip.HeaderDigest != "") {
			journal.damaged = true
			journal.damageReason = "usage journal was truncated"
		}
	}
	noteIDs, err := s.listNotDispatchedNotesLocked()
	if err != nil {
		return UsageReconciliation{}, UsageTotals{}, err
	}
	planCommitted := map[string]bool{}
	if planErr == nil && planAssess.exists && planAssess.resumable {
		for _, id := range planAssess.plan.CommittedIDs {
			planCommitted[id] = true
		}
	}
	states := map[string]string{}
	for id := range pending {
		if journal.ids[id] || planCommitted[id] {
			states[id] = usageStateCommitted
			continue
		}
		noted, err := s.notDispatchedUsageLocked(id)
		if err != nil {
			return UsageReconciliation{}, UsageTotals{}, err
		}
		if noted {
			states[id] = usageStateNotDispatched
			continue
		}
		states[id] = usageStateUnknown
	}
	if includeSessionMemory {
		for _, id := range s.usageCommitted {
			if _, seen := states[id]; !seen {
				states[id] = usageStateCommitted
			}
		}
		for _, id := range s.usageNotDispatched {
			if _, seen := states[id]; !seen {
				states[id] = usageStateNotDispatched
			}
		}
	}
	for _, id := range noteIDs {
		if states[id] == "" {
			states[id] = usageStateNotDispatched
		}
	}
	report := UsageReconciliation{
		SessionID:          s.ID,
		RecordedAt:         time.Now().UTC(),
		States:             states,
		ChainSequences:     journal.sequences,
		CarryForward:       journal.carryForward,
		LowerBoundAccepted: journal.totals.LowerBoundBaselineReady(),
	}
	for id, state := range states {
		if state != usageStateUnknown {
			continue
		}
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path:   filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+id),
			Kind:   "pending_marker",
			Reason: "unmatched crash or discontinuity marker; usage may have been spent",
		})
	}
	for _, path := range backups {
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path:   path,
			Kind:   "recovery_backup",
			Reason: "torn tail retained as evidence; RecoveryGap stays until quarantine",
		})
	}
	if planErr != nil || (planAssess.exists && !planAssess.resumable && !planAssess.rollbackOnly) {
		reason := planAssess.invalidReason
		if planErr != nil {
			reason = planErr.Error()
		}
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path:   s.quarantinePlanPathLocked(),
			Kind:   "invalid_quarantine_plan",
			Reason: reason,
		})
	} else if planAssess.exists && planAssess.rollbackOnly {
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path:   s.quarantinePlanPathLocked(),
			Kind:   "pending_quarantine_rollback",
			Reason: fmt.Sprintf("interrupted quarantine of %s before move; next open or --reconcile rolls back the staged plan and leaves the artifact in place", planAssess.plan.Artifact),
		})
	} else if planAssess.exists {
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path:   s.quarantinePlanPathLocked(),
			Kind:   "pending_quarantine_plan",
			Reason: fmt.Sprintf("interrupted quarantine of %s pending completion on next open or repair", planAssess.plan.Artifact),
		})
	}
	if hasMissing {
		report.Artifacts = append(report.Artifacts, missingArt)
	}
	report.Artifacts = s.appendJournalArtifact(report.Artifacts, journal)
	slices.SortFunc(report.Artifacts, func(a, b UsageArtifact) int { return strings.Compare(a.Path, b.Path) })
	report.RecoveryGap = len(report.Artifacts) > 0
	journal.totals.RecoveryGap = report.RecoveryGap
	return report, journal.totals, nil
}

// ReconcileUsage clears markers whose journal record is already committed and
// records an explicit state for every other marker. It never deletes a marker
// that might represent a request the journal does not contain.
func (s *Store) ReconcileUsage() (UsageReconciliation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return UsageReconciliation{}, os.ErrClosed
	}
	if s.usageWriteFailed {
		if err := s.reopenUsageAfterWriteFailureLocked(); err != nil && !errors.Is(err, errUsageDamaged) {
			return UsageReconciliation{}, err
		}
	}
	if err := s.loadUsageLocked(); err != nil && !errors.Is(err, errUsageDamaged) {
		return UsageReconciliation{}, err
	}
	return s.reconcileUsageLocked(usageRepairClearMarker)
}

func (s *Store) reconcileUsageLocked(action string) (UsageReconciliation, error) {
	journal, exists, err := s.readUsageJournalWithExistenceLocked()
	if err != nil {
		return UsageReconciliation{}, err
	}
	pending, err := s.pendingUsageIDsLocked()
	if err != nil {
		return UsageReconciliation{}, err
	}
	backups, err := recoveryBackups(s.usagePathLocked())
	if os.IsNotExist(err) {
		backups, err = nil, nil
	}
	if err != nil {
		return UsageReconciliation{}, err
	}
	states := map[string]string{}
	var cleared []string
	var committedToClear []string
	var notDispatchedToClear []string
	var orphanNotesToClear []string
	for id := range pending {
		if journal.ids[id] {
			states[id] = usageStateCommitted
			committedToClear = append(committedToClear, id)
			cleared = append(cleared, id)
			continue
		}
		noted, err := s.notDispatchedUsageLocked(id)
		if err != nil {
			return UsageReconciliation{}, err
		}
		if noted {
			states[id] = usageStateNotDispatched
			notDispatchedToClear = append(notDispatchedToClear, id)
			cleared = append(cleared, id)
			continue
		}
		states[id] = usageStateUnknown
	}
	for _, id := range s.usageCommitted {
		if _, seen := states[id]; seen {
			continue
		}
		states[id] = usageStateCommitted
		cleared = append(cleared, id)
	}
	for _, id := range s.usageNotDispatched {
		if _, seen := states[id]; seen {
			continue
		}
		states[id] = usageStateNotDispatched
		cleared = append(cleared, id)
	}
	noteIDs, err := s.listNotDispatchedNotesLocked()
	if err != nil {
		return UsageReconciliation{}, err
	}
	for _, id := range noteIDs {
		if states[id] == "" {
			states[id] = usageStateNotDispatched
			cleared = append(cleared, id)
		}
		orphanNotesToClear = append(orphanNotesToClear, id)
	}
	slices.Sort(cleared)
	report := UsageReconciliation{
		SessionID: s.ID, RecordedAt: time.Now().UTC(), States: states, Cleared: cleared,
		ChainSequences: journal.sequences, CarryForward: journal.carryForward,
		LowerBoundAccepted: journal.totals.LowerBoundBaselineReady(),
	}
	for id, state := range states {
		if state != usageStateUnknown {
			continue
		}
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path:   filepath.Join(filepath.Dir(s.usagePathLocked()), usagePendingPrefix+id),
			Kind:   "pending_marker",
			Reason: "unmatched crash or discontinuity marker; usage may have been spent",
		})
	}
	for _, path := range backups {
		report.Artifacts = append(report.Artifacts, UsageArtifact{
			Path: path, Kind: "recovery_backup", Reason: "torn tail retained as evidence; RecoveryGap stays until quarantine",
		})
	}
	if !exists {
		missingArt, hasMissing, err := s.missingUsageJournalArtifactLocked()
		if err != nil {
			return UsageReconciliation{}, err
		}
		if hasMissing {
			report.Artifacts = append(report.Artifacts, missingArt)
		}
	}
	report.Artifacts = s.appendJournalArtifact(report.Artifacts, journal)
	slices.SortFunc(report.Artifacts, func(a, b UsageArtifact) int { return strings.Compare(a.Path, b.Path) })
	report.RecoveryGap = len(report.Artifacts) > 0
	if action == usageRepairClearMarker || len(committedToClear) > 0 || len(notDispatchedToClear) > 0 || len(orphanNotesToClear) > 0 {
		if err := s.recordReconciledHistoryLocked(action, states, cleared, nil, false); err != nil {
			return UsageReconciliation{}, err
		}
	}
	for _, id := range committedToClear {
		if err := s.clearPendingUsageLocked(id); err != nil {
			return UsageReconciliation{}, err
		}
		s.rememberCommitted(id)
	}
	for _, id := range notDispatchedToClear {
		if err := s.clearPendingUsageLocked(id); err != nil {
			return UsageReconciliation{}, err
		}
		if err := s.clearNotDispatchedUsageLocked(id); err != nil {
			return UsageReconciliation{}, err
		}
		s.rememberNotDispatched(id)
	}
	for _, id := range orphanNotesToClear {
		if err := s.clearNotDispatchedUsageLocked(id); err != nil {
			return UsageReconciliation{}, err
		}
		s.rememberNotDispatched(id)
	}
	s.usageRecovery = report
	s.usageTotals.RecoveryGap = report.RecoveryGap
	return report, nil
}

type usageJournalScan struct {
	ids                 map[string]bool
	totals              UsageTotals
	carryForward        *UsageCarryForward
	sequences           int64
	chainStarted        bool
	lastDigest          string
	headerDigest        string
	sawTipSequence      bool
	tipDigest           string
	hasHeader           bool
	hasNonHeader        bool
	damaged             bool
	tooLong             bool
	recoverableTornTail bool
	damageReason        string
}

func (s *Store) appendJournalArtifact(artifacts []UsageArtifact, journal usageJournalScan) []UsageArtifact {
	if journal.recoverableTornTail {
		return append(artifacts, UsageArtifact{
			Path:   s.usagePathLocked(),
			Kind:   "torn_tail",
			Reason: "unterminated trailing record; run usage-repair --reconcile to extract recovery_backup before quarantining",
		})
	}
	if journal.damaged {
		return append(artifacts, UsageArtifact{
			Path:   s.usagePathLocked(),
			Kind:   "damaged_journal",
			Reason: journal.damageReason,
		})
	}
	return artifacts
}

func scanUsageJournal(r io.Reader, onValid func(UsageAttempt) error) (usageJournalScan, error) {
	return scanUsageJournalWithTip(r, nil, onValid)
}

func scanUsageJournalWithTip(r io.Reader, tip *usageChainTip, onValid func(UsageAttempt) error) (usageJournalScan, error) {
	scan := usageJournalScan{ids: map[string]bool{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 64<<10)
	first := true
	var previous string
	var want int64 = 1
	var headerVerifiedTotals UsageTotals
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		record, chain, _, err := unwrapUsageRecord(line)
		if err != nil {
			scan.damaged = true
			scan.damageReason = err.Error()
			break
		}
		if err := linkUsageChain(chain, want, previous, scan.chainStarted); err != nil {
			scan.damaged = true
			scan.damageReason = err.Error()
			break
		}
		lineDigest := hashUsageRecord(append(append([]byte(nil), line...), '\n'))
		if first && tip != nil && tip.HeaderDigest != "" && lineDigest != tip.HeaderDigest {
			scan.damaged = true
			scan.damageReason = "usage journal header checksum mismatch"
			break
		}
		if chain != nil && tip != nil && tip.Sequence > 0 && chain.Sequence == tip.Sequence {
			if lineDigest != tip.Digest {
				scan.damaged = true
				scan.damageReason = fmt.Sprintf("usage journal checksum mismatch at sequence %d", tip.Sequence)
				scan.totals = headerVerifiedTotals
				scan.ids = map[string]bool{}
				scan.sequences = 0
				scan.lastDigest = ""
				scan.chainStarted = false
				break
			}
			scan.sawTipSequence = true
			scan.tipDigest = lineDigest
		}
		var a UsageAttempt
		if err := json.Unmarshal(record, &a); err != nil {
			scan.damaged = true
			scan.damageReason = "journal line is not valid JSON"
			break
		}
		if a.Version != 1 || (first && a.ID != "") || (!first && (a.ID == "" || a.Request.ID != a.ID)) {
			scan.damaged = true
			scan.damageReason = "invalid usage journal record"
			break
		}
		if first && (a.AcceptLowerBound || a.InvalidUsage || a.Request.Usage != nil || a.EstimateUSD != nil || a.ExactEstimateUSD != "") {
			scan.damaged = true
			scan.damageReason = "invalid usage journal header"
			break
		}
		if !first && (a.CarryForward != nil || a.LegacyHistory) {
			scan.damaged = true
			scan.damageReason = "invalid usage journal record"
			break
		}
		if !first && a.AcceptLowerBound && (a.Request.Usage != nil || a.EstimateUSD != nil || a.ExactEstimateUSD != "" || a.InvalidUsage) {
			scan.damaged = true
			scan.damageReason = "invalid usage acknowledgment record"
			break
		}
		if a.Request.Usage != nil && (!a.Request.Usage.Valid() || !scan.totals.Usage.CanAdd(*a.Request.Usage)) {
			scan.damaged = true
			scan.damageReason = "invalid or overflowing usage counters"
			break
		}
		if a.InvalidUsage && (a.Request.Usage != nil || a.EstimateUSD != nil || a.ExactEstimateUSD != "") {
			scan.damaged = true
			scan.damageReason = "invalid usage marker"
			break
		}
		nextTotals := scan.totals
		if err := nextTotals.add(a); err != nil {
			scan.damaged = true
			scan.damageReason = err.Error()
			break
		}
		scan.totals = nextTotals
		if chain != nil {
			scan.chainStarted = true
			previous = lineDigest
			scan.lastDigest = previous
			want = chain.Sequence + 1
			scan.sequences = chain.Sequence
		}
		if first {
			scan.hasHeader = true
			scan.headerDigest = lineDigest
			scan.carryForward = a.CarryForward
			headerVerifiedTotals = scan.totals
		} else {
			scan.hasNonHeader = true
			if !a.AcceptLowerBound && a.ID != "" {
				scan.ids[a.ID] = true
			}
		}
		if onValid != nil {
			if err := onValid(a); err != nil {
				return scan, err
			}
		}
		first = false
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			scan.damaged = true
			scan.tooLong = true
			scan.damageReason = "usage journal record exceeds 64 KiB limit"
			return scan, nil
		}
		return scan, err
	}
	if !scan.damaged {
		verifyUsageChainTip(&scan, tip)
	}
	return scan, nil
}

func verifyUsageChainTip(scan *usageJournalScan, tip *usageChainTip) {
	if tip == nil || !scan.hasHeader {
		return
	}
	if tip.HeaderDigest != "" && scan.headerDigest != tip.HeaderDigest {
		scan.damaged = true
		scan.damageReason = "usage journal header checksum mismatch"
		return
	}
	if tip.Sequence > 0 {
		if scan.sequences < tip.Sequence {
			scan.damaged = true
			scan.damageReason = fmt.Sprintf("usage journal truncated at sequence %d (expected at least %d)", scan.sequences, tip.Sequence)
			return
		}
		if !scan.sawTipSequence || scan.tipDigest != tip.Digest {
			scan.damaged = true
			scan.damageReason = fmt.Sprintf("usage journal checksum mismatch at sequence %d", tip.Sequence)
			return
		}
	}
}

func (s *Store) readUsageJournalLocked() (usageJournalScan, error) {
	scan, _, err := s.readUsageJournalWithExistenceLocked()
	return scan, err
}

func (s *Store) readUsageJournalWithExistenceLocked() (usageJournalScan, bool, error) {
	return s.readUsageJournalWithOptionsLocked(false)
}

func (s *Store) readUsageJournalWithOptionsLocked(skipChainTip bool) (usageJournalScan, bool, error) {
	f, err := s.openUsageReadOnlyLocked()
	if os.IsNotExist(err) {
		return usageJournalScan{ids: map[string]bool{}}, false, nil
	}
	if err != nil {
		return usageJournalScan{}, false, err
	}
	defer f.Close()
	var tip *usageChainTip
	var tipErr error
	if !skipChainTip {
		tip, _, tipErr = s.readUsageChainTipLocked()
		if tipErr != nil && !errors.Is(tipErr, errInvalidUsageChainState) {
			return usageJournalScan{}, true, tipErr
		}
	}
	scan, err := scanUsageJournalWithTip(f, tip, nil)
	if err != nil {
		return usageJournalScan{}, true, err
	}
	if tipErr != nil {
		if !scan.damaged {
			scan.damaged = true
			scan.damageReason = tipErr.Error()
		}
		return scan, true, nil
	}
	if scan.damaged {
		if !scan.tooLong {
			if _, seekErr := f.Seek(0, 0); seekErr == nil {
				if end, _, torn, tailErr := scanRecords(f, nil); tailErr == nil && torn {
					if _, seekErr := f.Seek(0, 0); seekErr == nil {
						prefixScan, prefixErr := scanUsageJournalWithTip(io.LimitReader(f, end), tip, nil)
						if prefixErr == nil && !prefixScan.damaged {
							prefixScan.recoverableTornTail = true
							if !prefixScan.hasHeader && !prefixScan.hasNonHeader && end > 0 {
								prefixScan.totals.LegacyHistory = true
							}
							return prefixScan, true, nil
						}
					}
				}
			}
		}
		return scan, true, nil
	}
	if !scan.hasHeader && !scan.hasNonHeader {
		if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
			scan.totals.LegacyHistory = true
		} else if !skipChainTip && tip != nil && (tip.Sequence > 0 || tip.HeaderDigest != "") {
			if pending, pErr := s.pendingUsageIDsLocked(); pErr == nil && len(pending) == 0 {
				scan.damaged = true
				scan.damageReason = "usage journal was truncated"
			}
		}
	}
	return scan, true, nil
}

// MarkUsageNotDispatched records that a pending marker was abandoned before
// any provider request. It writes the note and leaves the marker in place until
// reconciliation, so a crash cannot turn "about to dispatch" into a silent success.
func (s *Store) MarkUsageNotDispatched(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	if !validBackupID(id) {
		return fmt.Errorf("invalid pending usage identity")
	}
	familyRoot, _, err := s.openUsageFamilyRootLocked(true)
	if err != nil {
		return err
	}
	defer familyRoot.Close()
	reconcileRoot, err := openSessionChildDirRoot(familyRoot, usageReconcileDir, true)
	if err != nil {
		return err
	}
	defer reconcileRoot.Close()
	return writePrivateJSONInRoot(reconcileRoot, id+".json", map[string]string{
		"id": id, "state": usageStateNotDispatched,
	})
}

func readNotDispatchedNoteInRoot(reconcileRoot *os.Root, id string) (bool, error) {
	name := id + ".json"
	info, err := checkRootRegularOrMissing(reconcileRoot, name, "reconcile note")
	if err != nil || info == nil {
		return false, err
	}
	f, err := reconcileRoot.OpenFile(name, os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return false, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 4096+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return false, errors.Join(readErr, closeErr)
	}
	if len(data) > 4096 {
		return false, fmt.Errorf("reconcile note %s exceeds size limit", name)
	}
	var note struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(data, &note); err != nil {
		return false, err
	}
	return note.ID == id && note.State == usageStateNotDispatched, nil
}

func (s *Store) notDispatchedUsageLocked(id string) (bool, error) {
	if !validBackupID(id) {
		return false, nil
	}
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer familyRoot.Close()
	reconcileRoot, err := openSessionChildDirRoot(familyRoot, usageReconcileDir, false)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer reconcileRoot.Close()
	return readNotDispatchedNoteInRoot(reconcileRoot, id)
}

func (s *Store) clearNotDispatchedUsageLocked(id string) error {
	if !validBackupID(id) {
		return nil
	}
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer familyRoot.Close()
	reconcileRoot, err := openSessionChildDirRoot(familyRoot, usageReconcileDir, false)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer reconcileRoot.Close()
	if err := reconcileRoot.Remove(id + ".json"); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return syncRootDirectory(reconcileRoot)
}

func (s *Store) listNotDispatchedNotesLocked() ([]string, error) {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer familyRoot.Close()
	reconcileRoot, err := openSessionChildDirRoot(familyRoot, usageReconcileDir, false)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer reconcileRoot.Close()
	dirFile, err := reconcileRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(100001)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(entries) > 100000 {
		return nil, fmt.Errorf("too many reconcile notes")
	}
	var ids []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if !validBackupID(id) {
			continue
		}
		noted, err := readNotDispatchedNoteInRoot(reconcileRoot, id)
		if err != nil {
			return nil, err
		}
		if noted {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// RepairUsage quarantines backups and damaged journals, or a named unknown
// marker, without deleting the bytes. Quarantine is the only path that clears
// RecoveryGap for evidence that is not already in the journal.
func (s *Store) RepairUsage(action, artifact string) (UsageReconciliation, error) {
	return s.RepairUsageWithOptions(action, artifact, UsageRepairOptions{})
}

// RepairUsageWithOptions behaves like RepairUsage with explicit repair options
// such as ForceHealthy to quarantine a journal that loads cleanly.
func (s *Store) RepairUsageWithOptions(action, artifact string, opts UsageRepairOptions) (UsageReconciliation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return UsageReconciliation{}, os.ErrClosed
	}
	switch action {
	case usageRepairQuarantine:
		if s.recoveredQuarantine != nil && len(s.recoveredQuarantine.Quarantined) > 0 && filepath.Clean(s.recoveredQuarantine.Quarantined[0]) == filepath.Clean(artifact) {
			report := *s.recoveredQuarantine
			s.recoveredQuarantine = nil
			return report, nil
		}
		pendingReport, recovered, err := s.recoverPendingQuarantineLocked()
		if err != nil {
			return UsageReconciliation{}, err
		}
		if recovered && len(pendingReport.Quarantined) > 0 && filepath.Clean(pendingReport.Quarantined[0]) == filepath.Clean(artifact) {
			return pendingReport, nil
		}
		if err := s.loadUsageAfterRecoveryLocked(); err != nil && !errors.Is(err, errUsageDamaged) {
			return UsageReconciliation{}, err
		}
		plan, planPath, staged, err := s.stageQuarantineLocked(artifact, opts)
		if err != nil {
			return UsageReconciliation{}, err
		}
		if !staged {
			clean, base, _ := s.validateUsageArtifactPathLocked(artifact)
			handled, checkErr := s.artifactPreviouslyHandledLocked(clean, base)
			if checkErr != nil {
				return UsageReconciliation{}, checkErr
			}
			if !handled {
				return UsageReconciliation{}, fmt.Errorf("usage artifact %s does not exist: %w", clean, os.ErrNotExist)
			}
			report, err := s.reconcileUsageLocked(action)
			if err != nil {
				return UsageReconciliation{}, err
			}
			s.usageRecovery = report
			if err := s.recordReconciledHistoryLocked(action, report.States, report.Cleared, report.Quarantined, report.HealthyOverride); err != nil {
				return UsageReconciliation{}, err
			}
			return report, nil
		}
		if err := s.executeQuarantineMovesLocked(plan); err != nil {
			return UsageReconciliation{}, err
		}
		familyRoot, _, err := s.openUsageFamilyRootLocked(false)
		if err != nil {
			return UsageReconciliation{}, err
		}
		defer familyRoot.Close()
		report, _, err := s.finishQuarantineLocked(familyRoot, plan, planPath, false)
		return report, err
	default:
		return UsageReconciliation{}, fmt.Errorf("unknown usage repair %q; use %s", action, usageRepairQuarantine)
	}
}

var errUsageDamaged = errors.New("usage journal is damaged")

// ErrUsageDamaged is a journal whose records cannot be trusted. The error
// text also names the file and the quarantine command.
var ErrUsageDamaged = errUsageDamaged

func (s *Store) damagedJournal(reason string) error {
	return errors.Join(ErrUsageDamaged, BlockingUsageError([]UsageArtifact{{
		Path: s.usagePathLocked(), Kind: "damaged_journal", Reason: reason,
	}}))
}

type pendingUsageQuarantine struct {
	Version         int                `json:"version"`
	Artifact        string             `json:"artifact"`
	Source          string             `json:"source"`
	Dest            string             `json:"dest"`
	StagedHeader    string             `json:"staged_header,omitempty"`
	LegacyHistory   bool               `json:"legacy_history,omitempty"`
	HealthyOverride bool               `json:"healthy_override,omitempty"`
	CarryForward    *UsageCarryForward `json:"carry_forward,omitempty"`
	CommittedIDs    []string           `json:"committed_ids,omitempty"`
}

func (s *Store) quarantinePlanPathLocked() string {
	return filepath.Join(filepath.Dir(s.usagePathLocked()), usageQuarantinePlanFile)
}

func (s *Store) validateUsageArtifactPathLocked(artifact string) (clean, base string, err error) {
	if artifact == "" {
		return "", "", fmt.Errorf("quarantine needs the artifact path named by the strict error")
	}
	clean = filepath.Clean(artifact)
	family := filepath.Dir(s.usagePathLocked())
	rel, relErr := filepath.Rel(family, clean)
	if relErr != nil || rel == "." || rel == ".." || strings.Contains(rel, string(os.PathSeparator)) {
		return "", "", fmt.Errorf("artifact %s is outside this session usage family", artifact)
	}
	base = filepath.Base(clean)
	allowed := base == "usage.jsonl" || base == usageChainStateFile || strings.HasPrefix(base, usagePendingPrefix) || strings.Contains(base, ".jsonl-torn-")
	if !allowed || strings.Contains(base, "..") {
		return "", "", fmt.Errorf("artifact %s is not a usage journal, marker, or recovery backup", artifact)
	}
	return clean, base, nil
}

func openSessionChildDirRoot(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must be a directory without symlinks", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		child.Close()
		return nil, fmt.Errorf("%s directory changed while opening", name)
	}
	return child, nil
}

func (s *Store) openUsageFamilyRootLocked(create bool) (*os.Root, string, error) {
	sessionsRoot, err := os.OpenRoot(Dir())
	if err != nil {
		return nil, "", err
	}
	defer sessionsRoot.Close()
	familyPath := filepath.Dir(s.usagePathLocked())
	familyName := filepath.Base(familyPath)
	if create {
		if err := sessionsRoot.Mkdir(familyName, 0700); err != nil && !os.IsExist(err) {
			return nil, "", err
		}
		if err := syncRecoveryDirectory(Dir()); err != nil {
			return nil, "", err
		}
	}
	familyRoot, err := openSessionChildDirRoot(sessionsRoot, familyName, false)
	if err != nil {
		return nil, "", err
	}
	return familyRoot, familyPath, nil
}

func checkRootRegularOrMissing(root *os.Root, name, label string) (os.FileInfo, error) {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %s is not a regular file", label, name)
	}
	return info, nil
}

func carryForwardMatches(got, want *UsageCarryForward) bool {
	if got == nil || want == nil {
		return got == want
	}
	return got.QuarantinedFile == want.QuarantinedFile &&
		got.Attempts == want.Attempts &&
		got.InvalidAttempts == want.InvalidAttempts &&
		got.UnreportedAttempts == want.UnreportedAttempts &&
		got.PartialAttempts == want.PartialAttempts &&
		got.PricedAttempts == want.PricedAttempts &&
		got.RejectedAttempts == want.RejectedAttempts &&
		got.TransientAttempts == want.TransientAttempts &&
		got.Usage.PromptTokens == want.Usage.PromptTokens &&
		got.Usage.CompletionTokens == want.Usage.CompletionTokens &&
		got.Usage.TotalTokens == want.Usage.TotalTokens &&
		got.EstimateUSD == want.EstimateUSD &&
		got.ExactEstimateUSD == want.ExactEstimateUSD &&
		got.LowerBound == want.LowerBound &&
		got.LowerBoundAccepted == want.LowerBoundAccepted &&
		got.HealthyOverride == want.HealthyOverride
}

func verifyReplacementJournalHeader(root *os.Root, name string, plan pendingUsageQuarantine) (bool, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, fmt.Errorf("replacement journal %s must be a regular file", name)
	}
	if err := checkTranscriptLinks(f); err != nil {
		return false, err
	}
	scan, err := scanUsageJournal(f, nil)
	if err != nil {
		return false, err
	}
	if scan.damaged || !scan.hasHeader {
		return false, nil
	}
	return scan.totals.LegacyHistory == plan.LegacyHistory && carryForwardMatches(scan.carryForward, plan.CarryForward), nil
}

func marshalPrivateJSON(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if len(data) > maxQuarantinePlanBytes {
		return nil, fmt.Errorf("pending quarantine metadata exceeds %d-byte limit", maxQuarantinePlanBytes)
	}
	return data, nil
}

func writePrivateJSONBytesInRootNoRename(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = root.Remove(name)
		return errors.Join(writeErr, syncErr, closeErr)
	}
	return nil
}

func writePrivateJSONInRootNoRename(root *os.Root, name string, v any) error {
	data, err := marshalPrivateJSON(v)
	if err != nil {
		return err
	}
	return writePrivateJSONBytesInRootNoRename(root, name, data)
}

func writePrivateJSONInRoot(root *os.Root, name string, v any) error {
	data, err := marshalPrivateJSON(v)
	if err != nil {
		return err
	}
	temp := name + ".tmp-" + rand.Text()
	if err := writePrivateJSONBytesInRootNoRename(root, temp, data); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		_ = root.Remove(temp)
		return err
	}
	return syncRootDirectory(root)
}

func (s *Store) validatePendingQuarantineLocked(familyRoot *os.Root, plan pendingUsageQuarantine) error {
	if plan.Version != 1 || plan.Artifact == "" || plan.Source == "" || plan.Dest == "" {
		return fmt.Errorf("invalid pending quarantine plan")
	}
	cleanSource, base, err := s.validateUsageArtifactPathLocked(plan.Source)
	if err != nil || cleanSource != plan.Source {
		return fmt.Errorf("invalid pending quarantine source path: %s", plan.Source)
	}
	cleanArtifact, _, err := s.validateUsageArtifactPathLocked(plan.Artifact)
	if err != nil || cleanArtifact != cleanSource {
		return fmt.Errorf("invalid pending quarantine artifact path: %s", plan.Artifact)
	}
	destDir := s.quarantinePathLocked()
	cleanDest := filepath.Clean(plan.Dest)
	relDest, relErr := filepath.Rel(destDir, cleanDest)
	if cleanDest != plan.Dest || relErr != nil || relDest == "." || relDest == ".." || strings.Contains(relDest, string(os.PathSeparator)) || !strings.HasSuffix(filepath.Base(cleanDest), "-"+base) {
		return fmt.Errorf("invalid pending quarantine destination path: %s", plan.Dest)
	}
	if _, err := checkRootRegularOrMissing(familyRoot, base, "quarantine source"); err != nil {
		return err
	}
	qRoot, err := openSessionChildDirRoot(familyRoot, usageQuarantineDir, false)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if qRoot != nil {
		defer qRoot.Close()
		if _, err := checkRootRegularOrMissing(qRoot, filepath.Base(cleanDest), "quarantine destination"); err != nil {
			return err
		}
	}
	if base == "usage.jsonl" || base == usageChainStateFile {
		family := filepath.Dir(s.usagePathLocked())
		cleanStaged := filepath.Clean(plan.StagedHeader)
		relStaged, relErr := filepath.Rel(family, cleanStaged)
		stagedBase := filepath.Base(cleanStaged)
		nonce := strings.TrimPrefix(stagedBase, "usage.jsonl.tmp-")
		if plan.StagedHeader == "" || cleanStaged != plan.StagedHeader || relErr != nil || relStaged == "." || relStaged == ".." || strings.Contains(relStaged, string(os.PathSeparator)) || !strings.HasPrefix(stagedBase, "usage.jsonl.tmp-") || !validBackupID(nonce) {
			return fmt.Errorf("invalid pending quarantine staged header path: %s", plan.StagedHeader)
		}
		if _, err := checkRootRegularOrMissing(familyRoot, stagedBase, "staged header"); err != nil {
			return err
		}
		if plan.CarryForward == nil {
			return fmt.Errorf("pending journal quarantine plan missing carry-forward data")
		}
		if err := plan.CarryForward.validate(); err != nil {
			return err
		}
		if plan.CarryForward.QuarantinedFile != plan.Dest {
			return fmt.Errorf("pending quarantine carry-forward destination mismatch")
		}
	} else {
		if plan.StagedHeader != "" || plan.CarryForward != nil {
			return fmt.Errorf("unexpected staged header or carry-forward on non-journal quarantine plan")
		}
	}
	return nil
}

func (s *Store) stageQuarantineLocked(artifact string, opts UsageRepairOptions) (pendingUsageQuarantine, string, bool, error) {
	clean, base, err := s.validateUsageArtifactPathLocked(artifact)
	if err != nil {
		return pendingUsageQuarantine{}, "", false, err
	}
	familyRoot, family, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return pendingUsageQuarantine{}, "", false, nil
	}
	if err != nil {
		return pendingUsageQuarantine{}, "", false, err
	}
	defer familyRoot.Close()
	if qRoot, qErr := openSessionChildDirRoot(familyRoot, usageQuarantineDir, false); qErr != nil && !os.IsNotExist(qErr) {
		return pendingUsageQuarantine{}, "", false, qErr
	} else if qRoot != nil {
		qRoot.Close()
	}
	info, err := checkRootRegularOrMissing(familyRoot, base, "artifact")
	if err != nil {
		return pendingUsageQuarantine{}, "", false, err
	}
	if info == nil {
		return pendingUsageQuarantine{}, "", false, nil
	}
	destDir := s.quarantinePathLocked()
	dest := filepath.Join(destDir, time.Now().UTC().Format("20060102T150405.000000000Z")+"-"+rand.Text()+"-"+base)
	plan := pendingUsageQuarantine{
		Version:  1,
		Artifact: artifact,
		Source:   clean,
		Dest:     dest,
	}
	if base == usageChainStateFile {
		usageInfo, usageErr := checkRootRegularOrMissing(familyRoot, "usage.jsonl", "usage journal")
		if usageErr != nil {
			return pendingUsageQuarantine{}, "", false, usageErr
		}
		if usageInfo != nil {
			handled, checkErr := s.artifactPreviouslyHandledLocked(clean, base)
			view, viewErr := s.readUsageJournalLocked()
			if checkErr == nil && handled && viewErr == nil && !view.damaged {
				return pendingUsageQuarantine{}, "", false, nil
			}
			return pendingUsageQuarantine{}, "", false, fmt.Errorf("cannot quarantine %s while usage.jsonl exists; quarantine %s instead", clean, s.usagePathLocked())
		}
		legacyHistory := false
		if hasMsgs, msgErr := s.transcriptHasMessagesLocked(); msgErr == nil && hasMsgs {
			legacyHistory = true
		}
		cf := &UsageCarryForward{
			QuarantinedFile: dest,
			QuarantinedAt:   time.Now().UTC(),
			LowerBound:      true,
			DamageReason:    "usage journal missing while usage-chain.json recorded prior chain state",
		}
		header := UsageAttempt{
			Version:       1,
			LegacyHistory: legacyHistory,
			CarryForward:  cf,
		}
		headerBytes, err := json.Marshal(header)
		if err != nil {
			return pendingUsageQuarantine{}, "", false, err
		}
		if len(headerBytes) >= 64<<10 {
			return pendingUsageQuarantine{}, "", false, fmt.Errorf("carry-forward header exceeds 64 KiB journal record limit")
		}
		stagedBase := "usage.jsonl.tmp-" + rand.Text()
		if err := writePrivateJSONInRootNoRename(familyRoot, stagedBase, header); err != nil {
			return pendingUsageQuarantine{}, "", false, err
		}
		if err := syncRootDirectory(familyRoot); err != nil {
			_ = familyRoot.Remove(stagedBase)
			return pendingUsageQuarantine{}, "", false, err
		}
		plan.StagedHeader = filepath.Join(family, stagedBase)
		plan.LegacyHistory = legacyHistory
		plan.CarryForward = cf
	} else if base == "usage.jsonl" {
		view, err := s.readUsageJournalLocked()
		if err != nil {
			return pendingUsageQuarantine{}, "", false, err
		}
		if !view.damaged && !opts.ForceHealthy {
			return pendingUsageQuarantine{}, "", false, fmt.Errorf("%w: %s loads cleanly; pass --allow-healthy to override", ErrUsageHealthy, clean)
		}
		legacyHistory := view.totals.LegacyHistory
		if !view.hasHeader {
			if hasMsgs, msgErr := s.transcriptHasMessagesLocked(); msgErr == nil && hasMsgs {
				legacyHistory = true
			}
		}
		estUSD, exactUSD, err := exactCostFields(view.totals.ExactCost())
		if err != nil {
			return pendingUsageQuarantine{}, "", false, err
		}
		healthyOverride := !view.damaged && opts.ForceHealthy
		cf := &UsageCarryForward{
			Usage:              view.totals.Usage,
			Attempts:           view.totals.Attempts,
			InvalidAttempts:    view.totals.InvalidAttempts,
			UnreportedAttempts: view.totals.UnreportedAttempts,
			PartialAttempts:    view.totals.PartialAttempts,
			PricedAttempts:     view.totals.PricedAttempts,
			RejectedAttempts:   view.totals.RejectedAttempts,
			TransientAttempts:  view.totals.TransientAttempts,
			TrailingTokenGaps:  view.totals.trailingTokenGaps,
			TrailingUnpriced:   view.totals.trailingUnpriced,
			EstimateUSD:        estUSD,
			ExactEstimateUSD:   exactUSD,
			QuarantinedFile:    dest,
			QuarantinedAt:      time.Now().UTC(),
			LowerBound:         view.damaged || view.totals.LowerBound,
			LowerBoundAccepted: !view.damaged && view.totals.LowerBoundBaselineReady(),
			HealthyOverride:    healthyOverride,
			DamageReason:       view.damageReason,
		}
		header := UsageAttempt{
			Version:       1,
			LegacyHistory: legacyHistory,
			CarryForward:  cf,
		}
		headerBytes, err := json.Marshal(header)
		if err != nil {
			return pendingUsageQuarantine{}, "", false, err
		}
		if len(headerBytes) >= 64<<10 {
			return pendingUsageQuarantine{}, "", false, fmt.Errorf("carry-forward header exceeds 64 KiB journal record limit")
		}
		stagedBase := base + ".tmp-" + rand.Text()
		if err := writePrivateJSONInRootNoRename(familyRoot, stagedBase, header); err != nil {
			return pendingUsageQuarantine{}, "", false, err
		}
		if err := syncRootDirectory(familyRoot); err != nil {
			_ = familyRoot.Remove(stagedBase)
			return pendingUsageQuarantine{}, "", false, err
		}
		plan.StagedHeader = filepath.Join(family, stagedBase)
		plan.LegacyHistory = legacyHistory
		plan.HealthyOverride = healthyOverride
		plan.CarryForward = cf
		pending, err := s.pendingUsageIDsLocked()
		if err != nil {
			_ = familyRoot.Remove(stagedBase)
			return pendingUsageQuarantine{}, "", false, err
		}
		for id := range pending {
			if view.ids[id] {
				plan.CommittedIDs = append(plan.CommittedIDs, id)
			}
		}
		slices.Sort(plan.CommittedIDs)
	}
	if err := writePrivateJSONInRoot(familyRoot, usageQuarantinePlanFile, plan); err != nil {
		if plan.StagedHeader != "" {
			_ = familyRoot.Remove(filepath.Base(plan.StagedHeader))
		}
		return pendingUsageQuarantine{}, "", false, err
	}
	return plan, s.quarantinePlanPathLocked(), true, nil
}

func (s *Store) executeQuarantineMovesLocked(plan pendingUsageQuarantine) error {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if err != nil {
		return err
	}
	defer familyRoot.Close()
	qRoot, err := openSessionChildDirRoot(familyRoot, usageQuarantineDir, true)
	if err != nil {
		return err
	}
	defer qRoot.Close()
	qBefore, err := qRoot.Stat(".")
	if err != nil {
		return err
	}
	sourceBase := filepath.Base(plan.Source)
	destBase := filepath.Base(plan.Dest)
	if info, err := checkRootRegularOrMissing(familyRoot, sourceBase, "quarantine source"); err != nil {
		return err
	} else if info != nil {
		if err := familyRoot.Rename(sourceBase, filepath.Join(usageQuarantineDir, destBase)); err != nil {
			return err
		}
		qAfter, statErr := qRoot.Stat(".")
		if statErr != nil || !os.SameFile(qBefore, qAfter) {
			return fmt.Errorf("quarantine directory changed during move")
		}
		if _, err := qRoot.Lstat(destBase); err != nil {
			return fmt.Errorf("quarantined artifact missing from verified directory: %w", err)
		}
		if err := syncRootDirectory(qRoot); err != nil {
			return err
		}
	}
	if plan.StagedHeader != "" {
		stagedBase := filepath.Base(plan.StagedHeader)
		if info, err := checkRootRegularOrMissing(familyRoot, stagedBase, "staged header"); err != nil {
			return err
		} else if info != nil {
			if err := familyRoot.Rename(stagedBase, "usage.jsonl"); err != nil {
				return err
			}
			if err := syncRootDirectory(familyRoot); err != nil {
				return err
			}
		}
	} else {
		if err := syncRootDirectory(familyRoot); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) finishQuarantineLocked(familyRoot *os.Root, plan pendingUsageQuarantine, planPath string, holdingMgmt bool) (UsageReconciliation, bool, error) {
	if len(plan.CommittedIDs) > 0 {
		pending, err := s.pendingUsageIDsLocked()
		if err != nil {
			return UsageReconciliation{}, false, err
		}
		committedStates := make(map[string]string, len(plan.CommittedIDs))
		for _, id := range plan.CommittedIDs {
			committedStates[id] = usageStateCommitted
		}
		if err := s.recordReconciledHistoryLocked(usageRepairQuarantine, committedStates, plan.CommittedIDs, nil, false); err != nil {
			return UsageReconciliation{}, false, err
		}
		for _, id := range plan.CommittedIDs {
			s.rememberCommitted(id)
			if pending[id] {
				if err := s.clearPendingUsageLocked(id); err != nil {
					return UsageReconciliation{}, false, err
				}
			}
		}
	}
	if plan.CarryForward != nil {
		headerDigest, err := readUsageHeaderDigestInRoot(familyRoot, "usage.jsonl")
		if err != nil {
			return UsageReconciliation{}, false, err
		}
		if err := writeUsageChainTipInRoot(familyRoot, usageChainTip{
			Version:      1,
			Sequence:     0,
			HeaderDigest: headerDigest,
		}); err != nil {
			return UsageReconciliation{}, false, err
		}
	}
	s.usageLoaded = false
	s.usageInfo = nil
	s.usageTotals = UsageTotals{}
	s.usageChainSeq = 0
	s.usageChainDigest = ""
	s.usageChainHeaderDigest = ""
	if err := s.loadUsageAfterRecoveryLocked(); err != nil && !errors.Is(err, errUsageDamaged) {
		return UsageReconciliation{}, false, err
	}
	if plan.CarryForward != nil && (!carryForwardMatches(s.usageRecovery.CarryForward, plan.CarryForward) || s.usageTotals.LegacyHistory != plan.LegacyHistory) {
		return UsageReconciliation{}, false, fmt.Errorf("pending quarantine plan %s does not match loaded carry-forward baseline", planPath)
	}
	report, err := s.reconcileUsageLocked(usageRepairQuarantine)
	if err != nil {
		return UsageReconciliation{}, false, err
	}
	report.Quarantined = append(report.Quarantined, plan.Artifact)
	report.HealthyOverride = plan.HealthyOverride
	if plan.CarryForward != nil {
		report.CarryForward = plan.CarryForward
	}
	s.usageRecovery = report
	if err := s.auditUsageActionWithMgmtLocked(usageRepairQuarantine, report, holdingMgmt); err != nil {
		return UsageReconciliation{}, false, err
	}
	if err := s.recordReconciledHistoryLocked(usageRepairQuarantine, report.States, report.Cleared, report.Quarantined, report.HealthyOverride); err != nil {
		return UsageReconciliation{}, false, err
	}
	if err := familyRoot.Remove(usageQuarantinePlanFile); err != nil && !os.IsNotExist(err) {
		return UsageReconciliation{}, false, err
	}
	if err := syncRootDirectory(familyRoot); err != nil {
		return UsageReconciliation{}, false, err
	}
	return report, true, nil
}

func (s *Store) readAndValidatePendingQuarantineLocked(familyRoot *os.Root, planPath string) (pendingUsageQuarantine, bool, error) {
	info, err := checkRootRegularOrMissing(familyRoot, usageQuarantinePlanFile, "pending quarantine plan")
	if err != nil {
		return pendingUsageQuarantine{}, true, err
	}
	if info == nil {
		return pendingUsageQuarantine{}, false, nil
	}
	f, err := familyRoot.OpenFile(usageQuarantinePlanFile, os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return pendingUsageQuarantine{}, true, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxQuarantinePlanBytes+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return pendingUsageQuarantine{}, true, fmt.Errorf("read pending quarantine plan %s: %w", planPath, errors.Join(readErr, closeErr))
	}
	if len(data) > maxQuarantinePlanBytes {
		return pendingUsageQuarantine{}, true, fmt.Errorf("pending quarantine plan %s exceeds %d-byte limit", planPath, maxQuarantinePlanBytes)
	}
	var plan pendingUsageQuarantine
	if err := json.Unmarshal(data, &plan); err != nil {
		return pendingUsageQuarantine{}, true, fmt.Errorf("decode pending quarantine plan %s: %w", planPath, err)
	}
	if err := s.validatePendingQuarantineLocked(familyRoot, plan); err != nil {
		return pendingUsageQuarantine{}, true, fmt.Errorf("invalid pending quarantine plan %s: %w", planPath, err)
	}
	return plan, true, nil
}

type pendingQuarantineAssessment struct {
	plan           pendingUsageQuarantine
	exists         bool
	resumable      bool
	rollbackOnly   bool
	invalidReason  string
	sourceBase     string
	destBase       string
	srcInfo        os.FileInfo
	dstInfo        os.FileInfo
	replInfo       os.FileInfo
	stagedBase     string
	stagedInfo     os.FileInfo
	stagedValid    bool
	installedValid bool
}

func (s *Store) inspectPendingQuarantineLocked(familyRoot *os.Root, planPath string) (pendingQuarantineAssessment, error) {
	plan, exists, err := s.readAndValidatePendingQuarantineLocked(familyRoot, planPath)
	if !exists {
		return pendingQuarantineAssessment{}, nil
	}
	if err != nil {
		return pendingQuarantineAssessment{exists: true, invalidReason: err.Error()}, err
	}
	assess := pendingQuarantineAssessment{
		plan:       plan,
		exists:     true,
		sourceBase: filepath.Base(plan.Source),
		destBase:   filepath.Base(plan.Dest),
	}
	assess.srcInfo, err = checkRootRegularOrMissing(familyRoot, assess.sourceBase, "quarantine source")
	if err != nil {
		assess.invalidReason = err.Error()
		return assess, err
	}
	qRoot, err := openSessionChildDirRoot(familyRoot, usageQuarantineDir, false)
	if err != nil && !os.IsNotExist(err) {
		assess.invalidReason = err.Error()
		return assess, err
	}
	if qRoot != nil {
		defer qRoot.Close()
		assess.dstInfo, err = checkRootRegularOrMissing(qRoot, assess.destBase, "quarantine destination")
		if err != nil {
			assess.invalidReason = err.Error()
			return assess, err
		}
	}
	if assess.srcInfo != nil && assess.dstInfo == nil {
		assess.rollbackOnly = true
		return assess, nil
	}
	if assess.dstInfo == nil {
		err = fmt.Errorf("pending quarantine plan %s missing quarantined artifact %s", planPath, plan.Dest)
		assess.invalidReason = err.Error()
		return assess, err
	}
	if plan.StagedHeader != "" {
		assess.stagedBase = filepath.Base(plan.StagedHeader)
		assess.stagedInfo, err = checkRootRegularOrMissing(familyRoot, assess.stagedBase, "staged header")
		if err != nil {
			assess.invalidReason = err.Error()
			return assess, err
		}
		if assess.stagedInfo != nil {
			assess.stagedValid, err = verifyReplacementJournalHeader(familyRoot, assess.stagedBase, plan)
			if err != nil {
				assess.invalidReason = err.Error()
				return assess, err
			}
		}
		assess.replInfo, err = checkRootRegularOrMissing(familyRoot, "usage.jsonl", "replacement journal")
		if err != nil {
			assess.invalidReason = err.Error()
			return assess, err
		}
		if assess.replInfo != nil {
			assess.installedValid, err = verifyReplacementJournalHeader(familyRoot, "usage.jsonl", plan)
			if err != nil {
				assess.invalidReason = err.Error()
				return assess, err
			}
			if !assess.installedValid && assess.replInfo.Size() != 0 {
				err = fmt.Errorf("pending quarantine plan %s does not match replacement journal %s", planPath, s.usagePathLocked())
				assess.invalidReason = err.Error()
				return assess, err
			}
		}
		if (assess.replInfo == nil || (!assess.installedValid && assess.replInfo.Size() == 0)) && !assess.stagedValid && plan.CarryForward == nil {
			err = fmt.Errorf("pending quarantine plan %s missing replacement header and carry-forward data", planPath)
			assess.invalidReason = err.Error()
			return assess, err
		}
	}
	assess.resumable = true
	return assess, nil
}

func (s *Store) readPendingQuarantinePlanReadOnlyLocked() (pendingQuarantineAssessment, error) {
	planPath := s.quarantinePlanPathLocked()
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return pendingQuarantineAssessment{}, nil
	}
	if err != nil {
		return pendingQuarantineAssessment{}, err
	}
	defer familyRoot.Close()
	return s.inspectPendingQuarantineLocked(familyRoot, planPath)
}

func (s *Store) recoverPendingQuarantineLocked() (UsageReconciliation, bool, error) {
	return s.recoverPendingQuarantineWithMgmtLocked(false)
}

func (s *Store) recoverPendingQuarantineWithMgmtLocked(holdingMgmt bool) (UsageReconciliation, bool, error) {
	planPath := s.quarantinePlanPathLocked()
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return UsageReconciliation{}, false, nil
	}
	if err != nil {
		return UsageReconciliation{}, false, err
	}
	defer familyRoot.Close()
	assess, err := s.inspectPendingQuarantineLocked(familyRoot, planPath)
	if err != nil || !assess.exists {
		return UsageReconciliation{}, false, err
	}
	plan := assess.plan
	if assess.rollbackOnly {
		// Interrupted before moving the original artifact; roll back staged files.
		if plan.StagedHeader != "" {
			_ = familyRoot.Remove(filepath.Base(plan.StagedHeader))
		}
		if err := familyRoot.Remove(usageQuarantinePlanFile); err != nil && !os.IsNotExist(err) {
			return UsageReconciliation{}, false, err
		}
		return UsageReconciliation{}, false, syncRootDirectory(familyRoot)
	}
	qRoot, err := openSessionChildDirRoot(familyRoot, usageQuarantineDir, false)
	if err != nil {
		return UsageReconciliation{}, false, err
	}
	defer qRoot.Close()
	if err := syncRootDirectory(qRoot); err != nil {
		return UsageReconciliation{}, false, err
	}
	if plan.StagedHeader != "" {
		installReplacement := func() error {
			if assess.stagedValid {
				if err := familyRoot.Rename(assess.stagedBase, "usage.jsonl"); err != nil {
					return err
				}
				return syncRootDirectory(familyRoot)
			}
			header := UsageAttempt{
				Version:       1,
				LegacyHistory: plan.LegacyHistory,
				CarryForward:  plan.CarryForward,
			}
			if err := writePrivateJSONInRoot(familyRoot, "usage.jsonl", header); err != nil {
				return err
			}
			if assess.stagedInfo != nil {
				_ = familyRoot.Remove(assess.stagedBase)
				_ = syncRootDirectory(familyRoot)
			}
			return nil
		}
		if assess.replInfo == nil || (!assess.installedValid && assess.replInfo.Size() == 0) {
			if err := installReplacement(); err != nil {
				return UsageReconciliation{}, false, err
			}
		} else if assess.stagedInfo != nil {
			_ = familyRoot.Remove(assess.stagedBase)
			_ = syncRootDirectory(familyRoot)
		}
	}
	report, ok, err := s.finishQuarantineLocked(familyRoot, plan, planPath, holdingMgmt)
	if err == nil && ok {
		report.RecoveredPriorPlan = true
	}
	return report, ok, err
}

func (s *Store) auditUsageActionLocked(action string, report UsageReconciliation) error {
	return s.auditUsageActionWithMgmtLocked(action, report, false)
}

func (s *Store) auditUsageActionWithMgmtLocked(action string, report UsageReconciliation, holdingMgmt bool) error {
	err := s.auditWithOptionsLocked(struct {
		Kind   string              `json:"kind"`
		Action string              `json:"action"`
		Report UsageReconciliation `json:"report"`
	}{"usage_reconciliation", action, report}, holdingMgmt, true)
	if errors.Is(err, errAuditPathOccupied) {
		return s.recordReconciledHistoryLocked(action, report.States, report.Cleared, report.Quarantined, report.HealthyOverride)
	}
	return err
}

func (s *Store) auditAcceptLowerBoundLocked(action, attemptID string, report UsageReconciliation) error {
	return s.auditWithOptionsLocked(struct {
		Kind      string              `json:"kind"`
		Action    string              `json:"action"`
		AttemptID string              `json:"attempt_id"`
		Report    UsageReconciliation `json:"report"`
	}{"usage_reconciliation", action, attemptID, report}, false, true)
}

func (s *Store) hasCommittedAcceptAuditLocked(attemptID string) bool {
	f, err := os.Open(s.AuditPath())
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 4<<20)
	for sc.Scan() {
		var rec struct {
			Kind      string `json:"kind"`
			Action    string `json:"action"`
			AttemptID string `json:"attempt_id"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Kind == "usage_reconciliation" && rec.Action == "accept_lower_bound" && rec.AttemptID == attemptID {
			return true
		}
	}
	return false
}

func (s *Store) artifactPreviouslyHandledLocked(clean, base string) (bool, error) {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer familyRoot.Close()
	qRoot, qErr := openSessionChildDirRoot(familyRoot, usageQuarantineDir, false)
	if qErr != nil && !os.IsNotExist(qErr) {
		return false, qErr
	}
	if qRoot != nil {
		defer qRoot.Close()
		qDir, err := qRoot.Open(".")
		if err != nil {
			return false, err
		}
		entries, readErr := qDir.ReadDir(100001)
		_ = qDir.Close()
		if readErr != nil && readErr != io.EOF {
			return false, readErr
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), "-"+base) {
				return true, nil
			}
		}
	}
	var pendingID string
	if strings.HasPrefix(base, usagePendingPrefix) {
		pendingID = strings.TrimPrefix(base, usagePendingPrefix)
		if slices.Contains(s.usageCommitted, pendingID) || slices.Contains(s.usageNotDispatched, pendingID) {
			return true, nil
		}
		if noted, nErr := s.notDispatchedUsageLocked(pendingID); nErr == nil && noted {
			return true, nil
		}
		if recorded, rErr := s.hasReconciledMarkerRecordLocked(pendingID); rErr == nil && recorded {
			return true, nil
		}
	}
	if recorded, rErr := s.hasReconciledQuarantineRecordLocked(clean, base); rErr == nil && recorded {
		return true, nil
	}
	return s.hasAuditedUsageArtifactLocked(clean, base, pendingID), nil
}

type usageHistoryRecord struct {
	Kind            string               `json:"kind"`
	Action          string               `json:"action"`
	ID              string               `json:"id,omitempty"`
	State           string               `json:"state,omitempty"`
	Quarantined     string               `json:"quarantined,omitempty"`
	HealthyOverride bool                 `json:"healthy_override,omitempty"`
	RecordedAt      time.Time            `json:"recorded_at"`
	Report          *UsageReconciliation `json:"report,omitempty"`
}

func (s *Store) recordReconciledHistoryLocked(action string, states map[string]string, cleared, quarantined []string, healthyOverride bool) error {
	now := time.Now().UTC()
	var records []usageHistoryRecord
	for _, id := range cleared {
		st := states[id]
		if st != usageStateCommitted && st != usageStateNotDispatched {
			continue
		}
		records = append(records, usageHistoryRecord{
			Kind:       "usage_reconciliation",
			Action:     action,
			ID:         id,
			State:      st,
			RecordedAt: now,
		})
	}
	for _, q := range quarantined {
		records = append(records, usageHistoryRecord{
			Kind:            "usage_reconciliation",
			Action:          action,
			Quarantined:     q,
			HealthyOverride: healthyOverride,
			RecordedAt:      now,
		})
	}
	if len(records) == 0 {
		records = append(records, usageHistoryRecord{
			Kind:       "usage_reconciliation",
			Action:     action,
			RecordedAt: now,
		})
	}

	familyRoot, _, err := s.openUsageFamilyRootLocked(true)
	if err != nil {
		return err
	}
	defer familyRoot.Close()
	if _, err := checkRootRegularOrMissing(familyRoot, usageReconcileHistoryFile, "usage reconcile history"); err != nil {
		return err
	}
	f, err := familyRoot.OpenFile(usageReconcileHistoryFile, os.O_CREATE|os.O_RDWR|imageBlobReadFlags, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("usage reconcile history must be a regular file: %v", err)
	}
	if err := checkTranscriptLinks(f); err != nil {
		return err
	}
	validEnd, err := recoverHistoryTail(f)
	if err != nil {
		return err
	}
	if _, err := f.Seek(validEnd, io.SeekStart); err != nil {
		return err
	}
	for _, rec := range records {
		line, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			return err
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return syncRootDirectory(familyRoot)
}

func recoverHistoryTail(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 {
		return 0, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	r := bufio.NewReaderSize(f, 64<<10)
	var lastNewlineEnd int64
	for {
		line, readErr := r.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return 0, readErr
		}
		if len(line) > 0 && line[len(line)-1] == '\n' {
			lastNewlineEnd += int64(len(line))
		}
		if readErr == io.EOF {
			break
		}
	}
	if lastNewlineEnd < info.Size() {
		if err := f.Truncate(lastNewlineEnd); err != nil {
			return 0, err
		}
		if err := f.Sync(); err != nil {
			return 0, err
		}
	}
	return lastNewlineEnd, nil
}

func (s *Store) scanReconciledHistoryLocked(match func(usageHistoryRecord) bool) (bool, error) {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer familyRoot.Close()
	info, err := checkRootRegularOrMissing(familyRoot, usageReconcileHistoryFile, "usage reconcile history")
	if err != nil || info == nil {
		return false, err
	}
	f, err := familyRoot.OpenFile(usageReconcileHistoryFile, os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := checkTranscriptLinks(f); err != nil {
		return false, err
	}
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, readErr := r.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return false, readErr
		}
		if len(line) > 0 {
			var rec usageHistoryRecord
			if json.Unmarshal(line, &rec) == nil && rec.Kind == "usage_reconciliation" {
				if match(rec) {
					return true, nil
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	return false, nil
}

func (s *Store) hasReconciledMarkerRecordLocked(id string) (bool, error) {
	if !validBackupID(id) {
		return false, nil
	}
	return s.scanReconciledHistoryLocked(func(rec usageHistoryRecord) bool {
		if rec.ID == id && (rec.State == usageStateCommitted || rec.State == usageStateNotDispatched) {
			return true
		}
		if rec.Report != nil {
			st := rec.Report.States[id]
			if slices.Contains(rec.Report.Cleared, id) || st == usageStateCommitted || st == usageStateNotDispatched {
				return true
			}
		}
		return false
	})
}

func (s *Store) hasReconciledQuarantineRecordLocked(clean, base string) (bool, error) {
	return s.scanReconciledHistoryLocked(func(rec usageHistoryRecord) bool {
		if rec.Quarantined != "" && (filepath.Clean(rec.Quarantined) == clean || filepath.Base(rec.Quarantined) == base) {
			return true
		}
		if rec.Report != nil {
			for _, q := range rec.Report.Quarantined {
				if filepath.Clean(q) == clean || filepath.Base(q) == base {
					return true
				}
			}
		}
		return false
	})
}

func (s *Store) hasAuditedUsageArtifactLocked(clean, base, pendingID string) bool {
	f, err := os.Open(s.AuditPath())
	if err != nil {
		return false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, readErr := r.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return false
		}
		if len(line) > 0 {
			var rec struct {
				Kind   string              `json:"kind"`
				Report UsageReconciliation `json:"report"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Kind == "usage_reconciliation" {
				for _, q := range rec.Report.Quarantined {
					if filepath.Clean(q) == clean || filepath.Base(q) == base {
						return true
					}
				}
				if pendingID != "" {
					st := rec.Report.States[pendingID]
					if slices.Contains(rec.Report.Cleared, pendingID) || st == usageStateCommitted || st == usageStateNotDispatched {
						return true
					}
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	return false
}

// FormatUsageArtifacts formats blocking usage artifacts as a semicolon-separated summary.
func FormatUsageArtifacts(artifacts []UsageArtifact) string {
	if len(artifacts) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		parts = append(parts, fmt.Sprintf("%s (%s: %s)", a.Path, a.Kind, a.Reason))
	}
	return strings.Join(parts, "; ")
}

// BlockingUsageError is the strict-mode failure. It names each artifact and the
// repair that clears it, so a repeated cap failure is actionable.
func BlockingUsageError(artifacts []UsageArtifact) error {
	if len(artifacts) == 0 {
		return nil
	}
	return fmt.Errorf("strict metering blocked by %s; repair: harness usage-repair --root <project> --session <id> --quarantine <artifact>", FormatUsageArtifacts(artifacts))
}

// IncompleteUsageError formats an actionable strict-metering failure when no
// unquarantined artifact remains, naming any quarantined journal and the way out.
func IncompleteUsageError(sessionID, root string, totals UsageTotals) string {
	if root == "" {
		root = "<project>"
	}
	repairCmd := fmt.Sprintf("harness usage-repair --root %s --session %s --accept-lower-bound", root, sessionID)
	if totals.QuarantinedFile != "" {
		return fmt.Sprintf("persisted session usage is a lower bound after quarantining %s (%d tokens carried forward); acknowledge lower-bound accounting with %q, or set strictMetering: false / maxSessionTokens: 0", totals.QuarantinedFile, totals.Usage.TotalTokens, repairCmd)
	}
	var reasons []string
	if totals.LegacyHistory {
		reasons = append(reasons, "legacy_history")
	}
	if totals.LowerBound {
		reasons = append(reasons, "lower_bound")
	}
	if totals.UnreportedAttempts > 0 {
		reasons = append(reasons, fmt.Sprintf("unreported=%d", totals.UnreportedAttempts))
	}
	if totals.PartialAttempts > 0 {
		reasons = append(reasons, fmt.Sprintf("partial=%d", totals.PartialAttempts))
	}
	if totals.InvalidAttempts > 0 {
		reasons = append(reasons, fmt.Sprintf("invalid=%d", totals.InvalidAttempts))
	}
	if totals.UnpricedAttempts() > 0 {
		reasons = append(reasons, fmt.Sprintf("unpriced=%d", totals.UnpricedAttempts()))
	}
	detail := "incomplete usage"
	if len(reasons) > 0 {
		detail = strings.Join(reasons, ", ")
	}
	return fmt.Sprintf("persisted session usage is incomplete (%s); acknowledge lower-bound accounting with %q, or set strictMetering: false / start a new session", detail, repairCmd)
}
