package rpc

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const maxOutputFrames = 1024
const maxOutputBytes = 16 << 20
const maxOutputFrameBytes = 8 << 20
const outputWriteTimeout = 5 * time.Second

// maxCriticalFrames is reserved for lifecycle events. A burst of deltas can
// fill the ordinary queue without taking this capacity.
const maxCriticalFrames = 64

// defaultOutputPolicy keeps a slow but still-connected client attached.
// Deltas are coalesced or dropped, with an output_gap marker, before the
// connection fails. A real write error still detaches. Set
// HARNESS_RPC_OUTPUT_POLICY=disconnect to fail the connection on sustained
// delta backpressure instead of dropping. Either way, detach does not cancel
// the active turn (see HARNESS_RPC_DETACH_CANCEL).
const (
	outputPolicyDrop       = "drop"
	outputPolicyDisconnect = "disconnect"
)

var errOutputBackpressure = errors.New("rpc client is not consuming output")

// protocolOutput owns the single writer. Producers never wait behind stdout.
// Ordinary frames share one bounded queue. Critical lifecycle frames use a
// separate queue that ordinary traffic cannot fill. While the connection is
// usable, a frame that does not fit is refused instead of closing stdout, so
// the caller can drop a delta and keep the turn running.
// A write error or write timeout still disconnects. A closable writer (stdio
// and pipes) is closed on that failure to interrupt an in-flight write. Custom
// io.Writers must make Close interrupt Write too.
type protocolOutput struct {
	mu          sync.Mutex
	writer      io.Writer
	normal      chan []byte
	critical    chan []byte
	wake        chan struct{}
	pending     int
	normalCount int // frames accepted into the ordinary lane and not yet taken
	inflight    int // frames taken from a lane and not yet written
	closed      bool
	err         error
	failed      chan struct{}
	done        chan struct{}
	failOnce    sync.Once
	onFailure   func()
	timeout     time.Duration
	policy      string
}

func newProtocolOutput(w io.Writer, onFailure func()) *protocolOutput {
	return newProtocolOutputWithPolicy(w, onFailure, outputPolicyDrop)
}

func newProtocolOutputWithPolicy(w io.Writer, onFailure func(), policy string) *protocolOutput {
	if policy != outputPolicyDisconnect {
		policy = outputPolicyDrop
	}
	p := &protocolOutput{
		writer:    w,
		normal:    make(chan []byte, maxOutputFrames),
		critical:  make(chan []byte, maxCriticalFrames),
		wake:      make(chan struct{}, 1),
		failed:    make(chan struct{}),
		done:      make(chan struct{}),
		onFailure: onFailure,
		timeout:   outputWriteTimeout,
		policy:    policy,
	}
	go p.run()
	return p
}

func (p *protocolOutput) fail(err error) {
	p.failOnce.Do(func() {
		p.mu.Lock()
		p.err = err
		close(p.failed)
		p.mu.Unlock()
		if p.onFailure != nil {
			p.onFailure()
		}
		if c, ok := p.writer.(io.Closer); ok {
			_ = c.Close()
		}
	})
}

func (p *protocolOutput) pendingFrames() int {
	return len(p.normal) + len(p.critical)
}

func (p *protocolOutput) pendingBytes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending
}

func (p *protocolOutput) failure() error {
	if p == nil {
		return nil
	}
	select {
	case <-p.failed:
	default:
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// pressure reports how full the ordinary queue is, from 0 to 1. Critical
// frames are not part of this signal: their reserved queue must not make
// deltas look idle, and a full delta queue must not look like the critical
// path is blocked.
func (p *protocolOutput) pressure() float64 {
	if p == nil {
		return 0
	}
	// A frame already taken off the lane and blocked in Write still occupies
	// the client. Counting only the channel length would report a half-empty
	// lane while the reader has stopped. normalCount is updated under the
	// same lock as the send, so it does not tear the way len(chan) can.
	p.mu.Lock()
	n := p.normalCount + p.inflight
	p.mu.Unlock()
	if n <= 0 {
		return 0
	}
	if n >= maxOutputFrames {
		return 1
	}
	return float64(n) / float64(maxOutputFrames)
}

// usable reports whether a producer can still send a frame. After a write
// failure the connection is closed, but durable replay remains readable on
// the next process. Refusing one frame because the queue is full does not
// make the connection unusable.
func (p *protocolOutput) usable() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.failed:
		return false
	default:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && p.err == nil
}

// disconnectOnSaturation reports whether a frame that cannot be queued should
// fail the connection. The default policy leaves the connection up.
func (p *protocolOutput) disconnectOnSaturation() bool {
	return p != nil && p.policy == outputPolicyDisconnect
}

// canAdmit reports whether a frame of n bytes would be accepted on the
// chosen lane without changing the queue. Replay uses it so a page is sent
// only when it fits the bytes and frames still available.
func (p *protocolOutput) canAdmit(n int, critical bool) bool {
	if p == nil {
		return true
	}
	if !p.usable() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.err != nil || n > maxOutputFrameBytes || n > maxOutputBytes-p.pending {
		return false
	}
	if critical {
		return len(p.critical) < cap(p.critical)
	}
	return len(p.normal) < cap(p.normal)
}

// enqueueCritical queues a lifecycle frame on the reserved path. It returns
// false when the frame cannot be accepted. The connection stays usable unless
// the output policy is disconnect or the writer has already failed.
func (p *protocolOutput) enqueueCritical(b []byte) bool {
	return p.enqueue(b, true)
}

// enqueueNormal queues an ordinary frame. A full ordinary queue refuses the
// frame without touching the critical reserve.
func (p *protocolOutput) enqueueNormal(b []byte) bool {
	return p.enqueue(b, false)
}

// enqueue is the compatibility entry used by tests that do not care which
// lane a frame takes. It uses the ordinary lane.
func (p *protocolOutput) enqueue(b []byte, critical bool) bool {
	p.mu.Lock()
	if p.closed || p.err != nil {
		p.mu.Unlock()
		return false
	}
	if len(b) > maxOutputFrameBytes || len(b) > maxOutputBytes-p.pending {
		policy := p.policy
		p.mu.Unlock()
		if policy == outputPolicyDisconnect {
			p.fail(errOutputBackpressure)
		}
		return false
	}
	dst := p.normal
	if critical {
		dst = p.critical
	} else {
		p.normalCount++
	}
	p.pending += len(b)
	select {
	case dst <- b:
		p.mu.Unlock()
		p.poke()
		return true
	default:
		if !critical {
			p.normalCount--
		}
		p.pending -= len(b)
		policy := p.policy
		p.mu.Unlock()
		if policy == outputPolicyDisconnect {
			p.fail(errOutputBackpressure)
		}
		return false
	}
}

func (p *protocolOutput) poke() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *protocolOutput) run() {
	defer close(p.done)
	for {
		b, ok := p.next()
		if !ok {
			return
		}
		select {
		case <-p.failed:
			return
		default:
		}
		p.mu.Lock()
		p.inflight++
		p.mu.Unlock()
		timer := time.AfterFunc(p.timeout, func() { p.fail(fmt.Errorf("rpc output write timed out: %w", errOutputBackpressure)) })
		n, err := p.writer.Write(b)
		timer.Stop()
		p.mu.Lock()
		p.inflight--
		p.mu.Unlock()
		p.poke()
		if err == nil && n != len(b) {
			err = io.ErrShortWrite
		}
		if err != nil {
			p.fail(fmt.Errorf("write rpc output: %w", err))
			return
		}
		p.mu.Lock()
		p.pending -= len(b)
		p.mu.Unlock()
	}
}

// next prefers a critical frame, then an ordinary one. It waits for either
// when both lanes are empty, and returns false once the output is closed and
// drained or the writer has failed.
func (p *protocolOutput) next() ([]byte, bool) {
	for {
		select {
		case <-p.failed:
			return nil, false
		default:
		}
		// One frame at a time. A frame already inside Write is the client's
		// backpressure; taking another here would hide a full lane and could
		// stall this goroutine on the writer.
		p.mu.Lock()
		busy := p.inflight > 0
		closed := p.closed
		p.mu.Unlock()
		if busy {
			select {
			case <-p.failed:
				return nil, false
			case <-p.wake:
			}
			continue
		}
		if closed && len(p.critical) == 0 && len(p.normal) == 0 {
			return nil, false
		}
		select {
		case <-p.failed:
			return nil, false
		case b := <-p.critical:
			return b, true
		case b := <-p.normal:
			p.mu.Lock()
			if p.normalCount > 0 {
				p.normalCount--
			}
			p.mu.Unlock()
			return b, true
		case <-p.wake:
		}
	}
}

func (p *protocolOutput) finish() error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
	}
	p.mu.Unlock()
	p.poke()
	select {
	case <-p.done:
	case <-p.failed:
	case <-time.After(p.timeout):
		p.fail(fmt.Errorf("rpc output flush timed out: %w", errOutputBackpressure))
	}
	p.mu.Lock()
	err := p.err
	p.mu.Unlock()
	if err != nil {
		for {
			select {
			case <-p.normal:
			case <-p.critical:
			default:
				return err
			}
		}
	}
	return err
}
