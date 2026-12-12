package session

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"minimalharness/internal/llm"
)

// ErrInvalidProviderUsage means a provider report was quarantined as unknown.
// It is not journal corruption: the record was written, with the counters omitted.
var ErrInvalidProviderUsage = errors.New("invalid or overflowing provider usage recorded as unknown")

// ErrUsageHealthy is returned when quarantining a usage journal that loads cleanly
// without an explicit override.
var ErrUsageHealthy = errors.New("usage journal is healthy")

// SetUsageAppendFault installs a test fault that fails an append after the
// record is sealed and before it is written. Nil restores normal writes.
func SetUsageAppendFault(fault func() error) { usageAppendFault = fault }

var usageAppendFault func() error

const (
	maxAttemptExactCostBytes      = 2048
	maxCarryForwardExactCostBytes = 32 << 10
)

// UsageCarryForward preserves verified prefix totals when a damaged or
// overridden usage journal is quarantined, so session caps never reset to zero.
// It is stored on the header record (ID == "") of the replacement journal.
type UsageCarryForward struct {
	Usage              llm.Usage `json:"usage"`
	Attempts           int       `json:"attempts,omitempty"`
	InvalidAttempts    int       `json:"invalid_attempts,omitempty"`
	UnreportedAttempts int       `json:"unreported_attempts,omitempty"`
	PartialAttempts    int       `json:"partial_attempts,omitempty"`
	PricedAttempts     int       `json:"priced_attempts,omitempty"`
	RejectedAttempts   int       `json:"rejected_attempts,omitempty"`
	TransientAttempts  int       `json:"transient_attempts,omitempty"`
	TrailingTokenGaps  int       `json:"trailing_token_gaps,omitempty"`
	TrailingUnpriced   int       `json:"trailing_unpriced,omitempty"`
	EstimateUSD        float64   `json:"estimate_usd,omitempty"`
	ExactEstimateUSD   string    `json:"exact_estimate_usd,omitempty"`
	QuarantinedFile    string    `json:"quarantined_file"`
	QuarantinedAt      time.Time `json:"quarantined_at"`
	LowerBound         bool      `json:"lower_bound,omitempty"`
	LowerBoundAccepted bool      `json:"lower_bound_accepted,omitempty"`
	HealthyOverride    bool      `json:"healthy_override,omitempty"`
	DamageReason       string    `json:"damage_reason,omitempty"`
}

// UsageAttempt is a content-free ledger entry for one actual provider request.
// Nil Usage records missing metering, never a fabricated zero-token request.
type UsageAttempt struct {
	Version          int                `json:"version"`
	ID               string             `json:"id"`
	Operation        string             `json:"operation"`
	Attempt          int                `json:"attempt"`
	Request          llm.RequestTrace   `json:"request"`
	EstimateUSD      *float64           `json:"estimate_usd,omitempty"`
	ExactEstimateUSD string             `json:"exact_estimate_usd,omitempty"`
	RateSource       string             `json:"rate_source,omitempty"`
	InvalidUsage     bool               `json:"invalid_usage,omitempty"`
	LegacyHistory    bool               `json:"legacy_history,omitempty"`
	CarryForward     *UsageCarryForward `json:"carry_forward,omitempty"`
	AcceptLowerBound bool               `json:"accept_lower_bound,omitempty"`
}

type acceptedBaseline struct {
	unreportedAttempts int
	partialAttempts    int
	invalidAttempts    int
	unpricedAttempts   int
}

type UsageTotals struct {
	Usage              llm.Usage `json:"usage"`
	Attempts           int       `json:"attempts"`
	InvalidAttempts    int       `json:"invalid_attempts"`
	UnreportedAttempts int       `json:"unreported_attempts"`
	PartialAttempts    int       `json:"partial_attempts"`
	PricedAttempts     int       `json:"priced_attempts"`
	RejectedAttempts   int       `json:"rejected_attempts,omitempty"`
	TransientAttempts  int       `json:"transient_attempts,omitempty"`
	EstimateUSD        float64   `json:"estimate_usd"`
	RecoveryGap        bool      `json:"recovery_gap"`
	LegacyHistory      bool      `json:"legacy_history"`
	LowerBound         bool      `json:"lower_bound,omitempty"`
	QuarantinedFile    string    `json:"quarantined_file,omitempty"`
	LowerBoundAccepted bool      `json:"lower_bound_accepted,omitempty"`
	accepted           acceptedBaseline
	// trailingTokenGaps counts the attempts since the last token-complete
	// report, skipping rejections and transient failures. trailingUnpriced is
	// the same run for attempts that carry no price. A failure does not reset
	// either run.
	trailingTokenGaps int
	trailingUnpriced  int
	lastAcceptID      string
	exactEstimateUSD  *big.Rat // replaced on each update so snapshots stay immutable
}

func (t *UsageTotals) addCost(cost *big.Rat) error {
	if cost == nil {
		return nil
	}
	sum := new(big.Rat).Set(cost)
	if t.exactEstimateUSD != nil {
		sum.Add(sum, t.exactEstimateUSD)
	}
	amount, _ := sum.Float64()
	if math.IsInf(amount, 0) {
		return fmt.Errorf("usage cost overflow")
	}
	t.exactEstimateUSD = sum
	t.EstimateUSD = amount
	return nil
}

func (t *UsageTotals) markLowerBoundAccepted() {
	t.LowerBoundAccepted = true
	t.accepted = acceptedBaseline{
		unreportedAttempts: t.UnreportedAttempts,
		partialAttempts:    t.PartialAttempts,
		invalidAttempts:    t.InvalidAttempts,
		unpricedAttempts:   t.UnpricedAttempts(),
	}
}

func (t *UsageTotals) addCarryForward(cf *UsageCarryForward) error {
	if err := cf.validate(); err != nil {
		return err
	}
	if !t.Usage.CanAdd(cf.Usage) {
		return fmt.Errorf("invalid or overflowing carry-forward usage counters")
	}
	cost, err := cf.exactCost()
	if err != nil {
		return err
	}
	t.Usage.Add(cf.Usage)
	t.Attempts += cf.Attempts
	t.InvalidAttempts += cf.InvalidAttempts
	t.UnreportedAttempts += cf.UnreportedAttempts
	t.PartialAttempts += cf.PartialAttempts
	t.PricedAttempts += cf.PricedAttempts
	t.RejectedAttempts += cf.RejectedAttempts
	t.TransientAttempts += cf.TransientAttempts
	if err := t.addCost(cost); err != nil {
		return err
	}
	if cf.TrailingTokenGaps > t.trailingTokenGaps {
		t.trailingTokenGaps = cf.TrailingTokenGaps
	}
	if cf.TrailingUnpriced > t.trailingUnpriced {
		t.trailingUnpriced = cf.TrailingUnpriced
	}
	t.LowerBound = t.LowerBound || cf.LowerBound
	t.QuarantinedFile = cf.QuarantinedFile
	if cf.LowerBoundAccepted {
		t.markLowerBoundAccepted()
	}
	return nil
}

func (t *UsageTotals) add(a UsageAttempt) error {
	if a.ID == "" {
		t.LegacyHistory = t.LegacyHistory || a.LegacyHistory
		if a.CarryForward != nil {
			return t.addCarryForward(a.CarryForward)
		}
		return nil
	}
	if a.AcceptLowerBound {
		t.markLowerBoundAccepted()
		t.lastAcceptID = a.ID
		return nil
	}
	t.noteCoverage(a)
	cost, err := a.exactCost()
	if err != nil {
		return err
	}
	if t.Attempts == math.MaxInt {
		return fmt.Errorf("usage attempt count overflow")
	}
	t.Attempts++
	if a.InvalidUsage {
		t.InvalidAttempts++
	}
	if a.Request.RejectedBeforeInference() {
		t.RejectedAttempts++
	} else if a.Request.Usage == nil {
		t.UnreportedAttempts++
		if a.Request.TransientFailure() {
			t.TransientAttempts++
		}
	} else {
		t.Usage.Add(*a.Request.Usage)
		if !a.Request.TokensComplete {
			t.PartialAttempts++
		}
	}
	if cost != nil {
		if err := t.addCost(cost); err != nil {
			return err
		}
		t.PricedAttempts++
	}
	return nil
}

func parseUsageCost(estimate *float64, raw string, rejected bool, maxExactBytes int) (*big.Rat, error) {
	if estimate == nil && raw == "" {
		return nil, nil
	}
	if estimate == nil || *estimate < 0 || math.IsNaN(*estimate) || math.IsInf(*estimate, 0) || rejected {
		return nil, fmt.Errorf("invalid usage cost")
	}
	if raw == "" {
		// Older ledgers store per-attempt float estimates. Interpret each
		// estimate as a decimal before summing it, as turn budgets do.
		cost, _ := new(big.Rat).SetString(strconv.FormatFloat(*estimate, 'g', -1, 64))
		return cost, nil
	}
	if len(raw) > maxExactBytes || strings.ContainsFunc(raw, func(r rune) bool { return r != '/' && (r < '0' || r > '9') }) {
		return nil, fmt.Errorf("invalid exact usage cost")
	}
	cost, ok := new(big.Rat).SetString(raw)
	if !ok || cost.RatString() != raw {
		return nil, fmt.Errorf("invalid exact usage cost")
	}
	if amount, _ := cost.Float64(); amount != *estimate {
		return nil, fmt.Errorf("exact usage cost does not match estimate")
	}
	return cost, nil
}

func (a UsageAttempt) exactCost() (*big.Rat, error) {
	return parseUsageCost(a.EstimateUSD, a.ExactEstimateUSD, a.Request.RejectedBeforeInference(), maxAttemptExactCostBytes)
}

func (cf UsageCarryForward) exactCost() (*big.Rat, error) {
	if cf.EstimateUSD == 0 && cf.ExactEstimateUSD == "" {
		return nil, nil
	}
	est := cf.EstimateUSD
	return parseUsageCost(&est, cf.ExactEstimateUSD, false, maxCarryForwardExactCostBytes)
}

func (cf UsageCarryForward) validate() error {
	if cf.QuarantinedFile == "" {
		return fmt.Errorf("carry-forward record missing quarantined file")
	}
	if !cf.Usage.Valid() {
		return fmt.Errorf("invalid carry-forward usage counters")
	}
	for _, n := range []int{cf.Attempts, cf.InvalidAttempts, cf.UnreportedAttempts, cf.PartialAttempts, cf.PricedAttempts, cf.RejectedAttempts, cf.TransientAttempts, cf.TrailingTokenGaps, cf.TrailingUnpriced} {
		if n < 0 {
			return fmt.Errorf("negative carry-forward attempt count")
		}
	}
	if cf.InvalidAttempts > cf.Attempts || cf.UnreportedAttempts > cf.Attempts || cf.PartialAttempts > cf.Attempts || cf.PricedAttempts > cf.Attempts-cf.RejectedAttempts || cf.TransientAttempts > cf.UnreportedAttempts || cf.TrailingTokenGaps > cf.Attempts || cf.TrailingUnpriced > cf.Attempts {
		return fmt.Errorf("inconsistent carry-forward attempt counts")
	}
	if _, err := cf.exactCost(); err != nil {
		return err
	}
	return nil
}

func exactCostFields(cost *big.Rat) (float64, string, error) {
	if cost == nil || cost.Sign() == 0 {
		return 0, "", nil
	}
	amount, _ := cost.Float64()
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
		return 0, "", fmt.Errorf("carry-forward cost overflow")
	}
	raw := cost.RatString()
	if len(raw) > maxCarryForwardExactCostBytes {
		return 0, "", fmt.Errorf("carry-forward exact cost exceeds %d-byte limit", maxCarryForwardExactCostBytes)
	}
	return amount, raw, nil
}

func (s *Store) usagePathLocked() string {
	id := s.ID
	if s.header != nil && s.header.OutputID != "" {
		id = s.header.OutputID
	}
	return filepath.Join(Dir(), id, "usage.jsonl")
}

func (s *Store) usageChainPathLocked() string {
	return filepath.Join(filepath.Dir(s.usagePathLocked()), usageChainStateFile)
}

func (s *Store) transcriptHasMessagesLocked() (bool, error) {
	r, err := os.Open(s.Path)
	if err != nil {
		return false, err
	}
	defer r.Close()
	hasMessages := false
	_, _, _, err = scanRecords(r, func(_ []byte, m llm.Message) {
		if m.Role != headerRole {
			hasMessages = true
		}
	})
	return hasMessages, err
}

// loadInitialUsageLocked runs inside openLocked while the caller already holds
// lockManagement. Ordinary callers use loadUsageLocked instead.
func (s *Store) loadInitialUsageLocked() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	return s.loadUsageWithMgmtLocked(true)
}

// loadUsageLocked validates/reconciles the journal once per writer acquisition.
// The transcript can be compacted or rolled back without erasing spent tokens.
func (s *Store) loadUsageLocked() error {
	return s.loadUsageWithMgmtLocked(false)
}

func (s *Store) loadUsageWithMgmtLocked(holdingMgmt bool) error {
	if s.usageLoaded {
		return nil
	}
	report, recovered, err := s.recoverPendingQuarantineWithMgmtLocked(holdingMgmt)
	if err != nil {
		return err
	}
	if recovered {
		cp := report
		s.recoveredQuarantine = &cp
	}
	return s.loadUsageAfterRecoveryLocked()
}

func (s *Store) loadUsageAfterRecoveryLocked() error {
	if s.usageLoaded {
		return nil
	}
	f, err := s.openUsageLocked(false)
	if os.IsNotExist(err) {
		// Existing histories predate metering. Keep that coverage gap visible.
		s.usageTotals = UsageTotals{}
		hasMessages, err := s.transcriptHasMessagesLocked()
		if err != nil {
			return err
		}
		s.usageTotals.LegacyHistory = hasMessages
		pending, err := s.pendingUsageIDsLocked()
		if err != nil {
			return err
		}
		backups, err := recoveryBackups(s.usagePathLocked())
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		artifacts := usageArtifactsLocked(s.usagePathLocked(), pending, backups)
		missingArt, hasMissing, err := s.missingUsageJournalArtifactLocked()
		if err != nil {
			return err
		}
		if hasMissing {
			artifacts = append(artifacts, missingArt)
			slices.SortFunc(artifacts, func(a, b UsageArtifact) int { return strings.Compare(a.Path, b.Path) })
		}
		s.usageTotals.RecoveryGap = len(artifacts) > 0
		s.usageRecovery = UsageReconciliation{SessionID: s.ID, Artifacts: artifacts, RecoveryGap: s.usageTotals.RecoveryGap}
		s.usageLoaded = true
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := checkTranscriptLinks(f); err != nil {
		return err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("usage journal must be a regular file: %v", err)
	}
	if err := checkUsageLineLimit(f); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return s.damagedJournal("usage journal record exceeds 64 KiB limit")
		}
		return err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	if err := recoverTail(f, nil); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return s.damagedJournal("usage journal record exceeds 64 KiB limit")
		}
		return s.damagedJournal(err.Error())
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	backups, err := recoveryBackups(f.Name())
	if err != nil {
		return err
	}
	pending, err := s.pendingUsageIDsLocked()
	if err != nil {
		return err
	}
	tip, tipExists, tipErr := s.readUsageChainTipLocked()
	if tipErr != nil && !errors.Is(tipErr, errInvalidUsageChainState) {
		return tipErr
	}
	var committedPending []string
	scan, err := scanUsageJournalWithTip(f, tip, func(a UsageAttempt) error {
		if a.ID != "" && pending[a.ID] {
			committedPending = append(committedPending, a.ID)
			delete(pending, a.ID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if tipErr != nil {
		return s.damagedJournal(tipErr.Error())
	}
	postRecoverInfo, err := f.Stat()
	if err != nil {
		return err
	}
	zeroTruncated := postRecoverInfo.Size() == 0 && tipExists && (tip.Sequence > 0 || tip.HeaderDigest != "")
	if scan.damaged && !zeroTruncated {
		return s.damagedJournal(scan.damageReason)
	}
	if !scan.hasHeader && !scan.hasNonHeader {
		// An empty file is not history. It is created before the first request
		// and must not look like a session that predates metering.
		if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
			scan.totals.LegacyHistory = true
		}
	}
	s.usageChainHeaderDigest = scan.headerDigest
	if scan.chainStarted {
		s.usageChainSeq = scan.sequences
		s.usageChainDigest = scan.lastDigest
	} else {
		// Old unchained journals and header-only journals start their chain at
		// sequence 1 on the next append; linkUsageChain accepts an unchained
		// prefix followed by sequence 1.
		s.usageChainSeq = 0
		s.usageChainDigest = ""
	}
	// Persist any recovered chain tip catch-up before clearing committed markers
	// so a failed sidecar update leaves the pending evidence intact.
	if scan.hasHeader && (!tipExists || s.usageChainSeq > tip.Sequence || (tip.HeaderDigest == "" && s.usageChainHeaderDigest != "")) {
		if err := s.writeUsageChainTipLocked(usageChainTip{
			Version:      1,
			Sequence:     s.usageChainSeq,
			Digest:       s.usageChainDigest,
			HeaderDigest: s.usageChainHeaderDigest,
		}); err != nil {
			return err
		}
	}
	// A marker removed before dispatch is not missing usage. Clear it on open
	// so a crash cannot leave RecoveryGap set for a request that never left.
	var notDispatchedPending []string
	for id := range pending {
		noted, err := s.notDispatchedUsageLocked(id)
		if err != nil {
			return err
		}
		if !noted {
			continue
		}
		notDispatchedPending = append(notDispatchedPending, id)
		delete(pending, id)
	}
	if len(committedPending) > 0 || len(notDispatchedPending) > 0 {
		autoStates := map[string]string{}
		autoCleared := make([]string, 0, len(committedPending)+len(notDispatchedPending))
		for _, id := range committedPending {
			autoStates[id] = usageStateCommitted
			autoCleared = append(autoCleared, id)
		}
		for _, id := range notDispatchedPending {
			autoStates[id] = usageStateNotDispatched
			autoCleared = append(autoCleared, id)
		}
		slices.Sort(autoCleared)
		if err := s.recordReconciledHistoryLocked(usageRepairClearMarker, autoStates, autoCleared, nil, false); err != nil {
			return err
		}
		for _, id := range committedPending {
			if err := s.clearPendingUsageLocked(id); err != nil {
				return err
			}
			s.rememberCommitted(id)
		}
		for _, id := range notDispatchedPending {
			if err := s.clearPendingUsageLocked(id); err != nil {
				return err
			}
			if err := s.clearNotDispatchedUsageLocked(id); err != nil {
				return err
			}
			s.rememberNotDispatched(id)
		}
	}
	if zeroTruncated && len(pending) == 0 {
		return s.damagedJournal("usage journal was truncated")
	}
	artifacts := usageArtifactsLocked(f.Name(), pending, backups)
	if zeroTruncated {
		artifacts = append(artifacts, UsageArtifact{
			Path:   f.Name(),
			Kind:   "damaged_journal",
			Reason: "usage journal was truncated",
		})
		slices.SortFunc(artifacts, func(a, b UsageArtifact) int { return strings.Compare(a.Path, b.Path) })
	}
	scan.totals.RecoveryGap = len(artifacts) > 0
	s.usageRecovery = UsageReconciliation{
		SessionID:          s.ID,
		Artifacts:          artifacts,
		RecoveryGap:        scan.totals.RecoveryGap,
		ChainSequences:     s.usageChainSeq,
		CarryForward:       scan.carryForward,
		LowerBoundAccepted: scan.totals.LowerBoundBaselineReady(),
	}
	s.usageInfo, err = f.Stat()
	if err != nil {
		return err
	}
	s.usageTotals = scan.totals
	s.usageLoaded = true
	return nil
}

func (s *Store) UsageTotals() (UsageTotals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A readable journal does not prove an append that failed reached disk.
	// Keep this writer's accounting unavailable, even if reconciliation can read
	// its previous valid prefix. Loading a different writer starts a new run.
	if s.usageWriteFailed {
		if !s.usageFailureReported {
			s.usageFailureReported = true
			return UsageTotals{}, fmt.Errorf("provider usage persistence failed; accounting incomplete for this writer")
		}
		if err := s.reopenUsageAfterWriteFailureLocked(); err != nil {
			return UsageTotals{}, err
		}
	}
	if s.closed {
		return UsageTotals{}, os.ErrClosed
	}
	if err := s.loadUsageLocked(); err != nil {
		return UsageTotals{}, err
	}
	return s.usageTotals, nil
}

// RecordUsage syncs each attempt before the next provider request or tool action.
// A journal failure stops the turn; it cannot silently discard billing evidence.
func (s *Store) RecordUsage(a UsageAttempt) (writeErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recorded := false
	defer func() {
		if writeErr != nil && !recorded {
			s.usageLoaded = false
			s.usageWriteFailed = true
			s.usageFailureReported = false
		}
	}()
	if s.usageWriteFailed {
		if err := s.reopenUsageAfterWriteFailureLocked(); err != nil {
			return err
		}
	}
	if s.closed {
		return os.ErrClosed
	}
	if err := s.loadUsageLocked(); err != nil {
		return err
	}
	a.Version = 1
	if a.ID == "" || a.Request.ID != a.ID {
		return fmt.Errorf("invalid usage attempt identity")
	}
	// Keep only accounting fields. Request hashes/message arrays are diagnostics,
	// and never grow the durable ledger with the entire request's shape.
	if a.Request.Usage != nil && (!a.Request.Usage.Valid() || !s.usageTotals.Usage.CanAdd(*a.Request.Usage)) {
		a.InvalidUsage = true
		a.Request.Usage = nil
		a.Request.TokensComplete = false
		a.Request.PriceCountsComplete = false
		a.EstimateUSD = nil
		a.ExactEstimateUSD = ""
		a.RateSource = ""
	}
	if a.InvalidUsage && (a.Request.Usage != nil || a.EstimateUSD != nil || a.ExactEstimateUSD != "") {
		return fmt.Errorf("invalid usage marker")
	}
	nextTotals := s.usageTotals
	if err := nextTotals.add(a); err != nil {
		return err
	}
	tr := a.Request
	a.Request = llm.RequestTrace{ID: tr.ID, StartedAt: tr.StartedAt, Provider: tr.Provider, Model: tr.Model, API: tr.API, EndpointHash: tr.EndpointHash, DurationMS: tr.DurationMS, Outcome: tr.Outcome, Usage: tr.Usage, TokensComplete: tr.TokensComplete, PriceCountsComplete: tr.PriceCountsComplete, StatusCode: tr.StatusCode}
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if err := s.appendJournalLineLocked(data, s.usageTotals.LegacyHistory); err != nil {
		return err
	}
	if err := s.clearPendingUsageLocked(a.ID); err != nil {
		return err
	}
	if s.usageRecovery.Artifacts != nil {
		kept := s.usageRecovery.Artifacts[:0]
		for _, artifact := range s.usageRecovery.Artifacts {
			if !strings.HasSuffix(artifact.Path, usagePendingPrefix+a.ID) {
				kept = append(kept, artifact)
			}
		}
		s.usageRecovery.Artifacts = kept
		s.usageRecovery.RecoveryGap = len(kept) > 0
		nextTotals.RecoveryGap = s.usageRecovery.RecoveryGap
	}
	s.usageTotals = nextTotals
	recorded = true
	if a.InvalidUsage {
		return ErrInvalidProviderUsage
	}
	return nil
}

func (s *Store) openUsageForAppendLocked() (*os.File, os.FileInfo, error) {
	f, err := s.openUsageLocked(false)
	if os.IsNotExist(err) {
		missingArt, hasMissing, mErr := s.missingUsageJournalArtifactLocked()
		if mErr != nil {
			return nil, nil, mErr
		}
		if hasMissing {
			return nil, nil, BlockingUsageError([]UsageArtifact{missingArt})
		}
		f, err = s.openUsageLocked(true)
	}
	if err != nil {
		return nil, nil, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		f.Close()
		return nil, nil, statErr
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("usage journal must be a regular file")
	}
	if info.Size() == 0 {
		tip, tipExists, tipErr := s.readUsageChainTipLocked()
		if tipErr != nil {
			f.Close()
			if errors.Is(tipErr, errInvalidUsageChainState) {
				return nil, nil, s.damagedJournal(tipErr.Error())
			}
			return nil, nil, tipErr
		}
		if tipExists && (tip.Sequence > 0 || tip.HeaderDigest != "") {
			f.Close()
			return nil, nil, s.damagedJournal("usage journal was truncated")
		}
	}
	return f, info, nil
}

func (s *Store) appendJournalLineLocked(data []byte, legacyHistory bool) error {
	if len(data) >= 64<<10 {
		return fmt.Errorf("usage record exceeds limit")
	}
	path := s.usagePathLocked()
	f, info, err := s.openUsageForAppendLocked()
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	// New records are always sealed. Empty, header-only, and previously
	// unchained journals start their chain at sequence 1 with an empty previous
	// digest (linkUsageChain accepts an unchained prefix before sequence 1).
	// Check the 64 KiB limit after sealing so a line cannot outgrow the scanner.
	nextSeq := s.usageChainSeq + 1
	prevDigest := s.usageChainDigest
	if info.Size() == 0 {
		nextSeq = 1
		prevDigest = ""
	}
	sealed, _, err := sealUsageRecord(data, nextSeq, prevDigest)
	if err != nil {
		return err
	}
	if len(sealed) >= 64<<10 {
		return fmt.Errorf("usage record exceeds limit")
	}
	data = sealed
	headerDigest := s.usageChainHeaderDigest
	if info.Size() == 0 {
		header, err := json.Marshal(UsageAttempt{Version: 1, LegacyHistory: legacyHistory})
		if err != nil {
			return err
		}
		headerLine := append(header, '\n')
		if _, err := f.Write(headerLine); err != nil {
			return err
		}
		headerDigest = hashUsageRecord(headerLine)
		// The header is not an attempt. The next record starts the chain.
		s.usageChainSeq = 0
		s.usageChainDigest = ""
		s.usageChainHeaderDigest = headerDigest
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if usageAppendFault != nil {
		if err := usageAppendFault(); err != nil {
			// The bytes were not written. Reload will see the previous prefix.
			s.usageLoaded = false
			s.usageInfo = nil
			return err
		}
	}
	line := append(data, '\n')
	if _, err := f.Write(line); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := syncRecoveryDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	s.usageInfo, err = f.Stat()
	if err != nil {
		return err
	}
	nextDigest := hashUsageRecord(line)
	if headerDigest == "" {
		if _, seekErr := f.Seek(0, 0); seekErr == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 4096), 64<<10)
			if sc.Scan() {
				headerDigest = hashUsageRecord(append(append([]byte(nil), sc.Bytes()...), '\n'))
			}
		}
	}
	if err := s.writeUsageChainTipLocked(usageChainTip{
		Version:      1,
		Sequence:     nextSeq,
		Digest:       nextDigest,
		HeaderDigest: headerDigest,
	}); err != nil {
		return err
	}
	s.usageChainSeq = nextSeq
	s.usageChainDigest = nextDigest
	s.usageChainHeaderDigest = headerDigest
	return nil
}

// AcceptUsageLowerBound records an audited acknowledgment of a historical
// metering gap or carried-forward lower bound so strict metering can proceed
// while enforcing session caps against the recorded subtotal. Any remaining
// unquarantined artifact or subsequent incomplete attempt blocks again.
func (s *Store) AcceptUsageLowerBound() (totals UsageTotals, changed bool, acceptErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	recorded := false
	defer func() {
		if acceptErr != nil && !recorded {
			s.usageLoaded = false
			s.usageWriteFailed = true
			s.usageFailureReported = false
		}
	}()
	if s.usageWriteFailed {
		if err := s.reopenUsageAfterWriteFailureLocked(); err != nil {
			return UsageTotals{}, false, err
		}
	}
	if s.closed {
		return UsageTotals{}, false, os.ErrClosed
	}
	if err := s.loadUsageLocked(); err != nil {
		return UsageTotals{}, false, err
	}
	if s.usageTotals.RecoveryGap {
		return UsageTotals{}, false, BlockingUsageError(s.usageRecovery.Artifacts)
	}
	if s.usageTotals.TokenCountsComplete() && s.usageTotals.UnpricedAttempts() == 0 {
		recorded = true
		return s.usageTotals, false, nil
	}
	if s.usageTotals.LowerBoundBaselineReady() {
		if s.usageTotals.lastAcceptID != "" && !s.hasCommittedAcceptAuditLocked(s.usageTotals.lastAcceptID) {
			committedReport := s.usageRecovery
			committedReport.LowerBoundAccepted = true
			committedReport.ChainSequences = s.usageChainSeq
			if err := s.auditAcceptLowerBoundLocked("accept_lower_bound", s.usageTotals.lastAcceptID, committedReport); err != nil {
				recorded = true
				return UsageTotals{}, false, err
			}
			s.usageRecovery = committedReport
			recorded = true
			return s.usageTotals, true, nil
		}
		recorded = true
		return s.usageTotals, false, nil
	}
	id := rand.Text()
	ack := UsageAttempt{
		Version:          1,
		ID:               id,
		Operation:        "usage_repair_accept_lower_bound",
		Request:          llm.RequestTrace{ID: id},
		AcceptLowerBound: true,
	}
	nextTotals := s.usageTotals
	if err := nextTotals.add(ack); err != nil {
		return UsageTotals{}, false, err
	}
	data, err := json.Marshal(ack)
	if err != nil {
		return UsageTotals{}, false, err
	}
	intentReport := s.usageRecovery
	intentReport.LowerBoundAccepted = false
	if err := s.auditAcceptLowerBoundLocked("accept_lower_bound_intent", id, intentReport); err != nil {
		recorded = true
		return UsageTotals{}, false, err
	}
	if err := s.appendJournalLineLocked(data, s.usageTotals.LegacyHistory); err != nil {
		return UsageTotals{}, false, err
	}
	s.usageTotals = nextTotals
	s.usageRecovery.LowerBoundAccepted = true
	s.usageRecovery.ChainSequences = s.usageChainSeq
	recorded = true
	if err := s.auditAcceptLowerBoundLocked("accept_lower_bound", id, s.usageRecovery); err != nil {
		return UsageTotals{}, true, err
	}
	return s.usageTotals, true, nil
}

func writeDiscontinuityPendingMarkerInRoot(familyRoot *os.Root, familyDir string) error {
	pending, err := familyRoot.OpenFile(usagePendingPrefix+rand.Text(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return errors.Join(pending.Sync(), pending.Close(), syncRecoveryDirectory(familyDir))
}

// Resolve only within the session root and reject aliasing of another owner's
// artifact family before opening the nonblocking regular-file journal.
func (s *Store) openUsageLocked(create bool) (*os.File, error) {
	path := s.usagePathLocked()
	root, err := os.OpenRoot(Dir())
	if err != nil {
		return nil, err
	}
	defer root.Close()
	family := filepath.Base(filepath.Dir(path))
	if create {
		if err := root.Mkdir(family, 0700); err != nil && !os.IsExist(err) {
			return nil, err
		}
		if err := syncRecoveryDirectory(Dir()); err != nil {
			return nil, err
		}
	}
	info, err := root.Lstat(family)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("usage artifact family must be a directory without symlinks")
	}
	rel := filepath.Join(family, "usage.jsonl")
	current, statErr := root.Lstat(rel)
	if s.usageInfo != nil && (statErr != nil || !os.SameFile(s.usageInfo, current) || current.Size() != s.usageInfo.Size() || !current.ModTime().Equal(s.usageInfo.ModTime())) {
		// A hot writer must never recreate/rebase a vanished or replaced ledger.
		// Persist the discontinuity separately before reporting it, so a cold
		// writer still sees the missing history even when the prefix is gone.
		familyRoot, markerErr := openSessionChildDirRoot(root, family, false)
		if markerErr == nil {
			markerErr = writeDiscontinuityPendingMarkerInRoot(familyRoot, filepath.Dir(path))
			markerErr = errors.Join(markerErr, familyRoot.Close())
		}
		return nil, errors.Join(fmt.Errorf("usage journal changed outside this writer"), markerErr)
	}
	if statErr == nil {
		if !current.Mode().IsRegular() {
			return nil, fmt.Errorf("usage journal must be a regular file without symlinks")
		}
	} else if !os.IsNotExist(statErr) {
		return nil, statErr
	}
	flags := os.O_RDWR | imageBlobReadFlags
	if create {
		flags |= os.O_CREATE
	}
	f, err := root.OpenFile(rel, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("invalid usage journal: %v", err)
	}
	if err := checkTranscriptLinks(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (s *Store) openUsageReadOnlyLocked() (*os.File, error) {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if err != nil {
		return nil, err
	}
	defer familyRoot.Close()
	current, err := familyRoot.Lstat("usage.jsonl")
	if err != nil {
		return nil, err
	}
	if !current.Mode().IsRegular() {
		return nil, fmt.Errorf("usage journal must be a regular file without symlinks")
	}
	f, err := familyRoot.OpenFile("usage.jsonl", os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("invalid usage journal: %v", err)
	}
	if err := checkTranscriptLinks(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func checkUsageLineLimit(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 64<<10)
	for sc.Scan() {
	}
	return sc.Err()
}

// TokenCountsComplete describes measured coverage separately from whether the
// writer/journal is available. A recovery backup is durable evidence that a
// final attempt was lost, even after its invalid tail has been truncated.
func (t UsageTotals) TokenCountsComplete() bool {
	return !t.LegacyHistory && !t.RecoveryGap && !t.LowerBound && t.UnreportedAttempts == 0 && t.PartialAttempts == 0 && t.InvalidAttempts == 0
}

// CostComplete reports whether the journal accounts for the cost of every
// attempt in the session. Accepting a lower bound only affects enforcement.
func (t UsageTotals) CostComplete() bool {
	return !t.LegacyHistory && !t.RecoveryGap && !t.LowerBound && t.UnpricedAttempts() == 0
}

// noteCoverage keeps the trailing runs used to seed the next turn's bound.
// A rejection, a transient failure, and a retryable rate-limit or gateway
// refusal are skipped, so none of them extends or resets a run of incomplete
// reports.
func (t *UsageTotals) noteCoverage(a UsageAttempt) {
	if a.Request.Outcome != "" && a.Request.Outcome != "complete" || a.Request.RejectedBeforeInference() || a.Request.TransientFailure() || a.Request.StatusCode == http.StatusTooManyRequests || a.Request.StatusCode == http.StatusForbidden {
		return
	}
	if a.InvalidUsage || a.Request.Usage == nil || !a.Request.TokensComplete {
		t.trailingTokenGaps++
	} else {
		t.trailingTokenGaps = 0
	}
	if a.EstimateUSD == nil && a.ExactEstimateUSD == "" {
		t.trailingUnpriced++
	} else {
		t.trailingUnpriced = 0
	}
}

// TrailingUnmeteredAttempts is how many of the latest finished attempts lack
// the evidence a new turn would still need. countPriceGaps includes attempts
// whose tokens were complete but which carry no price; rejections and
// transient failures are already excluded from both runs.
func (t UsageTotals) TrailingUnmeteredAttempts(countPriceGaps bool) int {
	if countPriceGaps && t.trailingUnpriced > t.trailingTokenGaps {
		return t.trailingUnpriced
	}
	return t.trailingTokenGaps
}

// LowerBoundTokensAccepted reports whether historical token metering gaps have
// been explicitly acknowledged and no unquarantined gap or newer incomplete
// attempt occurred since that acknowledgment.
func (t UsageTotals) LowerBoundTokensAccepted() bool {
	if !t.LowerBoundAccepted || t.RecoveryGap {
		return false
	}
	return t.UnreportedAttempts == t.accepted.unreportedAttempts &&
		t.PartialAttempts == t.accepted.partialAttempts &&
		t.InvalidAttempts == t.accepted.invalidAttempts
}

// LowerBoundCostAccepted reports whether historical cost metering gaps have
// been explicitly acknowledged and no unquarantined gap or newer unpriced or
// incomplete attempt occurred since that acknowledgment.
func (t UsageTotals) LowerBoundCostAccepted() bool {
	return t.LowerBoundTokensAccepted() && t.UnpricedAttempts() == t.accepted.unpricedAttempts
}

// LowerBoundBaselineReady reports whether both historical token and cost gaps
// are covered by the latest lower-bound acknowledgment.
func (t UsageTotals) LowerBoundBaselineReady() bool {
	return t.LowerBoundCostAccepted()
}

// UnpricedAttempts counts requests whose cost is unknown.
func (t UsageTotals) UnpricedAttempts() int {
	return t.Attempts - t.PricedAttempts - t.RejectedAttempts
}

// ExactCost returns the recorded subtotal as an independent value.
func (t UsageTotals) ExactCost() *big.Rat {
	cost := new(big.Rat)
	if t.exactEstimateUSD != nil {
		cost.Set(t.exactEstimateUSD)
	}
	return cost
}

func (s *Store) rememberCommitted(id string) {
	for _, existing := range s.usageCommitted {
		if existing == id {
			return
		}
	}
	s.usageCommitted = append(s.usageCommitted, id)
}

func (s *Store) rememberNotDispatched(id string) {
	for _, existing := range s.usageNotDispatched {
		if existing == id {
			return
		}
	}
	s.usageNotDispatched = append(s.usageNotDispatched, id)
}

func usageArtifactsLocked(journalPath string, pending map[string]bool, backups []string) []UsageArtifact {
	var artifacts []UsageArtifact
	for id := range pending {
		artifacts = append(artifacts, UsageArtifact{
			Path:   filepath.Join(filepath.Dir(journalPath), usagePendingPrefix+id),
			Kind:   "pending_marker",
			Reason: "unmatched crash or discontinuity marker; usage may have been spent",
		})
	}
	for _, path := range backups {
		artifacts = append(artifacts, UsageArtifact{
			Path: path, Kind: "recovery_backup", Reason: "torn tail retained as evidence; RecoveryGap stays until quarantine",
		})
	}
	slices.SortFunc(artifacts, func(a, b UsageArtifact) int { return strings.Compare(a.Path, b.Path) })
	return artifacts
}

// reopenUsageAfterWriteFailureLocked keeps the failed attempt's evidence and
// lets a later call use a fresh descriptor. The pending marker, or a torn tail
// recovered on the next open, is what proves the attempt was not discarded.
func (s *Store) reopenUsageAfterWriteFailureLocked() error {
	if !s.usageWriteFailed {
		return nil
	}
	s.usageLoaded = false
	s.usageInfo = nil
	s.usageWriteFailed = false
	s.usageFailureReported = false
	if err := s.loadUsageLocked(); err != nil {
		s.usageWriteFailed = true
		s.usageFailureReported = true
		return fmt.Errorf("provider usage persistence failed; accounting incomplete for this writer: %w", err)
	}
	// The failed call may have cleared the loaded flag without refreshing the
	// totals. A successful reopen replaces both.
	return nil
}
