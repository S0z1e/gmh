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
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"minimalharness/internal/verification"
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
	MemberPreviews      int `json:"member_previews,omitempty"`
}

func (e EvictionStats) Total() int {
	return e.Constraints + e.Artifacts + e.Jobs + e.Decisions + e.InterruptedFailures + e.Failures + e.MemberPreviews
}

func (e *EvictionStats) Add(other EvictionStats) {
	e.Constraints += other.Constraints
	e.Artifacts += other.Artifacts
	e.Jobs += other.Jobs
	e.Decisions += other.Decisions
	e.InterruptedFailures += other.InterruptedFailures
	e.Failures += other.Failures
	e.MemberPreviews += other.MemberPreviews
}

func (e EvictionStats) String() string {
	return fmt.Sprintf("constraints=%d artifacts=%d jobs=%d decisions=%d interrupted_failures=%d failures=%d member_previews=%d",
		e.Constraints, e.Artifacts, e.Jobs, e.Decisions, e.InterruptedFailures, e.Failures, e.MemberPreviews)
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
		encoded, err := Encode(previous)
		if err != nil {
			return State{}, err
		}
		var decErr error
		out, decErr = Decode(encoded)
		if decErr != nil {
			return State{}, decErr
		}
	}
	var err error
	nextActive := out.ActiveTask
	if d.ActiveTask != nil {
		nextActive = d.ActiveTask
	}
	constraints := append([]Text(nil), d.Constraints...)
	if d.ActiveTask != nil {
		constraints = append(constraints, *d.ActiveTask)
	}
	if out.Constraints, err = mergeConstraints(out.Constraints, constraints, nextActive); err != nil {
		return State{}, err
	}
	if out.Decisions, err = mergeText(out.Decisions, d.Decisions); err != nil {
		return State{}, err
	}
	if d.ActiveTask != nil {
		out.ActiveTask = d.ActiveTask
	}
	out.Verification = upsert(out.Verification, d.Verification, func(e verification.Evidence) string { return e.Check })
	out.Failures = removeFailures(out.Failures, d.ResolvedFailures)
	out.Failures = upsertFailures(out.Failures, d.Failures)
	out.Pending = remove(out.Pending, d.ResolvedCalls, func(p PendingCall) string { return p.ID })
	knownCalls := make(map[string]PendingCall, len(out.Pending)+len(d.Pending))
	for _, old := range out.Pending {
		knownCalls[old.ID] = old
	}
	for _, added := range d.Pending {
		if old, ok := knownCalls[added.ID]; ok && old != added {
			return State{}, fmt.Errorf("pending checkpoint call identity changed")
		}
		knownCalls[added.ID] = added
	}
	out.Pending = upsert(out.Pending, d.Pending, func(p PendingCall) string { return p.ID })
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
	out.Jobs = upsert(out.Jobs, d.Jobs, jobKey)
	out.Artifacts = upsert(out.Artifacts, d.Artifacts, func(a Artifact) string { b, _ := json.Marshal(a); return string(b) })
	if skipBounds {
		// Detach incoming pointer/slice fields (ActiveTask, Verification/Jobs ExitCode)
		// without enforcing MaxEntries/MaxBytes prematurely.
		return Clone(out), nil
	}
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

func encodeWithEviction(s *State, maxBytes int, stats *EvictionStats, evictConstraints bool) ([]byte, error) {
	for {
		encoded, err := Encode(*s)
		if err == nil {
			if len(encoded) <= maxBytes {
				return encoded, nil
			}
			err = fmt.Errorf("checkpoint exceeds %d bytes", maxBytes)
		}
		if !evictOneOldest(s, stats, evictConstraints) {
			return nil, err
		}
	}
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

// evictOneOldest drops one oldest low-priority historical entry or compacts
// older unresolved failures into the aggregate entry so compaction can degrade
// gracefully instead of aborting long turns. ActiveTask, Pending, Verification,
// Running jobs, and unresolved failure coverage are never dropped.
func evictOneOldest(s *State, stats *EvictionStats, evictConstraints bool) bool {
	if len(s.Artifacts) > 0 {
		s.Artifacts = s.Artifacts[1:]
		recordEviction(s, stats, func(e *EvictionStats) { e.Artifacts++ })
		return true
	}
	for i, j := range s.Jobs {
		if j.Status == Done && j.Delivered {
			s.Jobs = append(s.Jobs[:i], s.Jobs[i+1:]...)
			recordEviction(s, stats, func(e *EvictionStats) { e.Jobs++ })
			return true
		}
	}
	for i, j := range s.Jobs {
		if j.Status == Done || j.Status == Unknown {
			s.Jobs = append(s.Jobs[:i], s.Jobs[i+1:]...)
			recordEviction(s, stats, func(e *EvictionStats) { e.Jobs++ })
			return true
		}
	}
	if len(s.Decisions) > 0 {
		s.Decisions = s.Decisions[1:]
		recordEviction(s, stats, func(e *EvictionStats) { e.Decisions++ })
		return true
	}
	if compactOneFailure(s, stats) {
		return true
	}
	if stripOldestMemberPreview(s, stats) {
		return true
	}
	if evictConstraints && evictOneOldestConstraint(s, stats) {
		return true
	}
	return false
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
		Tool:        truncateUTF8Prefix(victim.Tool, MaxMemberToolBytes),
		Command:     truncateUTF8Prefix(victim.Command, MaxMemberCommandBytes),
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

// stripOldestMemberPreview frees space by removing cached metadata/previews in
// sequence order (oldest Seq first), while preserving the latest backup member's
// preview (and keeping ExcerptFingerprint redundant preview strippable only after
// older backups, or failing closed if no backup preview would remain).
func stripOldestMemberPreview(s *State, stats *EvictionStats) bool {
	for i := range s.Failures {
		agg := &s.Failures[i]
		if !agg.Aggregate || len(agg.Members) == 0 {
			continue
		}
		// Protect the latest non-supplier member's preview so resolving the
		// current ExcerptFingerprint always has a current unresolved excerpt.
		protectedIdx := -1
		var maxBackupSeq int64 = -1
		for j, m := range agg.Members {
			if m.Fingerprint == agg.ExcerptFingerprint {
				continue
			}
			if m.Seq >= maxBackupSeq {
				maxBackupSeq = m.Seq
				protectedIdx = j
			}
		}
		victimIdx := -1
		for j, m := range agg.Members {
			if j == protectedIdx {
				continue
			}
			if m.Preview == "" && m.Command == "" && m.Tool == "" {
				continue
			}
			if victimIdx < 0 || m.Seq < agg.Members[victimIdx].Seq {
				victimIdx = j
			}
		}
		if victimIdx < 0 {
			continue
		}
		agg.Members = slices.Clone(agg.Members)
		agg.Members[victimIdx].Preview = ""
		agg.Members[victimIdx].Command = ""
		agg.Members[victimIdx].Tool = ""
		recordEviction(s, stats, func(e *EvictionStats) { e.MemberPreviews++ })
		return true
	}
	return false
}

func truncateUTF8Prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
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
		return truncateUTF8Prefix(ex.Head, limit)
	}
	const sep = "\n...\n"
	if len(ex.Head)+len(sep)+len(ex.Tail) <= limit {
		return ex.Head + sep + ex.Tail
	}
	avail := limit - len(sep)
	if avail < 2 {
		return truncateUTF8Prefix(ex.Head, limit)
	}
	return truncateUTF8Prefix(ex.Head, avail/2) + sep + truncateUTF8Suffix(ex.Tail, avail-avail/2)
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
	check := func(s State) error { s.Version = Version; _, err := Encode(s); return err }
	if d.ActiveTask != nil {
		if err := check(State{ActiveTask: d.ActiveTask, Constraints: []Text{*d.ActiveTask}}); err != nil {
			return err
		}
	}
	for _, list := range [][]Text{d.Constraints, d.Decisions} {
		for _, record := range list {
			if err := check(State{Constraints: []Text{record}}); err != nil {
				return err
			}
		}
	}
	for _, record := range d.Verification {
		if err := check(State{Verification: []verification.Evidence{record}}); err != nil {
			return err
		}
	}
	for _, record := range d.Failures {
		if err := check(State{Failures: []Failure{record}}); err != nil {
			return err
		}
	}
	for _, record := range d.Pending {
		if err := check(State{Pending: []PendingCall{record}}); err != nil {
			return err
		}
	}
	for _, record := range d.Jobs {
		if err := check(State{Jobs: []Job{record}}); err != nil {
			return err
		}
	}
	for _, record := range d.Artifacts {
		if err := check(State{Artifacts: []Artifact{record}}); err != nil {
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

// upsert updates existing items or appends new ones, placing every updated item
// at the end so slice order reflects the last occurrence.
func upsert[T any](old, added []T, key func(T) string) []T {
	if len(added) == 0 {
		return old
	}
	addedKeys := make(map[string]bool, len(added))
	lastIdx := make(map[string]int, len(added))
	for i, item := range added {
		k := key(item)
		addedKeys[k] = true
		lastIdx[k] = i
	}
	out := make([]T, 0, len(old)+len(added))
	for _, item := range old {
		if !addedKeys[key(item)] {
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

func ensureFailureSeqs(failures []Failure) int64 {
	var nextSeq int64
	for _, f := range failures {
		if f.Seq > nextSeq {
			nextSeq = f.Seq
		}
	}
	for i := range failures {
		if !failures[i].Aggregate && failures[i].Seq == 0 {
			nextSeq++
			failures[i].Seq = nextSeq
		}
	}
	return nextSeq
}

func upsertFailures(old, added []Failure) []Failure {
	out := slices.Clone(old)
	nextSeq := ensureFailureSeqs(out)
	if len(added) == 0 {
		return out
	}
	for i := range out {
		out[i].Members = slices.Clone(out[i].Members)
	}
	for _, item := range added {
		item.Members = slices.Clone(item.Members)
		idx := slices.IndexFunc(out, func(f Failure) bool { return f.Fingerprint == item.Fingerprint })
		if idx >= 0 {
			prev := out[idx]
			if !item.Aggregate && !prev.Aggregate {
				item.Count = prev.occurrences() + item.occurrences()
			}
			out = append(out[:idx], out[idx+1:]...)
		} else if !item.Aggregate {
			for ai := range out {
				if !out[ai].Aggregate {
					continue
				}
				if mi := slices.IndexFunc(out[ai].Members, func(m FailureMember) bool { return m.Fingerprint == item.Fingerprint }); mi >= 0 {
					m := out[ai].Members[mi]
					item.Count = m.occurrences() + item.occurrences()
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
			nextSeq++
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
	agg.Source = "checkpoint:aggregate:" + latest.Fingerprint
	body := latest.Preview
	if body == "" {
		if agg.Command != "" {
			body = fmt.Sprintf("unresolved failure %s (%s)", agg.Command, latest.Fingerprint)
		} else {
			body = fmt.Sprintf("unresolved failure %s (%s)", agg.Tool, latest.Fingerprint)
		}
	}
	if ex, err := Observe(body, MaxTextBytes); err == nil {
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

func (s State) validate() error {
	if s.Version != Version {
		return fmt.Errorf("unsupported checkpoint version %d", s.Version)
	}
	if len(s.Constraints)+len(s.Decisions)+len(s.Verification)+len(s.Failures)+len(s.Pending)+len(s.Jobs)+len(s.Artifacts) > MaxEntries {
		return fmt.Errorf("checkpoint exceeds %d entries", MaxEntries)
	}
	bytes := 0
	text := func(fields ...string) error {
		for _, field := range fields {
			if len(field) > MaxTextBytes || !utf8.ValidString(field) {
				return fmt.Errorf("invalid or oversized checkpoint text")
			}
			bytes += len(field)
			if bytes > MaxBytes {
				return fmt.Errorf("checkpoint exceeds %d text bytes", MaxBytes)
			}
		}
		return nil
	}
	sources := make(map[string]string)
	for _, list := range [][]Text{s.Constraints, s.Decisions} {
		for _, item := range list {
			if item.Source == "" || strings.TrimSpace(item.Content) == "" {
				return fmt.Errorf("checkpoint text requires source and content")
			}
			if err := text(item.Source, item.Content); err != nil {
				return err
			}
			if _, ok := sources[item.Source]; ok {
				return fmt.Errorf("duplicate checkpoint text source")
			}
			sources[item.Source] = item.Content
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
	seen := make(map[string]bool)
	unique := func(kind, key string) error {
		key = kind + "\x00" + key
		if seen[key] {
			return fmt.Errorf("duplicate checkpoint %s key", kind)
		}
		seen[key] = true
		return nil
	}
	for _, e := range s.Verification {
		if e.Check == "" || e.Command == "" || e.Cwd == "" || e.Started.IsZero() || e.Finished.Before(e.Started) || e.ExitCode == nil && e.Error == "" {
			return fmt.Errorf("invalid historical verification evidence")
		}
		if err := text(e.Check, e.Command, e.Cwd, e.Version, e.Error, e.InvocationID, e.ToolCallID); err != nil {
			return err
		}
		if err := unique("verification", e.Check); err != nil {
			return err
		}
	}
	for _, f := range s.Failures {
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
				if err := text(m.Fingerprint, m.Tool, m.Command, m.Preview); err != nil {
					return err
				}
				if err := unique("failure", m.Fingerprint); err != nil {
					return err
				}
				if m.Interrupted {
					memberInterrupted++
				} else {
					memberConfirmed++
				}
				memberOccurrences += m.occurrences()
			}
			if memberConfirmed != f.ConfirmedCount || memberInterrupted != f.InterruptedCount || memberOccurrences != f.Count {
				return fmt.Errorf("checkpoint aggregate counts do not match members")
			}
			if f.ExcerptFingerprint != "" {
				if err := text(f.ExcerptFingerprint); err != nil {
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
		if err := text(f.Fingerprint, f.Source, f.Tool, f.Command, f.Cwd, f.Output.Head, f.Output.Tail, f.Output.SHA256); err != nil {
			return err
		}
		if err := unique("failure", f.Fingerprint); err != nil {
			return err
		}
	}
	for _, p := range s.Pending {
		if p.ID == "" || p.Tool == "" || !digest(p.ArgumentsSHA256) {
			return fmt.Errorf("invalid pending checkpoint call")
		}
		if err := text(p.ID, p.Tool, p.ArgumentsSHA256); err != nil {
			return err
		}
		if err := unique("pending", p.ID); err != nil {
			return err
		}
	}
	for _, j := range s.Jobs {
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
		if err := text(j.ID, j.InvocationID, j.Command, j.Cwd, j.OutputFile, j.OutputID, j.OutputReceipt, j.ProcessStarted, j.Error); err != nil {
			return err
		}
		if err := unique("job", jobKey(j)); err != nil {
			return err
		}
	}
	for _, a := range s.Artifacts {
		switch a.Kind {
		case "image", "tool_output", "transcript", "workspace_path":
		default:
			return fmt.Errorf("unknown checkpoint artifact kind")
		}
		if a.Path == "" || a.Source == "" || a.SHA256 != "" && !digest(a.SHA256) {
			return fmt.Errorf("invalid checkpoint artifact reference")
		}
		if err := text(a.Kind, a.Path, a.Source, a.SHA256, a.MediaType); err != nil {
			return err
		}
		b, _ := json.Marshal(a)
		if err := unique("artifact", string(b)); err != nil {
			return err
		}
	}
	if s.Evictions != nil {
		if s.Evictions.Constraints < 0 || s.Evictions.Artifacts < 0 || s.Evictions.Jobs < 0 || s.Evictions.Decisions < 0 || s.Evictions.InterruptedFailures < 0 || s.Evictions.Failures < 0 || s.Evictions.MemberPreviews < 0 || s.Evictions.Total() == 0 {
			return fmt.Errorf("invalid checkpoint eviction counts")
		}
	}
	return nil
}
