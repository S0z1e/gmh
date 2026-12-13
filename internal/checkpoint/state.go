// Package checkpoint preserves source facts independently of model summaries.
// A checkpoint describes history; it never grants approval or certifies the
// current workspace. Callers must still consult live policy and verification.
package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"velorax/internal/textutil"
	"velorax/internal/verification"
)

const (
	Version                     = 1
	MaxBytes                    = 256 << 10
	MaxEntries                  = 2048
	MaxTextBytes                = 64 << 10
	MaxConstraintBytes          = 64 << 10
	MaxConstraintEntries        = 128
	MaxMemberToolBytes          = 64
	MaxMemberCommandBytes       = 128
	MaxMemberPreviewBytes       = 256
	AggregateFailureFingerprint = "checkpoint:aggregated_unresolved_failures"
)

// Text retains an exact source statement. Source is a stable transcript record
// identity, not a model-generated paraphrase. The caller classifies human
// instructions as constraints and assistant/user-answer statements as decisions;
// their original wording remains available to interpret scope and supersession.
type Text struct {
	Source  string `json:"source"`
	Content string `json:"content"`
}

// Excerpt keeps both ends of a large observation and its full-content digest.
// Bytes is the original byte count; omitted middle text is never implied present.
type Excerpt struct {
	Head   string `json:"head"`
	Tail   string `json:"tail,omitempty"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

func Observe(text string, limit int) (Excerpt, error) {
	if !utf8.ValidString(text) || limit < 8 || limit > MaxTextBytes {
		return Excerpt{}, fmt.Errorf("invalid checkpoint observation or limit")
	}
	sum := sha256.Sum256([]byte(text))
	out := Excerpt{SHA256: hex.EncodeToString(sum[:]), Bytes: len(text)}
	if len(text) <= limit {
		out.Head = text
		return out, nil
	}
	head, tail := limit/2, len(text)-(limit-limit/2)
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	out.Head, out.Tail = text[:head], text[tail:]
	return out, nil
}

type FailureMember struct {
	Fingerprint string `json:"fingerprint"`
	Interrupted bool   `json:"interrupted,omitempty"`
	Count       int    `json:"count,omitempty"`
	Seq         int64  `json:"seq,omitempty"`
	Tool        string `json:"tool,omitempty"`
	Command     string `json:"command,omitempty"`
	Preview     string `json:"preview,omitempty"`
}

func (m FailureMember) occurrences() int {
	if m.Count > 1 {
		return m.Count
	}
	return 1
}

type Failure struct {
	Fingerprint        string          `json:"fingerprint"`
	Source             string          `json:"source"`
	Tool               string          `json:"tool"`
	Command            string          `json:"command,omitempty"`
	Cwd                string          `json:"cwd,omitempty"`
	Output             Excerpt         `json:"output"`
	Interrupted        bool            `json:"interrupted,omitempty"`
	Seq                int64           `json:"seq,omitempty"`
	Aggregate          bool            `json:"aggregate,omitempty"`
	ExcerptFingerprint string          `json:"excerpt_fingerprint,omitempty"`
	Count              int             `json:"count,omitempty"`
	ConfirmedCount     int             `json:"confirmed_count,omitempty"`
	InterruptedCount   int             `json:"interrupted_count,omitempty"`
	Members            []FailureMember `json:"members,omitempty"`
}

func (f Failure) occurrences() int {
	if f.Count > 1 {
		return f.Count
	}
	return 1
}

type PendingCall struct {
	ID              string `json:"id"`
	Tool            string `json:"tool"`
	ArgumentsSHA256 string `json:"arguments_sha256"`
}

type JobStatus string

const (
	Running JobStatus = "running"
	Done    JobStatus = "done"
	Unknown JobStatus = "unknown"
)

// ID plus Started identifies a job incarnation, including registries that reuse
// display IDs after restart. Running is only an observation at checkpoint time.
type Job struct {
	ID              string    `json:"id"`
	Started         time.Time `json:"started"`
	Deadline        time.Time `json:"deadline,omitempty"`
	Unlimited       bool      `json:"unlimited,omitempty"`
	InvocationID    string    `json:"invocation_id,omitempty"`
	Command         string    `json:"command"`
	Cwd             string    `json:"cwd,omitempty"`
	OutputFile      string    `json:"output_file,omitempty"`
	OutputID        string    `json:"output_id,omitempty"`
	OutputReceipt   string    `json:"output_receipt,omitempty"`
	PID             int       `json:"pid,omitempty"`
	PGID            int       `json:"pgid,omitempty"`
	ProcessStarted  string    `json:"process_started,omitempty"`
	Status          JobStatus `json:"status"`
	ExitCode        *int      `json:"exit_code,omitempty"`
	Error           string    `json:"error,omitempty"`
	Delivered       bool      `json:"delivered,omitempty"`
	AdoptionNoticed bool      `json:"adoption_noticed,omitempty"`
	UnknownNoticed  bool      `json:"unknown_noticed,omitempty"`
}

// Artifact is a reference, never file contents or proof that a mutable path
// still exists. SHA256, when present, identifies immutable captured bytes.
type Artifact struct {
	Kind      string `json:"kind"` // image, tool_output, transcript, workspace_path
	Path      string `json:"path"`
	Source    string `json:"source"`
	SHA256    string `json:"sha256,omitempty"`
	MediaType string `json:"media_type,omitempty"`
}

type State struct {
	Version      int                     `json:"version"`
	ActiveTask   *Text                   `json:"active_task,omitempty"`
	Constraints  []Text                  `json:"constraints,omitempty"`
	Decisions    []Text                  `json:"decisions,omitempty"`
	Verification []verification.Evidence `json:"verification,omitempty"`
	Failures     []Failure               `json:"failures,omitempty"`
	Pending      []PendingCall           `json:"pending,omitempty"`
	Jobs         []Job                   `json:"jobs,omitempty"`
	Artifacts    []Artifact              `json:"artifacts,omitempty"`
	Evictions    *EvictionStats          `json:"evictions,omitempty"`
}

// Delta contains facts in observation order, not model proposals. A later
// verification attempt replaces the prior attempt of that named check, even
// when the later attempt failed. Only an observed successful rerun may resolve
// a failure fingerprint. Empty fields never silently erase preserved sources.
type Delta struct {
	ActiveTask       *Text
	Constraints      []Text
	Decisions        []Text
	Verification     []verification.Evidence
	Failures         []Failure
	ResolvedFailures []string
	Pending          []PendingCall
	ResolvedCalls    []string
	Jobs             []Job
	RefreshJobs      bool
	Artifacts        []Artifact
}

// Merge owns its result and leaves both inputs unchanged, including on errors.
// Bounds fail closed instead of evicting or compacting historical records.
func Merge(previous State, d Delta) (State, error) {
	if err := d.validate(true); err != nil {
		return State{}, err
	}
	return mergeValidated(previous, d, false)
}

// EvictionStats reports how many records of each class were evicted or
// compacted to keep a checkpoint within bounds.
type EvictionStats struct {
	Constraints         int `json:"constraints,omitempty"`
	Artifacts           int `json:"artifacts,omitempty"`
	Jobs                int `json:"jobs,omitempty"`
	Decisions           int `json:"decisions,omitempty"`
	InterruptedFailures int `json:"interrupted_failures,omitempty"`
	Failures            int `json:"failures,omitempty"`
}

func (e EvictionStats) Total() int {
	sum := 0
	for _, v := range []int{e.Constraints, e.Artifacts, e.Jobs, e.Decisions, e.InterruptedFailures, e.Failures} {
		if v > math.MaxInt-sum {
			return math.MaxInt
		}
		sum += v
	}
	return sum
}

func (e *EvictionStats) Add(other EvictionStats) {
	e.Constraints += other.Constraints
	e.Artifacts += other.Artifacts
	e.Jobs += other.Jobs
	e.Decisions += other.Decisions
	e.InterruptedFailures += other.InterruptedFailures
	e.Failures += other.Failures
}

func (e EvictionStats) String() string {
	return fmt.Sprintf("constraints=%d artifacts=%d jobs=%d decisions=%d interrupted_failures=%d failures=%d",
		e.Constraints, e.Artifacts, e.Jobs, e.Decisions, e.InterruptedFailures, e.Failures)
}

// MergeWithEviction behaves like Merge, but deduplicates and bounds older
// non-active constraints and, when the combined state exceeds MaxEntries or
// MaxBytes, deterministically evicts the oldest lowest-priority historical
// records (artifacts, delivered jobs, finished/unknown jobs, decisions),
// compacts older unresolved failures into a single aggregate entry (counts
// plus latest excerpt) rather than dropping them, and only evicts non-active
// constraints if bounds still fail. ActiveTask, Pending, Verification, Running
// jobs, and unresolved failure coverage are preserved; if those mandatory
// records still exceed limits, it fails closed.
func MergeWithEviction(previous State, d Delta) (State, error) {
	out, _, err := MergeWithEvictionStats(previous, d)
	return out, err
}

// MergeWithEvictionStats is MergeWithEviction returning structured eviction counts.
func MergeWithEvictionStats(previous State, d Delta) (State, EvictionStats, error) {
	merged, err := MergeUnbounded(previous, d)
	if err != nil {
		return State{}, EvictionStats{}, err
	}
	return FinalizeWithEvictionStats(merged)
}

// MergeUnbounded applies Delta onto previous without enforcing checkpoint-wide
// MaxEntries/MaxBytes bounds or evicting records. Per-record validation and
// source/pending invariants still apply. Callers folding multiple transcript
// observations should finalize with FinalizeWithEvictionStats after folding so
// temporary overflows that are resolved by later outcomes do not fail early.
func MergeUnbounded(previous State, d Delta) (State, error) {
	if err := d.validate(false); err != nil {
		return State{}, err
	}
	return mergeValidatedWithStats(previous, d, false, true, nil)
}

// MergeUnboundedInPlace mutates s directly with d without enforcing
// checkpoint-wide entry or byte bounds. Callers must own s exclusively
// (or clone it first when retaining a prior snapshot).
func MergeUnboundedInPlace(s *State, d Delta) error {
	if s.Version == 0 {
		if s.ActiveTask != nil || len(s.Constraints)+len(s.Decisions)+len(s.Verification)+len(s.Failures)+len(s.Pending)+len(s.Jobs)+len(s.Artifacts) != 0 {
			return fmt.Errorf("unversioned checkpoint contains state")
		}
		s.Version = Version
	}
	if err := d.validate(false); err != nil {
		return err
	}
	return applyDeltaInPlace(s, d)
}

// MergeUnboundedBatch applies a slice of deltas onto previous in a single clone,
// avoiding O(N^2) intermediate slice copies when folding many deltas.
func MergeUnboundedBatch(previous State, deltas []Delta) (State, error) {
	out := Clone(previous)
	for _, d := range deltas {
		if err := MergeUnboundedInPlace(&out, d); err != nil {
			return State{}, err
		}
	}
	return out, nil
}

// FinalizeWithEvictionStats bounds constraints and evicts/compacts historical
// records as needed so s fits within MaxEntries and MaxBytes.
func FinalizeWithEvictionStats(s State) (State, EvictionStats, error) {
	out := Clone(s)
	if out.Version == 0 {
		if out.ActiveTask != nil || len(out.Constraints)+len(out.Decisions)+len(out.Verification)+len(out.Failures)+len(out.Pending)+len(out.Jobs)+len(out.Artifacts) != 0 {
			return State{}, EvictionStats{}, fmt.Errorf("unversioned checkpoint contains state")
		}
		out.Version = Version
	}
	ensureFailureSeqs(out.Failures)
	var stats EvictionStats
	boundConstraints(&out, &stats)
	encoded, err := encodeWithEviction(&out, MaxBytes, &stats, true)
	if err != nil {
		return State{}, EvictionStats{}, err
	}
	decoded, err := Decode(encoded)
	return decoded, stats, err
}

// Clone returns a detached deep copy of s.
func Clone(s State) State {
	out := s
	if s.ActiveTask != nil {
		cp := *s.ActiveTask
		out.ActiveTask = &cp
	}
	out.Constraints = slices.Clone(s.Constraints)
	out.Decisions = slices.Clone(s.Decisions)
	out.Verification = slices.Clone(s.Verification)
	for i := range out.Verification {
		if out.Verification[i].ExitCode != nil {
			code := *out.Verification[i].ExitCode
			out.Verification[i].ExitCode = &code
		}
	}
	out.Failures = slices.Clone(s.Failures)
	for i := range out.Failures {
		out.Failures[i].Members = slices.Clone(out.Failures[i].Members)
	}
	out.Pending = slices.Clone(s.Pending)
	out.Jobs = slices.Clone(s.Jobs)
	for i := range out.Jobs {
		if out.Jobs[i].ExitCode != nil {
			code := *out.Jobs[i].ExitCode
			out.Jobs[i].ExitCode = &code
		}
	}
	out.Artifacts = slices.Clone(s.Artifacts)
	if s.Evictions != nil {
		cp := *s.Evictions
		out.Evictions = &cp
	}
	return out
}

func mergeValidated(previous State, d Delta, allowEviction bool) (State, error) {
	return mergeValidatedWithStats(previous, d, allowEviction, false, nil)
}

func mergeValidatedWithStats(previous State, d Delta, allowEviction bool, skipBounds bool, stats *EvictionStats) (State, error) {
	if previous.Version == 0 {
		if previous.ActiveTask != nil || len(previous.Constraints)+len(previous.Decisions)+len(previous.Verification)+len(previous.Failures)+len(previous.Pending)+len(previous.Jobs)+len(previous.Artifacts) != 0 {
			return State{}, fmt.Errorf("unversioned checkpoint contains state")
		}
		previous.Version = Version
	}
	var out State
	if skipBounds {
		out = Clone(previous)
	} else {
		if _, err := Encode(previous); err != nil {
			return State{}, err
		}
		out = Clone(previous)
	}
	if err := applyDeltaInPlace(&out, d); err != nil {
		return State{}, err
	}
	if skipBounds {
		return out, nil
	}
	var err error
	var encoded []byte
	if allowEviction {
		boundConstraints(&out, stats)
		encoded, err = encodeWithEviction(&out, MaxBytes, stats, true)
	} else {
		encoded, err = Encode(out)
	}
	if err != nil {
		return State{}, err
	}
	return Decode(encoded) // Detach incoming slices and pointer fields too.
}

// EncodeForSummary encodes an independent view of the checkpoint within the
// summary's available bytes, retaining the full state for persistence.
// Like MergeWithEviction, EncodeForSummary never drops unresolved Failures
// (compacting >1 into an aggregate entry if needed) and never evicts Constraints.
func EncodeForSummary(s State, maxBytes int) ([]byte, error) {
	b, _, err := EncodeForSummaryStats(s, maxBytes)
	return b, err
}

// EncodeForSummaryStats is EncodeForSummary returning structured eviction counts.
func EncodeForSummaryStats(s State, maxBytes int) ([]byte, EvictionStats, error) {
	// Eviction may move job/failure entries in place.
	s.Jobs = slices.Clone(s.Jobs)
	s.Failures = slices.Clone(s.Failures)
	for i := range s.Failures {
		s.Failures[i].Members = slices.Clone(s.Failures[i].Members)
	}
	ensureFailureSeqs(s.Failures)
	if s.Evictions != nil {
		cp := *s.Evictions
		s.Evictions = &cp
	}
	var stats EvictionStats
	b, err := encodeWithEviction(&s, maxBytes, &stats, false)
	return b, stats, err
}

var encodeBufPool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, 16*1024)) },
}

func encodeToScratch(s *State, maxBytes int, dst *[]byte) (int, error) {
	if err := s.validateLimits(); err != nil {
		return 0, err
	}
	buf := encodeBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 512*1024 {
			encodeBufPool.Put(buf)
		}
	}()
	if err := json.NewEncoder(buf).Encode(*s); err != nil {
		return 0, err
	}
	raw := buf.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	n := len(raw)
	if n > maxBytes {
		return n, fmt.Errorf("checkpoint exceeds %d bytes", maxBytes)
	}
	if dst != nil {
		*dst = append((*dst)[:0], raw...)
	}
	return n, nil
}

func encodeWithinLimit(s *State, maxBytes int) ([]byte, error) {
	var out []byte
	if _, err := encodeToScratch(s, maxBytes, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// evictTierBatch uses interpolation-seeded binary search to find the minimal
// count k in [1, total] of evictions within a strictly monotonic drop tier so
// the encoded checkpoint fits within maxBytes and MaxEntries/MaxBytes bounds.
// Produces the exact same state and EvictionStats as calling evictOneOldest
// one by one, in O(log N) worst-case (and typically ~3) marshals.
func evictTierBatch(s *State, maxBytes int, stats *EvictionStats, total int, apply func(base State, k int) State, record func(*EvictionStats, int)) ([]byte, bool) {
	if total <= 0 {
		return nil, false
	}
	buildCand := func(k int) State {
		cand := apply(*s, k)
		if cand.Evictions == nil {
			cand.Evictions = &EvictionStats{}
		} else {
			cp := *cand.Evictions
			cand.Evictions = &cp
		}
		record(cand.Evictions, k)
		return cand
	}
	// First check whether dropping all items in this tier is sufficient.
	full := buildCand(total)
	var bestEnc []byte
	fullBytes, err := encodeToScratch(&full, maxBytes, &bestEnc)
	if err != nil {
		// Still doesn't fit even after dropping the whole tier; commit all drops.
		*s = full
		if stats != nil {
			record(stats, total)
		}
		return nil, false
	}
	if total == 1 {
		*s = full
		if stats != nil {
			record(stats, 1)
		}
		return bestEnc, true
	}
	// Binary search the smallest k in [1, total] that fits, using secant
	// interpolation whenever byte sizes are available and reusing bestEnc.
	lo, hi := 1, total
	bestState := full
	bestK := total
	loBytes, hiBytes := 0, fullBytes
	iter := 0
	for lo < hi {
		mid := lo + (hi-lo)/2
		if iter%2 == 1 && loBytes > maxBytes && hiBytes > 0 && loBytes > hiBytes {
			span := hi - lo
			est := lo + int(int64(loBytes-maxBytes)*int64(span)/int64(loBytes-hiBytes))
			if est > lo && est < hi {
				mid = est
			}
		}
		iter++
		cand := buildCand(mid)
		if n, e := encodeToScratch(&cand, maxBytes, &bestEnc); e == nil {
			bestState = cand
			bestK = mid
			hi = mid
			hiBytes = n
		} else {
			lo = mid + 1
			loBytes = n
		}
	}
	*s = bestState
	if stats != nil {
		record(stats, bestK)
	}
	return bestEnc, true
}

func encodeWithEviction(s *State, maxBytes int, stats *EvictionStats, evictConstraints bool) ([]byte, error) {
	// Never mask structural validation errors (e.g., duplicate text sources,
	// invalid digests, bad versions) by evicting historical records.
	if err := s.validateStructure(); err != nil {
		return nil, err
	}
	if encoded, err := encodeWithinLimit(s, maxBytes); err == nil {
		return encoded, nil
	}

	// Tier 1: Artifacts (oldest first).
	if len(s.Artifacts) > 0 {
		if enc, ok := evictTierBatch(s, maxBytes, stats, len(s.Artifacts),
			func(base State, k int) State { base.Artifacts = base.Artifacts[k:]; return base },
			func(e *EvictionStats, k int) { e.Artifacts += k },
		); ok {
			return enc, nil
		}
	}

	// Tier 2: Jobs where Status == Done && Delivered (oldest first).
	deliveredIdxs := make([]int, 0)
	for i, j := range s.Jobs {
		if j.Status == Done && j.Delivered {
			deliveredIdxs = append(deliveredIdxs, i)
		}
	}
	if len(deliveredIdxs) > 0 {
		if enc, ok := evictTierBatch(s, maxBytes, stats, len(deliveredIdxs),
			func(base State, k int) State {
				base.Jobs = dropIndices(base.Jobs, deliveredIdxs[:k])
				return base
			},
			func(e *EvictionStats, k int) { e.Jobs += k },
		); ok {
			return enc, nil
		}
	}

	// Tier 3: Jobs where Status == Done || Status == Unknown (oldest first).
	finishedIdxs := make([]int, 0)
	for i, j := range s.Jobs {
		if j.Status == Done || j.Status == Unknown {
			finishedIdxs = append(finishedIdxs, i)
		}
	}
	if len(finishedIdxs) > 0 {
		if enc, ok := evictTierBatch(s, maxBytes, stats, len(finishedIdxs),
			func(base State, k int) State {
				base.Jobs = dropIndices(base.Jobs, finishedIdxs[:k])
				return base
			},
			func(e *EvictionStats, k int) { e.Jobs += k },
		); ok {
			return enc, nil
		}
	}

	// Tier 4: Decisions (oldest first).
	if len(s.Decisions) > 0 {
		if enc, ok := evictTierBatch(s, maxBytes, stats, len(s.Decisions),
			func(base State, k int) State { base.Decisions = base.Decisions[k:]; return base },
			func(e *EvictionStats, k int) { e.Decisions += k },
		); ok {
			return enc, nil
		}
	}

	// Tier 5: Compact unresolved failures step-by-step (order & member growth can be non-linear).
	for compactOneFailure(s, stats) {
		if encoded, err := encodeWithinLimit(s, maxBytes); err == nil {
			return encoded, nil
		}
	}

	// Tier 6: Non-active constraints (oldest first), if permitted.
	if evictConstraints {
		constraintIdxs := make([]int, 0)
		for i, c := range s.Constraints {
			if s.ActiveTask != nil && c == *s.ActiveTask {
				continue
			}
			constraintIdxs = append(constraintIdxs, i)
		}
		if len(constraintIdxs) > 0 {
			if enc, ok := evictTierBatch(s, maxBytes, stats, len(constraintIdxs),
				func(base State, k int) State {
					base.Constraints = dropIndices(base.Constraints, constraintIdxs[:k])
					return base
				},
				func(e *EvictionStats, k int) { e.Constraints += k },
			); ok {
				return enc, nil
			}
		}
	}

	return encodeWithinLimit(s, maxBytes)
}

func dropIndices[T any](items []T, drop []int) []T {
	out := make([]T, 0, len(items)-len(drop))
	d := 0
	for i, item := range items {
		if d < len(drop) && drop[d] == i {
			d++
			continue
		}
		out = append(out, item)
	}
	return out
}

func recordEviction(s *State, stats *EvictionStats, apply func(*EvictionStats)) {
	if stats != nil {
		apply(stats)
	}
	if s.Evictions == nil {
		s.Evictions = &EvictionStats{}
	}
	apply(s.Evictions)
}

// compactOneFailure folds the oldest non-aggregate failure (interrupted unknown
// failures before confirmed failures) into the single aggregate failure entry,
// tracking member identities for resolution and preserving excerpt recency
// independently of eviction priority.
func compactOneFailure(s *State, stats *EvictionStats) bool {
	aggIdx := -1
	nonAgg := 0
	victimIdx := -1
	victimInterruptedIdx := -1
	for i, f := range s.Failures {
		if f.Aggregate {
			aggIdx = i
			continue
		}
		nonAgg++
		if f.Interrupted && victimInterruptedIdx < 0 {
			victimInterruptedIdx = i
		}
		if victimIdx < 0 {
			victimIdx = i
		}
	}
	if nonAgg == 0 || (aggIdx < 0 && nonAgg < 2) {
		return false
	}
	if victimInterruptedIdx >= 0 {
		victimIdx = victimInterruptedIdx
	}
	victim := s.Failures[victimIdx]
	var agg Failure
	if aggIdx >= 0 {
		agg = s.Failures[aggIdx]
		agg.Members = slices.Clone(agg.Members)
	} else {
		agg = Failure{
			Fingerprint: AggregateFailureFingerprint,
			Aggregate:   true,
		}
	}
	if aggIdx < 0 || victim.Seq >= agg.Seq {
		agg.Source = victim.Source
		agg.Tool = victim.Tool
		agg.Command = victim.Command
		agg.Cwd = victim.Cwd
		agg.Output = victim.Output
		agg.Seq = victim.Seq
		agg.ExcerptFingerprint = victim.Fingerprint
	}
	agg.Count += victim.occurrences()
	agg.Members = append(agg.Members, FailureMember{
		Fingerprint: victim.Fingerprint,
		Interrupted: victim.Interrupted,
		Count:       victim.Count,
		Seq:         victim.Seq,
		Tool:        textutil.Prefix(victim.Tool, MaxMemberToolBytes),
		Command:     textutil.Prefix(victim.Command, MaxMemberCommandBytes),
		Preview:     compactExcerptPreview(victim.Output, MaxMemberPreviewBytes),
	})
	if victim.Interrupted {
		agg.InterruptedCount++
		recordEviction(s, stats, func(e *EvictionStats) { e.InterruptedFailures++ })
	} else {
		agg.ConfirmedCount++
		recordEviction(s, stats, func(e *EvictionStats) { e.Failures++ })
	}
	rest := make([]Failure, 0, len(s.Failures))
	rest = append(rest, agg)
	for i, f := range s.Failures {
		if i == aggIdx || i == victimIdx {
			continue
		}
		rest = append(rest, f)
	}
	s.Failures = rest
	return true
}

func truncateUTF8Suffix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func compactExcerptPreview(ex Excerpt, limit int) string {
	if limit < 8 || (ex.Head == "" && ex.Tail == "") {
		return ""
	}
	if ex.Tail == "" {
		return textutil.Prefix(ex.Head, limit)
	}
	const sep = "\n...\n"
	if len(ex.Head)+len(sep)+len(ex.Tail) <= limit {
		return ex.Head + sep + ex.Tail
	}
	avail := limit - len(sep)
	if avail < 2 {
		return textutil.Prefix(ex.Head, limit)
	}
	return textutil.Prefix(ex.Head, avail/2) + sep + truncateUTF8Suffix(ex.Tail, avail-avail/2)
}

func constraintsBytes(constraints []Text) int {
	total := 0
	for _, c := range constraints {
		total += len(c.Source) + len(c.Content)
	}
	return total
}

func evictOneOldestConstraint(s *State, stats *EvictionStats) bool {
	for i, c := range s.Constraints {
		if s.ActiveTask != nil && c == *s.ActiveTask {
			continue
		}
		s.Constraints = append(s.Constraints[:i], s.Constraints[i+1:]...)
		recordEviction(s, stats, func(e *EvictionStats) { e.Constraints++ })
		return true
	}
	return false
}

func boundConstraints(s *State, stats *EvictionStats) {
	for len(s.Constraints) > MaxConstraintEntries || constraintsBytes(s.Constraints) > MaxConstraintBytes {
		if !evictOneOldestConstraint(s, stats) {
			return
		}
	}
}

// Check incoming facts before upsert/removal can hide an invalid record behind
// a later observation. The limit covers all inputs, including resolutions.
func (d Delta) validate(enforceEntryLimit bool) error {
	entries := len(d.Constraints) + len(d.Decisions) + len(d.Verification) + len(d.Failures) + len(d.Pending) + len(d.Jobs) + len(d.Artifacts) + len(d.ResolvedCalls) + len(d.ResolvedFailures)
	if d.ActiveTask != nil {
		entries++
	}
	if enforceEntryLimit && entries > MaxEntries {
		return fmt.Errorf("checkpoint delta exceeds %d entries", MaxEntries)
	}
	if d.ActiveTask != nil {
		if err := validateTextRecord(*d.ActiveTask); err != nil {
			return err
		}
	}
	for _, list := range [][]Text{d.Constraints, d.Decisions} {
		for _, record := range list {
			if err := validateTextRecord(record); err != nil {
				return err
			}
		}
	}
	for _, record := range d.Verification {
		if err := validateVerificationRecord(record); err != nil {
			return err
		}
	}
	for _, record := range d.Failures {
		if record.Aggregate {
			return fmt.Errorf("checkpoint delta cannot directly inject aggregate failure")
		}
		if err := validateFailureRecord(record, nil); err != nil {
			return err
		}
	}
	for _, record := range d.Pending {
		if err := validatePendingRecord(record); err != nil {
			return err
		}
	}
	for _, record := range d.Jobs {
		if err := validateJobRecord(record); err != nil {
			return err
		}
	}
	for _, record := range d.Artifacts {
		if err := validateArtifactRecord(record); err != nil {
			return err
		}
	}
	for _, keys := range [][]string{d.ResolvedCalls, d.ResolvedFailures} {
		for _, key := range keys {
			if key == "" || len(key) > MaxTextBytes || !utf8.ValidString(key) {
				return fmt.Errorf("invalid checkpoint resolution key")
			}
		}
	}
	return nil
}

func mergeConstraints(old, added []Text, nextActive *Text) ([]Text, error) {
	bySource := make(map[string]Text, len(old)+len(added))
	for _, item := range old {
		bySource[item.Source] = item
	}
	for _, item := range added {
		if prev, ok := bySource[item.Source]; ok {
			if prev != item {
				return nil, fmt.Errorf("checkpoint source %q changed", item.Source)
			}
			continue
		}
		bySource[item.Source] = item
	}
	merged := append([]Text(nil), old...)
	for _, item := range added {
		if slices.ContainsFunc(merged, func(t Text) bool { return t.Source == item.Source }) {
			continue
		}
		if dupIdx := slices.IndexFunc(merged, func(t Text) bool { return t.Content == item.Content }); dupIdx >= 0 {
			if nextActive != nil && merged[dupIdx] == *nextActive && nextActive.Source != item.Source {
				continue
			}
			merged = append(merged[:dupIdx], merged[dupIdx+1:]...)
		}
		merged = append(merged, item)
	}
	return merged, nil
}

func mergeText(old, added []Text) ([]Text, error) {
	if len(added) == 0 {
		return old, nil
	}
	if len(added) == 1 {
		item := added[0]
		for i := range old {
			if old[i].Source == item.Source {
				if old[i] != item {
					return nil, fmt.Errorf("checkpoint source %q changed", item.Source)
				}
				return old, nil
			}
		}
		return append(old, item), nil
	}
	positions := make(map[string]int, len(old)+len(added))
	for i, item := range old {
		positions[item.Source] = i
	}
	for _, item := range added {
		if i, ok := positions[item.Source]; ok {
			if old[i] != item {
				return nil, fmt.Errorf("checkpoint source %q changed", item.Source)
			}
			continue
		}
		positions[item.Source] = len(old)
		old = append(old, item)
	}
	return old, nil
}

// upsertKey updates existing items or appends new ones, placing every updated item
// at the end so slice order reflects the last occurrence.
func upsertKey[T any, K comparable](old, added []T, key func(T) K) []T {
	if len(added) == 0 {
		return old
	}
	if len(added) == 1 {
		item := added[0]
		k := key(item)
		for i := range old {
			if key(old[i]) == k {
				copy(old[i:], old[i+1:])
				old[len(old)-1] = item
				return old
			}
		}
		return append(old, item)
	}
	lastIdx := make(map[K]int, len(added))
	for i, item := range added {
		lastIdx[key(item)] = i
	}
	out := make([]T, 0, len(old)+len(added))
	for _, item := range old {
		if _, replaced := lastIdx[key(item)]; !replaced {
			out = append(out, item)
		}
	}
	for i, item := range added {
		if lastIdx[key(item)] == i {
			out = append(out, item)
		}
	}
	return out
}

func saturatingAddInt(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

func nextFailureSeq(cur int64) int64 {
	if cur >= math.MaxInt64 {
		return math.MaxInt64
	}
	return cur + 1
}

func ensureFailureSeqs(failures []Failure) int64 {
	var nextSeq int64
	for _, f := range failures {
		if f.Seq > nextSeq {
			nextSeq = f.Seq
		}
	}
	for i := range failures {
		if !failures[i].Aggregate && failures[i].Seq == 0 {
			nextSeq = nextFailureSeq(nextSeq)
			failures[i].Seq = nextSeq
		}
	}
	return nextSeq
}

// applyDeltaInPlace mutates an already-cloned State with a validated Delta.
func applyDeltaInPlace(out *State, d Delta) error {
	var err error
	nextActive := out.ActiveTask
	if d.ActiveTask != nil {
		cp := *d.ActiveTask
		nextActive = &cp
	}
	constraints := d.Constraints
	if d.ActiveTask != nil {
		constraints = make([]Text, len(d.Constraints)+1)
		copy(constraints, d.Constraints)
		constraints[len(d.Constraints)] = *d.ActiveTask
	}
	if len(constraints) > 0 {
		if out.Constraints, err = mergeConstraints(out.Constraints, constraints, nextActive); err != nil {
			return err
		}
	}
	if len(d.Decisions) > 0 {
		if out.Decisions, err = mergeText(out.Decisions, d.Decisions); err != nil {
			return err
		}
	}
	if d.ActiveTask != nil {
		out.ActiveTask = nextActive
	}
	if len(d.Verification) > 0 {
		addedVer := make([]verification.Evidence, len(d.Verification))
		for i, v := range d.Verification {
			if v.ExitCode != nil {
				code := *v.ExitCode
				v.ExitCode = &code
			}
			addedVer[i] = v
		}
		out.Verification = upsertKey(out.Verification, addedVer, func(e verification.Evidence) string { return e.Check })
	}
	if len(d.ResolvedFailures) > 0 {
		out.Failures = removeFailures(out.Failures, d.ResolvedFailures)
	}
	if len(d.Failures) > 0 {
		out.Failures = upsertFailuresInPlace(out.Failures, d.Failures)
	}
	if len(d.ResolvedCalls) > 0 {
		out.Pending = remove(out.Pending, d.ResolvedCalls, func(p PendingCall) string { return p.ID })
	}
	if len(d.Pending) > 0 {
		knownCalls := make(map[string]PendingCall, len(out.Pending)+len(d.Pending))
		for _, old := range out.Pending {
			knownCalls[old.ID] = old
		}
		for _, added := range d.Pending {
			if old, ok := knownCalls[added.ID]; ok && old != added {
				return fmt.Errorf("pending checkpoint call identity changed")
			}
			knownCalls[added.ID] = added
		}
		out.Pending = upsertKey(out.Pending, d.Pending, func(p PendingCall) string { return p.ID })
	}
	if d.RefreshJobs {
		seen := make(map[string]bool, len(d.Jobs))
		for _, job := range d.Jobs {
			seen[jobKey(job)] = true
		}
		for i := range out.Jobs {
			if out.Jobs[i].Status == Running && !seen[jobKey(out.Jobs[i])] {
				out.Jobs[i].Status = Unknown
			}
		}
	}
	if len(d.Jobs) > 0 {
		addedJobs := make([]Job, len(d.Jobs))
		for i, j := range d.Jobs {
			if j.ExitCode != nil {
				code := *j.ExitCode
				j.ExitCode = &code
			}
			addedJobs[i] = j
		}
		out.Jobs = upsertKey(out.Jobs, addedJobs, jobKey)
	}
	if len(d.Artifacts) > 0 {
		out.Artifacts = upsertKey(out.Artifacts, d.Artifacts, func(a Artifact) Artifact { return a })
	}
	return nil
}

func upsertFailuresInPlace(out, added []Failure) []Failure {
	nextSeq := ensureFailureSeqs(out)
	if len(added) == 0 {
		return out
	}
	for _, item := range added {
		if len(item.Members) > 0 {
			item.Members = slices.Clone(item.Members)
		}
		idx := slices.IndexFunc(out, func(f Failure) bool { return f.Fingerprint == item.Fingerprint })
		if idx >= 0 {
			prev := out[idx]
			if !item.Aggregate && !prev.Aggregate {
				item.Count = saturatingAddInt(prev.occurrences(), item.occurrences())
			}
			out = append(out[:idx], out[idx+1:]...)
		} else if !item.Aggregate {
			for ai := range out {
				if !out[ai].Aggregate {
					continue
				}
				if mi := slices.IndexFunc(out[ai].Members, func(m FailureMember) bool { return m.Fingerprint == item.Fingerprint }); mi >= 0 {
					m := out[ai].Members[mi]
					item.Count = saturatingAddInt(m.occurrences(), item.occurrences())
					out[ai].Members = append(out[ai].Members[:mi], out[ai].Members[mi+1:]...)
					out[ai].Count -= m.occurrences()
					if m.Interrupted {
						out[ai].InterruptedCount--
					} else {
						out[ai].ConfirmedCount--
					}
					if out[ai].ConfirmedCount+out[ai].InterruptedCount <= 0 || out[ai].Count <= 0 {
						out = append(out[:ai], out[ai+1:]...)
					} else if out[ai].ExcerptFingerprint == m.Fingerprint {
						refreshAggregateExcerpt(&out[ai])
					}
					break
				}
			}
		}
		if item.Aggregate {
			out = append([]Failure{item}, out...)
		} else {
			nextSeq = nextFailureSeq(nextSeq)
			item.Seq = nextSeq
			out = append(out, item)
		}
	}
	return out
}

func refreshAggregateExcerpt(agg *Failure) {
	if len(agg.Members) == 0 {
		return
	}
	latest := agg.Members[len(agg.Members)-1]
	for _, m := range agg.Members {
		if m.Seq >= latest.Seq {
			latest = m
		}
	}
	agg.ExcerptFingerprint = latest.Fingerprint
	agg.Seq = latest.Seq
	if latest.Tool != "" {
		agg.Tool = latest.Tool
	} else {
		agg.Tool = "unknown"
	}
	agg.Command = latest.Command
	agg.Cwd = ""
	const aggPrefix = "checkpoint:aggregate:"
	agg.Source = aggPrefix + textutil.Prefix(latest.Fingerprint, MaxTextBytes-len(aggPrefix))
	if ex, err := Observe(latest.Preview, MaxTextBytes); err == nil {
		agg.Output = ex
	}
}

func removeFailures(old []Failure, keys []string) []Failure {
	if len(keys) == 0 || len(old) == 0 {
		return old
	}
	removed := make(map[string]bool, len(keys))
	for _, k := range keys {
		removed[k] = true
	}
	out := make([]Failure, 0, len(old))
	for _, item := range old {
		if !item.Aggregate {
			if !removed[item.Fingerprint] {
				out = append(out, item)
			}
			continue
		}
		if len(item.Members) == 0 {
			out = append(out, item)
			continue
		}
		kept := make([]FailureMember, 0, len(item.Members))
		excerptResolved := false
		for _, m := range item.Members {
			if removed[m.Fingerprint] {
				item.Count -= m.occurrences()
				if m.Interrupted {
					item.InterruptedCount--
				} else {
					item.ConfirmedCount--
				}
				if item.ExcerptFingerprint == m.Fingerprint {
					excerptResolved = true
				}
				continue
			}
			kept = append(kept, m)
		}
		item.Members = kept
		if item.ConfirmedCount+item.InterruptedCount > 0 && item.Count > 0 {
			if excerptResolved {
				refreshAggregateExcerpt(&item)
			}
			out = append(out, item)
		}
	}
	return out
}

func remove[T any](old []T, keys []string, key func(T) string) []T {
	removed := make(map[string]bool, len(keys))
	for _, k := range keys {
		removed[k] = true
	}
	out := old[:0]
	for _, item := range old {
		if !removed[key(item)] {
			out = append(out, item)
		}
	}
	return out
}

func jobKey(j Job) string { return j.ID + "\x00" + j.Started.UTC().Format(time.RFC3339Nano) }

func Encode(s State) ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("checkpoint exceeds %d encoded bytes", MaxBytes)
	}
	return b, nil
}

func Decode(data []byte) (State, error) {
	if len(data) > MaxBytes {
		return State{}, fmt.Errorf("checkpoint exceeds %d encoded bytes", MaxBytes)
	}
	if !utf8.Valid(data) {
		return State{}, fmt.Errorf("checkpoint is not valid UTF-8")
	}
	if err := validateUnicodeEscapes(data); err != nil {
		return State{}, err
	}
	if err := validateJSONFields(json.NewDecoder(bytes.NewReader(data)), 0); err != nil {
		return State{}, err
	}
	var out State
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&out); err != nil {
		return State{}, fmt.Errorf("decode checkpoint: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return State{}, fmt.Errorf("trailing checkpoint data")
	}
	// A compact input may expand under the canonical encoder (for example
	// literal HTML characters). Every decoded state must remain re-encodable.
	if _, err := Encode(out); err != nil {
		return State{}, err
	}
	return out, nil
}

func validateJSONFields(d *json.Decoder, depth int) error {
	if depth > 32 {
		return fmt.Errorf("checkpoint JSON nesting exceeds limit")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok {
				return fmt.Errorf("invalid checkpoint JSON field")
			}
			// All version-one field names use lowercase ASCII. Reject aliases
			// before encoding/json's Unicode folding can overwrite a field.
			for _, c := range name {
				if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
					return fmt.Errorf("noncanonical checkpoint JSON field %q", name)
				}
			}
			if seen[name] {
				return fmt.Errorf("duplicate checkpoint JSON field %q", name)
			}
			seen[name] = true
			if err := validateJSONFields(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := validateJSONFields(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("invalid checkpoint JSON delimiter")
	}
	_, err = d.Token()
	return err
}

// encoding/json repairs unpaired UTF-16 escapes with U+FFFD. Reject those
// escapes before decoding so a source statement can never change silently.
func validateUnicodeEscapes(data []byte) error {
	hex4 := func(p []byte) (uint16, error) {
		var n uint16
		for _, c := range p {
			var digit byte
			switch {
			case c >= '0' && c <= '9':
				digit = c - '0'
			case c >= 'a' && c <= 'f':
				digit = c - 'a' + 10
			case c >= 'A' && c <= 'F':
				digit = c - 'A' + 10
			default:
				return 0, fmt.Errorf("invalid checkpoint Unicode escape")
			}
			n = n*16 + uint16(digit)
		}
		return n, nil
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '"' {
			continue
		}
		for i++; i < len(data) && data[i] != '"'; i++ {
			if data[i] != '\\' {
				continue
			}
			i++
			if i >= len(data) || data[i] != 'u' {
				continue
			}
			if i+4 >= len(data) {
				return fmt.Errorf("incomplete checkpoint Unicode escape")
			}
			n, err := hex4(data[i+1 : i+5])
			if err != nil {
				return err
			}
			i += 4
			if n >= 0xd800 && n <= 0xdbff {
				if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
					return fmt.Errorf("unpaired checkpoint Unicode surrogate")
				}
				low, err := hex4(data[i+3 : i+7])
				if err != nil {
					return err
				}
				if low < 0xdc00 || low > 0xdfff {
					return fmt.Errorf("unpaired checkpoint Unicode surrogate")
				}
				i += 6
			} else if n >= 0xdc00 && n <= 0xdfff {
				return fmt.Errorf("unpaired checkpoint Unicode surrogate")
			}
		}
	}
	return nil
}

func digest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func checkTextField(field string) error {
	if len(field) > MaxTextBytes || !utf8.ValidString(field) {
		return fmt.Errorf("invalid or oversized checkpoint text")
	}
	return nil
}

func checkTextFields(fields ...string) error {
	for _, field := range fields {
		if err := checkTextField(field); err != nil {
			return err
		}
	}
	return nil
}

func validateTextRecord(item Text) error {
	if item.Source == "" || strings.TrimSpace(item.Content) == "" {
		return fmt.Errorf("checkpoint text requires source and content")
	}
	return checkTextFields(item.Source, item.Content)
}

func validateVerificationRecord(e verification.Evidence) error {
	if e.Check == "" || e.Command == "" || e.Cwd == "" || e.Started.IsZero() || e.Finished.Before(e.Started) || e.ExitCode == nil && e.Error == "" {
		return fmt.Errorf("invalid historical verification evidence")
	}
	return checkTextFields(e.Check, e.Command, e.Cwd, e.Version, e.Error, e.InvocationID, e.ToolCallID)
}

func validateFailureRecord(f Failure, unique func(kind, key string) error) error {
	if f.Fingerprint == "" || f.Source == "" || f.Tool == "" || !digest(f.Output.SHA256) || f.Output.Bytes < len(f.Output.Head)+len(f.Output.Tail) {
		return fmt.Errorf("invalid checkpoint failure observation")
	}
	if f.Seq < 0 || f.Count < 0 || f.ConfirmedCount < 0 || f.InterruptedCount < 0 {
		return fmt.Errorf("invalid checkpoint failure counts")
	}
	if f.Aggregate {
		if f.Fingerprint != AggregateFailureFingerprint || f.Interrupted || f.ConfirmedCount+f.InterruptedCount == 0 || f.Count < f.ConfirmedCount+f.InterruptedCount {
			return fmt.Errorf("invalid checkpoint aggregate failure")
		}
		var memberConfirmed, memberInterrupted, memberOccurrences int
		for _, m := range f.Members {
			if m.Fingerprint == "" || m.Fingerprint == AggregateFailureFingerprint || m.Count < 0 || m.Seq < 0 {
				return fmt.Errorf("invalid checkpoint aggregate member")
			}
			if err := checkTextFields(m.Fingerprint, m.Tool, m.Command, m.Preview); err != nil {
				return err
			}
			if unique != nil {
				if err := unique("failure", m.Fingerprint); err != nil {
					return err
				}
			}
			if m.Interrupted {
				memberInterrupted++
			} else {
				memberConfirmed++
			}
			memberOccurrences = saturatingAddInt(memberOccurrences, m.occurrences())
		}
		if memberConfirmed != f.ConfirmedCount || memberInterrupted != f.InterruptedCount || memberOccurrences != f.Count {
			return fmt.Errorf("checkpoint aggregate counts do not match members")
		}
		if f.ExcerptFingerprint != "" {
			if err := checkTextField(f.ExcerptFingerprint); err != nil {
				return err
			}
			if !slices.ContainsFunc(f.Members, func(m FailureMember) bool { return m.Fingerprint == f.ExcerptFingerprint }) {
				return fmt.Errorf("checkpoint aggregate excerpt fingerprint is not an unresolved member")
			}
		}
	} else {
		if f.Fingerprint == AggregateFailureFingerprint {
			return fmt.Errorf("reserved checkpoint aggregate failure fingerprint")
		}
		if f.ExcerptFingerprint != "" || f.ConfirmedCount != 0 || f.InterruptedCount != 0 || len(f.Members) != 0 {
			return fmt.Errorf("non-aggregate checkpoint failure carries aggregate counts")
		}
	}
	if f.Output.Tail == "" && f.Output.Bytes != len(f.Output.Head) || f.Output.Tail != "" && f.Output.Bytes <= len(f.Output.Head)+len(f.Output.Tail) {
		return fmt.Errorf("inconsistent checkpoint excerpt bounds")
	}
	if f.Output.Tail == "" {
		sum := sha256.Sum256([]byte(f.Output.Head))
		if hex.EncodeToString(sum[:]) != f.Output.SHA256 {
			return fmt.Errorf("checkpoint excerpt digest mismatch")
		}
	}
	if err := checkTextFields(f.Fingerprint, f.Source, f.Tool, f.Command, f.Cwd, f.Output.Head, f.Output.Tail, f.Output.SHA256); err != nil {
		return err
	}
	if unique != nil {
		if err := unique("failure", f.Fingerprint); err != nil {
			return err
		}
	}
	return nil
}

func validatePendingRecord(p PendingCall) error {
	if p.ID == "" || p.Tool == "" || !digest(p.ArgumentsSHA256) {
		return fmt.Errorf("invalid pending checkpoint call")
	}
	return checkTextFields(p.ID, p.Tool, p.ArgumentsSHA256)
}

func validateJobRecord(j Job) error {
	if j.ID == "" || j.Started.IsZero() || j.Command == "" {
		return fmt.Errorf("checkpoint job requires identity and command")
	}
	if j.PID < 0 || j.PGID < 0 {
		return fmt.Errorf("checkpoint job process identity must be non-negative")
	}
	if !j.Deadline.IsZero() && j.Unlimited {
		return fmt.Errorf("checkpoint job cannot set both deadline and unlimited")
	}
	switch j.Status {
	case Running, Unknown:
		if j.ExitCode != nil || j.Error != "" || j.Delivered || j.OutputReceipt != "" {
			return fmt.Errorf("unfinished checkpoint job claims a delivered result")
		}
	case Done:
		if j.ExitCode == nil && j.Error == "" {
			return fmt.Errorf("finished checkpoint job has no result")
		}
		if !j.Delivered && j.OutputReceipt != "" {
			return fmt.Errorf("undelivered checkpoint job claims an output receipt")
		}
	default:
		return fmt.Errorf("unknown checkpoint job status")
	}
	return checkTextFields(j.ID, j.InvocationID, j.Command, j.Cwd, j.OutputFile, j.OutputID, j.OutputReceipt, j.ProcessStarted, j.Error)
}

func validateArtifactRecord(a Artifact) error {
	switch a.Kind {
	case "image", "tool_output", "transcript", "workspace_path":
	default:
		return fmt.Errorf("unknown checkpoint artifact kind")
	}
	if a.Path == "" || a.Source == "" || a.SHA256 != "" && !digest(a.SHA256) {
		return fmt.Errorf("invalid checkpoint artifact reference")
	}
	return checkTextFields(a.Kind, a.Path, a.Source, a.SHA256, a.MediaType)
}

func (s State) validateLimits() error {
	if len(s.Constraints)+len(s.Decisions)+len(s.Verification)+len(s.Failures)+len(s.Pending)+len(s.Jobs)+len(s.Artifacts) > MaxEntries {
		return fmt.Errorf("checkpoint exceeds %d entries", MaxEntries)
	}
	total := 0
	add := func(fields ...string) error {
		for _, f := range fields {
			total += len(f)
			if total > MaxBytes {
				return fmt.Errorf("checkpoint exceeds %d text bytes", MaxBytes)
			}
		}
		return nil
	}
	for _, list := range [][]Text{s.Constraints, s.Decisions} {
		for _, item := range list {
			if err := add(item.Source, item.Content); err != nil {
				return err
			}
		}
	}
	for _, e := range s.Verification {
		if err := add(e.Check, e.Command, e.Cwd, e.Version, e.Error, e.InvocationID, e.ToolCallID); err != nil {
			return err
		}
	}
	for _, f := range s.Failures {
		if f.Aggregate {
			for _, m := range f.Members {
				if err := add(m.Fingerprint, m.Tool, m.Command, m.Preview); err != nil {
					return err
				}
			}
			if f.ExcerptFingerprint != "" {
				if err := add(f.ExcerptFingerprint); err != nil {
					return err
				}
			}
		}
		if err := add(f.Fingerprint, f.Source, f.Tool, f.Command, f.Cwd, f.Output.Head, f.Output.Tail, f.Output.SHA256); err != nil {
			return err
		}
	}
	for _, p := range s.Pending {
		if err := add(p.ID, p.Tool, p.ArgumentsSHA256); err != nil {
			return err
		}
	}
	for _, j := range s.Jobs {
		if err := add(j.ID, j.InvocationID, j.Command, j.Cwd, j.OutputFile, j.OutputID, j.OutputReceipt, j.ProcessStarted, j.Error); err != nil {
			return err
		}
	}
	for _, a := range s.Artifacts {
		if err := add(a.Kind, a.Path, a.Source, a.SHA256, a.MediaType); err != nil {
			return err
		}
	}
	return nil
}

func (s State) validateStructure() error {
	if s.Version != Version {
		return fmt.Errorf("unsupported checkpoint version %d", s.Version)
	}
	sources := make(map[string]struct{}, len(s.Constraints)+len(s.Decisions))
	for _, list := range [][]Text{s.Constraints, s.Decisions} {
		for _, item := range list {
			if err := validateTextRecord(item); err != nil {
				return err
			}
			if _, ok := sources[item.Source]; ok {
				return fmt.Errorf("duplicate checkpoint text source")
			}
			sources[item.Source] = struct{}{}
		}
	}
	if s.ActiveTask != nil {
		found := false
		for _, item := range s.Constraints {
			if item == *s.ActiveTask {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("active task is not a preserved instruction source")
		}
	}
	type seenKey struct{ kind, key string }
	seen := make(map[seenKey]struct{}, len(s.Verification)+len(s.Failures)+len(s.Pending)+len(s.Jobs))
	unique := func(kind, key string) error {
		k := seenKey{kind: kind, key: key}
		if _, ok := seen[k]; ok {
			return fmt.Errorf("duplicate checkpoint %s key", kind)
		}
		seen[k] = struct{}{}
		return nil
	}
	for _, e := range s.Verification {
		if err := validateVerificationRecord(e); err != nil {
			return err
		}
		if err := unique("verification", e.Check); err != nil {
			return err
		}
	}
	for _, f := range s.Failures {
		if err := validateFailureRecord(f, unique); err != nil {
			return err
		}
	}
	for _, p := range s.Pending {
		if err := validatePendingRecord(p); err != nil {
			return err
		}
		if err := unique("pending", p.ID); err != nil {
			return err
		}
	}
	for _, j := range s.Jobs {
		if err := validateJobRecord(j); err != nil {
			return err
		}
		if err := unique("job", jobKey(j)); err != nil {
			return err
		}
	}
	if len(s.Artifacts) > 0 {
		seenArtifacts := make(map[Artifact]struct{}, len(s.Artifacts))
		for _, a := range s.Artifacts {
			if err := validateArtifactRecord(a); err != nil {
				return err
			}
			if _, ok := seenArtifacts[a]; ok {
				return fmt.Errorf("duplicate checkpoint artifact key")
			}
			seenArtifacts[a] = struct{}{}
		}
	}
	if s.Evictions != nil {
		if s.Evictions.Constraints < 0 || s.Evictions.Artifacts < 0 || s.Evictions.Jobs < 0 || s.Evictions.Decisions < 0 || s.Evictions.InterruptedFailures < 0 || s.Evictions.Failures < 0 || s.Evictions.Total() == 0 {
			return fmt.Errorf("invalid checkpoint eviction counts")
		}
	}
	return nil
}

func (s State) validate() error {
	if err := s.validateStructure(); err != nil {
		return err
	}
	return s.validateLimits()
}
