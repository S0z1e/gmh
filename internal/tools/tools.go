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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"velorax/internal/textutil"

	"velorax/internal/fileguard"
	"velorax/internal/guidance"
	"velorax/internal/hooks"
	"velorax/internal/llm"
	"velorax/internal/skills"
	"velorax/internal/toolargs"
	"velorax/internal/workdir"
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
	// Plugins runs plugin-registered tools (nil = no plugins loaded).
	// The interface keeps this package free of the moejs dependency:
	// app.Setup sets it to the loaded *plugins.Registry. A plugin
	// tool needs no approval: it runs JS only, inside its runtime,
	// with its file access jailed to its own data dir.
	Plugins PluginRunner
	// MCP runs tools discovered from configured MCP servers.
	MCP MCPRunner
	// LSP queries language servers for diagnostics, definitions, references, and hover.
	LSP LSPRunner
	// Memory persists and recalls cross-session notes.
	Memory MemoryRunner
	// Hooks runs optional declarative shell hooks (PreToolUse / PostToolUse).
	Hooks *hooks.Runner
	// Todos holds the current session's structured task list (todo_write).
	Todos *TodoStore
	// WebSearchConfig configures the optional websearch backend.
	WebSearchConfig *WebSearchConfig
	// Undo records pre-modification file snapshots per turn for /undo rollback.
	Undo *UndoStack

	jobsMu      sync.Mutex
	jobs        *JobRegistry
	sessionJobs map[string]*JobRegistry
	sessionID   string
	nextJobSeq  int
	jobsClosed  bool
	activeBash  map[*bashRun]struct{}

	auditMu sync.Mutex

	cacheOnce  sync.Once
	fetchCache *webfetchCache
}

// webfetchCache returns the executor's page cache, creating it on
// first use. The cache is per-executor (per run), never shared
// between tests or runs.
func (e *Executor) webfetchCache() *webfetchCache {
	e.cacheOnce.Do(func() { e.fetchCache = &webfetchCache{entries: map[string]*webfetchCacheEntry{}} })
	return e.fetchCache
}

// SetAudit updates Executor.Audit safely with respect to concurrent job readers.
func (e *Executor) SetAudit(fn func(AuditEntry)) {
	if e == nil {
		return
	}
	e.auditMu.Lock()
	e.Audit = fn
	e.auditMu.Unlock()
}

func (e *Executor) auditSnapshot() func(AuditEntry) {
	if e == nil {
		return nil
	}
	e.auditMu.Lock()
	fn := e.Audit
	e.auditMu.Unlock()
	return fn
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
	if e.Undo != nil {
		if abs, rerr := e.resolve(a.Path); rerr == nil {
			e.Undo.RecordBeforeModify(abs)
		}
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
	oldLines := strings.Split(oldText, "\n")
	for i, l := range oldLines {
		oldLines[i] = strings.TrimLeft(l, " \t")
	}
	if content == "" {
		return "no line of oldText matches any line in the file (0 lines total)"
	}
	body := strings.TrimSuffix(content, "\n")
	// Longest contiguous run of oldText's lines (at any offset in
	// oldText) occurring in the file: the region the caller almost
	// wrote. A run must start at oldLines[j], not only at oldLines[0]
	// — a stale oldText usually matches from the second line on.
	oldIndex := make(map[string][]int, len(oldLines))
	for j, line := range oldLines {
		oldIndex[line] = append(oldIndex[line], j)
	}
	prev := make([]int, len(oldLines))
	curr := make([]int, len(oldLines))
	var prevTouched, currTouched []int
	bestStart, bestRun := -1, 0
	n := 0
	rem := body
	for {
		var line string
		nl := strings.IndexByte(rem, '\n')
		if nl >= 0 {
			line, rem = rem[:nl], rem[nl+1:]
		} else {
			line = rem
		}
		trimmed := strings.TrimLeft(line, " \t")
		if js, ok := oldIndex[trimmed]; ok {
			for _, j := range js {
				run := 1
				if j > 0 {
					run = prev[j-1] + 1
				}
				curr[j] = run
				currTouched = append(currTouched, j)
				if run > bestRun {
					bestRun, bestStart = run, n-run+1
				}
			}
			for _, j := range prevTouched {
				prev[j] = 0
			}
			prevTouched = prevTouched[:0]
			prev, curr = curr, prev
			prevTouched, currTouched = currTouched, prevTouched
		} else if len(prevTouched) > 0 {
			for _, j := range prevTouched {
				prev[j] = 0
			}
			prevTouched = prevTouched[:0]
		}
		n++
		if nl < 0 {
			break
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
	rem = body
	for i := 0; i < hi; i++ {
		var line string
		nl := strings.IndexByte(rem, '\n')
		if nl >= 0 {
			line, rem = rem[:nl], rem[nl+1:]
		} else {
			line = rem
		}
		if i < lo {
			continue
		}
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
		rootPath, rerr := filepath.EvalSymlinks(e.Root)
		if rerr != nil {
			rootPath = e.Root
		}
		dirPath, derr := filepath.EvalSymlinks(dir)
		if derr != nil {
			return nil, fmt.Errorf("invalid cwd %q: %w", cwd, derr)
		}
		rel, err := filepath.Rel(rootPath, dirPath)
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
		maxSecs := int(MaxBashTimeout / time.Second)
		if a.Timeout >= maxSecs {
			timeout = MaxBashTimeout
		} else {
			timeout = time.Duration(a.Timeout) * time.Second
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

// MemoryRunner persists and recalls cross-session memories.
type MemoryRunner interface {
	Execute(action, scope, key, content, query string, tags []string) (string, error)
}

// MemoryArgs are the arguments for the memory tool.
type MemoryArgs struct {
	Action  string   `json:"action"`
	Scope   string   `json:"scope,omitempty"`
	Key     string   `json:"key,omitempty"`
	Content string   `json:"content,omitempty"`
	Query   string   `json:"query,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

// LSPRunner queries language servers for semantic code intelligence.
type LSPRunner interface {
	Query(ctx context.Context, action, absPath string, line, character int, query string) (string, error)
}

// LSPArgs are the arguments for the lsp tool.
type LSPArgs struct {
	Action    string `json:"action"`
	Path      string `json:"path"`
	Line      int    `json:"line,omitempty"`
	Character int    `json:"character,omitempty"`
	Query     string `json:"query,omitempty"`
}

// MCPRunner executes tools provided by connected MCP servers.
type MCPRunner interface {
	Has(name string) bool
	Call(ctx context.Context, name, argsJSON string) (string, error)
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

func decodeToolArgs[T any](name, argsJSON string) (T, error) {
	var a T
	if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
		return a, &InputError{Err: fmt.Errorf("bad %s args: %w", name, err)}
	}
	return a, nil
}

// Dispatch runs a tool call by name and returns the observation.
// A read of an image file (png, jpg, gif, webp) returns the image
// alongside its marker text instead of the file's bytes as text.
func dispatchTyped[T any](name, argsJSON string, fn func(T) (ToolResult, error)) (ToolResult, error) {
	a, err := decodeToolArgs[T](name, argsJSON)
	if err != nil {
		return ToolResult{}, err
	}
	return fn(a)
}

func dispatchText[T any](name, argsJSON string, fn func(T) (string, error)) (ToolResult, error) {
	a, err := decodeToolArgs[T](name, argsJSON)
	if err != nil {
		return ToolResult{}, err
	}
	out, err := fn(a)
	return ToolResult{Text: out}, err
}

func (e *Executor) dispatchRead(ctx context.Context, a ReadArgs) (ToolResult, error) {
	if _, ok := MediaTypeForPath(a.Path); ok {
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
}

func (e *Executor) dispatchWrite(ctx context.Context, a WriteArgs) (ToolResult, error) {
	target, err := e.mutationTarget(ctx, a.Path)
	if err != nil {
		return ToolResult{}, err
	}
	out, err := e.write(a, target)
	if err != nil {
		return ToolResult{Text: out}, err
	}
	return ToolResult{Text: out, Detail: capDetail(a.Content)}, nil
}

func (e *Executor) dispatchEdit(ctx context.Context, a EditArgs) (ToolResult, error) {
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
}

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
	if e.Hooks != nil {
		sessionID := e.currentSessionID()
		if _, err := e.Hooks.Run(ctx, hooks.Payload{
			Event: hooks.EventPreToolUse, SessionID: sessionID,
			Tool: name, Args: json.RawMessage(argsJSON), Workspace: e.Root,
		}); err != nil {
			return ToolResult{Status: ResultNotExecuted}, err
		}
		defer func() {
			_, _ = e.Hooks.Run(ctx, hooks.Payload{
				Event: hooks.EventPostToolUse, SessionID: sessionID,
				Tool: name, Args: json.RawMessage(argsJSON),
				Output: result.Text, IsError: resultErr != nil, Workspace: e.Root,
			})
		}()
	}
	switch name {
	case GitStatusTool:
		return e.gitStatus(ctx)
	case GuidanceTool:
		return e.readGuidance(ctx, argsJSON)
	case "read":
		return dispatchTyped(name, argsJSON, func(a ReadArgs) (ToolResult, error) { return e.dispatchRead(ctx, a) })
	case "write":
		return dispatchTyped(name, argsJSON, func(a WriteArgs) (ToolResult, error) { return e.dispatchWrite(ctx, a) })
	case "edit":
		return dispatchTyped(name, argsJSON, func(a EditArgs) (ToolResult, error) { return e.dispatchEdit(ctx, a) })
	case ApplyPatchTool:
		return dispatchTyped(name, argsJSON, func(a ApplyPatchArgs) (ToolResult, error) { return e.ApplyPatch(ctx, a) })
	case "bash":
		return dispatchTyped(name, argsJSON, func(a BashArgs) (ToolResult, error) { return e.bashResult(ctx, a) })
	case "grep":
		return dispatchTyped(name, argsJSON, func(a GrepArgs) (ToolResult, error) { return e.grepResult(ctx, a) })
	case "glob":
		return dispatchTyped(name, argsJSON, func(a GlobArgs) (ToolResult, error) { return e.globResult(ctx, a) })
	case LSPTool:
		return dispatchText(name, argsJSON, func(a LSPArgs) (string, error) {
			if e.LSP == nil {
				return "", fmt.Errorf("lsp is not enabled for this workspace")
			}
			absPath, err := e.resolve(a.Path)
			if err != nil {
				return "", err
			}
			return e.LSP.Query(ctx, a.Action, absPath, a.Line, a.Character, a.Query)
		})
	case MemoryTool:
		return dispatchText(name, argsJSON, func(a MemoryArgs) (string, error) {
			if e.Memory == nil {
				return "", fmt.Errorf("persistent memory is not configured")
			}
			return e.Memory.Execute(a.Action, a.Scope, a.Key, a.Content, a.Query, a.Tags)
		})
	case TodoWriteTool:
		return dispatchText(name, argsJSON, e.TodoWrite)
	case "load_skill":
		return dispatchText(name, argsJSON, e.LoadSkill)
	case "webfetch":
		return dispatchText(name, argsJSON, func(a WebfetchArgs) (string, error) { return e.Webfetch(ctx, a) })
	case WebSearchTool:
		return dispatchText(name, argsJSON, func(a WebSearchArgs) (string, error) { return e.WebSearch(ctx, a) })
	default:
		if e.MCP != nil && e.MCP.Has(name) {
			out, err := e.MCP.Call(ctx, name, argsJSON)
			return ToolResult{Text: out}, err
		}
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

// StopJob stops a running background job by ID.
func (e *Executor) StopJob(id string) (ToolResult, error) {
	return e.killJob(id)
}

// killJob stops a running background job and returns its output so far.
func (e *Executor) killJob(id string) (ToolResult, error) {
	job := e.registry().Get(id)
	if job == nil {
		return ToolResult{}, fmt.Errorf("unknown background job %q", id)
	}
	_ = job.CancelErr()
	select {
	case <-job.Done():
	case <-time.After(5 * time.Second):
	}
	snap := job.Snapshot()
	if snap.Status == JobDone {
		res := snap.Result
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
	if e.Undo != nil {
		if abs, rerr := e.resolve(path); rerr == nil {
			e.Undo.RecordBeforeModify(abs)
		}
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
	return rel == ".velorax.json" ||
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
