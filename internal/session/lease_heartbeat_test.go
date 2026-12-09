package session

import (
	"errors"
	"os"
	"strings"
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
		warnings := make(chan HeartbeatWarning, 2)
		s, err := Open("retry", OpenOptions{HeartbeatWarnings: warnings})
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
		w := <-warnings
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
		warnings := make(chan HeartbeatWarning) // No reader during either outage.
		s, err := Open("idle", OpenOptions{HeartbeatWarnings: warnings})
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
		for range 2 {
			select {
			case w := <-warnings:
				if w.SessionID != "idle" {
					t.Fatalf("wrong writer: %+v", w)
				}
			case <-time.After(time.Second):
				t.Fatal("missing outage warning")
			}
		}
		select {
		case w := <-warnings:
			t.Fatalf("duplicate warning: %+v", w)
		default:
		}

		// Disconnect again before the third outage. Close must release the
		// lease even with a warning that nobody will ever receive.
		time.Sleep(lockHeartbeatInterval)
		synctest.Wait()
		if calls != 8 {
			t.Fatalf("got %d refreshes, want 8", calls)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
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
