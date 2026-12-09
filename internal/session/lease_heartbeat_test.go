package session

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// BeforeHeartbeatRefresh injects failures into writers started by this test.
// Each writer captures the hook when it acquires its lease.
func BeforeHeartbeatRefresh(t *testing.T, before func(*os.File) error) {
	t.Helper()
	previous := writeLockOwnerFn
	writeLockOwnerFn = func(f *os.File, owner LockOwner) error {
		if err := before(f); err != nil {
			return err
		}
		return previous(f, owner)
	}
	t.Cleanup(func() { writeLockOwnerFn = previous })
}

func TestHeartbeatRetriesOneWriteFailure(t *testing.T) {
	setTestHome(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		injected := errors.New("injected write failure")
		calls := 0
		BeforeHeartbeatRefresh(t, func(*os.File) error {
			calls++
			if calls == 1 {
				return injected
			}
			return nil
		})
		queue := NewHeartbeatWarnings()
		var warnings []HeartbeatWarning
		stop := queue.Start(func(w HeartbeatWarning) { warnings = append(warnings, w) })
		defer stop()
		s, err := Open("retry", OpenOptions{HeartbeatWarnings: queue})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		before, ok := parseLockOwner(s.writer)
		if !ok {
			t.Fatal("missing initial owner")
		}

		time.Sleep(lockHeartbeatInterval + lockHeartbeatBackoffMin)
		synctest.Wait()
		after, ok := parseLockOwner(s.writer)
		if calls != 2 || !ok || before.Heartbeat == after.Heartbeat || lockOwnerStale(after, time.Now()) {
			t.Fatalf("after %d refresh attempts: before=%+v after=%+v", calls, before, after)
		}
		if len(warnings) != 1 {
			t.Fatalf("got %d warnings, want 1", len(warnings))
		}
		w := warnings[0]
		if w.SessionID != s.ID || w.Err != injected || !strings.Contains(w.String(), "retrying") {
			t.Fatalf("unexpected warning: %+v", w)
		}
	})
}

func TestHeartbeatBlockedConsumerCanCatchUpOrDisconnect(t *testing.T) {
	setTestHome(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		refreshed := make(chan struct{})
		BeforeHeartbeatRefresh(t, func(*os.File) error {
			calls++
			switch calls {
			case 1, 2, 4, 5, 8:
				return errors.New("injected write failure")
			case 7:
				close(refreshed)
			}
			return nil
		})
		queue := NewHeartbeatWarnings()
		blocked := make(chan struct{})
		release := sync.OnceFunc(func() { close(blocked) })
		var got []HeartbeatWarning
		stop := queue.Start(func(w HeartbeatWarning) {
			<-blocked
			got = append(got, w)
		})
		defer stop()
		defer release()
		s, err := Open("idle", OpenOptions{HeartbeatWarnings: queue})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		select {
		case <-refreshed:
		case <-time.After(2 * time.Minute):
			t.Fatal("writer stopped refreshing while the reader was blocked")
		}
		synctest.Wait()
		// The consumer is still blocked in its first callback when the third
		// outage begins and the lease is closed.
		time.Sleep(lockHeartbeatInterval)
		synctest.Wait()
		if calls != 8 {
			t.Fatalf("got %d refreshes, want 8", calls)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		stopped := make(chan struct{})
		go func() {
			stop()
			close(stopped)
		}()
		synctest.Wait()
		queue.publish(HeartbeatWarning{SessionID: "after-cutoff"})
		release()
		<-stopped
		if len(got) != 3 {
			t.Fatalf("received %d outage notices, want 3", len(got))
		}
		for _, w := range got {
			if w.SessionID != "idle" {
				t.Fatalf("wrong writer: %+v", w)
			}
		}
		var later []HeartbeatWarning
		next := queue.Start(func(w HeartbeatWarning) { later = append(later, w) })
		next()
		if len(later) != 1 || later[0].SessionID != "after-cutoff" {
			t.Fatalf("notices after cutoff: %+v", later)
		}
	})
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
