// Bash output files (output-to-file batch). Every bash execution
// writes its FULL stdout+stderr to a per-call file under the
// executor's OutputDir (session-scoped, set by app.Setup), and the
// observation returned to the model carries only head + tail plus
// the file's path. Per-file and session quotas stop excessive capture. The
// file grows while a background job runs, so
// the model can read partial output mid-run with the read tool —
// the pull affordance every surveyed production agent has (Claude
// reads an output file, OpenCode a synthetic task message, Codex
// wait_agent). Without OutputDir a temporary capture file backs a bounded
// inline result.
package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"velorax/internal/textutil"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// BashOutputHeadLines / BashOutputTailLines are how many lines
	// of a long bash output the model sees inline.
	BashOutputHeadLines = 30
	BashOutputTailLines = 30
	// bashOutputInlineMaxChars bounds the inline result (head+tail
	// included) so one enormous line cannot blow up the context;
	// the full output is always in the file.
	bashOutputInlineMaxChars = 32 * 1024
	// bashOutputMaxLineChars caps one stored head/tail line in the
	// inline result; the file keeps the line whole.
	bashOutputMaxLineChars = 4096
	// OutputFileMaxBytes caps one output file on disk: a command
	// spewing output for the whole 600s timeout must not fill the
	// disk. Past the cap the file stops growing and the inline
	// result says so; the file still holds the first 64 MiB.
	OutputFileMaxBytes = 64 << 20
)

// BashOutputPreview keeps captured output and its capture notice separate from paths.
// A missing tail means Head contains the whole (short) output.
type BashOutputPreview struct {
	Head, Tail string
	Notice     string
}

func bashPreview(head, tail []string, whole bool) BashOutputPreview {
	// Cuts must see valid UTF-8: a raw continuation byte at the cut can
	// otherwise move it past valid output at the beginning of the buffer.
	first := strings.ToValidUTF8(strings.Join(head, "\n"), "\uFFFD")
	last := strings.ToValidUTF8(strings.Join(tail, "\n"), "\uFFFD")
	if whole && len(first) <= bashOutputInlineMaxChars {
		return BashOutputPreview{Head: first}
	}
	headLimit := min(len(first), bashOutputInlineMaxChars/2)
	tailLimit := min(len(last), bashOutputInlineMaxChars/2)
	remaining := bashOutputInlineMaxChars - headLimit - tailLimit
	extra := min(remaining, len(first)-headLimit)
	headLimit += extra
	tailLimit += min(remaining-extra, len(last)-tailLimit)
	return BashOutputPreview{Head: textutil.Prefix(first, headLimit), Tail: textutil.Suffix(last, tailLimit)}
}

// bashOutputSink retains bounded prefixes of the first and last lines while
// counting all captured bytes. runBashCmd feeds it as output is written, so a
// giant unterminated line never requires re-reading or buffering the whole file.
// It is safe for concurrent use.
type bashOutputSink struct {
	mu        sync.Mutex
	pending   []byte // bytes of the current, unterminated line
	lines     int
	bytes     int64
	head      []string
	tailRing  [BashOutputTailLines][]byte
	tailPos   int
	tailCount int
	capped    bool // fed more than OutputFileMaxBytes
	closed    bool
}

func newBashOutputSink() *bashOutputSink {
	return &bashOutputSink{}
}

// Write feeds p through the line splitter. A line is text
// terminated by '\n'; a trailing partial line is counted when
// Close flushes it.
func (s *bashOutputSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return len(p), nil
	}
	if !s.capped && s.bytes+int64(len(p)) > OutputFileMaxBytes {
		s.capped = true
	}
	s.bytes += int64(len(p))
	written := len(p)
	// Fast path: once head is full, if p contains more than BashOutputTailLines
	// newlines, every line before the final BashOutputTailLines complete lines
	// is overwritten in tailRing. Count their newlines in bulk with SIMD
	// bytes.Count and only parse the tiny tail slice.
	if len(s.head) == BashOutputHeadLines && len(p) > 1024 {
		if cut := findTailWindowStart(p, BashOutputTailLines); cut >= 0 {
			s.lines += bytes.Count(p[:cut], newlineByte)
			s.pending = s.pending[:0]
			p = p[cut:]
		}
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		part := p
		if i >= 0 {
			part = p[:i]
		}
		if len(s.pending) == 0 && i >= 0 {
			// Fast path: full line lies inside p with no pending bytes.
			if len(part) > bashOutputMaxLineChars+4 {
				part = part[:bashOutputMaxLineChars+4]
			}
			s.addLineBytes(part)
			p = p[i+1:]
			continue
		}
		keep := min(len(part), bashOutputMaxLineChars+4-len(s.pending))
		s.pending = append(s.pending, part[:keep]...)
		if i < 0 {
			break
		}
		s.addLineBytes(s.pending)
		s.pending = s.pending[:0]
		p = p[i+1:]
	}
	return written, nil
}

var newlineByte = []byte{'\n'}

// findTailWindowStart returns the byte offset just after the (tailLines+1)-th
// newline from the end of p, or -1 if p contains <= tailLines newlines.
// All lines ending before the returned offset are guaranteed to be evicted
// from tailRing by the tailLines complete lines that follow.
func findTailWindowStart(p []byte, tailLines int) int {
	end := len(p)
	for n := 0; n <= tailLines; n++ {
		i := bytes.LastIndexByte(p[:end], '\n')
		if i < 0 {
			return -1
		}
		end = i
	}
	return end + 1
}

// addLineBytes records one complete line. Callers hold s.mu.
func (s *bashOutputSink) addLineBytes(line []byte) {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	s.lines++
	if len(s.head) < BashOutputHeadLines {
		s.head = append(s.head, capLine(string(line)))
	}
	slot := s.tailRing[s.tailPos]
	s.tailRing[s.tailPos] = append(slot[:0], line...)
	s.tailPos = (s.tailPos + 1) % BashOutputTailLines
	if s.tailCount < BashOutputTailLines {
		s.tailCount++
	}
}

// capLine bounds one inline line; the file keeps it whole.
func capLine(line string) string {
	if len(line) <= bashOutputMaxLineChars {
		return line
	}
	return textutil.Prefix(line, bashOutputMaxLineChars) + "… [line truncated]"
}

// Close flushes a trailing partial line as a line (when non-empty).
// It is safe to call twice.
func (s *bashOutputSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if len(s.pending) > 0 {
		s.addLineBytes(s.pending)
		s.pending = nil
	}
	return nil
}

// snapshot returns the totals and the head/tail lines for formatting.
func (s *bashOutputSink) snapshot() (lines int, bytes int64, capped bool, head, tail []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	head = append([]string(nil), s.head...)
	if s.tailCount > 0 {
		tail = make([]string, s.tailCount)
		start := 0
		if s.tailCount == BashOutputTailLines {
			start = s.tailPos
		}
		for i := range s.tailCount {
			raw := s.tailRing[(start+i)%BashOutputTailLines]
			tail[i] = capLine(string(raw))
		}
	}
	return s.lines, s.bytes, s.capped, head, tail
}

// FormatBashOutput renders the inline result for a finished (or
// timed-out) bash call: a header line with the totals, the output
// file's path and the directory the call ran in, then the whole
// output when it is short, else head + tail with a marker. The
// header comes first so it survives every downstream cap (agent
// capText and RPC capOutput both keep head + tail). The cwd is in
// the header because every call is a fresh shell starting in the
// workspace root: without it the model cannot tell a bare `npm run
// build` ran in the wrong directory.
func FormatBashOutput(lines int, bytes int64, fileCapped bool, head, tail []string, path, cwd string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[bash output: %d lines, %d bytes; full output in %s; cwd: %s]", lines, bytes, path, cwd)
	if fileCapped {
		fmt.Fprintf(&b, " [output file capped at %d bytes]", OutputFileMaxBytes)
	}
	if lines == 0 {
		return b.String()
	}
	b.WriteString("\n")
	if lines <= BashOutputHeadLines+BashOutputTailLines {
		// Short output: whole, from the head lines (they hold all
		// of it). A whole output over the inline char budget is
		// still shown head + tail by the loop below.
		whole := strings.Join(head, "\n")
		if len(whole) <= bashOutputInlineMaxChars {
			b.WriteString(whole)
			return b.String()
		}
	}
	// Long output: first 30 + marker + last 30. Drop tail lines
	// from the front until the inline result fits the char budget
	// (the header, the marker and at least the last line survive).
	marker := fmt.Sprintf("\n... [showing first %d and last %d of %d lines] ...\n", BashOutputHeadLines, BashOutputTailLines, lines)
	for {
		out := strings.Join(head, "\n") + marker + strings.Join(tail, "\n")
		if len(b.String())+len(out) <= bashOutputInlineMaxChars || len(tail) <= 1 {
			b.WriteString(out)
			return b.String()
		}
		tail = tail[1:]
	}
}

// outputDirBase resolves p for the read tool's narrow exception:
// an absolute path inside OutputDir is readable even though it
// sits outside the workspace root. It returns ("", false) when
// OutputDir is unset or p is not under it. Only Read uses this;
// Write, Edit, Glob and Grep keep the workspace jail, so the model
// can never write into the session directory.
func (e *Executor) outputDirBase(p string) (string, bool) {
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", false
	}
	// Retained jobs grant access to their own file, not the old directory:
	// another session can reuse that directory after a rename.
	for _, job := range e.Jobs() {
		if job.OutputFile != "" && filepath.Clean(job.OutputFile) == clean {
			return filepath.Dir(job.OutputFile), true
		}
	}
	if e.OutputDir != "" {
		rel, err := filepath.Rel(e.OutputDir, clean)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return e.OutputDir, true
		}
	}
	return "", false
}

type bashOutputFile struct {
	path      string
	file      *os.File
	legacy    bool
	closeOnce sync.Once
}

func (f *bashOutputFile) publicPath() string {
	if f.legacy {
		return ""
	}
	return f.path
}

func (f *bashOutputFile) Close() {
	f.closeOnce.Do(func() {
		if f.file != nil {
			_ = f.file.Close()
		}
		if f.legacy && f.path != "" {
			_ = os.Remove(f.path)
		}
	})
}

func (e *Executor) newBashOutput(_ context.Context) (*bashOutputFile, error) {
	if e.OutputDir == "" {
		f, err := os.CreateTemp("", "gmh-bash-out-*")
		if err != nil {
			return nil, fmt.Errorf("create temp bash output file: %w", err)
		}
		return &bashOutputFile{path: f.Name(), file: f, legacy: true}, nil
	}
	dir, err := filepath.Abs(e.OutputDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create bash output directory: %w", err)
	}
	name := fmt.Sprintf("bash-%s.log", rand.Text())
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create bash output file: %w", err)
	}
	return &bashOutputFile{path: path, file: f}, nil
}
