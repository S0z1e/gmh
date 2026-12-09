package session

import (
	"fmt"
	"os"
	"sync"
)

// HeartbeatWarning identifies the writer whose refresh is being retried.
type HeartbeatWarning struct {
	SessionID string
	Err       error
}

func (w HeartbeatWarning) String() string {
	text := fmt.Sprintf("Writer lock heartbeat failed for session %q", w.SessionID)
	if w.Err != nil {
		text += " (" + w.Err.Error() + ")"
	}
	return text + ". The writer is retrying the refresh. This session can look stalled and become eligible for steal."
}

type queuedHeartbeat struct {
	warning HeartbeatWarning
	count   int
}

// HeartbeatWarnings belongs to the consumer, so accepted outages survive the
// originating writer closing or changing names. Only the pending queue is
// locked. Rendering, RPC output and stderr writes all happen outside that lock.
// Construct it with NewHeartbeatWarnings.
type HeartbeatWarnings struct {
	mu       sync.Mutex
	ready    *sync.Cond
	pending  []queuedHeartbeat
	overflow map[string]int // session ID -> position in pending
}

func NewHeartbeatWarnings() *HeartbeatWarnings {
	q := &HeartbeatWarnings{}
	q.ready = sync.NewCond(&q.mu)
	return q
}

func (q *HeartbeatWarnings) publish(w HeartbeatWarning) {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Preserve individual causes in the ordinary queue. If the consumer falls
	// behind, keep every subsequent outage count and the latest cause per
	// session, even when the writer is released before the consumer catches up.
	const detailLimit = 16
	if len(q.pending) >= detailLimit {
		if i, ok := q.overflow[w.SessionID]; ok {
			q.pending[i].count++
			q.pending[i].warning = w
			return
		}
		if q.overflow == nil {
			q.overflow = make(map[string]int)
		}
		q.overflow[w.SessionID] = len(q.pending)
	}
	q.pending = append(q.pending, queuedHeartbeat{warning: w, count: 1})
	q.ready.Signal()
}

func (q *HeartbeatWarnings) takeLocked() []queuedHeartbeat {
	batch := q.pending
	q.pending = nil
	q.overflow = nil
	return batch
}

func deliverHeartbeatBatch(batch []queuedHeartbeat, emit func(HeartbeatWarning)) {
	for _, group := range batch {
		for i := 1; i < group.count; i++ {
			emit(HeartbeatWarning{SessionID: group.warning.SessionID})
		}
		emit(group.warning)
	}
}

// Start attaches one consumer. Its stop function delivers the entire prefix
// accepted before stop takes the queue lock, after any in-flight batch.
func (q *HeartbeatWarnings) Start(emit func(HeartbeatWarning)) func() {
	stopping := false // protected by q.mu
	var relay sync.WaitGroup
	relay.Go(func() {
		for {
			q.mu.Lock()
			for !stopping && len(q.pending) == 0 {
				q.ready.Wait()
			}
			if stopping {
				q.mu.Unlock()
				return
			}
			batch := q.takeLocked()
			q.mu.Unlock()
			deliverHeartbeatBatch(batch, emit)
		}
	})
	return sync.OnceFunc(func() {
		q.mu.Lock()
		stopping = true
		last := q.takeLocked()
		q.ready.Broadcast()
		q.mu.Unlock()
		relay.Wait()
		deliverHeartbeatBatch(last, emit)
	})
}

// Share one stderr writer so even a blocked CLI pipe cannot stall a lease.
var stderrHeartbeatWarnings = sync.OnceValue(func() *HeartbeatWarnings {
	q := NewHeartbeatWarnings()
	q.Start(func(w HeartbeatWarning) { fmt.Fprintln(os.Stderr, "harness:", w.String()) })
	return q
})
