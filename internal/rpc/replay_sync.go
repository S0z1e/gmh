package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const replaySyncInterval = time.Second

type replaySyncBatch struct {
	timer   *time.Timer
	lines   [][]byte // owned, LF-terminated appends since the last successful sync
	rewrite bool     // a writeback error can leave dirty pages marked clean
}

func (l *replayLog) syncAfterWriteLocked(line []byte, already, syncWrite bool) error {
	var err error
	if l.batch == nil {
		l.batch = &replaySyncBatch{}
	}
	batch := l.batch
	if !already || len(batch.lines) == 0 || !bytes.Equal(batch.lines[len(batch.lines)-1], line) {
		batch.lines = append(batch.lines, line)
	}
	if syncWrite {
		if err = l.flushLocked(); err == nil {
			return nil
		}
	}
	// Only the first unsynced append arms the timer. Further deltas share
	// its deadline, even if they arrive continuously.
	if batch.timer == nil {
		batch.timer = time.AfterFunc(replaySyncInterval, func() {
			if l.flushPending(batch) != nil {
				l.syncMu.Lock()
				if l.batch == batch {
					batch.timer.Reset(replaySyncInterval)
				}
				l.syncMu.Unlock()
			}
		})
	}
	if err != nil {
		// The complete record belongs to this batch. The server must leave
		// the timer and its evidence together when the sync fails.
		return fmt.Errorf("%w: %w", errReplaySync, err)
	}
	return nil
}

// flushLocked holds syncMu. Repair also requires the cross-process sidecar.
func (l *replayLog) flushLocked() error {
	if l.batch == nil {
		return nil
	}
	var err error
	if l.batch.rewrite {
		err = l.repairWritebackLocked()
	} else {
		err = l.syncFile(l.file)
		if err != nil && !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EAGAIN) {
			l.batch.rewrite = true
		}
	}
	if err != nil {
		if !l.syncFailed.Swap(true) {
			fmt.Fprintf(os.Stderr, "harness rpc replay log sync failed: %v\n", err)
		}
		return err
	}
	l.finishSyncLocked()
	return nil
}

func (l *replayLog) finishSyncLocked() {
	if l.batch != nil && l.batch.timer != nil {
		l.batch.timer.Stop()
	}
	l.batch = nil
	l.syncFailed.Store(false)
}

// A new fsync on the old inode may succeed after the filesystem has discarded
// failed writeback. Publish a freshly written and synced generation instead.
// Use the published file under the sidecar so another writer's appends and
// rotation are preserved. A missing batch member gets an explicit gap.
func (l *replayLog) repairWritebackLocked() error {
	id := strings.TrimSuffix(filepath.Base(l.path), ".jsonl")
	f, err := openReplayFile(id, os.O_RDWR)
	if err != nil {
		return err
	}
	defer f.Close()
	old, err := l.file.Stat()
	if err != nil {
		return err
	}
	published, err := f.Stat()
	if err != nil {
		return err
	}
	replaced := !os.SameFile(old, published)

	pending := make(map[replayOmission][]byte, len(l.batch.lines))
	var order []replayOmission
	for _, line := range l.batch.lines {
		var head replayHead
		if json.Unmarshal(line, &head) != nil || head.ConnectionID == "" || head.Sequence == 0 {
			return errors.New("cannot identify replay record after writeback failure")
		}
		key := replayOmission{seq: head.Sequence, conn: head.ConnectionID}
		if _, exists := pending[key]; !exists {
			order = append(order, key)
		}
		pending[key] = line
	}
	var repaired bytes.Buffer
	var keepConnection string
	seen := make(map[string]bool)
	evicted := make(map[string]uint64)
	err = scanReplayReader(f, func(line []byte, head replayHead) {
		if head.ConnectionID == "" {
			return
		}
		if !seen[head.ConnectionID] {
			seen[head.ConnectionID] = true
			keepConnection = head.ConnectionID
		}
		if head.Type == "replay_rotated" {
			through := head.EvictedThrough
			if through == 0 {
				through = head.Sequence
			}
			evicted[head.ConnectionID] = max(evicted[head.ConnectionID], through)
		}
		key := replayOmission{seq: head.Sequence, conn: head.ConnectionID}
		// A legacy rotation marker uses sequence for its eviction bound.
		// It must survive even when that number matches a failed append.
		if original, tracked := pending[key]; tracked && head.Type != "replay_rotated" {
			delete(pending, key)
			if head.Type != "replay_omitted" && head.Type != "replay_capped" {
				repaired.Write(original)
				return
			}
		}
		repaired.Write(line)
		repaired.WriteByte('\n')
	})
	if err != nil {
		return err
	}
	needsRepair := !replaced
	for _, key := range order {
		if pending[key] != nil && replaced && (!seen[key.conn] || key.seq <= evicted[key.conn]) {
			// A separately published rotation can evict a whole connection
			// or explicitly cover the sequence with its retention marker.
			continue
		}
		needsRepair = true
		if pending[key] == nil {
			continue
		}
		marker, err := replayOmittedMarker(key)
		if err != nil {
			return err
		}
		repaired.Write(marker)
		repaired.WriteByte('\n')
	}
	if !needsRepair {
		return nil
	}
	if keepConnection == "" && len(order) > 0 {
		keepConnection = order[len(order)-1].conn
	}
	// The current writer will reopen the published inode on its next append.
	// Its seek position and byte count are owned by the append path.
	return l.rotateLocked(bytes.NewReader(repaired.Bytes()), 0, keepConnection)
}

var errReplaySync = errors.New("rpc replay record appended but sync failed")

// A nil expected batch flushes the current tail for close or rename. A
// stopped timer can already be waiting here and must never flush a new batch.
func (l *replayLog) flushPending(expected *replaySyncBatch) error {
	l.syncMu.Lock()
	batch := l.batch
	if batch == nil || (expected != nil && expected != batch) {
		l.syncMu.Unlock()
		return nil
	}
	if !batch.rewrite {
		err := l.flushLocked()
		l.syncMu.Unlock()
		return err
	}
	l.syncMu.Unlock()

	// Appends take the sidecar before syncMu. Recheck the batch after
	// acquiring them in that order, since another writer may have recovered.
	unlock, err := lockSidecar(strings.TrimSuffix(filepath.Base(l.path), ".jsonl"))
	if err != nil {
		return err
	}
	defer unlock()
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	if l.batch != batch {
		return nil
	}
	return l.flushLocked()
}

func (l *replayLog) close() error {
	_, err := l.closeWithPending()
	return err
}

func (l *replayLog) closeWithPending() ([][]byte, error) {
	if l == nil || l.file == nil {
		return nil, nil
	}
	syncErr := l.flushPending(nil)
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	var pending [][]byte
	if l.batch != nil {
		pending = l.batch.lines
		l.finishSyncLocked()
	}
	err := l.file.Close()
	l.file = nil
	return pending, errors.Join(syncErr, err)
}
