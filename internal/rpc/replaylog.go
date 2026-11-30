package rpc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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
	health     string // ok, capped, or failed
	failWrites int    // tests: the next N appends fail before touching the file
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

const maxReplayLogBytes int64 = 64 << 20

// Tests lower this. Production stays at 64 MiB.
var replayLogByteCap = maxReplayLogBytes

// replayLogRetention is how long an unreferenced replay file survives
// prune_artifacts. Tests shorten it.
var replayLogRetention = 7 * 24 * time.Hour

func openReplayFile(sessionID string, flags int) (*os.File, func(), error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return nil, nil, err
	}
	parent, err := os.OpenRoot(session.Dir())
	if err != nil {
		return nil, nil, err
	}
	defer parent.Close()
	observed, err := parent.Lstat("rpc-replay")
	if err != nil {
		return nil, nil, err
	}
	if observed.Mode()&os.ModeSymlink != 0 || !observed.IsDir() {
		return nil, nil, fmt.Errorf("rpc replay directory must not be an alias")
	}
	dir, err := parent.OpenRoot("rpc-replay")
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(observed, opened) {
		return nil, nil, fmt.Errorf("rpc replay directory changed while opening")
	}
	name := sessionID + ".jsonl"
	f, err := dir.OpenFile(name, flags, 0600)
	if err != nil {
		return nil, nil, err
	}
	named, nameErr := dir.Lstat(name)
	actual, statErr := f.Stat()
	if statErr != nil || nameErr != nil || named.Mode()&os.ModeSymlink != 0 || !named.Mode().IsRegular() || !os.SameFile(actual, named) {
		f.Close()
		return nil, nil, fmt.Errorf("rpc replay log must be a regular, unaliased file")
	}
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return nil, nil, err
	}
	if err := checkReplayLinks(f); err != nil {
		f.Close()
		return nil, nil, err
	}
	unlock, err := lockReplay(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, unlock, nil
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
	path, err := replayLogPath(sessionID)
	if err != nil {
		return nil, err
	}
	if _, err := ensureReplayDirectory(); err != nil {
		return nil, err
	}
	f, unlock, err := openReplayFile(sessionID, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		unlock()
		f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		unlock()
		f.Close()
		return nil, err
	}
	size := info.Size()
	// A crash mid-write leaves a torn tail. Leave it torn: the reader ignores a
	// final line without LF. Terminating it here would turn garbage into a
	// complete line that cannot be attributed to a connection.
	unlock()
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

func (l *replayLog) appendLine(data []byte, syncWrite, rotate bool, keep ...string) error {
	if l != nil && l.failWrites > 0 {
		l.failWrites--
		return errors.New("replay log write failed")
	}
	if l == nil || l.file == nil {
		return errors.New("replay log is closed")
	}
	line := append(append([]byte(nil), data...), '\n')
	unlock, err := lockReplay(l.file)
	if err != nil {
		return err
	}
	defer unlock()
	info, err := l.file.Stat()
	if err != nil {
		return err
	}
	l.bytes = info.Size()
	limit := replayLogByteCap
	if rotate && l.bytes+int64(len(line)) > limit {
		keepID := ""
		if len(keep) > 0 {
			keepID = keep[0]
		}
		if err := l.rotateLocked(int64(len(line)), keepID); err != nil {
			return err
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
	// A torn tail is not a record. Truncate back to the last complete line
	// before extending, or the next event is spliced onto the garbage and
	// neither line can be parsed.
	if l.bytes > 0 {
		var last [1]byte
		if _, err := l.file.ReadAt(last[:], l.bytes-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			var back int64 = 1
			chunk := make([]byte, 1)
			for back < l.bytes && back < int64(maxOutputFrameBytes) {
				if _, err := l.file.ReadAt(chunk, l.bytes-1-back); err != nil {
					return err
				}
				if chunk[0] == '\n' {
					break
				}
				back++
			}
			cut := l.bytes - back
			if chunk[0] != '\n' {
				cut = 0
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
	if _, err := l.file.Write(line); err != nil {
		return err
	}
	l.bytes += int64(len(line))
	if l.health == "" {
		l.health = replayHealthOK
	}
	if !syncWrite {
		return nil
	}
	return l.file.Sync()
}

// rotateLocked rewrites the file without the oldest connections until the
// incoming line fits, or until only the connection being written remains.
// The file lock is already held. Copying the kept lines back over the same
// inode preserves the lock. A failure before Truncate leaves the previous
// bytes; a failure after Truncate is reported and the caller closes the log.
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
	spans := map[string]*connSpan{}
	var next int
	var prefix int64
	var torn bool
	for {
		line, isTorn, tooLong, err := readReplayLine(reader)
		if isTorn {
			torn = true
			break
		}
		if tooLong {
			// An unreadable span cannot be attributed. Count it with the prefix
			// that rotation may drop, never as its own connection.
			prefix += int64(maxOutputFrameBytes) + 1
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		n := int64(len(line)) + 1
		if len(line) == 0 {
			prefix += n
			continue
		}
		var head struct {
			ConnectionID string `json:"connection_id"`
		}
		if json.Unmarshal(line, &head) != nil || head.ConnectionID == "" {
			prefix += n
			continue
		}
		span, ok := spans[head.ConnectionID]
		if !ok {
			next++
			span = &connSpan{id: head.ConnectionID, order: next}
			spans[head.ConnectionID] = span
		}
		span.bytes += n
	}
	if torn {
		// The torn tail is not a stored event. Dropping it is safe and keeps
		// the next append from sitting after garbage.
	}
	dropped := map[string]bool{}
	remaining := l.bytes
	// Unattributable prefix bytes go first, then oldest connections, never the
	// connection this append belongs to.
	if remaining+incoming > replayLogByteCap && prefix > 0 {
		remaining -= prefix
		prefix = 0
	}
	ordered := make([]*connSpan, 0, len(spans))
	for _, span := range spans {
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
		dropped[span.id] = true
		remaining -= span.bytes
	}
	if len(dropped) == 0 && prefix == 0 && !torn {
		if _, err := l.file.Seek(0, io.SeekEnd); err != nil {
			return err
		}
		return nil
	}
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return err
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
	reader = bufio.NewReaderSize(l.file, 64*1024)
	var written int64
	var wroteBoundary bool
	for {
		line, isTorn, tooLong, err := readReplayLine(reader)
		if isTorn || tooLong {
			break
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
		var head struct {
			ConnectionID string `json:"connection_id"`
		}
		if json.Unmarshal(line, &head) != nil || head.ConnectionID == "" || dropped[head.ConnectionID] {
			continue
		}
		if !wroteBoundary {
			marker, mErr := json.Marshal(map[string]any{
				"type": "replay_rotated", "dropped_connections": len(dropped),
			})
			if mErr != nil {
				return mErr
			}
			if _, err := tmp.Write(append(marker, '\n')); err != nil {
				return err
			}
			written += int64(len(marker)) + 1
			wroteBoundary = true
		}
		if _, err := tmp.Write(append(line, '\n')); err != nil {
			return err
		}
		written += int64(len(line)) + 1
	}
	if !wroteBoundary {
		// Everything attributable was dropped, or the file was only a torn tail.
		// Still record that rotation happened so a reader can tell the prefix is gone.
		marker, mErr := json.Marshal(map[string]any{
			"type": "replay_rotated", "dropped_connections": len(dropped),
		})
		if mErr != nil {
			return mErr
		}
		if _, err := tmp.Write(append(marker, '\n')); err != nil {
			return err
		}
		written += int64(len(marker)) + 1
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	cleanup = false
	// Publish by copying back over the locked inode. Renaming would drop the
	// open handle and the exclusive lock other processes share.
	src, err := os.Open(tmpName)
	if err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	defer src.Close()
	defer os.Remove(tmpName)
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := l.file.Truncate(0); err != nil {
		return err
	}
	if _, err := io.Copy(l.file, src); err != nil {
		return err
	}
	if err := l.file.Sync(); err != nil {
		return err
	}
	if _, err := l.file.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	info, err := l.file.Stat()
	if err != nil {
		return err
	}
	l.bytes = info.Size()
	if l.bytes != written {
		// Stat is authoritative after the copy.
		l.bytes = info.Size()
	}
	return nil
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

// loadReplayLog reads a connection's durable events. A truncated final line is
// ignored so a crash mid-write does not drop the prefix. Events larger than
// maxReplayEventSize are reported as gaps and do not erase earlier records.
// An unreadable line is not attributed to the requested connection. When the
// connection never appears, known is false and the caller returns an error
// instead of a false truncation.
func loadReplayLog(sessionID, connectionID string) (events []replayEvent, evicted, capAt uint64, oversized []uint64, known bool, err error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return nil, 0, 0, nil, false, err
	}
	if _, err := replayDirectory(); err != nil {
		if os.IsNotExist(err) {
			return nil, 0, 0, nil, false, nil
		}
		return nil, 0, 0, nil, false, err
	}
	// O_RDWR: Windows LockFileEx rejects a read-only handle.
	f, unlock, err := openReplayFile(sessionID, os.O_RDWR)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, 0, nil, false, nil
		}
		return nil, 0, 0, nil, false, err
	}
	defer f.Close()
	defer unlock()
	reader := bufio.NewReaderSize(f, 64*1024)
	var stored int
	var last uint64
	var sawConnection bool
	var sawBeforeRotation bool
	var rotatedBefore bool
	for {
		line, torn, tooLong, err := readReplayLine(reader)
		if torn {
			break
		}
		if tooLong {
			// Cannot attribute this span. Leave other connections' cursors alone.
			continue
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return events, evicted, capAt, oversized, sawConnection, err
		}
		if len(line) == 0 {
			continue
		}
		var head struct {
			Sequence     uint64 `json:"sequence"`
			ConnectionID string `json:"connection_id"`
			Type         string `json:"type"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			continue
		}
		if head.Type == "replay_rotated" {
			if sawConnection {
				// This connection already had events before the rotation, so the
				// rewrite kept it in full. A connection that only appears after the
				// marker lost an earlier prefix.
				sawBeforeRotation = true
			} else {
				rotatedBefore = true
			}
			continue
		}
		if head.Type == "replay_boundary" {
			if head.ConnectionID == connectionID {
				sawConnection = true
				if head.Sequence > last {
					last = head.Sequence
				}
			}
			continue
		}
		if head.Type == "replay_capped" {
			if head.ConnectionID == connectionID {
				sawConnection = true
				if !rotatedBefore {
					sawBeforeRotation = true
				}
				if head.Sequence > capAt {
					capAt = head.Sequence
				}
			}
			continue
		}
		if head.ConnectionID != connectionID || head.Sequence == 0 {
			continue
		}
		sawConnection = true
		if !rotatedBefore {
			sawBeforeRotation = true
		}
		if head.Sequence > last {
			last = head.Sequence
		}
		if head.Type == "replay_omitted" || len(line) > maxReplayEventSize {
			oversized = append(oversized, head.Sequence)
			raiseEvicted(&evicted, head.Sequence)
			continue
		}
		copied := append([]byte(nil), line...)
		var dropped uint64
		events, stored, dropped = admitReplayEvent(events, stored, replayEvent{sequence: head.Sequence, data: copied, critical: criticalReplayType(copied)})
		raiseEvicted(&evicted, dropped)
	}
	if rotatedBefore && sawConnection && !sawBeforeRotation {
		// This connection only appears after a rotation marker, so an earlier
		// prefix of it was removed. Its oldest retained sequence is the gap.
		if len(events) > 0 && (evicted == 0 || events[0].sequence <= evicted) {
			evicted = events[0].sequence
		} else if evicted == 0 && last > 0 {
			evicted = last
		}
	}
	if !sawConnection {
		// The file may contain other connections. This id is still unknown.
		return nil, 0, 0, nil, false, nil
	}
	return events, evicted, capAt, oversized, true, nil
}

func raiseEvicted(evicted *uint64, seq uint64) {
	if seq > *evicted {
		*evicted = seq
	}
}

// readReplayLine returns one LF-terminated record. A final line without LF is
// torn and ignored. A line longer than the frame limit is discarded.
func readReplayLine(r *bufio.Reader) (line []byte, torn, tooLong bool, err error) {
	var buf []byte
	for {
		part, readErr := r.ReadSlice('\n')
		if len(buf)+len(part) > maxOutputFrameBytes {
			tooLong = true
		}
		if !tooLong {
			buf = append(buf, part...)
		}
		if readErr == nil {
			if tooLong {
				return nil, false, true, nil
			}
			return bytes.TrimRight(buf, "\r\n"), false, false, nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if tooLong {
				return nil, false, true, nil
			}
			if len(part) == 0 && len(buf) == 0 {
				return nil, false, false, io.EOF
			}
			return nil, true, false, nil
		}
		return nil, false, false, readErr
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
	if sessions, listErr := session.List(); listErr == nil {
		for _, info := range sessions {
			live[info.ID] = true
		}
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
