package rpc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"minimalharness/internal/session"
)

// replayLog appends encoded events for one RPC session so a later process
// can resume from after_sequence. The file lives next to the session transcript.
// Past the per-session byte bound the oldest connections are dropped so the
// latest ones stay replayable after a restart.
type replayLog struct {
	path       string
	file       *os.File
	bytes      int64
	health     string               // ok, capped, or failed
	failWrites int                  // tests: the next N appends fail before touching the file
	syncFile   func(*os.File) error // tests: model which bytes reach storage
	// rotated is set after an atomic rename. The open handle still refers to
	// the previous inode, so the next append must reopen the published path.
	rotated bool
}

const (
	replayHealthOK     = "ok"
	replayHealthCapped = "capped"
	replayHealthFailed = "failed"
)

func replayLogPath(sessionID string) (string, error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	return filepath.Join(session.Dir(), "rpc-replay", sessionID+".jsonl"), nil
}

func sessionTranscriptExists(sessionID string) (bool, error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return false, err
	}
	_, err := os.Stat(filepath.Join(session.Dir(), sessionID+".jsonl"))
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

const maxReplayLogBytes int64 = 64 << 20

// Tests lower this. Production stays at 64 MiB.
var replayLogByteCap = maxReplayLogBytes

// replayLogRetention is how long an unreferenced replay file survives
// prune_artifacts. Tests shorten it.
var replayLogRetention = 7 * 24 * time.Hour

func openReplayFile(sessionID string, flags int) (*os.File, error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(session.Dir())
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	observed, err := parent.Lstat("rpc-replay")
	if err != nil {
		return nil, err
	}
	if observed.Mode()&os.ModeSymlink != 0 || !observed.IsDir() {
		return nil, fmt.Errorf("rpc replay directory must not be an alias")
	}
	dir, err := parent.OpenRoot("rpc-replay")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(observed, opened) {
		return nil, fmt.Errorf("rpc replay directory changed while opening")
	}
	name := sessionID + ".jsonl"
	f, err := dir.OpenFile(name, flags, 0600)
	if err != nil {
		return nil, err
	}
	named, nameErr := dir.Lstat(name)
	actual, statErr := f.Stat()
	if statErr != nil || nameErr != nil || named.Mode()&os.ModeSymlink != 0 || !named.Mode().IsRegular() || !os.SameFile(actual, named) {
		f.Close()
		return nil, fmt.Errorf("rpc replay log must be a regular, unaliased file")
	}
	// A redundant chmod changes Unix ctime and invalidates cached summaries.
	if actual.Mode() != 0600 {
		if err := f.Chmod(0600); err != nil {
			f.Close()
			return nil, err
		}
	}
	if err := checkReplayLinks(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func replayDirectory() (string, error) {
	root, err := os.OpenRoot(session.Dir())
	if err != nil {
		return "", err
	}
	defer root.Close()
	st, err := root.Lstat("rpc-replay")
	if err != nil {
		return "", err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return "", fmt.Errorf("rpc replay directory must not be an alias")
	}
	return filepath.Join(session.Dir(), "rpc-replay"), nil
}

func ensureReplayDirectory() (string, error) {
	dir, err := replayDirectory()
	if err == nil || !os.IsNotExist(err) {
		return dir, err
	}
	if err := os.MkdirAll(session.Dir(), 0700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(session.Dir())
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir("rpc-replay", replayDirMode()); err != nil && !os.IsExist(err) {
		return "", err
	}
	return replayDirectory()
}

func openReplayLog(sessionID string) (*replayLog, error) {
	return openReplayLogFlags(sessionID, os.O_CREATE|os.O_RDWR)
}

// openReplayLogExisting refuses to create the file. Recovery uses it so a
// rename or delete that lands before the open cannot be undone by O_CREATE.
func openReplayLogExisting(sessionID string) (*replayLog, error) {
	return openReplayLogFlags(sessionID, os.O_RDWR)
}

func openReplayLogFlags(sessionID string, flags int) (*replayLog, error) {
	path, err := replayLogPath(sessionID)
	if err != nil {
		return nil, err
	}
	if _, err := ensureReplayDirectory(); err != nil {
		return nil, err
	}
	f, err := openReplayFile(sessionID, flags)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := info.Size()
	// A crash mid-write leaves a torn tail. Leave it torn: the reader ignores a
	// final line without LF. Terminating it here would turn garbage into a
	// complete line that cannot be attributed to a connection.
	return &replayLog{path: path, file: f, bytes: size, health: replayHealthOK}, nil
}

func (l *replayLog) status() string {
	if l == nil || l.file == nil {
		if l != nil && l.health == replayHealthFailed {
			return replayHealthFailed
		}
		return replayHealthFailed
	}
	if l.health == "" {
		return replayHealthOK
	}
	return l.health
}

func (l *replayLog) append(data []byte, syncWrite bool) error {
	return l.appendLine(data, syncWrite, false)
}

// appendRotated writes data, dropping the oldest connections when the
// per-session bound would be exceeded. The latest connection is never dropped
// to make room for itself.
func (l *replayLog) appendRotated(data []byte, syncWrite bool, keepConnection string) error {
	return l.appendLine(data, syncWrite, true, keepConnection)
}

// appendPreserving appends data without rotating another connection out of the
// file. A recovery write belongs to an older process, so the newest connection
// already stored stays readable even when the line itself does not fit.
func (l *replayLog) appendPreserving(data []byte, syncWrite bool) error {
	return l.appendLine(data, syncWrite, false)
}

func lockSidecar(sessionID string) (func(), error) {
	dir, err := replayDirectory()
	if err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "."+sessionID+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	unlock, err := lockReplay(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		unlock()
		f.Close()
	}, nil
}

func (l *replayLog) ensureCurrentLocked() error {
	if l.file == nil {
		return errors.New("replay log is closed")
	}
	info, err := l.file.Stat()
	if err != nil {
		return err
	}
	named, err := os.Stat(l.path)
	if err != nil {
		return err
	}
	if os.SameFile(info, named) {
		l.bytes = named.Size()
		return nil
	}
	return l.reopenPublishedLocked()
}

func (l *replayLog) appendLine(data []byte, syncWrite, rotate bool, keep ...string) error {
	if l != nil && l.failWrites > 0 {
		l.failWrites--
		return errors.New("replay log write failed")
	}
	if l == nil || l.file == nil {
		return errors.New("replay log is closed")
	}
	line := append(append([]byte(nil), data...), '\n')
	// The lock lives on a sidecar, not the log inode, so a rename does not
	// leave another writer appending to the replaced file.
	unlock, err := lockSidecar(strings.TrimSuffix(filepath.Base(l.path), ".jsonl"))
	if err != nil {
		return err
	}
	defer unlock()
	if err := l.ensureCurrentLocked(); err != nil {
		return err
	}
	info, err := l.file.Stat()
	if err != nil {
		return err
	}
	l.bytes = info.Size()
	limit := replayLogByteCap
	if rotate && (l.rotated || l.bytes+int64(len(line))+256 > limit) {
		if l.rotated {
			if err := l.reopenPublishedLocked(); err != nil {
				return err
			}
			info, err = l.file.Stat()
			if err != nil {
				return err
			}
			l.bytes = info.Size()
			if l.bytes+int64(len(line)) <= limit {
				return l.writeLineLocked(line, syncWrite)
			}
		}
		keepID := ""
		if len(keep) > 0 {
			keepID = keep[0]
		}
		if err := l.rotateLocked(int64(len(line)), keepID); err != nil {
			return err
		}
		if l.rotated {
			if err := l.reopenPublishedLocked(); err != nil {
				return err
			}
		}
		info, err = l.file.Stat()
		if err != nil {
			return err
		}
		l.bytes = info.Size()
	}
	if l.bytes+int64(len(line)) > limit {
		// One event can be larger than the free space even after the oldest
		// connections are gone. That event is not stored. Later events that do
		// fit are still written, so the log is not sealed.
		return errReplayLogFull
	}
	return l.writeLineLocked(line, syncWrite)
}

func (l *replayLog) writeLineLocked(line []byte, syncWrite bool) error {
	// A torn tail is not a record. Truncate back to the last complete line
	// before extending, or the next event is spliced onto the garbage and
	// neither line can be parsed.
	if l.bytes > 0 {
		var last [1]byte
		if _, err := l.file.ReadAt(last[:], l.bytes-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			// Scan backward in 64 KiB chunks all the way to offset 0 so a torn
			// tail >= maxOutputFrameBytes never truncates valid earlier records.
			const scanChunk = 64 * 1024
			buf := make([]byte, scanChunk)
			pos := l.bytes - 1
			var cut int64
			for pos > 0 {
				start := pos - scanChunk
				if start < 0 {
					start = 0
				}
				n := int(pos - start)
				if _, err := l.file.ReadAt(buf[:n], start); err != nil {
					return err
				}
				if idx := bytes.LastIndexByte(buf[:n], '\n'); idx >= 0 {
					cut = start + int64(idx) + 1
					break
				}
				pos = start
			}
			if err := l.file.Truncate(cut); err != nil {
				return err
			}
			l.bytes = cut
		}
	}
	// Stat, not SeekEnd: a torn tail makes the logical offset shorter than the
	// file, and seeking there would splice the next event onto the garbage.
	if _, err := l.file.Seek(l.bytes, io.SeekStart); err != nil {
		return err
	}
	already, err := l.tailMatchesLocked(line)
	if err != nil {
		return err
	}
	if !already {
		if _, err := l.file.Write(line); err != nil {
			return err
		}
		l.bytes += int64(len(line))
		if l.health == "" {
			l.health = replayHealthOK
		}
	}
	if !syncWrite {
		return nil
	}
	if l.syncFile != nil {
		return l.syncFile(l.file)
	}
	return l.file.Sync()
}

func (l *replayLog) tailMatchesLocked(line []byte) (bool, error) {
	if int64(len(line)) > l.bytes {
		return false, nil
	}
	buf := make([]byte, len(line))
	if _, err := l.file.ReadAt(buf, l.bytes-int64(len(line))); err != nil {
		return false, err
	}
	return bytes.Equal(buf, line), nil
}

func (l *replayLog) reopenPublishedLocked() error {
	sessionID := strings.TrimSuffix(filepath.Base(l.path), ".jsonl")
	old := l.file
	next, err := openReplayFile(sessionID, os.O_RDWR)
	if err != nil {
		return err
	}
	l.file = next
	l.rotated = false
	l.bytes = 0
	if info, err := next.Stat(); err == nil {
		l.bytes = info.Size()
	}
	if old != nil && old != next {
		_ = old.Close()
	}
	return nil
}

// rotateLocked rewrites the file without the oldest connections until the
// incoming line fits, or until only the connection being written remains.
// The file lock is already held. The replacement is synced and then swapped
// into the directory name before the previous inode is discarded.
type replayHead struct {
	Sequence       uint64 `json:"sequence"`
	EvictedThrough uint64 `json:"evicted_through"`
	ConnectionID   string `json:"connection_id"`
	Type           string `json:"type"`
}

func (l *replayLog) rotateLocked(incoming int64, keepConnection string) error {
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(l.file, 64*1024)
	type connSpan struct {
		id    string
		order int
		bytes int64
	}
	type keptLine struct {
		conn     string
		seq      uint64
		through  uint64
		typ      string
		critical bool
		data     []byte
	}
	spans := map[string]*connSpan{}
	var all []keptLine
	var next int
	// Single-pass read: collect both per-connection byte spans and parsed lines.
	for {
		line, _, isTorn, tooLong, err := readReplayLine(reader)
		if isTorn {
			break
		}
		if tooLong {
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if len(line) == 0 {
			continue
		}
		head, ok := parseReplayHead(line)
		if !ok || head.ConnectionID == "" {
			continue
		}
		n := int64(len(line)) + 1
		span, exists := spans[head.ConnectionID]
		if !exists {
			next++
			span = &connSpan{id: head.ConnectionID, order: next}
			spans[head.ConnectionID] = span
		}
		span.bytes += n
		copied := append([]byte(nil), line...)
		all = append(all, keptLine{
			conn:     head.ConnectionID,
			seq:      head.Sequence,
			through:  head.EvictedThrough,
			typ:      head.Type,
			critical: criticalEventType(head.Type),
			data:     copied,
		})
	}
	droppedConns := map[string]bool{}
	var remaining int64
	ordered := make([]*connSpan, 0, len(spans))
	for _, span := range spans {
		remaining += span.bytes
		ordered = append(ordered, span)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].order < ordered[j].order })
	for _, span := range ordered {
		if remaining+incoming <= replayLogByteCap {
			break
		}
		if span.id == keepConnection {
			continue
		}
		droppedConns[span.id] = true
		remaining -= span.bytes
	}
	tmp, err := os.CreateTemp(filepath.Dir(l.path), ".replay-rotate-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return err
	}
	kept := all[:0]
	var keptBytes int64
	var existingMarkerBytes int64
	for _, line := range all {
		if droppedConns[line.conn] {
			continue
		}
		kept = append(kept, line)
		n := int64(len(line.data)) + 1
		keptBytes += n
		if line.conn == keepConnection && line.typ == "replay_rotated" {
			existingMarkerBytes += n
		}
	}
	if keepConnection != "" {
		var oldest uint64
		var carried uint64
		var saw bool
		rotationSlack := func(through uint64, replacing bool) int64 {
			if !replacing {
				return 0
			}
			net := replayRotatedLineBytes(keepConnection, through) - existingMarkerBytes
			if net < 0 {
				return 0
			}
			return net
		}
		droppedLine := make([]bool, len(kept))
		nextNonCrit := 0
		nextCrit := 0
		dropNext := func(recordCarried bool) bool {
			for nextNonCrit < len(kept) {
				i := nextNonCrit
				nextNonCrit++
				if droppedLine[i] {
					continue
				}
				line := kept[i]
				if line.conn != keepConnection || line.critical || line.typ == "replay_rotated" {
					continue
				}
				droppedLine[i] = true
				if line.seq > oldest {
					oldest = line.seq
				}
				if recordCarried && line.seq > 0 {
					saw = true
				}
				keptBytes -= int64(len(line.data)) + 1
				return true
			}
			for nextCrit < len(kept) {
				i := nextCrit
				nextCrit++
				if droppedLine[i] {
					continue
				}
				line := kept[i]
				if line.conn != keepConnection || line.typ == "replay_rotated" {
					continue
				}
				droppedLine[i] = true
				if recordCarried && line.through > carried {
					carried = line.through
				}
				if line.seq > oldest {
					oldest = line.seq
				}
				if recordCarried && line.seq > 0 {
					saw = true
				}
				keptBytes -= int64(len(line.data)) + 1
				return true
			}
			return false
		}
		for keptBytes+incoming+rotationSlack(oldest, saw) > replayLogByteCap {
			if !dropNext(true) {
				break
			}
		}
		for i, line := range kept {
			if !droppedLine[i] && line.conn == keepConnection && line.through > carried {
				carried = line.through
			}
		}
		if carried > oldest {
			oldest = carried
		}
		for saw && keptBytes+incoming+rotationSlack(oldest, true) > replayLogByteCap {
			if !dropNext(false) {
				break
			}
		}
		compacted := kept[:0]
		for i, line := range kept {
			if droppedLine[i] {
				continue
			}
			if saw && line.conn == keepConnection && line.typ == "replay_rotated" {
				keptBytes -= int64(len(line.data)) + 1
				continue
			}
			compacted = append(compacted, line)
		}
		kept = compacted
		if saw {
			marker, mErr := replayRotatedMarker(keepConnection, oldest)
			if mErr != nil {
				return mErr
			}
			kept = append([]keptLine{{conn: keepConnection, data: marker, typ: "replay_rotated", through: oldest}}, kept...)
			keptBytes += int64(len(marker)) + 1
		}
	}
	bw := bufio.NewWriterSize(tmp, 64*1024)
	var written int64
	for _, line := range kept {
		if _, err := bw.Write(line.data); err != nil {
			return err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return err
		}
		written += int64(len(line.data)) + 1
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	cleanup = false
	// The replacement is already synced. Swap the directory entry before
	// touching the live inode, so a crash or a failed copy cannot erase the
	// previous generation. The exclusive lock stays on this handle until the
	// caller reopens the published file.
	if err := publishReplayFile(tmpName, l.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := syncReplayDirectory(filepath.Dir(l.path)); err != nil {
		return err
	}
	l.rotated = true
	l.bytes = written
	return nil
}

func replayRotatedMarker(conn string, through uint64) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type": "replay_rotated", "connection_id": conn, "evicted_through": through,
	})
}

func replayRotatedLineBytes(conn string, through uint64) int64 {
	marker, err := replayRotatedMarker(conn, through)
	if err != nil {
		return 96
	}
	return int64(len(marker)) + 1
}

func syncReplayDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

var errReplayLogFull = errors.New("rpc replay log is full")

var errReplayLogUnknown = errors.New("unknown connection_id")

func (l *replayLog) close() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

type replayConnectionSummary struct {
	ConnectionID   string `json:"connection_id"`
	Current        bool   `json:"current"`
	OldestSequence uint64 `json:"oldest_sequence"`
	LatestSequence uint64 `json:"latest_sequence"`
	Truncated      bool   `json:"truncated"`
}

func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' || c >= 0x80 {
			b, _ := json.Marshal(s)
			return append(dst, b...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	dst = append(dst, '"')
	return dst
}

func appendReplayConnJSON(dst []byte, c replayConnectionSummary) []byte {
	dst = append(dst, `{"connection_id":`...)
	dst = appendJSONString(dst, c.ConnectionID)
	dst = append(dst, `,"current":`...)
	dst = strconv.AppendBool(dst, c.Current)
	dst = append(dst, `,"oldest_sequence":`...)
	dst = strconv.AppendUint(dst, c.OldestSequence, 10)
	dst = append(dst, `,"latest_sequence":`...)
	dst = strconv.AppendUint(dst, c.LatestSequence, 10)
	dst = append(dst, `,"truncated":`...)
	dst = strconv.AppendBool(dst, c.Truncated)
	dst = append(dst, '}')
	return dst
}

type replayConnState struct {
	events    []replayEvent
	stored    int
	evicted   uint64
	capAt     uint64
	latest    uint64
	oversized []uint64
	seen      bool
}

// openReplaySnapshot opens a validated log at offset zero and captures its
// extent under the sidecar lock. Reading and decoding do not block appends.
// A nil file with no error means the log does not exist.
func openReplaySnapshot(sessionID string) (*os.File, os.FileInfo, error) {
	// O_RDWR keeps the Windows sharing rules consistent with the writers.
	f, err := openReplayFile(sessionID, os.O_RDWR)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	unlock, err := lockSidecar(sessionID)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	info, err := f.Stat()
	unlock()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func readReplaySnapshot(sessionID string) ([]byte, bool, error) {
	f, info, err := openReplaySnapshot(sessionID)
	if err != nil || f == nil {
		return nil, false, err
	}
	defer f.Close()
	snapshot, err := io.ReadAll(io.LimitReader(f, info.Size()))
	if err != nil {
		return nil, false, err
	}
	return snapshot, true, nil
}

// parseReplayHead fast-parses standard single-line JSON objects emitted by our
// RPC encoder without allocating via encoding/json, falling back to json.Unmarshal
// for escaped strings or non-standard JSON syntax.
func parseReplayHead(line []byte) (replayHead, bool) {
	if head, ok := parseReplayHeadFast(line); ok {
		return head, true
	}
	var head replayHead
	if err := json.Unmarshal(line, &head); err != nil {
		return replayHead{}, false
	}
	return head, true
}

func parseReplayHeadFast(line []byte) (replayHead, bool) {
	n := len(line)
	i := 0
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n || line[i] != '{' {
		return replayHead{}, false
	}
	i++
	var head replayHead
	var seenKey bool
	for {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return replayHead{}, false
		}
		if line[i] == '}' {
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			return head, i == n
		}
		if seenKey {
			if line[i] != ',' {
				return replayHead{}, false
			}
			i++
			for i < n && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
		}
		seenKey = true
		if i >= n || line[i] != '"' {
			return replayHead{}, false
		}
		i++
		ks := i
		for i < n && line[i] != '"' {
			if line[i] == '\\' || line[i] < 0x20 {
				return replayHead{}, false
			}
			i++
		}
		if i >= n {
			return replayHead{}, false
		}
		key := line[ks:i]
		i++
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n || line[i] != ':' {
			return replayHead{}, false
		}
		i++
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return replayHead{}, false
		}
		switch string(key) {
		case "sequence":
			v, next, ok := parseFastUint64(line, i)
			if !ok {
				return replayHead{}, false
			}
			head.Sequence = v
			i = next
		case "evicted_through":
			v, next, ok := parseFastUint64(line, i)
			if !ok {
				return replayHead{}, false
			}
			head.EvictedThrough = v
			i = next
		case "connection_id":
			s, next, ok := parseFastPlainString(line, i)
			if !ok {
				return replayHead{}, false
			}
			head.ConnectionID = string(s)
			i = next
		case "type":
			s, next, ok := parseFastPlainString(line, i)
			if !ok {
				return replayHead{}, false
			}
			head.Type = string(s)
			i = next
		default:
			next, ok := skipFastJSONValue(line, i)
			if !ok {
				return replayHead{}, false
			}
			i = next
		}
	}
}

func parseFastUint64(b []byte, i int) (uint64, int, bool) {
	if i >= len(b) || b[i] < '0' || b[i] > '9' {
		return 0, i, false
	}
	if b[i] == '0' && i+1 < len(b) && b[i+1] >= '0' && b[i+1] <= '9' {
		return 0, i, false
	}
	var v uint64
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		d := uint64(b[i] - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, i, false
		}
		v = v*10 + d
		i++
	}
	if i < len(b) && (b[i] == '.' || b[i] == 'e' || b[i] == 'E') {
		return 0, i, false
	}
	return v, i, true
}

func parseFastPlainString(b []byte, i int) ([]byte, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	i++
	s := i
	for i < len(b) && b[i] != '"' {
		if b[i] == '\\' || b[i] < 0x20 {
			return nil, i, false
		}
		i++
	}
	if i >= len(b) {
		return nil, i, false
	}
	return b[s:i], i + 1, true
}

func skipFastJSONValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		i++
		for i < len(b) {
			c := b[i]
			if c == '"' {
				return i + 1, true
			}
			if c == '\\' {
				i += 2
				continue
			}
			if c < 0x20 {
				return i, false
			}
			i++
		}
		return i, false
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '{', '[':
				depth++
				i++
			case '}', ']':
				depth--
				i++
				if depth == 0 {
					return i, true
				}
			case '"':
				next, ok := skipFastJSONValue(b, i)
				if !ok {
					return i, false
				}
				i = next
			default:
				i++
			}
		}
		return i, false
	case 't':
		if i+4 <= len(b) && string(b[i:i+4]) == "true" {
			return i + 4, true
		}
		return i, false
	case 'f':
		if i+5 <= len(b) && string(b[i:i+5]) == "false" {
			return i + 5, true
		}
		return i, false
	case 'n':
		if i+4 <= len(b) && string(b[i:i+4]) == "null" {
			return i + 4, true
		}
		return i, false
	default:
		if b[i] != '-' && (b[i] < '0' || b[i] > '9') {
			return i, false
		}
		if b[i] == '-' {
			i++
			if i >= len(b) || b[i] < '0' || b[i] > '9' {
				return i, false
			}
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i < len(b) && b[i] == '.' {
			i++
			if i >= len(b) || b[i] < '0' || b[i] > '9' {
				return i, false
			}
			for i < len(b) && b[i] >= '0' && b[i] <= '9' {
				i++
			}
		}
		if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
			i++
			if i < len(b) && (b[i] == '+' || b[i] == '-') {
				i++
			}
			if i >= len(b) || b[i] < '0' || b[i] > '9' {
				return i, false
			}
			for i < len(b) && b[i] >= '0' && b[i] <= '9' {
				i++
			}
		}
		return i, true
	}
}

func scanReplaySnapshot(snapshot []byte, visit func(line []byte, head replayHead)) error {
	for pos := 0; pos < len(snapshot); {
		nl := bytes.IndexByte(snapshot[pos:], '\n')
		if nl < 0 {
			// Torn final line without LF: stop like readReplayLine.
			break
		}
		line := snapshot[pos : pos+nl]
		pos += nl + 1
		if nl+1 > maxOutputFrameBytes {
			continue
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			continue
		}
		head, ok := parseReplayHead(line)
		if !ok {
			continue
		}
		visit(line, head)
	}
	return nil
}

func applyReplayLine(st *replayConnState, line []byte, head replayHead, copyData bool) {
	payload := line
	if copyData {
		payload = append([]byte(nil), line...)
	}
	switch head.Type {
	case "replay_rotated":
		st.seen = true
		through := head.EvictedThrough
		if through == 0 {
			through = head.Sequence
		}
		raiseEvicted(&st.evicted, through)
	case "replay_boundary":
		st.seen = true
		if head.Sequence > st.latest {
			st.latest = head.Sequence
		}
		st.events = append(st.events, replayEvent{sequence: head.Sequence, data: payload, critical: true})
	case "replay_capped":
		st.seen = true
		if head.Sequence > st.capAt {
			st.capAt = head.Sequence
		}
	default:
		if head.Sequence == 0 {
			return
		}
		st.seen = true
		if head.Sequence > st.latest {
			st.latest = head.Sequence
		}
		if head.Type == "replay_omitted" || len(line) > maxReplayEventSize {
			st.oversized = append(st.oversized, head.Sequence)
			raiseEvicted(&st.evicted, head.Sequence)
			return
		}
		var dropped uint64
		st.events, st.stored, dropped = admitReplayEvent(st.events, st.stored, replayEvent{
			sequence: head.Sequence,
			data:     payload,
			critical: criticalEventType(head.Type),
		})
		raiseEvicted(&st.evicted, dropped)
	}
}

// loadReplayLog reads a connection's durable events. A truncated final line is
// ignored so a crash mid-write does not drop the prefix. Events larger than
// maxReplayEventSize are reported as gaps and do not erase earlier records.
// An unreadable line is not attributed to the requested connection. When the
// connection never appears, known is false and the caller returns an error
// instead of a false truncation.
func loadReplayLog(sessionID, connectionID string) (events []replayEvent, evicted, capAt uint64, oversized []uint64, known bool, err error) {
	snapshot, exists, err := readReplaySnapshot(sessionID)
	if err != nil || !exists {
		return nil, 0, 0, nil, false, err
	}
	var st replayConnState
	if err := scanReplaySnapshot(snapshot, func(line []byte, head replayHead) {
		if head.ConnectionID != connectionID {
			return
		}
		applyReplayLine(&st, line, head, true)
	}); err != nil {
		return st.events, st.evicted, st.capAt, st.oversized, st.seen, err
	}
	if !st.seen {
		// The file may contain other connections. This id is still unknown.
		return nil, 0, 0, nil, false, nil
	}
	return st.events, st.evicted, st.capAt, st.oversized, true, nil
}

// summarizeReplayConnections reports connections in order of first appearance.
func summarizeReplayConnections(snapshot []byte) ([]replayConnectionSummary, string, error) {
	var order []string
	states := map[string]*replayConnState{}
	if err := scanReplaySnapshot(snapshot, func(line []byte, head replayHead) {
		if head.ConnectionID == "" {
			return
		}
		st := states[head.ConnectionID]
		if st == nil {
			st = &replayConnState{}
			states[head.ConnectionID] = st
			order = append(order, head.ConnectionID)
		}
		applyReplayLine(st, line, head, false)
	}); err != nil {
		return nil, replayHealthFailed, err
	}
	health := replayHealthOK
	conns := make([]replayConnectionSummary, 0, len(order))
	for _, id := range order {
		st := states[id]
		if !st.seen {
			continue
		}
		var oldest uint64
		if len(st.events) > 0 {
			oldest = st.events[0].sequence
		}
		latest := max(st.latest, st.evicted, st.capAt)
		if st.capAt > 0 {
			health = replayHealthCapped
		}
		conns = append(conns, replayConnectionSummary{
			ConnectionID:   id,
			OldestSequence: oldest,
			LatestSequence: latest,
			Truncated:      st.evicted > 0 || st.capAt > 0,
		})
	}
	return conns, health, nil
}

func raiseEvicted(evicted *uint64, seq uint64) {
	if seq > *evicted {
		*evicted = seq
	}
}

// readReplayLine returns one LF-terminated record. A final line without LF is
// torn and ignored. A line longer than the frame limit is discarded. n is the
// number of bytes consumed, including the delimiter.
func readReplayLine(r *bufio.Reader) (line []byte, n int, torn, tooLong bool, err error) {
	var buf []byte
	var consumed int
	for {
		part, readErr := r.ReadSlice('\n')
		consumed += len(part)
		if len(buf)+len(part) > maxOutputFrameBytes {
			tooLong = true
		}
		if !tooLong {
			buf = append(buf, part...)
		}
		if readErr == nil {
			if tooLong {
				return nil, consumed, false, true, nil
			}
			return bytes.TrimRight(buf, "\r\n"), consumed, false, false, nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if tooLong {
				return nil, consumed, false, true, nil
			}
			if len(part) == 0 && len(buf) == 0 {
				return nil, 0, false, false, io.EOF
			}
			return nil, consumed, true, false, nil
		}
		return nil, consumed, false, false, readErr
	}
}

// pruneReplayLogs removes replay files that are older than replayLogRetention
// and do not belong to a session that still has a transcript. It also drops
// the oldest files when the directory exceeds twice the per-session bound.
func pruneReplayLogs(now time.Time) (deleted int, reclaimed int64, err error) {
	dir, err := replayDirectory()
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	f, err := os.Open(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return 0, 0, err
	}
	type replayFile struct {
		name    string
		size    int64
		mod     time.Time
		session string
	}
	var files []replayFile
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return deleted, reclaimed, err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		id := entry.Name()[:len(entry.Name())-len(".jsonl")]
		if session.ValidateSessionID(id) != nil {
			continue
		}
		files = append(files, replayFile{name: entry.Name(), size: info.Size(), mod: info.ModTime(), session: id})
		total += info.Size()
	}
	live := map[string]bool{}
	sessions, listErr := session.SessionIDs()
	if listErr != nil {
		return deleted, reclaimed, listErr
	}
	for _, id := range sessions {
		live[id] = true
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	bound := replayLogByteCap * 2
	for _, file := range files {
		age := !file.mod.After(now.Add(-replayLogRetention))
		orphan := !live[file.session]
		over := total > bound
		if !((age && orphan) || (over && orphan)) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, file.name)); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return deleted, reclaimed, err
		}
		deleted++
		reclaimed += file.size
		total -= file.size
	}
	return deleted, reclaimed, nil
}
