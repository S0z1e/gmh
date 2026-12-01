package session

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHeartbeatRetriesOneWriteFailure(t *testing.T) {
	origWait := lockHeartbeatInterval
	origBackoff := lockHeartbeatBackoffMin
	lockHeartbeatInterval = 40 * time.Millisecond
	lockHeartbeatBackoffMin = 40 * time.Millisecond
	t.Cleanup(func() {
		lockHeartbeatInterval = origWait
		lockHeartbeatBackoffMin = origBackoff
	})

	dir := t.TempDir()
	f, err := os.OpenFile(dir+"/writer.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	owner := LockOwner{
		PID: os.Getpid(), Host: "local",
		Started: time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeLockOwner(f, owner); err != nil {
		t.Fatal(err)
	}
	before, ok := parseLockOwner(f)
	if !ok {
		t.Fatal("missing owner")
	}

	var (
		mu       sync.Mutex
		reports  []string
		calls    int
		injected = errors.New("injected write failure")
	)
	origWrite := writeLockOwnerFn
	origReport := heartbeatFailureReport
	t.Cleanup(func() {
		writeLockOwnerFn = origWrite
		heartbeatFailureReport = origReport
	})
	writeLockOwnerFn = func(file *os.File, next LockOwner) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return injected
		}
		return origWrite(file, next)
	}
	heartbeatFailureReport = func(msg string) {
		mu.Lock()
		reports = append(reports, msg)
		mu.Unlock()
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWriterHeartbeat(stop, f, owner)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			close(stop)
			<-done
			t.Fatalf("heartbeat stopped after %d writes", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	<-done

	after, ok := parseLockOwner(f)
	if !ok {
		t.Fatal("owner missing after retry")
	}
	beforeAt, err := time.Parse(time.RFC3339Nano, before.Heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	afterAt, err := time.Parse(time.RFC3339Nano, after.Heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	if !afterAt.After(beforeAt) {
		t.Fatalf("heartbeat did not advance: before %s after %s", before.Heartbeat, after.Heartbeat)
	}
	if lockOwnerStale(after, time.Now()) {
		t.Fatal("owner became stale after one write failure")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 1 || !strings.Contains(reports[0], "heartbeat failed") || !strings.Contains(reports[0], injected.Error()) {
		t.Fatalf("reports = %v", reports)
	}
}

func TestHeartbeatReportsEachOutage(t *testing.T) {
	origWait := lockHeartbeatInterval
	origBackoff := lockHeartbeatBackoffMin
	lockHeartbeatInterval = 20 * time.Millisecond
	lockHeartbeatBackoffMin = 20 * time.Millisecond
	t.Cleanup(func() {
		lockHeartbeatInterval = origWait
		lockHeartbeatBackoffMin = origBackoff
	})

	dir := t.TempDir()
	f, err := os.OpenFile(dir+"/writer.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	owner := LockOwner{PID: os.Getpid(), Host: "local", Started: time.Now().UTC().Format(time.RFC3339)}

	var (
		mu      sync.Mutex
		reports []string
		calls   int
	)
	origWrite := writeLockOwnerFn
	origReport := heartbeatFailureReport
	t.Cleanup(func() {
		writeLockOwnerFn = origWrite
		heartbeatFailureReport = origReport
	})
	// Fail, recover, then fail again and stay failed. Each outage is visible.
	failing := map[int]bool{1: true, 3: true, 4: true}
	writeLockOwnerFn = func(file *os.File, next LockOwner) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if failing[n] {
			return errors.New("injected write failure")
		}
		return origWrite(file, next)
	}
	heartbeatFailureReport = func(msg string) {
		mu.Lock()
		reports = append(reports, msg)
		mu.Unlock()
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWriterHeartbeat(stop, f, owner)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n, got := calls, len(reports)
		mu.Unlock()
		if n >= 4 && got >= 2 {
			break
		}
		if time.Now().After(deadline) {
			close(stop)
			<-done
			t.Fatalf("calls=%d reports=%d", n, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(reports) != 2 {
		t.Fatalf("recovered outage was not reported again: %v", reports)
	}
}

func TestHeartbeatBackoffGrowsThenCaps(t *testing.T) {
	if got := heartbeatBackoff(1, 0); got != lockHeartbeatBackoffMin {
		t.Fatalf("first backoff = %s", got)
	}
	if got := heartbeatBackoff(2, time.Second); got != 2*time.Second {
		t.Fatalf("second backoff = %s", got)
	}
	if got := heartbeatBackoff(8, lockHeartbeatBackoffMax); got != lockHeartbeatBackoffMax {
		t.Fatalf("capped backoff = %s", got)
	}
}
