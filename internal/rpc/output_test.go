package rpc

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockedProtocolWriter struct {
	started, release chan struct{}
	start, close     sync.Once
}

func newBlockedProtocolWriter() *blockedProtocolWriter {
	return &blockedProtocolWriter{started: make(chan struct{}), release: make(chan struct{})}
}
func (w *blockedProtocolWriter) Write([]byte) (int, error) {
	w.start.Do(func() { close(w.started) })
	<-w.release
	return 0, io.ErrClosedPipe
}
func (w *blockedProtocolWriter) Close() error { w.close.Do(func() { close(w.release) }); return nil }

func TestProtocolOutputBackpressureDisconnectsAndBoundsQueue(t *testing.T) {
	w := newBlockedProtocolWriter()
	var calls atomic.Int32
	p := newProtocolOutputWithPolicy(w, func() { calls.Add(1) }, outputPolicyDisconnect)
	if !p.enqueue([]byte("first\n"), outputNormal) {
		t.Fatal("first frame was refused")
	}
	<-w.started
	for i := 0; i < maxOutputFrames-maxCriticalFrames+10; i++ {
		p.enqueue([]byte("frame\n"), outputNormal)
	}
	if err := p.finish(); !errors.Is(err, errOutputBackpressure) {
		t.Fatalf("backpressure was ignored: %v", err)
	}
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("blocked writer did not stop")
	}
	p.mu.Lock()
	pending := p.pending
	p.mu.Unlock()
	if pending > maxOutputBytes || calls.Load() != 1 {
		t.Fatalf("pending=%d disconnects=%d", pending, calls.Load())
	}
}
func TestProtocolOutputDeadlineInterruptsWrite(t *testing.T) {
	w := newBlockedProtocolWriter()
	p := newProtocolOutput(w, nil)
	p.timeout = 30 * time.Millisecond
	if !p.enqueue([]byte("blocked\n"), outputNormal) {
		t.Fatal("blocked frame was refused")
	}
	<-w.started
	start := time.Now()
	if err := p.finish(); !errors.Is(err, errOutputBackpressure) {
		t.Fatalf("missing deadline: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("deadline did not bound shutdown")
	}
	select {
	case <-p.done:
	case <-time.After(time.Second):
		t.Fatal("writer remained blocked")
	}
}

type shortProtocolWriter struct{}

func (shortProtocolWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }
func TestProtocolOutputRejectsShortWrites(t *testing.T) {
	p := newProtocolOutput(shortProtocolWriter{}, nil)
	if !p.enqueue([]byte("frame\n"), outputNormal) {
		t.Fatal("frame was refused")
	}
	if err := p.finish(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write accepted: %v", err)
	}
}

// slowCaptureWriter records frames and can be paused after the first one.
// Pausing blocks inside Write, the way a GUI that stops reading stdout does,
// without closing the stream.
type slowCaptureWriter struct {
	mu      sync.Mutex
	started chan struct{}
	hold    chan struct{}
	delay   time.Duration
	start   sync.Once
	got     [][]byte
}

func newSlowCaptureWriter() *slowCaptureWriter {
	open := make(chan struct{})
	close(open)
	return &slowCaptureWriter{started: make(chan struct{}), hold: open}
}

func (w *slowCaptureWriter) Write(p []byte) (int, error) {
	w.start.Do(func() { close(w.started) })
	w.mu.Lock()
	hold := w.hold
	delay := w.delay
	w.mu.Unlock()
	<-hold
	if delay > 0 {
		time.Sleep(delay)
	}
	w.mu.Lock()
	w.got = append(w.got, append([]byte(nil), p...))
	w.mu.Unlock()
	return len(p), nil
}

// drip makes each write take d once the writer is released. The queue stays
// under pressure without a write ever blocking long enough to time out.
func (w *slowCaptureWriter) drip(d time.Duration) {
	w.mu.Lock()
	w.delay = d
	w.mu.Unlock()
}

// pause blocks the next Write until unblock. Frames already in the output
// queue stay there, so a test can fill the lane behind a stuck write.
func (w *slowCaptureWriter) pause() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.hold:
		w.hold = make(chan struct{})
	default:
	}
}

func (w *slowCaptureWriter) unblock() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.hold:
	default:
		close(w.hold)
	}
}

func (w *slowCaptureWriter) frames() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([][]byte, len(w.got))
	copy(out, w.got)
	return out
}

func TestSlowClientDropsDeltasAndKeepsCriticalEvents(t *testing.T) {
	w := newSlowCaptureWriter()
	var failed atomic.Int32
	p := newProtocolOutput(w, func() { failed.Add(1) })
	w.pause()
	if !p.enqueueNormal([]byte("stuck\n")) {
		t.Fatal("first frame was refused")
	}
	<-w.started
	// Fill the ordinary budget. Further deltas must be refused without taking
	// the critical reserve or failing the connection.
	ordinary := maxOutputFrames - maxCriticalFrames - 1
	for range ordinary {
		if !p.enqueueNormal([]byte("delta\n")) {
			t.Fatal("ordinary queue rejected a frame before it was full")
		}
	}
	if p.enqueueNormal([]byte("one-more-delta\n")) {
		t.Fatal("a full ordinary queue accepted another delta")
	}
	if !p.usable() || failed.Load() != 0 {
		t.Fatal("refusing a delta disconnected the client")
	}
	if !p.enqueueCritical([]byte(`{"type":"tool_end"}`+"\n")) || !p.enqueueCritical([]byte(`{"type":"agent_settled"}`+"\n")) {
		t.Fatal("critical events were blocked by the delta burst")
	}
	w.unblock()
	if err := p.finish(); err != nil {
		t.Fatal(err)
	}
	joined := bytes.Join(w.frames(), nil)
	if !bytes.Contains(joined, []byte("tool_end")) || !bytes.Contains(joined, []byte("agent_settled")) {
		t.Fatalf("critical events did not arrive: %s", joined)
	}
	// Accepted frames leave in admission order. A later critical frame must
	// not overtake the ordinary frames already queued ahead of it.
	if bytes.Index(joined, []byte("delta")) > bytes.Index(joined, []byte("tool_end")) {
		t.Fatal("a critical frame overtook an earlier ordinary frame")
	}
}

func TestCriticalReserveSurvivesFullOrdinaryBytes(t *testing.T) {
	w := newSlowCaptureWriter()
	w.pause()
	var failed atomic.Int32
	p := newProtocolOutput(w, func() { failed.Add(1) })
	chunk := bytes.Repeat([]byte("d"), 64<<10)
	for p.pressure() < 1 {
		if !p.enqueueNormal(chunk) {
			break
		}
	}
	if p.pressure() < 1 {
		t.Fatalf("ordinary budget never filled: %v", p.pressure())
	}
	if p.enqueueNormal(chunk) {
		t.Fatal("ordinary frame accepted after the ordinary budget was full")
	}
	if !p.enqueueCritical([]byte("{\"type\":\"tool_end\"}\n")) {
		t.Fatal("tool_end was refused while critical reserve remained")
	}
	if !p.usable() || failed.Load() != 0 {
		t.Fatal("refusing an ordinary frame failed the connection")
	}
	w.unblock()
	if err := p.finish(); err != nil {
		t.Fatal(err)
	}
}

func TestInflightWriteStaysInsideTheByteBudget(t *testing.T) {
	w := newSlowCaptureWriter()
	w.pause()
	p := newProtocolOutput(w, nil)
	big := bytes.Repeat([]byte("c"), maxOutputFrameBytes)
	if !p.enqueueCritical(big) {
		t.Fatal("critical frame was refused")
	}
	<-w.started
	time.Sleep(20 * time.Millisecond)
	if !p.enqueueNormal(bytes.Repeat([]byte("n"), maxOutputFrameBytes)) {
		t.Fatal("ordinary frame should fit beside the in-flight write")
	}
	if p.enqueueNormal([]byte("x")) {
		t.Fatal("a frame was admitted after the 16 MiB total, including the write in progress")
	}
	if got := p.pendingBytes(); got != 2*maxOutputFrameBytes {
		t.Fatalf("pending = %d, want %d including the in-flight frame", got, 2*maxOutputFrameBytes)
	}
	w.unblock()
	if err := p.finish(); err != nil {
		t.Fatal(err)
	}
}
