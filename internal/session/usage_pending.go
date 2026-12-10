package session

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const usagePendingPrefix = "usage-pending-"

// LeaveUsageAttemptPending keeps an interrupted dispatch's durable marker
// and makes the live session reload the same recovery evidence as a reopen.
func (s *Store) LeaveUsageAttemptPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageLoaded = false
}

// usageBeginFaultHook, when set by tests, fails one durability step
// inside BeginUsageAttempt. Production leaves it nil. The points are
// "sync", "close", "dirsync", and "create".
var usageBeginFaultHook func(point string) error

// ErrPendingUsageMarker wraps a BeginUsageAttempt failure that happened
// after the pending marker may already exist. Callers record that id as
// not-dispatched. Failures before the marker is created are not wrapped.
type ErrPendingUsageMarker struct {
	Err error
}

func (e *ErrPendingUsageMarker) Error() string { return e.Err.Error() }
func (e *ErrPendingUsageMarker) Unwrap() error { return e.Err }

func pendingUsageMarkerErr(err error) error {
	if err == nil {
		return nil
	}
	return &ErrPendingUsageMarker{Err: err}
}

func usageBeginFault(point string) error {
	if !testing.Testing() || usageBeginFaultHook == nil {
		return nil
	}
	return usageBeginFaultHook(point)
}

// SetUsageBeginFaultForTest installs fn for the duration of the returned
// cleanup. Tests outside this package use it to fail Sync, Close, the
// directory sync, or marker creation inside BeginUsageAttempt.
func SetUsageBeginFaultForTest(fn func(point string) error) func() {
	prev := usageBeginFaultHook
	usageBeginFaultHook = fn
	return func() { usageBeginFaultHook = prev }
}

// BeginUsageAttempt persists evidence before dispatch. An interrupted or failed
// append can then never make the missing request disappear on a cold reopen.
func (s *Store) BeginUsageAttempt(id string) (beginErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if beginErr != nil {
			s.usageWriteFailed = true
			s.usageFailureReported = false
		}
	}()
	if s.closed {
		return os.ErrClosed
	}
	if !validBackupID(id) {
		return fmt.Errorf("invalid pending usage identity")
	}
	if s.usageWriteFailed {
		if err := s.reopenUsageAfterWriteFailureLocked(); err != nil {
			return err
		}
	}
	if err := s.loadUsageLocked(); err != nil {
		return err
	}
	// This also validates/creates the owned family, with durable parent entries,
	// while refusing to recreate a missing or truncated journal before repair.
	f, _, err := s.openUsageForAppendLocked()
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	dir := filepath.Dir(s.usagePathLocked())
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if fault := usageBeginFault("create"); fault != nil {
		return fault
	}
	pending, err := root.OpenFile(usagePendingPrefix+id, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = pending.Sync()
	if err == nil {
		err = usageBeginFault("sync")
	}
	closeErr := pending.Close()
	if closeErr == nil {
		closeErr = usageBeginFault("close")
	}
	if err != nil {
		return pendingUsageMarkerErr(err)
	}
	if closeErr != nil {
		return pendingUsageMarkerErr(closeErr)
	}
	if err := syncRecoveryDirectory(dir); err != nil {
		return pendingUsageMarkerErr(err)
	}
	if err := usageBeginFault("dirsync"); err != nil {
		return pendingUsageMarkerErr(err)
	}
	return nil
}

func (s *Store) clearPendingUsageLocked(id string) error {
	if !validBackupID(id) {
		return nil
	} // Legacy/direct records never made a marker.
	familyRoot, dir, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer familyRoot.Close()
	if err := familyRoot.Remove(usagePendingPrefix + id); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return syncRecoveryDirectory(dir)
}

// CompleteUsageScope clears the wrapper marker when a compaction callback's
// actual streams have already been individually journaled (or no HTTP ran).
func (s *Store) CompleteUsageScope(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	return s.clearPendingUsageLocked(id)
}

func (s *Store) pendingUsageIDsLocked() (map[string]bool, error) {
	ids := map[string]bool{}
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return ids, nil
	}
	if err != nil {
		return nil, err
	}
	defer familyRoot.Close()
	f, err := familyRoot.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(100001)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if len(entries) > 100000 {
		return nil, fmt.Errorf("too many usage artifacts")
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), usagePendingPrefix) {
			continue
		}
		id := strings.TrimPrefix(e.Name(), usagePendingPrefix)
		if !validBackupID(id) {
			return nil, fmt.Errorf("invalid pending usage artifact")
		}
		st, err := e.Info()
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() || st.Size() != 0 {
			return nil, fmt.Errorf("invalid pending usage artifact")
		}
		ids[id] = true
	}
	return ids, nil
}
