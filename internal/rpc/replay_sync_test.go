package rpc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func advanceReplayClock(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// The crash model keeps exactly the prefix of the inode covered by the last
// successful sync. Failed syncs leave that boundary in place.
type replaySyncDevice struct {
	mu    sync.Mutex
	last  os.FileInfo
	syncs int
	err   error
}

func (d *replaySyncDevice) syncFile(f *os.File) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	info, err := f.Stat()
	if err == nil {
		d.last = info
		d.syncs++
	}
	return err
}

func (d *replaySyncDevice) snapshot() (os.FileInfo, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last, d.syncs
}

func (d *replaySyncDevice) setError(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

func TestReplayStreamSyncAcrossRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, out := usageRegressionServer(t, false)
		log, err := openReplayLog(s.app.Store.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer log.close()
		s.replayLog, s.replayLogID, s.connectionID = log, s.app.Store.ID, "stream"
		origCap := replayLogByteCap
		replayLogByteCap = 32 << 10
		defer func() { replayLogByteCap = origCap }()

		var device replaySyncDevice
		log.syncFile = device.syncFile
		// The next rotation evicts the large connection. Keep a small prior
		// connection so a file-backed query can inspect the active log's health.
		for _, seed := range []Event{
			{Type: "text_delta", ConnectionID: "old", Sequence: 1, Text: strings.Repeat("o", 24<<10)},
			{Type: "text_delta", ConnectionID: "prior", Sequence: 1, Text: "keep"},
		} {
			line, err := json.Marshal(seed)
			if err != nil {
				t.Fatal(err)
			}
			if err := log.append(line, true); err != nil {
				t.Fatal(err)
			}
		}
		old, _ := device.snapshot()
		s.writeEvent(Event{Type: "thinking_delta", Text: "retained in the replacement"})
		advanceReplayClock(replaySyncInterval / 2)
		s.writeEvent(Event{Type: "text_delta", Text: strings.Repeat("x", 12<<10)})
		current, err := os.Stat(log.path)
		if err != nil {
			t.Fatal(err)
		}
		synced, syncs := device.snapshot()
		if os.SameFile(old, current) || !os.SameFile(synced, current) || synced.Size() >= current.Size() || syncs != 3 {
			t.Fatalf("rotation: durable=%v current=%v syncs=%d", synced, current, syncs)
		}

		// Continuous ordinary appends must not postpone the first delta's
		// deadline. Check each batch on the published inode.
		for batch := 1; batch <= 4; batch++ {
			for range 32 {
				s.writeEvent(Event{Type: "text_delta", Text: " more"})
				advanceReplayClock(replaySyncInterval / 32)
			}
			synced, syncs := device.snapshot()
			if syncs != 3+batch || !os.SameFile(synced, current) || synced.Size() != log.bytes {
				t.Fatalf("batch %d: syncs=%d durable=%v appended=%d", batch, syncs, synced, log.bytes)
			}
		}
		s.writeEvent(Event{Type: "thinking_delta", Text: "pending"})
		device.setError(syscall.EAGAIN)
		advanceReplayClock(replaySyncInterval)
		checkHealth := func(want string) {
			t.Helper()
			for _, req := range []Request{{Type: "get_state"}, {Type: "list_connections"}, {Type: "replay", ConnectionID: "prior"}} {
				out.Reset()
				s.handleQuery(req)
				var resp struct {
					Type string     `json:"type"`
					Data replayPage `json:"data"`
				}
				if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Type != "response" || resp.Data.ReplayLog != want {
					t.Fatalf("%s: type=%s health=%q want %q decode=%v", req.Type, resp.Type, resp.Data.ReplayLog, want, err)
				}
				if req.Type == "replay" && (!resp.Data.StreamTailMayBeMissing || len(resp.Data.Events) != 1) {
					t.Fatalf("file-backed replay: %+v", resp.Data)
				}
			}
		}
		checkHealth(replayHealthFailed)
		s.writeEvent(Event{Type: "text_delta", Text: "while offline"})
		checkHealth(replayHealthFailed)
		device.setError(nil)
		advanceReplayClock(replaySyncInterval)
		checkHealth(replayHealthOK)
		synced, _ = device.snapshot()
		if !os.SameFile(synced, current) || synced.Size() != log.bytes {
			t.Fatalf("idle retry synced %d of %d bytes", synced.Size(), log.bytes)
		}

		// Record the power-loss boundary before an orderly close flushes the
		// younger tail. Simulate losing that tail and read the rotated file.
		crashBytes, wantEvents := synced.Size(), len(s.eventHistory)
		lastSequence := s.eventHistory[wantEvents-1].sequence
		s.writeEvent(Event{Type: "text_delta", Text: "too new"})
		if err := log.close(); err != nil {
			t.Fatal(err)
		}
		if final, _ := device.snapshot(); final.Size() != log.bytes {
			t.Fatalf("close: durable=%d appended=%d", final.Size(), log.bytes)
		}
		if err := os.Truncate(log.path, crashBytes); err != nil {
			t.Fatal(err)
		}
		events, evicted, capped, skipped, known, err := loadReplayLog(s.replayLogID, s.connectionID)
		if err != nil || !known || evicted != 0 || capped != 0 || len(skipped) != 0 || len(events) != wantEvents ||
			events[0].sequence != 1 || events[len(events)-1].sequence != lastSequence {
			t.Fatalf("recovered stream: events=%d evicted=%d capped=%d skipped=%v known=%t error=%v", len(events), evicted, capped, skipped, known, err)
		}
	})
}

func TestActiveRenameKeepsReplaySyncRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, out := usageRegressionServer(t, false)
		id := s.app.Store.ID
		log, err := openReplayLog(id)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.replayLog.close() }()
		s.replayLog, s.replayLogID, s.connectionID = log, id, "stream"
		var device replaySyncDevice
		log.syncFile = device.syncFile
		s.writeEvent(Event{Type: "turn_started"})
		s.writeEvent(Event{Type: "text_delta", Text: "quiet before rename"})
		device.setError(syscall.EAGAIN)
		advanceReplayClock(time.Second)

		rename := func() Response {
			t.Helper()
			out.Reset()
			s.doControl(Request{ID: "rename", Type: "rename_session", Name: id, New: "renamed"})
			var resp Response
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			return resp
		}
		if resp := rename(); resp.Type != "error" || !strings.Contains(resp.Error, "replay") {
			t.Fatalf("rename during failed sync: %+v", resp)
		}
		if s.app.Store.ID != id || s.replayLog != log || s.replayLogHealth() != replayHealthFailed {
			t.Fatalf("failed rename changed writer: session=%q health=%q", s.app.Store.ID, s.replayLogHealth())
		}
		device.setError(nil)
		advanceReplayClock(time.Second)
		if synced, n := device.snapshot(); n != 2 || synced.Size() != log.bytes || s.replayLogHealth() != replayHealthOK {
			t.Fatalf("idle recovery after refused rename: syncs=%d durable=%v health=%q", n, synced, s.replayLogHealth())
		}
		if resp := rename(); resp.Type != "response" || s.app.Store.ID != "renamed" {
			t.Fatalf("rename after sync: session=%q response=%+v", s.app.Store.ID, resp)
		}
		events, _, _, _, _, err := loadReplayLog("renamed", s.connectionID)
		if err != nil || len(events) != 2 || !bytes.Contains(events[1].data, []byte("quiet before rename")) {
			t.Fatalf("renamed replay: events=%d err=%v", len(events), err)
		}
	})
}

func TestReplayWritebackErrorNeedsFreshDurableEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, out := usageRegressionServer(t, false)
		id := s.app.Store.ID
		log, err := openReplayLog(id)
		if err != nil {
			t.Fatal(err)
		}
		defer log.close()
		s.replayLog, s.replayLogID, s.connectionID = log, id, "stream"
		original, err := log.file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		var device replaySyncDevice
		var loseWriteback, reported, refuseRepair atomic.Bool
		log.syncFile = func(f *os.File) error {
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if loseWriteback.Load() && os.SameFile(info, original) {
				if !reported.Swap(true) {
					return &os.PathError{Op: "sync", Path: f.Name(), Err: syscall.EIO}
				}
				// The kernel has marked the dirty pages clean. Another sync
				// succeeds without advancing the device's durable prefix.
				return nil
			}
			if refuseRepair.Load() {
				return syscall.ENOSPC
			}
			return device.syncFile(f)
		}
		s.writeEvent(Event{Type: "turn_started"})
		s.writeEvent(Event{Type: "text_delta", Text: "original text"})
		beforeLost := log.bytes
		s.writeEvent(Event{Type: "thinking_delta", Text: "lost tail"})
		loseWriteback.Store(true)
		advanceReplayClock(time.Second)
		if s.replayLogHealth() != replayHealthFailed {
			t.Fatal("writeback failure was not reported")
		}
		// Discard the last dirty page and corrupt the preceding JSON payload
		// while keeping its connection and sequence identifiable.
		if err := log.file.Truncate(beforeLost); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(log.path)
		if err != nil {
			t.Fatal(err)
		}
		offset := bytes.Index(raw, []byte("original text"))
		if offset < 0 {
			t.Fatal("missing retained delta")
		}
		if _, err := log.file.WriteAt([]byte("damaged bytes"), int64(offset)); err != nil {
			t.Fatal(err)
		}
		// A separate writer can append to the published file during the
		// outage. The repair must preserve its record, too.
		other, err := openReplayLog(id)
		if err != nil {
			t.Fatal(err)
		}
		other.syncFile = log.syncFile
		if err := other.appendPreserving([]byte(`{"type":"turn_started","connection_id":"other","sequence":1}`), true); err != nil {
			t.Fatal(err)
		}
		if err := other.close(); err != nil {
			t.Fatal(err)
		}
		refuseRepair.Store(true)
		advanceReplayClock(time.Second)
		if synced, n := device.snapshot(); n != 1 || synced.Size() >= beforeLost || s.replayLogHealth() != replayHealthFailed {
			t.Fatalf("failed repair advanced durability: syncs=%d durable=%v health=%q", n, synced, s.replayLogHealth())
		}
		refuseRepair.Store(false)
		advanceReplayClock(time.Second)
		published, err := os.Stat(log.path)
		if err != nil {
			t.Fatal(err)
		}
		if synced, n := device.snapshot(); n != 2 || os.SameFile(original, published) || !os.SameFile(synced, published) || synced.Size() != published.Size() || s.replayLogHealth() != replayHealthOK {
			t.Fatalf("repair durability: syncs=%d durable=%v published=%v health=%q", n, synced, published, s.replayLogHealth())
		}
		s.connectionID = "reader"
		out.Reset()
		s.handleQuery(Request{ID: "page", Type: "replay", ConnectionID: "stream", ResumeSession: id})
		var resp struct {
			Data replayPage `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		p := resp.Data
		if !p.StreamTailMayBeMissing || !p.Truncated || !slices.Equal(p.SkippedSequences, []uint64{3}) ||
			p.LatestSequence != 3 || p.NextAfterSequence != 3 || len(p.Events) != 2 || !bytes.Contains(p.Events[1], []byte("original text")) {
			t.Fatalf("repaired page: %+v", p)
		}
		if events, _, _, _, known, err := loadReplayLog(id, "other"); err != nil || !known || len(events) != 1 {
			t.Fatalf("concurrent writer after repair: events=%d known=%t err=%v", len(events), known, err)
		}
	})
}

func TestReplayWritebackRetryHonorsAnotherWritersRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := usageRegressionServer(t, false)
		id := s.app.Store.ID
		log, err := openReplayLog(id)
		if err != nil {
			t.Fatal(err)
		}
		defer log.close()
		s.replayLog, s.replayLogID, s.connectionID = log, id, "old"
		origCap := replayLogByteCap
		replayLogByteCap = 4096
		defer func() { replayLogByteCap = origCap }()
		var device replaySyncDevice
		log.syncFile = device.syncFile
		payload := strings.Repeat("x", 2700)
		s.writeEvent(Event{Type: "text_delta", Text: payload})
		device.setError(syscall.EIO)
		advanceReplayClock(time.Second)
		if s.replayLogHealth() != replayHealthFailed {
			t.Fatal("expected a failed old writer")
		}
		newer, err := openReplayLog(id)
		if err != nil {
			t.Fatal(err)
		}
		defer newer.close()
		line, err := json.Marshal(Event{Type: "turn_started", ConnectionID: "new", Sequence: 1, Text: payload})
		if err != nil {
			t.Fatal(err)
		}
		if err := newer.appendRotated(line, true, "new"); err != nil {
			t.Fatal(err)
		}
		generation, err := newer.file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		device.setError(nil)
		advanceReplayClock(time.Second)
		info, err := os.Stat(log.path)
		if err != nil || !os.SameFile(info, generation) || s.replayLogHealth() != replayHealthOK {
			t.Fatalf("retry replaced the new writer's generation: health=%s err=%v", s.replayLogHealth(), err)
		}
		if _, _, _, _, known, err := loadReplayLog(id, "old"); err != nil || known {
			t.Fatalf("retired connection reappeared after rotation: known=%t err=%v", known, err)
		}
	})
}

func TestReplayHandoffPreservesWritebackGaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, out := usageRegressionServer(t, false)
		id := s.app.Store.ID
		log, err := openReplayLog(id)
		if err != nil {
			t.Fatal(err)
		}
		defer log.close()
		s.replayLog, s.replayLogID, s.connectionID = log, id, "stream"
		var device replaySyncDevice
		log.syncFile = device.syncFile
		s.writeEvent(Event{Type: "turn_started"})
		s.writeEvent(Event{Type: "text_delta", Text: "unconfirmed"})
		s.writeEvent(Event{Type: "thinking_delta", Text: "also unconfirmed"})
		device.setError(syscall.EIO)
		advanceReplayClock(time.Second)
		s.sealReplayBoundary("next")
		if v := s.pendingViewLocked(id, "stream"); !v.sessionFailed || !slices.Equal(v.seqs, []uint64{2, 3}) {
			t.Fatalf("handoff discarded the failed batch: %+v", v)
		}
		s.recoverQueuedLogsLocked()
		s.connectionID, s.state.sessionID = "reader", "next"
		out.Reset()
		s.handleQuery(Request{ID: "page", Type: "replay", ConnectionID: "stream", ResumeSession: id})
		var resp struct {
			Data replayPage `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		p := resp.Data
		if !p.StreamTailMayBeMissing || !p.Truncated || p.ReplayLog != replayHealthOK ||
			!slices.Equal(p.SkippedSequences, []uint64{2, 3}) || p.NextAfterSequence != 4 ||
			len(p.Events) != 2 || !bytes.Contains(p.Events[1], []byte("replay_boundary")) {
			t.Fatalf("retired writer's replay: %+v", p)
		}
	})
}

// Run with -benchtime=1x. Each turn has two lifecycle events and 2,048
// small deltas, paced at 250/s or delivered as fast as the log can append.
func BenchmarkReplayStream(b *testing.B) {
	const deltas = 2048
	for _, workload := range []struct {
		name     string
		interval time.Duration
	}{{"paced", 4 * time.Millisecond}, {"burst", 0}} {
		b.Run(workload.name, func(b *testing.B) {
			home := b.TempDir()
			b.Setenv("HOME", home)
			b.Setenv("USERPROFILE", home)
			lines := make([][]byte, deltas)
			for i := range lines {
				kind := "text_delta"
				if i < deltas/4 {
					kind = "thinking_delta"
				}
				lines[i] = fmt.Appendf(nil, `{"type":"%s","connection_id":"bench","sequence":%d,"text":" the next word"}`, kind, i+2)
			}
			var syncs atomic.Int64
			var elapsed time.Duration
			for b.Loop() {
				log, err := openReplayLog("bench")
				if err != nil {
					b.Fatal(err)
				}
				log.syncFile = func(f *os.File) error {
					syncs.Add(1)
					return f.Sync()
				}
				write := func(line []byte, critical bool) {
					if err := log.appendRotated(line, critical, "bench"); err != nil {
						b.Fatal(err)
					}
				}
				start := time.Now()
				write([]byte(`{"type":"turn_started","connection_id":"bench","sequence":1}`), true)
				for i, line := range lines {
					if workload.interval > 0 {
						time.Sleep(time.Until(start.Add(time.Duration(i+1) * workload.interval)))
					}
					write(line, false)
				}
				write([]byte(`{"type":"agent_settled","connection_id":"bench","sequence":2050}`), true)
				elapsed += time.Since(start)
				if err := log.close(); err != nil {
					b.Fatal(err)
				}
				if err := os.Remove(log.path); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(syncs.Load())/float64(b.N), "syncs/turn")
			b.ReportMetric(float64(b.N*deltas)/elapsed.Seconds(), "deltas/s")
		})
	}
}
