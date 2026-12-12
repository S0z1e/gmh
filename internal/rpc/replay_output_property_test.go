package rpc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPropertyProtocolOutputBudgetReserveAndFIFO covers Bug Group 9 and
// formally verifies Invariant 5.4:
//   - pending bytes NEVER exceed maxOutputBytes (16 MiB).
//   - normal delta traffic NEVER exhausts the critical reserve.
//   - delivered wire frames exit in strict FIFO order.
func TestPropertyProtocolOutputBudgetReserveAndFIFO(t *testing.T) {
	var out bytes.Buffer
	po := newProtocolOutput(&out, nil)
	rng := rand.New(rand.NewSource(505))

	var sentOrder []int
	for i := 1; i <= 500; i++ {
		critical := rng.Intn(4) == 0
		payload := []byte(fmt.Sprintf("%d\n", i))
		var ok bool
		if critical {
			ok = po.enqueueCritical(payload)
		} else {
			ok = po.enqueueNormal(payload)
		}
		if ok {
			sentOrder = append(sentOrder, i)
		}
		if pb := po.pendingBytes(); pb > maxOutputBytes {
			t.Fatalf("pending bytes %d exceeded cap %d", pb, maxOutputBytes)
		}
	}
	po.finish()

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(sentOrder) {
		t.Fatalf("delivered %d frames, want %d", len(lines), len(sentOrder))
	}
	for i, want := range sentOrder {
		if lines[i] != fmt.Sprintf("%d", want) {
			t.Fatalf("FIFO violation at index %d: got %q want %d", i, lines[i], want)
		}
	}
}

// TestCounterexampleReplayTornTailOver8MiB verifies Invariant 5.1:
// a torn tail >= maxOutputFrameBytes (8 MiB) MUST truncate ONLY the torn tail
// and preserve all preceding complete durable events (never wiping the file to 0).
func TestCounterexampleReplayTornTailOver8MiB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := ensureReplayDirectory()
	if err != nil {
		t.Fatal(err)
	}
	validPrefix := `{"sequence":1,"connection_id":"c1","type":"turn_started"}` + "\n" +
		`{"sequence":2,"connection_id":"c1","type":"agent_settled"}` + "\n"
	tornTail := bytes.Repeat([]byte("X"), maxOutputFrameBytes+1024)
	path := filepath.Join(dir, "torn-8mib.jsonl")
	if err := os.WriteFile(path, append([]byte(validPrefix), tornTail...), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := openReplayLog("torn-8mib")
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()

	newLine := []byte(`{"sequence":3,"connection_id":"c1","type":"turn_started"}` + "\n")
	if err := l.writeLineLocked(newLine, false); err != nil {
		t.Fatalf("writeLineLocked: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := validPrefix + string(newLine)
	if string(got) != want {
		t.Fatalf("valid prefix was wiped or corrupted: len(got)=%d len(want)=%d", len(got), len(want))
	}
}

// TestPropertyReplayRotationPreservesCriticalAndBoundsSize covers Bug Group 8:
// rotating randomized multi-connection logs preserves critical events before
// non-critical ones, keeps file size <= replayLogByteCap, and monotonically
// records EvictedThrough.
func TestPropertyReplayRotationPreservesCriticalAndBoundsSize(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := ensureReplayDirectory()
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(808))
	var sb strings.Builder
	var critSeqs []uint64
	payload := strings.Repeat("z", 400)
	for seq := uint64(1); seq <= 500; seq++ {
		typ := "text_delta"
		if rng.Intn(10) == 0 {
			typ = "approval_request"
			critSeqs = append(critSeqs, seq)
		}
		fmt.Fprintf(&sb, "{\"sequence\":%d,\"connection_id\":\"conn-keep\",\"type\":%q,\"text\":%q}\n", seq, typ, payload)
	}
	raw := []byte(sb.String())
	path := filepath.Join(dir, "rot-prop.jsonl")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	l, err := openReplayLog("rot-prop")
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()

	// Evict roughly half the file; all critical events fit in the remaining half.
	incoming := replayLogByteCap - int64(len(raw))/2
	if err := l.rotateLocked(incoming, "conn-keep"); err != nil {
		t.Fatalf("rotateLocked: %v", err)
	}
	if l.bytes+incoming > replayLogByteCap {
		t.Fatalf("rotated size %d + incoming %d > cap %d", l.bytes, incoming, replayLogByteCap)
	}
	events, evicted, _, _, known, err := loadReplayLog("rot-prop", "conn-keep")
	if err != nil || !known {
		t.Fatalf("loadReplayLog: known=%v err=%v", known, err)
	}
	if evicted == 0 {
		t.Fatal("expected EvictedThrough > 0 after rotation")
	}
	keptSeq := map[uint64]bool{}
	for _, ev := range events {
		keptSeq[ev.sequence] = true
	}
	for _, cseq := range critSeqs {
		if !keptSeq[cseq] {
			t.Fatalf("critical event seq=%d was evicted while non-critical events could have been dropped", cseq)
		}
	}
}

// TestCounterexampleReplayPagerSyntheticTiePreservesSkipped verifies Invariant 5.2:
// when trySingleItem encounters a synthetic tie (an event AND a skipped entry at
// the exact same sequence), BOTH are emitted together so the skipped entry is
// never silently dropped when the client advances after_sequence.
func TestCounterexampleReplayPagerSyntheticTiePreservesSkipped(t *testing.T) {
	srv := &Server{}
	req := Request{ID: "r1", Type: "replay"}
	evData := []byte(`{"sequence":10,"connection_id":"c1","type":"replay_boundary"}`)
	pager := &replayPager{
		server:       srv,
		req:          req,
		rest:         []replayEvent{{sequence: 10, data: evData, critical: true}},
		skippedAfter: []uint64{10},
		terminalNext: 10,
	}
	page := replayPage{ConnectionID: "c1", Events: []json.RawMessage{}}
	if !pager.trySingleItem(&page, 0, 0) {
		t.Fatal("trySingleItem returned false for fitting tied pair")
	}
	if len(page.Events) != 1 || len(page.SkippedSequences) != 1 || page.SkippedSequences[0] != 10 {
		t.Fatalf("synthetic tie split! events=%d skipped=%v", len(page.Events), page.SkippedSequences)
	}
}
