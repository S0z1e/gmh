// Package tools provides the tools: read, write, edit, bash, grep, glob,
// load_skill, webfetch. All paths are jailed to the workspace root. bash runs with
// a timeout.
package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"minimalharness/internal/textutil"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"minimalharness/internal/fileguard"
	"minimalharness/internal/guidance"
	"minimalharness/internal/llm"
	"minimalharness/internal/skills"
	"minimalharness/internal/toolargs"
	"minimalharness/internal/workdir"
)

const (
	MaxReadBytes       = 1 << 20 // 1 MiB per read
	MaxOutBytes        = 64 << 10
	DefaultBashTimeout = 120 * time.Second
	MaxBashTimeout     = 600 * time.Second
	// DefaultBackgroundThreshold is how long a bash call runs before
	// the loop backgrounds it instead of blocking (0 = disabled).
	// 120s is the industry consensus (Claude Code, OpenCode): a
	// normal install, build or test stays foreground and returns
	// its result directly; only the truly long tail backgrounds.
	DefaultBackgroundThreshold = 120 * time.Second
	// DefaultBackgroundMaxLifetime bounds explicit background:true jobs when
	// no per-call timeout is given (negative BackgroundMaxLifetime disables).
	DefaultBackgroundMaxLifetime = 2 * time.Hour
)

type Executor struct {
	// In an investigation the supervisor owns the entire worker process tree.
	// Keep search subprocesses inside that tree even on a forced stop.
	InvestigationProcess bool
	// UntrustedWorkspace disables discovery of project guidance and skills.
	UntrustedWorkspace bool
	Guidance           *guidance.Resolver
	Root               string
	editMu             editMutex
	snapshots          map[string][32]byte
	// BashTimeout overrides the default 120s bash timeout (0 = default).
	// The per-call timeout argument still caps at 600s.
	BashTimeout time.Duration
	// BashEnv names the inherited environment variables. nil uses OS basics;
	// an empty list inherits none. Provider credentials require explicit opt-in.
	BashEnv []string
	// BackgroundThreshold is how long a bash call may run before the
	// loop backgrounds it (0 = never background; DefaultBackgroundThreshold
	// when Setup leaves it unset).
	BackgroundThreshold time.Duration
	// BackgroundMaxLifetime caps background:true jobs when Timeout == 0
	// (0 = DefaultBackgroundMaxLifetime; <0 = unlimited).
	BackgroundMaxLifetime time.Duration
	// Audit receives one entry per bash execution and denylist denial
	// (nil = no audit). Approval decisions are audited by the loop.
	Audit func(AuditEntry)
	// OnNotice receives non-fatal warnings such as job-record persistence
	// failures and damaged recovery records.
	OnNotice func(JobNotice)
	// ImageInput is set from the selected model's config input: true
	// only when the model declares "image". LoadImage and image
	// reads refuse when it is false, so a text-only model never
	// receives image bytes it cannot use.
	ImageInput bool
	// Sandbox runs bash calls under bwrap (opt-in, --sandbox): the
	// workspace root is the only writable directory. BwrapPath names
	// the bwrap binary ("" = "bwrap" on PATH; Setup resolves it and
	// probes that a sandbox can actually be created).
	Sandbox   bool
	BwrapPath string
	// WebfetchTimeout bounds one webfetch call (0 = the 30s default).
	WebfetchTimeout time.Duration
	// HTTPClient is the client webfetch uses (nil = a default client
	// with the same timeout). Tests set it to reach a local server.
	HTTPClient *http.Client
	// LookupIP resolves hosts for webfetch's SSRF check (nil = the
	// system resolver). Tests inject a fake.
	LookupIP func(ctx context.Context, host string) ([]net.IP, error)
	// OutputDir is where bash output files go (session-scoped, set
	// by app.Setup; "" = disabled, bash falls back to the in-memory
	// result). Read allows absolute paths under it even though they
	// sit outside the workspace root; Write/Edit/Glob/Grep do not.
	OutputDir string
	// OutputID identifies the active session's output family directory.
	OutputID string
	// JobsDir stores durable background-job recovery metadata across crashes.
	// When empty and OutputDir is non-empty, a sibling "<OutputDir>-jobs"
	// directory is used so OutputDir continues holding only raw bash-*.log files.
	JobsDir string
	// OutputMaxBytes bounds all retained Bash output for the session. Zero uses
	// DefaultSessionOutputMaxBytes. A session switch selects a separate budget.
	OutputMaxBytes int64
	// Plugins runs plugin-registered tools (nil = no plugins loaded).
	// The interface keeps this package free of the moejs dependency:
	// app.Setup sets it to the loaded *plugins.Registry. A plugin
	// tool needs no approval: it runs JS only, inside its runtime,
	// with its file access jailed to its own data dir.
	Plugins PluginRunner

	jobsMu            sync.Mutex
	jobs              *JobRegistry
	sessionJobs       map[string]*JobRegistry
	recoveredSessions map[string]bool
	recovering        map[string]chan struct{}
	sessionID         string
	nextJobSeq        int
	jobsClosed        bool
	activeBash        map[*bashRun]struct{}

	noticeMu        sync.Mutex
	recoveryNotices map[string][]JobNotice
	pendingNotices  []JobNotice

	deleteMu       sync.Mutex
	pendingDeletes []pendingJobDelete
	deleteRetry    *deleteRetryRun

	outMu         sync.Mutex
	outputBudgets map[string]*bashOutputBudget

	cacheOnce  sync.Once
	fetchCache *webfetchCache

	// waitAdopted overrides waitAdoptedProcess in tests.
	waitAdopted func(context.Context, ProcessIdentityInfo) (int, bool, error)
	// stopAdoptedGroupAfterExit overrides stopAdoptedProcessGroupAfterExit in tests.
	stopAdoptedGroupAfterExit func(processGroupProof) error
	// beforeJobPublish runs right before startBashJob publishes a newly started
	// job into the registry, allowing deterministic race tests.
	beforeJobPublish func()
}

// webfetchCache returns the executor's page cache, creating it on
// first use. The cache is per-executor (per run), never shared
// between tests or runs.
func (e *Executor) webfetchCache() *webfetchCache {
	e.cacheOnce.Do(func() { e.fetchCache = &webfetchCache{entries: map[string]*webfetchCacheEntry{}} })
	return e.fetchCache
}

// JobNotice describes a non-fatal warning from background job persistence or
// recovery.
type JobNotice struct {
	Kind      string
	SessionID string
	JobID     string
	Message   string
	Err       error
}

type pendingJobDelete struct {
	jobsDir   string
	id        string
	started   time.Time
	sessionID string
	invID     string
	callID    string
	audit     func(AuditEntry)
}

type deleteRetryRun struct {
	done  chan struct{}
	items []pendingJobDelete
}

func (e *Executor) pendingDeleteKeys(jobsDir string) map[JobIdentityKey]bool {
	return e.collectPendingDeleteKeys(jobsDir, nil)
}

func (e *Executor) collectPendingDeleteKeys(jobsDir string, dst map[JobIdentityKey]bool) map[JobIdentityKey]bool {
	if e == nil || jobsDir == "" {
		return dst
	}
	cleanDir := filepath.Clean(jobsDir)
	e.deleteMu.Lock()
	defer e.deleteMu.Unlock()
	addItem := func(d pendingJobDelete) {
		if filepath.Clean(d.jobsDir) != cleanDir || d.id == "" {
			return
		}
		if dst == nil {
			dst = map[JobIdentityKey]bool{}
		}
		dst[MakeJobIdentityKey(d.id, d.started)] = true
	}
	for _, d := range e.pendingDeletes {
		addItem(d)
	}
	if e.deleteRetry != nil {
		for _, d := range e.deleteRetry.items {
			addItem(d)
		}
	}
	return dst
}

// SetAudit updates Executor.Audit safely with respect to concurrent job readers.
func (e *Executor) SetAudit(fn func(AuditEntry)) {
	if e == nil {
		return
	}
	e.noticeMu.Lock()
	e.Audit = fn
	e.noticeMu.Unlock()
}

// SetOnNotice updates Executor.OnNotice safely with respect to concurrent job readers.
func (e *Executor) SetOnNotice(fn func(JobNotice)) {
	if e == nil {
		return
	}
	e.noticeMu.Lock()
	e.OnNotice = fn
	e.noticeMu.Unlock()
}

func (e *Executor) auditSnapshot() func(AuditEntry) {
	if e == nil {
		return nil
	}
	e.noticeMu.Lock()
	fn := e.Audit
	e.noticeMu.Unlock()
	return fn
}

func (e *Executor) queuePendingDelete(d pendingJobDelete) {
	if e == nil || d.jobsDir == "" || d.id == "" {
		return
	}
	e.deleteMu.Lock()
	defer e.deleteMu.Unlock()
	for i := range e.pendingDeletes {
		existing := e.pendingDeletes[i]
		if existing.jobsDir == d.jobsDir && existing.id == d.id && existing.started.Equal(d.started) {
			e.pendingDeletes[i] = d
			return
		}
	}
	e.pendingDeletes = append(e.pendingDeletes, d)
}

func (e *Executor) clearPendingDelete(jobsDir, id string, started time.Time) {
	if e == nil || jobsDir == "" || id == "" {
		return
	}
	e.deleteMu.Lock()
	defer e.deleteMu.Unlock()
	kept := e.pendingDeletes[:0]
	for _, d := range e.pendingDeletes {
		if d.jobsDir == jobsDir && d.id == id && d.started.Equal(started) {
			continue
		}
		kept = append(kept, d)
	}
	e.pendingDeletes = kept
}

type deleteRetryMode uint8

const (
	retrySyncIfIdle deleteRetryMode = iota
	retrySyncWait
	retryAsyncIfIdle
)

func (e *Executor) retryPendingDeletesIfIdle() {
	_ = e.retryPendingDeletes(context.Background(), retrySyncIfIdle)
}

func (e *Executor) retryPendingDeletesAsync() {
	_ = e.retryPendingDeletes(context.Background(), retryAsyncIfIdle)
}

func (e *Executor) retryPendingDeletesContext(ctx context.Context) error {
	return e.retryPendingDeletes(ctx, retrySyncWait)
}

func (e *Executor) retryPendingDeletes(ctx context.Context, mode deleteRetryMode) error {
	if e == nil {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.deleteMu.Lock()
		if e.deleteRetry != nil {
			if mode != retrySyncWait {
				e.deleteMu.Unlock()
				return nil
			}
			wait := e.deleteRetry.done
			e.deleteMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if len(e.pendingDeletes) == 0 {
			e.deleteMu.Unlock()
			return nil
		}
		items := append([]pendingJobDelete(nil), e.pendingDeletes...)
		e.pendingDeletes = nil
		run := &deleteRetryRun{done: make(chan struct{}), items: items}
		e.deleteRetry = run
		e.deleteMu.Unlock()

		go func() {
			var stillPending []pendingJobDelete
			defer func() {
				e.deleteMu.Lock()
				for _, d := range stillPending {
					exists := false
					for _, cur := range e.pendingDeletes {
						if cur.jobsDir == d.jobsDir && cur.id == d.id && cur.started.Equal(d.started) {
							exists = true
							break
						}
					}
					if !exists {
						e.pendingDeletes = append(e.pendingDeletes, d)
					}
				}
				e.deleteRetry = nil
				close(run.done)
				e.deleteMu.Unlock()
			}()
			for _, d := range items {
				if err := removePersistedJob(d.jobsDir, d.id, d.started, true); err != nil {
					stillPending = append(stillPending, d)
					e.reportPersistError(d.sessionID, d.id, d.invID, d.callID, "remove", err, false, d.audit)
				}
			}
		}()

		if mode == retryAsyncIfIdle {
			return nil
		}

		select {
		case <-run.done:
			// Re-check loop: if everything succeeded and nothing new arrived, next
			// iteration returns nil; if a retry failed and re-queued stillPending,
			// we attempted one pass per caller and return now unless another caller
			// is waiting on fresh items.
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (e *Executor) emitNotice(n JobNotice, auditFn func(AuditEntry), invID, callID string, forRecovery bool) {
	if n.Message == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "warning: %s\n", n.Message)
	if auditFn != nil {
		auditFn(AuditEntry{
			TS:           time.Now(),
			Kind:         n.Kind,
			Tool:         "bash",
			Args:         n.JobID,
			ExitCode:     -1,
			Error:        n.Message,
			ToolCallID:   callID,
			InvocationID: invID,
		})
	}
	if e == nil {
		return
	}
	if forRecovery {
		e.noticeMu.Lock()
		if e.recoveryNotices == nil {
			e.recoveryNotices = map[string][]JobNotice{}
		}
		e.recoveryNotices[n.SessionID] = append(e.recoveryNotices[n.SessionID], n)
		e.noticeMu.Unlock()
		return
	}
	e.noticeMu.Lock()
	onNotice := e.OnNotice
	if onNotice == nil {
		e.pendingNotices = append(e.pendingNotices, n)
	}
	e.noticeMu.Unlock()
	if onNotice != nil {
		onNotice(n)
	}
}

func (e *Executor) reportPersistError(sessionID, jobID, invID, callID, op string, err error, forRecovery bool, auditFn func(AuditEntry)) {
	if err == nil {
		return
	}
	if op == "" {
		op = "save"
	}
	msg := fmt.Sprintf("failed to %s background job record %s: %v (will retry on next state change)", op, jobID, err)
	if jobID == "" {
		msg = fmt.Sprintf("failed to %s background job record: %v (will retry on next state change)", op, err)
	}
	e.emitNotice(JobNotice{
		Kind:      "job_persist_error",
		SessionID: sessionID,
		JobID:     jobID,
		Message:   msg,
		Err:       err,
	}, auditFn, invID, callID, forRecovery)
}

func (e *Executor) reportRecoveryWarning(sessionID, jobID, msg string, err error, auditFn func(AuditEntry)) {
	if msg == "" {
		return
	}
	e.emitNotice(JobNotice{
		Kind:      "job_recovery_warning",
		SessionID: sessionID,
		JobID:     jobID,
		Message:   msg,
		Err:       err,
	}, auditFn, "", "", true)
}

// DrainRecoveryNotices returns and clears any warnings or persistence failures
// observed while recovering jobs for sessionID.
func (e *Executor) DrainRecoveryNotices(sessionID string) []JobNotice {
	if e == nil {
		return nil
	}
	e.noticeMu.Lock()
	defer e.noticeMu.Unlock()
	if len(e.recoveryNotices) == 0 {
		return nil
	}
	out := e.recoveryNotices[sessionID]
	delete(e.recoveryNotices, sessionID)
	return out
}

// DrainPendingNotices returns and clears any runtime job notices buffered while
// OnNotice was unset.
func (e *Executor) DrainPendingNotices() []JobNotice {
	if e == nil {
		return nil
	}
	e.noticeMu.Lock()
	defer e.noticeMu.Unlock()
	out := e.pendingNotices
	e.pendingNotices = nil
	return out
}

func (e *Executor) audit(ctx context.Context, entry AuditEntry) {
	identity := invocationFromContext(ctx)
	entry.InvocationID, entry.ToolCallID = identity.id, identity.callID
	if fn := e.auditSnapshot(); fn != nil {
		entry.TS = time.Now()
		fn(entry)
	}
}

func (e *Executor) resolve(p string) (string, error) {
	return fileguard.Validate(e.Root, p)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return textutil.Prefix(s, n) + "\n... [truncated]"
	}
	return s
}

type ReadArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type WriteArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	// Overwrite replaces an existing file instead of failing.
	// Default false: writing to an existing file is an error, and
	// the model should use edit. Set it only to replace a whole
	// file; a small change belongs in edit.
	Overwrite bool `json:"overwrite,omitempty"`
}

func (e *Executor) Write(a WriteArgs) (string, error) { return e.write(a, nil) }

func (e *Executor) write(a WriteArgs, target *fileguard.Target) (string, error) {
	e.editMu.Lock()
	defer e.editMu.Unlock()
	if target == nil {
		var err error
		target, err = fileguard.Prepare(e.Root, a.Path)
		if err != nil {
			return "", err
		}
		defer target.Close()
	}
	if err := target.Check(); err != nil {
		return "", err
	}
	if target.Info != nil && !a.Overwrite {
		return "", fmt.Errorf("file exists, use edit instead: %s", a.Path)
	}
	if a.Overwrite && target.Info != nil {
		e.invalidateSnapshot(a.Path)
		if err := atomicWriteTarget(target, []byte(a.Content)); err != nil {
			return "", err
		}
		e.rememberSnapshot(a.Path, sha256.Sum256([]byte(a.Content)))
		return "overwrote " + a.Path, nil
	}
	if err := target.CreateParents(); err != nil {
		return "", err
	}
	f, err := target.Parent.OpenFile(target.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return "", err
	}
	// Open may already have truncated the file. A partial write cannot retain
	// the previous version, and a successful write records exactly our bytes.
	e.invalidateSnapshot(a.Path)
	_, err = f.WriteString(a.Content)
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	e.rememberSnapshot(a.Path, sha256.Sum256([]byte(a.Content)))
	return "wrote " + a.Path, nil
}

type EditArgs struct {
	Path    string `json:"path"`
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
	// StartLine/EndLine are the line-range form (1-based, inclusive):
	// when StartLine > 0 the edit replaces exactly those lines with
	// NewText after validating the last known version. EndLine 0 means StartLine
	// (one line). A read or full write establishes that version; edits can update it.
	StartLine int `json:"startLine,omitempty"`
	EndLine   int `json:"endLine,omitempty"`
}

func (a EditArgs) validateRange() error {
	if a.StartLine < 0 {
		return &InputError{Err: fmt.Errorf("startLine must be >= 1, got %d in %s", a.StartLine, a.Path)}
	}
	if a.StartLine > 0 && a.EndLine != 0 && a.EndLine < a.StartLine {
		return &InputError{Err: fmt.Errorf("endLine %d is before startLine %d in %s", a.EndLine, a.StartLine, a.Path)}
	}
	return nil
}

// splitFileLines splits file content into lines without terminators.
// A trailing newline does not create an extra line: "a\nb\n" is 2
// lines, and the returned parts keep the trailing "" sentinel so a
// rejoin preserves it.
func splitFileLines(s string) ([]string, int) {
	if s == "" {
		return nil, 0
	}
	parts := strings.Split(s, "\n")
	n := len(parts)
	if strings.HasSuffix(s, "\n") {
		n--
	}
	return parts, n
}

func (e *Executor) Edit(a EditArgs) (string, error) { return e.edit(a, nil) }

func (e *Executor) edit(a EditArgs, target *fileguard.Target) (string, error) {
	if err := a.validateRange(); err != nil {
		return "", err
	}
	e.editMu.Lock()
	defer e.editMu.Unlock()
	if target == nil {
		var err error
		target, err = fileguard.Prepare(e.Root, a.Path)
		if err != nil {
			return "", err
		}
		defer target.Close()
	}
	p := e.snapshotPath(a.Path)
	data, err := target.ReadFile()
	if err != nil {
		return "", err
	}
	raw := string(data)
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	normOld := strings.ReplaceAll(a.OldText, "\r\n", "\n")
	normNew := strings.ReplaceAll(a.NewText, "\r\n", "\n")
	if a.StartLine > 0 {
		expected, ok := e.snapshots[p]
		if !ok {
			return "", fmt.Errorf("line edit requires a known version of %s; read the target lines before editing", a.Path)
		}
		if sha256.Sum256(data) != expected {
			return "", fmt.Errorf("file changed since last read or write: %s; read the target lines again before editing", a.Path)
		}
		return e.editLines(target, p, raw, s, a, normNew)
	}
	if n := strings.Count(s, normOld); n != 1 {
		return "", editMatchError(a.Path, s, normOld, n)
	}
	expected, known := e.snapshots[p]
	known = known && sha256.Sum256(data) == expected && strings.Count(normOld, "\n") == strings.Count(normNew, "\n")
	start := strings.Index(s, normOld)
	if err := e.writeExisting(target, p, replaceNormalizedRange(raw, start, start+len(normOld), normNew), known); err != nil {
		return "", err
	}
	return "edited " + a.Path, nil
}

// editLines replaces lines StartLine..EndLine (1-based, inclusive)
// with normNew. The normalized range excludes the final line separator,
// preserving the file's original separators outside the replacement.
func (e *Executor) editLines(target *fileguard.Target, p, raw, s string, a EditArgs, normNew string) (string, error) {
	parts, n := splitFileLines(s)
	end := a.EndLine
	if end == 0 {
		end = a.StartLine
	}
	switch {
	case a.StartLine < 1:
		return "", &InputError{Err: fmt.Errorf("startLine must be >= 1, got %d in %s (file has %d lines)", a.StartLine, a.Path, n)}
	case end < a.StartLine:
		return "", &InputError{Err: fmt.Errorf("endLine %d is before startLine %d in %s (file has %d lines)", end, a.StartLine, a.Path, n)}
	case end > n:
		return "", fmt.Errorf("endLine %d is beyond the last line (%d) in %s", end, n, a.Path)
	}
	start := 0
	for _, part := range parts[:a.StartLine-1] {
		start += len(part) + 1
	}
	endOffset := start + end - a.StartLine
	for _, part := range parts[a.StartLine-1 : end] {
		endOffset += len(part)
	}
	keepSnapshot := strings.Count(normNew, "\n") == end-a.StartLine
	if err := e.writeExisting(target, p, replaceNormalizedRange(raw, start, endOffset, normNew), keepSnapshot); err != nil {
		return "", err
	}
	return "edited " + a.Path, nil
}

// editMatchError is the oldText failure: the existing greppable
// prefix, plus a diagnostic naming where to look, so the caller can
// fix the call instead of re-reading the whole file blind. The
// diagnostic is capped so a huge file cannot bloat the observation.
func editMatchError(path, content, oldText string, n int) error {
	base := fmt.Sprintf("oldText must match exactly once, got %d matches in %s", n, path)
	if strings.TrimSpace(oldText) == "" {
		return errors.New(base)
	}
	var diag string
	if n == 0 {
		diag = editNoMatchDiag(content, oldText)
	} else {
		diag = editMultiMatchDiag(content, oldText, n)
	}
	if diag == "" {
		return errors.New(base)
	}
	if r := []rune(diag); len(r) > 800 {
		diag = string(r[:800]) + "… [diagnostic truncated]"
	}
	return fmt.Errorf("%s; %s", base, diag)
}

// editNoMatchDiag locates a 0-match oldText: first, whether its first
// non-empty line occurs anywhere in the file (even as a substring);
// otherwise the closest-matching region by trimmed-line comparison.
func editNoMatchDiag(content, oldText string) string {
	var first string
	for _, l := range strings.Split(oldText, "\n") {
		if strings.TrimSpace(l) != "" {
			first = strings.TrimSpace(l)
			break
		}
	}
	if first != "" {
		var at []int
		for i, l := range strings.Split(content, "\n") {
			if strings.Contains(l, first) {
				at = append(at, i+1)
				if len(at) >= 10 {
					break
				}
			}
		}
		if len(at) > 0 {
			return fmt.Sprintf("first line %q occurs at line(s) %s — use those lines (startLine/endLine) or copy oldText from there", first, intsString(at))
		}
	}
	return editClosestRegion(content, oldText)
}

// editClosestRegion finds the longest run of oldText's lines (leading
// whitespace ignored on both sides) occurring contiguously in the
// file, and shows that region with line numbers.
func editClosestRegion(content, oldText string) string {
	trim := func(lines []string) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = strings.TrimLeft(l, " \t")
		}
		return out
	}
	raw, n := splitFileLines(content)
	fileLines := trim(raw[:n])
	oldLines := trim(strings.Split(oldText, "\n"))
	// Longest contiguous run of oldText's lines (at any offset in
	// oldText) occurring in the file: the region the caller almost
	// wrote. A run must start at oldLines[j], not only at oldLines[0]
	// — a stale oldText usually matches from the second line on.
	bestStart, bestRun := -1, 0
	for i := 0; i < len(fileLines); i++ {
		for j := 0; j < len(oldLines); j++ {
			run := 0
			for k := 0; j+k < len(oldLines) && i+k < len(fileLines); k++ {
				if fileLines[i+k] != oldLines[j+k] {
					break
				}
				run++
			}
			if run > bestRun {
				bestRun, bestStart = run, i
			}
		}
	}
	if bestRun == 0 {
		return fmt.Sprintf("no line of oldText matches any line in the file (%d lines total)", n)
	}
	lo := bestStart - 1
	if lo < 0 {
		lo = 0
	}
	hi := bestStart + bestRun + 1
	if hi-lo > 10 {
		hi = lo + 10
	}
	if hi > n {
		hi = n
	}
	var b strings.Builder
	fmt.Fprintf(&b, "closest match (%d of %d lines) around line %d:\n", bestRun, len(oldLines), bestStart+1)
	for i := lo; i < hi; i++ {
		line := raw[i]
		if len(line) > 120 {
			line = line[:120] + "…"
		}
		fmt.Fprintf(&b, "%d: %s\n", i+1, line)
	}
	return strings.TrimRight(b.String(), "\n")
}

// editMultiMatchDiag lists the lines where oldText matches, so the
// caller can disambiguate with a longer oldText or a line range.
func editMultiMatchDiag(content, oldText string, n int) string {
	var at []int
	for off := 0; ; {
		i := strings.Index(content[off:], oldText)
		if i < 0 {
			break
		}
		abs := off + i
		at = append(at, strings.Count(content[:abs], "\n")+1)
		off = abs + len(oldText)
		if len(at) >= 20 {
			break
		}
	}
	if len(at) == 0 {
		return ""
	}
	s := "matches at line(s) " + intsString(at)
	if n > len(at) {
		s += fmt.Sprintf(" (and %d more)", n-len(at))
	}
	return s
}

func intsString(ns []int) string {
	parts := make([]string, len(ns))
	for i, v := range ns {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

type BashArgs struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"` // seconds, default 120, max 600
	// Cwd runs the command in this directory instead of the
	// workspace root. A relative path resolves against the root.
	// Every bash call is a fresh shell starting in the root, and
	// cd does not persist between calls, so a bare `npm run build`
	// in a nested project fails with "Missing script" — pass cwd
	// (or prefix the command with `cd <dir> && `) instead.
	Cwd string `json:"cwd,omitempty"`
	// Background starts the command in the background and returns
	// at once with a job id, for commands that will not exit on
	// their own (dev server, watcher). The result is delivered
	// at the next step boundary, like any backgrounded job.
	// With no per-call timeout, an explicit background job has NO
	// timeout: a dev server must outlive any cap (a per-call
	// timeout, when given, is still honored).
	Background bool   `json:"background,omitempty"`
	KillJobID  string `json:"killJobId,omitempty"`
}

// bashDir resolves the effective working directory for one bash
// call: the per-call cwd argument, or the workspace root when
// unset. A relative cwd resolves against the root. It must exist
// and be a directory; under the sandbox it must also stay inside
// the root, because only the root is bound into the jail. The
// shell itself is not jailed outside the sandbox — an approved
// bash call can cd anywhere — so cwd is validated, not jailed.
func (e *Executor) bashDir(a BashArgs) (string, error) {
	dir := workdir.Resolve(e.Root, a.Cwd)
	_, err := e.validateBashDirectory(a.Cwd, dir)
	return dir, err
}

func (e *Executor) validateBashDirectory(cwd, dir string) (os.FileInfo, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("invalid cwd %q: %w", cwd, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid cwd %q: not a directory", cwd)
	}
	if e.Sandbox {
		rel, err := filepath.Rel(e.Root, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("invalid cwd %q: outside workspace root (sandbox)", cwd)
		}
	}
	return info, nil
}

// bashTimeout resolves the effective timeout for one bash call:
// per-call argument (capped at 600s), else the executor default.
func (e *Executor) bashTimeout(a BashArgs) time.Duration {
	timeout := DefaultBashTimeout
	if e.BashTimeout > 0 {
		timeout = e.BashTimeout
	}
	if a.Timeout > 0 {
		timeout = time.Duration(a.Timeout) * time.Second
		if timeout > MaxBashTimeout {
			timeout = MaxBashTimeout
		}
	}
	return timeout
}

func (e *Executor) Bash(ctx context.Context, a BashArgs) (string, error) {
	res, err := e.bashResult(ctx, a)
	return res.Text, err
}

func (e *Executor) bashResult(ctx context.Context, a BashArgs) (ToolResult, error) {
	if strings.TrimSpace(a.KillJobID) != "" {
		return e.killJob(a.KillJobID)
	}
	ctx, finish, err := e.beginBashRun(ctx)
	if err != nil {
		return ToolResult{}, err
	}
	defer finish()
	if reason := DeniedCommand(a.Command); reason != "" {
		e.audit(ctx, AuditEntry{Kind: AuditKindDenied, Tool: "bash", Args: truncate(a.Command, 500), Disposition: AuditDispositionDenied, OutcomeSource: AuditSourceDenylist, ExitCode: -1, Error: reason})
		return ToolResult{}, &PolicyError{Reason: reason}
	}
	dir, err := e.bashDir(a)
	if err != nil {
		return ToolResult{}, err
	}
	output, err := e.newBashOutput(ctx)
	if err != nil {
		e.audit(ctx, AuditEntry{Kind: "bash", Tool: "bash", Args: truncate(a.Command, 500), ExitCode: -1, Error: err.Error()})
		return ToolResult{Status: ResultNotExecuted}, err
	}
	out, code, err := e.runBashCmd(ctx, a.Command, e.bashTimeout(a), bashOutputDrainTimeout, output, dir, nil)
	e.audit(ctx, bashExecutionAudit(a.Command, code, err))
	return ToolResult{Text: out, ExitCode: &code, OutputFile: output.publicPath()}, err
}

// ToolResult is one tool call's observation. Images is set only by
// read on an image file: the text is the marker, and the loop
// attaches the image itself to the next request as a user message
// (tool messages cannot carry images in any of the three APIs).
// Detail is display-only content for the timeline (never sent to the
// model): write carries the written content, edit a -/+ diff of the
// replaced lines. Count is the number of matches (grep) or files
// (glob) found; only those two tools set it, and the TUI reads it
// only for them.
type ResultStatus string

const (
	ResultSuccess     ResultStatus = "success"
	ResultError       ResultStatus = "error"
	ResultDeferred    ResultStatus = "deferred"
	ResultNotExecuted ResultStatus = "not_executed"
	ResultBackground  ResultStatus = "background"
)

type ToolResult struct {
	Guidance        *GuidanceDelivery
	StoppedJob      *Job // Job targeted by a stop request; its outcome is delivered separately.
	Status          ResultStatus
	ExitCode        *int
	OutputFile      string
	Text            string
	Images          []llm.Image
	Detail          string
	Count           int
	Truncated       bool // Result omits matches or bytes.
	CountLowerBound bool // Search ended before its total count was known.
}

// maxDetailChars caps display-only detail: a huge write must not
// bloat the event stream (the model never sees it, but the TUI and
// the RPC client do).
const maxDetailChars = 4096

// capDetail truncates display detail with a marker.
func capDetail(s string) string {
	if len([]rune(s)) <= maxDetailChars {
		return s
	}
	return string([]rune(s)[:maxDetailChars]) + "\n[… truncated: detail continues, first 4 KiB shown]"
}

// diffDetail renders an edit as a small -/+ diff: the removed lines,
// then the added lines. No context lines — the replaced block is
// the whole change.
func diffDetail(oldText, newText string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(oldText, "\n"), "\n") {
		b.WriteString("− " + l + "\n")
	}
	for _, l := range strings.Split(strings.TrimRight(newText, "\n"), "\n") {
		b.WriteString("+ " + l + "\n")
	}
	return capDetail(strings.TrimRight(b.String(), "\n"))
}

// PluginRunner runs plugin-registered tools. The plugins package
// implements it; the tools package only knows this interface.
type PluginRunner interface {
	Has(name string) bool
	Call(ctx context.Context, name, argsJSON string) (string, error)
	// RunToolCallHooks runs the registered tool_call hooks in load
	// order, before approval. It returns the (possibly rewritten)
	// args JSON and a denial: "" when the call is allowed, otherwise
	// "plugin <name>: <reason>". A hook that throws or times out
	// denies too (fail closed), with the failure as the reason.
	// The first denial stops the chain; arg rewrites chain on.
	RunToolCallHooks(ctx context.Context, tool, argsJSON string) (string, string)
	// RunToolResultHooks runs the registered tool_result hooks in
	// load order, each seeing the previous one's rewrite, and returns
	// the observation to use. A hook that throws, times out, or
	// returns a non-string keeps the current result (fail open);
	// the failure is logged to stderr by the implementation.
	RunToolResultHooks(ctx context.Context, tool, argsJSON, result string, toolErr error) string
	// RunStopHooks runs the registered stop hooks in load order
	// when a turn would otherwise end. It returns the first block
	// reason ("" = the turn may end): a hook returns a non-empty
	// string to veto the turn end — typically a check the final
	// answer failed, e.g. "go test failed". A hook that throws,
	// times out, or returns a non-string is skipped with a stderr
	// warning (fail open: a broken check must not endlessly block
	// a turn).
	RunStopHooks(ctx context.Context, session, lastText string) string
}

// Dispatch runs a tool call by name and returns the observation.
// A read of an image file (png, jpg, gif, webp) returns the image
// alongside its marker text instead of the file's bytes as text.
func (e *Executor) Dispatch(ctx context.Context, name, argsJSON string) (result ToolResult, resultErr error) {
	defer func() {
		if resultErr != nil && result.Status != ResultNotExecuted {
			result.Status = ResultError
		} else if result.Status == "" {
			result.Status = ResultSuccess
		}
	}()
	for _, def := range Defs() {
		if def.Function.Name == name {
			if err := toolargs.Validate(def.Function.Parameters, argsJSON); err != nil {
				return ToolResult{}, &InputError{Err: fmt.Errorf("bad %s args: %w", name, err)}
			}
			break
		}
	}
	switch name {
	case GitStatusTool:
		return e.gitStatus(ctx)
	case GuidanceTool:
		return e.readGuidance(ctx, argsJSON)
	case "read":
		var a ReadArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad read args: %w", err)}
		}
		if _, ok := MediaTypeForPath(a.Path); ok {
			// The model chose the path, so the workspace jail
			// still applies here (unlike -image, which the user
			// named themselves). Resolve first, then load.
			if !e.ImageInput {
				return ToolResult{}, fmt.Errorf("image input is not enabled for this model: add \"image\" to the model's input in the config file")
			}
			img, err := e.ReadImage(a.Path)
			if err != nil {
				return ToolResult{}, err
			}
			return ToolResult{
				Text:   fmt.Sprintf("Image %s — attached as an image below.", img.Describe()),
				Images: []llm.Image{img},
			}, nil
		}
		out, err := e.ReadContext(ctx, a)
		return ToolResult{Text: out}, err
	case "write":
		var a WriteArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad write args: %w", err)}
		}
		target, err := e.mutationTarget(ctx, a.Path)
		if err != nil {
			return ToolResult{}, err
		}
		out, err := e.write(a, target)
		if err != nil {
			return ToolResult{Text: out}, err
		}
		return ToolResult{Text: out, Detail: capDetail(a.Content)}, nil
	case "edit":
		var a EditArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad edit args: %w", err)}
		}
		if err := a.validateRange(); err != nil {
			return ToolResult{}, err
		}
		target, err := e.mutationTarget(ctx, a.Path)
		if err != nil {
			return ToolResult{}, err
		}
		if target == nil {
			target, err = fileguard.Prepare(e.Root, a.Path)
			if err != nil {
				return ToolResult{}, err
			}
			defer target.Close()
		}
		// For a line edit the diff needs the removed lines, which
		// Edit overwrites: read them first (cheap, local, and the
		// bounds are re-checked by Edit itself).
		removed := a.OldText
		if a.StartLine > 0 {
			if data, rerr := target.ReadFile(); rerr == nil {
				lines, n := splitFileLines(string(data))
				end := a.EndLine
				if end == 0 {
					end = a.StartLine
				}
				if a.StartLine >= 1 && end >= a.StartLine && end <= n {
					removed = strings.Join(lines[a.StartLine-1:end], "\n")
				}
			}
		}
		out, err := e.edit(a, target)
		if err != nil {
			return ToolResult{Text: out}, err
		}
		return ToolResult{Text: out, Detail: diffDetail(removed, a.NewText)}, nil
	case "bash":
		var a BashArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad bash args: %w", err)}
		}
		return e.bashResult(ctx, a)
	case "grep":
		var a GrepArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad grep args: %w", err)}
		}
		return e.grepResult(ctx, a)
	case "glob":
		var a GlobArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad glob args: %w", err)}
		}
		return e.globResult(ctx, a)
	case "load_skill":
		var a LoadSkillArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad load_skill args: %w", err)}
		}
		out, err := e.LoadSkill(a)
		return ToolResult{Text: out}, err
	case "webfetch":
		var a WebfetchArgs
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return ToolResult{}, &InputError{Err: fmt.Errorf("bad webfetch args: %w", err)}
		}
		out, err := e.Webfetch(ctx, a)
		return ToolResult{Text: out}, err
	default:
		if e.Plugins != nil && e.Plugins.Has(name) {
			out, err := e.Plugins.Call(ctx, name, argsJSON)
			return ToolResult{Text: out}, err
		}
		return ToolResult{}, fmt.Errorf("unknown tool: %s", name)
	}
}

// LoadSkillArgs names one skill to load, and optionally one file from
// its references/ directory.
type LoadSkillArgs struct {
	Name      string `json:"name"`
	Reference string `json:"reference,omitempty"`
}

// LoadSkill returns the SKILL.md body for a skill by name (plus a footer
// listing its references/), or the content of one references/ file when
// Reference is set. Read-only: it never writes, so it needs no approval.
// The name match is exact first, then case-insensitive.
func (e *Executor) LoadSkill(a LoadSkillArgs) (string, error) {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return "", &InputError{Err: fmt.Errorf("load_skill needs a skill name")}
	}
	found := skills.DiscoverForTrust(e.Root, !e.UntrustedWorkspace)
	var match *skills.Skill
	for i, sk := range found {
		if sk.Name == name {
			match = &found[i]
			break
		}
	}
	if match == nil {
		for i, sk := range found {
			if strings.EqualFold(sk.Name, name) {
				match = &found[i]
				break
			}
		}
	}
	if match == nil {
		var names []string
		for _, sk := range found {
			names = append(names, sk.Name)
		}
		return "", fmt.Errorf("unknown skill %q (available: %s)", name, strings.Join(names, ", "))
	}
	if strings.TrimSpace(a.Reference) != "" {
		return match.LoadReference(a.Reference)
	}
	return match.Load()
}

// killJob stops a running background job and returns its output so far.
func (e *Executor) killJob(id string) (ToolResult, error) {
	job := e.registry().Get(id)
	if job == nil {
		return ToolResult{}, fmt.Errorf("unknown background job %q", id)
	}
	if job.Status() == JobUnknown {
		reason := job.RecoveryNoteText()
		return ToolResult{
			Text:       fmt.Sprintf("Background job %s has status unknown (%s); no signal was sent. Inspect its output file before manually acting.", job.ID, reason),
			OutputFile: job.OutputFile,
		}, fmt.Errorf("cannot stop background job %s: %s", job.ID, reason)
	}
	if err := job.CancelErr(); err != nil {
		if job.Status() == JobUnknown {
			reason := job.RecoveryNoteText()
			return ToolResult{
				Text:       fmt.Sprintf("Background job %s became unknown (%s); no signal was sent.", job.ID, reason),
				OutputFile: job.OutputFile,
			}, fmt.Errorf("cannot stop background job %s: %s", job.ID, reason)
		}
		return ToolResult{
			Text:       fmt.Sprintf("Failed to signal background job %s: %v", job.ID, err),
			OutputFile: job.OutputFile,
		}, fmt.Errorf("cannot stop background job %s: %w", job.ID, err)
	}
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
	}
	snap := job.Snapshot()
	if snap.Status == JobUnknown {
		return ToolResult{
			Text:       fmt.Sprintf("Background job %s became unknown (%s); no signal was sent.", job.ID, snap.RecoveryNote),
			OutputFile: job.OutputFile,
		}, fmt.Errorf("cannot stop background job %s: %s", job.ID, snap.RecoveryNote)
	}
	if snap.Status == JobDone {
		res := snap.Result
		if res.ExitCodeUnknown {
			if snap.Delivered {
				return ToolResult{Text: fmt.Sprintf("Background job %s already finished (exit status unavailable); its result was delivered.", job.ID), OutputFile: job.OutputFile}, nil
			}
			return ToolResult{Text: fmt.Sprintf("Stopped background job %s (exit status unavailable).\nOutput:\n%s", job.ID, truncate(res.Output, 32*1024)), OutputFile: job.OutputFile, StoppedJob: job}, nil
		}
		if snap.Delivered {
			return ToolResult{Text: fmt.Sprintf("Background job %s already finished (exit %d); its result was delivered.", job.ID, res.ExitCode), ExitCode: &res.ExitCode, OutputFile: job.OutputFile}, nil
		}
		return ToolResult{Text: fmt.Sprintf("Stopped background job %s (exit %d).\nOutput:\n%s", job.ID, res.ExitCode, truncate(res.Output, 32*1024)), ExitCode: &res.ExitCode, OutputFile: job.OutputFile, StoppedJob: job}, nil
	}
	return ToolResult{Text: fmt.Sprintf("Signalled background job %s to stop.", job.ID), OutputFile: job.OutputFile, StoppedJob: job}, nil
}

// writeExisting atomically replaces an existing file while preserving its mode.
// keepSnapshot requires the caller to have validated the original bytes against
// a known version and preserved line numbers.
func (e *Executor) writeExisting(target *fileguard.Target, path string, data []byte, keepSnapshot bool) error {
	if err := target.Check(); err != nil {
		return err
	}
	if err := atomicWriteTarget(target, data); err != nil {
		e.invalidateSnapshot(path)
		return err
	}
	if keepSnapshot {
		e.rememberSnapshot(path, sha256.Sum256(data))
	} else {
		e.invalidateSnapshot(path)
	}
	return nil
}

// IsProtectedWorkspacePath reports whether path points to harness config,
// plugins, or git internals that should always require explicit approval.
func IsProtectedWorkspacePath(root, path string) bool {
	if protectedSpelling(root, path) {
		return true
	}
	target, err := fileguard.Prepare(root, path)
	if err != nil {
		return false
	}
	defer target.Close()
	return protectedTarget(root, target)
}

func protectedSpelling(root, path string) bool {
	abs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	full := filepath.Clean(path)
	if !filepath.IsAbs(full) {
		full = filepath.Join(abs, full)
	}
	rel, err := filepath.Rel(abs, full)
	if err != nil {
		return false
	}
	rel = strings.ToLower(filepath.ToSlash(filepath.Clean(rel)))
	if runtime.GOOS == "windows" {
		parts := strings.Split(rel, "/")
		for i, part := range parts {
			part, _, _ = strings.Cut(part, ":") // Alternate data streams share the file.
			parts[i] = strings.TrimRight(part, ". ")
		}
		rel = strings.Join(parts, "/")
	}
	return rel == ".harness.json" ||
		rel == ".git" || strings.HasPrefix(rel, ".git/") ||
		rel == ".agents/plugins" || strings.HasPrefix(rel, ".agents/plugins/")
}

func (e *Executor) snapshotPath(path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(e.Root, filepath.Clean(path))
	}
	return filepath.Clean(path)
}

func (e *Executor) rememberSnapshot(path string, digest [32]byte) {
	if e.snapshots == nil {
		e.snapshots = map[string][32]byte{}
	}
	e.snapshots[e.snapshotPath(path)] = digest
}

func (e *Executor) invalidateSnapshot(path string) {
	delete(e.snapshots, e.snapshotPath(path))
}
