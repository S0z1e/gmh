package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"nook/internal/guidance"
	"nook/internal/llm"
	"nook/internal/textutil"
	"nook/internal/tools"
	"nook/internal/workspace"
)

const guidanceDeferredKind = "guidance_deferred"
const guidanceMessageKind = "project_guidance"
const guidanceChunkKind = "project_guidance_chunk"
const maxGuidancePreviewBytes = 32 << 10

const (
	guidanceDirPrefix         = "[harness project guidance for directory "
	guidanceSupersedeLine     = "This snapshot supersedes previous guidance for this directory. Apply files in the order shown; closer directories refine ancestors, and CLAUDE.md follows AGENTS.md in the same directory.\n"
	guidanceTargetPrefix      = "Target available for read_guidance: "
	guidanceNoFilesLine       = "There are no applicable guidance files for this target."
	guidanceUnavailablePrefix = "[harness project guidance] Workspace guidance is unavailable: "
	guidanceChunkPrefix       = "[project guidance "
	guidanceOmittedChunkText  = "[Earlier project guidance chunk omitted; discover current guidance for the next target.]"
)

// guidanceTurn tracks which trusted project guidance snapshots are already live
// in the current prompt view, reconstructed from persisted same-workspace
// guidance on turn start and reset on checkpoint compaction.
type guidanceTurn struct {
	resolver      *guidance.Resolver
	root          string
	investigation bool
	rootKey       string
	rootStatus    string
	lastTarget    string
	shown         map[string]guidanceView
	unread        *tools.GuidanceDelivery
}

type guidanceView struct {
	scopeKey string
	rootKey  string
	stale    bool
}

func (c *Config) newGuidanceTurn() *guidanceTurn {
	if !c.Exec.GuidanceEnabled() {
		return nil
	}
	root := c.Exec.Root
	if canonical, err := workspace.CanonicalDirectory(root); err == nil {
		root = canonical
	}
	return &guidanceTurn{
		resolver: c.Exec.Guidance, root: root, investigation: c.worker != nil,
		shown: map[string]guidanceView{},
	}
}

func guidanceKey(files []guidance.File) string {
	var ids strings.Builder
	for _, f := range files {
		ids.WriteString(f.SHA256)
		ids.WriteString(f.Path)
		ids.WriteByte(0)
	}
	return factDigest(ids.String())
}

// The sources are ordered outermost-first. Everything before the first
// descendant scope is also part of the workspace-wide snapshot.
func guidanceViewFor(s guidance.Snapshot) guidanceView {
	count := len(s.Files)
	for i, f := range s.Files {
		rel, err := filepath.Rel(f.Scope, s.Root)
		if err != nil || !filepath.IsLocal(rel) {
			count = i
			break
		}
	}
	return guidanceView{scopeKey: guidanceKey(s.Files), rootKey: guidanceKey(s.Files[:count])}
}

func (g *guidanceTurn) changeRoot(status, key string) {
	for directory, view := range g.shown {
		if key == "" || view.rootKey != key {
			// The old scoped message is still in the prompt. Remember
			// that it must be superseded even if only root rules remain.
			view.stale = true
			g.shown[directory] = view
		}
	}
	g.rootStatus, g.rootKey = status, key
}

func (g *guidanceTurn) renderGuidance(s guidance.Snapshot, scope string, remaining int) llm.Message {
	var b strings.Builder
	var offers []llm.GuidanceCursor
	fmt.Fprintf(&b, "%s%q]\n%s", guidanceDirPrefix, scope, guidanceSupersedeLine)
	if !g.investigation {
		fmt.Fprintf(&b, "%s%q.\n", guidanceTargetPrefix, s.Target)
	}
	if len(s.Files) == 0 {
		b.WriteString(guidanceNoFilesLine)
	}
	for _, f := range s.Files {
		preview := textutil.Prefix(f.Prefix, remaining)
		remaining -= len(preview)
		fmt.Fprintf(&b, "\nSource %q, SHA-256 %s, total bytes %d:\n%s\n", f.Path, f.SHA256, f.Bytes, preview)
		if len(preview) < f.Bytes {
			offers = append(offers, llm.GuidanceCursor{Target: s.Target, Path: f.Path, SHA256: f.SHA256, Offset: len(preview)})
			if g.investigation {
				// Keep source metadata useful on tool-free requests too. The
				// tool schema explains how to continue when it is offered.
				fmt.Fprintf(&b, "[Source continues at byte offset %d for target %q.]\n", len(preview), s.Target)
			} else {
				fmt.Fprintf(&b, "[Source continues; use read_guidance with target %q, path %q, sha256 %q and offset %d when the remainder is needed.]\n", s.Target, f.Path, f.SHA256, len(preview))
			}
		}
	}
	return llm.Message{Role: "user", Kind: guidanceMessageKind, Content: b.String(), GuidanceOffers: offers}
}

// WithoutHistoricalGuidance returns a view without earlier project guidance
// text, used for context hooks, compaction summaries, and checkpoints.
func WithoutHistoricalGuidance(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		switch m.Kind {
		case guidanceMessageKind:
			continue
		case guidanceChunkKind:
			if m.Role != "tool" {
				continue
			}
			m.Content = guidanceOmittedChunkText
			m.GuidanceOffers = nil
		}
		out = append(out, m)
	}
	return out
}

type parsedGuidanceMessage struct {
	unavailable    bool
	unavailableErr string
	scope          string
	target         string
	hasTarget      bool
	files          []guidance.File
	offers         []llm.GuidanceCursor
}

func guidanceContained(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func parseQuotedPrefix(s string) (val, rest string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		return "", s, false
	}
	q, err := strconv.QuotedPrefix(s)
	if err != nil {
		return "", s, false
	}
	v, err := strconv.Unquote(q)
	if err != nil {
		return "", s, false
	}
	return v, s[len(q):], true
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func consumeGuidancePreview(body, target string, hasTarget bool, path, sha string, totalBytes int) (rest string, offer *llm.GuidanceCursor, ok bool) {
	matchComplete := func() (string, bool) {
		if len(body) > totalBytes && body[totalBytes] == '\n' {
			tail := body[totalBytes+1:]
			if tail == "" || strings.HasPrefix(tail, "\nSource \"") {
				return tail, true
			}
		}
		return "", false
	}
	if !hasTarget {
		if tail, matched := matchComplete(); matched {
			return tail, nil, true
		}
		const invPrefix = "\n[Source continues at byte offset "
		limit := min(len(body), totalBytes)
		searchEnd := min(len(body), totalBytes+len(invPrefix)-1)
		for searchFrom := 0; searchFrom < limit; {
			rel := strings.Index(body[searchFrom:searchEnd], invPrefix)
			if rel < 0 {
				break
			}
			idx := searchFrom + rel
			if idx >= totalBytes {
				break
			}
			after := body[idx+len(invPrefix):]
			if mid := strings.Index(after, " for target "); mid > 0 {
				if off, err := strconv.Atoi(after[:mid]); err == nil && off == idx {
					if contTarget, restAfterQuote, ok := parseQuotedPrefix(after[mid+len(" for target "):]); ok && contTarget != "" {
						if tail, ok := strings.CutPrefix(restAfterQuote, ".]\n"); ok && (tail == "" || strings.HasPrefix(tail, "\nSource \"")) {
							cur := llm.GuidanceCursor{Target: contTarget, Path: path, SHA256: sha, Offset: off}
							return tail, &cur, true
						}
					}
				}
			}
			searchFrom = idx + 1
		}
		return "", nil, false
	}
	markerPrefix := fmt.Sprintf("\n[Source continues; use read_guidance with target %q, path %q, sha256 %q and offset ", target, path, sha)
	const markerSuffix = " when the remainder is needed.]\n"
	limit := min(len(body), totalBytes)
	searchEnd := min(len(body), totalBytes+len(markerPrefix)-1)
	for searchFrom := 0; searchFrom < limit; {
		rel := strings.Index(body[searchFrom:searchEnd], markerPrefix)
		if rel < 0 {
			break
		}
		idx := searchFrom + rel
		if idx >= totalBytes {
			break
		}
		after := body[idx+len(markerPrefix):]
		if end := strings.Index(after, markerSuffix); end > 0 {
			if off, err := strconv.Atoi(after[:end]); err == nil && off == idx {
				tail := after[end+len(markerSuffix):]
				if tail == "" || strings.HasPrefix(tail, "\nSource \"") {
					cur := llm.GuidanceCursor{Target: target, Path: path, SHA256: sha, Offset: off}
					return tail, &cur, true
				}
			}
		}
		searchFrom = idx + 1
	}
	if tail, matched := matchComplete(); matched {
		return tail, nil, true
	}
	return "", nil, false
}

func parseGuidanceMessage(content string) (parsedGuidanceMessage, bool) {
	if errText, ok := strings.CutPrefix(content, guidanceUnavailablePrefix); ok {
		return parsedGuidanceMessage{unavailable: true, unavailableErr: errText}, true
	}
	rest, ok := strings.CutPrefix(content, guidanceDirPrefix)
	if !ok {
		return parsedGuidanceMessage{}, false
	}
	scope, rest, ok := parseQuotedPrefix(rest)
	if !ok || scope == "" {
		return parsedGuidanceMessage{}, false
	}
	rest, ok = strings.CutPrefix(rest, "]\n"+guidanceSupersedeLine)
	if !ok {
		return parsedGuidanceMessage{}, false
	}
	var target string
	hasTarget := false
	if after, ok := strings.CutPrefix(rest, guidanceTargetPrefix); ok {
		var ok2 bool
		target, after, ok2 = parseQuotedPrefix(after)
		if !ok2 || target == "" {
			return parsedGuidanceMessage{}, false
		}
		after, ok2 = strings.CutPrefix(after, ".\n")
		if !ok2 {
			return parsedGuidanceMessage{}, false
		}
		rest = after
		hasTarget = true
	}
	if rest == guidanceNoFilesLine {
		return parsedGuidanceMessage{scope: scope, target: target, hasTarget: hasTarget}, true
	}
	var files []guidance.File
	var offers []llm.GuidanceCursor
	for rest != "" {
		after, ok := strings.CutPrefix(rest, "\nSource ")
		if !ok {
			return parsedGuidanceMessage{}, false
		}
		path, after, ok := parseQuotedPrefix(after)
		if !ok || path == "" {
			return parsedGuidanceMessage{}, false
		}
		after, ok = strings.CutPrefix(after, ", SHA-256 ")
		if !ok || len(after) < 64 {
			return parsedGuidanceMessage{}, false
		}
		sha := after[:64]
		if !isLowerHex64(sha) {
			return parsedGuidanceMessage{}, false
		}
		after, ok = strings.CutPrefix(after[64:], ", total bytes ")
		if !ok {
			return parsedGuidanceMessage{}, false
		}
		colon := strings.Index(after, ":\n")
		if colon <= 0 {
			return parsedGuidanceMessage{}, false
		}
		totalBytes, err := strconv.Atoi(after[:colon])
		if err != nil || totalBytes < 0 {
			return parsedGuidanceMessage{}, false
		}
		body := after[colon+2:]
		nextRest, offer, ok := consumeGuidancePreview(body, target, hasTarget, path, sha, totalBytes)
		if !ok {
			return parsedGuidanceMessage{}, false
		}
		files = append(files, guidance.File{
			Path:   path,
			Scope:  filepath.Dir(path),
			SHA256: sha,
			Bytes:  totalBytes,
		})
		if offer != nil {
			offers = append(offers, *offer)
		}
		rest = nextRest
	}
	if len(files) == 0 {
		return parsedGuidanceMessage{}, false
	}
	return parsedGuidanceMessage{
		scope:     scope,
		target:    target,
		hasTarget: hasTarget,
		files:     files,
		offers:    offers,
	}, true
}

func parseGuidanceChunk(content string) (target string, offer *llm.GuidanceCursor, ok bool) {
	header, body, found := strings.Cut(content, "\n")
	if !found {
		return "", nil, false
	}
	rest, ok := strings.CutPrefix(header, guidanceChunkPrefix)
	if !ok {
		return "", nil, false
	}
	path, rest, ok := parseQuotedPrefix(rest)
	if !ok || path == "" {
		return "", nil, false
	}
	rest, ok = strings.CutPrefix(rest, " for target ")
	if !ok {
		return "", nil, false
	}
	target, rest, ok = parseQuotedPrefix(rest)
	if !ok || target == "" {
		return "", nil, false
	}
	rest, ok = strings.CutPrefix(rest, ", SHA-256 ")
	if !ok || len(rest) < 64 {
		return "", nil, false
	}
	sha := rest[:64]
	if !isLowerHex64(sha) {
		return "", nil, false
	}
	rest, ok = strings.CutPrefix(rest[64:], ", bytes [")
	if !ok {
		return "", nil, false
	}
	comma := strings.IndexByte(rest, ',')
	if comma <= 0 {
		return "", nil, false
	}
	offset, err := strconv.Atoi(rest[:comma])
	if err != nil || offset < 0 {
		return "", nil, false
	}
	rest = rest[comma+1:]
	closeParen := strings.Index(rest, ") of ")
	if closeParen <= 0 {
		return "", nil, false
	}
	next, err := strconv.Atoi(rest[:closeParen])
	if err != nil || next < offset {
		return "", nil, false
	}
	rest = rest[closeParen+len(") of "):]
	nextSep := strings.Index(rest, ", next=")
	if nextSep <= 0 {
		return "", nil, false
	}
	total, err := strconv.Atoi(rest[:nextSep])
	if err != nil || total < next {
		return "", nil, false
	}
	rest = rest[nextSep+len(", next="):]
	moreSep := strings.Index(rest, ", more=")
	if moreSep <= 0 {
		return "", nil, false
	}
	nextRepeat, err := strconv.Atoi(rest[:moreSep])
	if err != nil || nextRepeat != next {
		return "", nil, false
	}
	rest = rest[moreSep+len(", more="):]
	if !strings.HasSuffix(rest, "]") {
		return "", nil, false
	}
	var more bool
	switch rest[:len(rest)-1] {
	case "true":
		more = true
	case "false":
		more = false
	default:
		return "", nil, false
	}
	if more != (next < total) || len(body) != next-offset {
		return "", nil, false
	}
	if more {
		cur := llm.GuidanceCursor{Target: target, Path: path, SHA256: sha, Offset: next}
		return target, &cur, true
	}
	return target, nil, true
}

// restoreHistory retains persisted guidance snapshots and chunks that belong to
// the current trusted workspace, reconstructing rootStatus, rootKey, shown
// scoped views, and continuation offers so unchanged guidance stays append-only
// across turns and --resume. Guidance from other workspaces (for example after
// --rebind-session) is omitted so stale foreign instructions never enter the
// prompt.
func (g *guidanceTurn) restoreHistory(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	activeForeign := false
	for _, m := range msgs {
		switch m.Kind {
		case guidanceMessageKind:
			if m.Role != "user" {
				continue
			}
			parsed, ok := parseGuidanceMessage(m.Content)
			if !ok {
				continue
			}
			if parsed.unavailable {
				if activeForeign {
					continue
				}
				g.changeRoot("error:"+parsed.unavailableErr, "")
				m.GuidanceOffers = nil
				out = append(out, m)
				continue
			}
			if parsed.hasTarget == g.investigation {
				continue
			}
			isRoot := !parsed.hasTarget || parsed.scope == parsed.target
			if isRoot {
				if parsed.scope != g.root {
					activeForeign = true
					continue
				}
				activeForeign = false
				key := guidanceKey(parsed.files)
				g.changeRoot(key, key)
			} else {
				if activeForeign || !guidanceContained(g.root, parsed.scope) || !guidanceContained(g.root, parsed.target) || filepath.Dir(parsed.target) != parsed.scope {
					continue
				}
				view := guidanceViewFor(guidance.Snapshot{
					Root:   g.root,
					Target: parsed.target,
					Files:  parsed.files,
				})
				if parsed.scope == g.root {
					g.changeRoot(view.rootKey, view.rootKey)
				} else {
					g.shown[parsed.scope] = view
				}
			}
			m.GuidanceOffers = parsed.offers
			out = append(out, m)
		case guidanceChunkKind:
			target, offer, ok := parseGuidanceChunk(m.Content)
			if ok && !activeForeign && guidanceContained(g.root, target) {
				if offer != nil {
					m.GuidanceOffers = []llm.GuidanceCursor{*offer}
				} else {
					m.GuidanceOffers = nil
				}
				out = append(out, m)
				continue
			}
			if m.Role != "tool" {
				continue
			}
			m.Content = guidanceOmittedChunkText
			m.GuidanceOffers = nil
			out = append(out, m)
		default:
			out = append(out, m)
		}
	}
	return out
}

func (g *guidanceTurn) resolveRoot(ctx context.Context) (guidance.Snapshot, error) {
	snapshot, err := g.resolver.Resolve(ctx, "")
	if err != nil {
		if status := "error:" + err.Error(); status != g.rootStatus {
			g.changeRoot(status, "")
		}
	} else if key := guidanceKey(snapshot.Files); key != g.rootStatus {
		g.changeRoot(key, key)
	}
	return snapshot, err
}

func (g *guidanceTurn) rootGuidance(snapshot guidance.Snapshot, err error, preview int) llm.Message {
	if err != nil {
		return llm.Message{Role: "user", Kind: guidanceMessageKind, Content: guidanceUnavailablePrefix + err.Error()}
	}
	return g.renderGuidance(snapshot, snapshot.Root, preview)
}

func (g *guidanceTurn) refreshRoot(ctx context.Context, c *Config, msgs []llm.Message) []llm.Message {
	if ctx.Err() != nil {
		return msgs
	}
	previous := g.rootStatus
	snapshot, err := g.resolveRoot(ctx)
	if previous == g.rootStatus || ctx.Err() != nil || previous == "" && err == nil && len(snapshot.Files) == 0 {
		return msgs
	}
	msg := g.rootGuidance(snapshot, err, maxGuidancePreviewBytes)
	c.persist(msg)
	return append(msgs, msg)
}

func (g *guidanceTurn) forMutation(ctx context.Context, draft *tools.Mutation) (*llm.Message, error) {
	snapshot, err := draft.ResolveGuidance(ctx)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(snapshot.Target)
	view := guidanceViewFor(snapshot)
	g.lastTarget = snapshot.Target
	shown, ok := g.shown[dir]
	if (ok && shown == view) || (!ok && view.scopeKey == g.rootKey) {
		return nil, nil
	}
	if dir == snapshot.Root {
		g.changeRoot(view.rootKey, view.rootKey)
	} else {
		g.shown[dir] = view
	}
	msg := g.renderGuidance(snapshot, dir, maxGuidancePreviewBytes)
	return &msg, nil
}

// Only messages included in this request grant offsets. A tool in the same
// batch as a successful read cannot use its next offset before seeing it.
func guidanceOffers(msgs []llm.Message) map[llm.GuidanceCursor]bool {
	offers := make(map[llm.GuidanceCursor]bool)
	for _, m := range msgs {
		for _, cursor := range m.GuidanceOffers {
			offers[cursor] = true
		}
	}
	return offers
}

func attachGuidanceDelivery(m *llm.Message, delivery tools.GuidanceDelivery) {
	m.Kind = guidanceChunkKind
	if next, more := delivery.Next(); more {
		m.GuidanceOffers = []llm.GuidanceCursor{next}
	}
}

// prepareCheckpoint rebuilds the live instructions before any durable rewrite.
// It also carries the latest tool result the model has not seen yet, after
// checking it again against the current source and target.
func (g *guidanceTurn) prepareCheckpoint(ctx context.Context, msgs []llm.Message, fits, fitsHeadroom func([]llm.Message) bool) []llm.Message {
	g.rootKey, g.rootStatus = "", ""
	clear(g.shown)
	root, rootErr := g.resolveRoot(ctx)
	var scope guidance.Snapshot
	if g.lastTarget != "" && ctx.Err() == nil {
		if snapshot, err := g.resolver.Resolve(ctx, g.lastTarget); err == nil && snapshot.Target == g.lastTarget {
			dir := filepath.Dir(snapshot.Target)
			if view := guidanceViewFor(snapshot); dir != snapshot.Root && view.scopeKey != g.rootKey {
				scope = snapshot
				g.shown[dir] = view
			}
		}
	}
	var delivery *tools.GuidanceDelivery
	if unread := g.unread; unread != nil && ctx.Err() == nil {
		cursor := unread.Cursor
		if chunk, err := g.resolver.Read(ctx, cursor.Target, cursor.Path, cursor.SHA256, cursor.Offset, unread.Limit); err == nil {
			fresh := *unread
			fresh.Chunk = chunk
			delivery = &fresh
		}
	}
	base := WithoutHistoricalGuidance(msgs)
	build := func(preview, chunkBytes int) []llm.Message {
		candidate := append([]llm.Message(nil), base...)
		if rootErr != nil || len(root.Files) > 0 {
			candidate = append(candidate, g.rootGuidance(root, rootErr, preview))
		}
		if scope.Target != "" {
			candidate = append(candidate, g.renderGuidance(scope, filepath.Dir(scope.Target), preview))
		}
		if delivery != nil {
			current := *delivery
			current.Chunk.Text = textutil.Prefix(current.Chunk.Text, chunkBytes)
			current.Chunk.Next = current.Chunk.Offset + len(current.Chunk.Text)
			current.Chunk.More = current.Chunk.Next < current.Chunk.Bytes
			// Summary compaction may have dropped the original tool call.
			m := llm.Message{Role: "user", Content: current.Text()}
			attachGuidanceDelivery(&m, current)
			candidate = append(candidate, m)
		}
		return candidate
	}
	chunkBytes := 0
	if delivery != nil {
		chunkBytes = len(delivery.Chunk.Text)
	}
	candidate := build(maxGuidancePreviewBytes, chunkBytes)
	if fits(candidate) {
		return candidate
	}
	// Keep unread bytes first. When shortening previews to fit a checkpoint,
	// prefer leaving headroom for the next step (fitsHeadroom) while falling
	// back to the largest preview that fits the hard budget (fits).
	var bestFit []llm.Message
	for preview := maxGuidancePreviewBytes / 2; ; preview /= 2 {
		candidate = build(preview, chunkBytes)
		if fitsHeadroom != nil && fitsHeadroom(candidate) {
			return candidate
		}
		if bestFit == nil && fits(candidate) {
			bestFit = candidate
		}
		if preview == 0 {
			break
		}
	}
	if bestFit != nil {
		return bestFit
	}
	for chunkBytes > 0 && !fits(candidate) {
		chunkBytes /= 2
		candidate = build(0, chunkBytes)
	}
	return candidate // the checkpoint's final budget check rejects even metadata if necessary
}

func (c *Config) deferForGuidance(msgs []llm.Message, calls []llm.ToolCall, invocation string, update *llm.Message, cause error) []llm.Message {
	if update != nil {
		c.DoomLoop().clearStreak()
	}
	for i, call := range calls {
		obs := "Not executed: reconsider this operation after reviewing the updated project guidance. Earlier calls in the batch may already have run."
		if cause != nil {
			obs = "Not executed: could not confirm current project guidance: " + cause.Error()
		}
		id := ""
		if i == 0 {
			id = invocation
		}
		if id == "" {
			c.emit(Event{Kind: EventToolStart, ToolName: call.Function.Name, ToolArgs: call.Function.Arguments, ToolCallID: call.ID})
		}
		c.emit(Event{Kind: EventToolEnd, ToolName: call.Function.Name, ToolCallID: call.ID, InvocationID: id, ToolOutput: obs, ToolStatus: tools.ResultDeferred})
		result := llm.Message{Role: "tool", Kind: guidanceDeferredKind, ToolCallID: call.ID, InvocationID: id, Content: obs}
		c.persist(result)
		msgs = append(msgs, result)
	}
	if update != nil {
		c.persist(*update)
		msgs = append(msgs, *update)
	}
	return msgs
}
