package rpc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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
		device.setError(errors.New("device offline"))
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
		if synced.Size() != log.bytes {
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
