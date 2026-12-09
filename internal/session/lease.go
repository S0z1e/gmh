package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"minimalharness/internal/workspace"
)

// heartbeatFailureReport receives a visible warning when the writer cannot
// refresh its lock heartbeat. Tests replace it; the default writes stderr.
var heartbeatFailureReport = func(msg string) {
	fmt.Fprintln(os.Stderr, msg)
}

// ErrSessionBusy reports a transcript already owned by another Store/process.
var ErrSessionBusy = fmt.Errorf("session is already open for writing")

// errWriterExited reports that the recorded owner had already exited when
// termination was attempted. The steal then waits for the OS lock.
var errWriterExited = fmt.Errorf("writer process has exited")

const (
	lockStaleTTL            = 90 * time.Second
	lockHeartbeatBackoffMax = 30 * time.Second
	heartbeatFailureMessage = "harness: writer lock heartbeat failed; retrying. This session can look stalled and become eligible for steal."
)

var (
	lockHeartbeatInterval   = 15 * time.Second
	lockHeartbeatBackoffMin = time.Second
	lockStealTermWait       = 2 * time.Second
	lockStealKillWait       = 2 * time.Second
)

// LockOwner describes the process holding a session writer lock.
type LockOwner struct {
	PID            int    `json:"pid"`
	Started        string `json:"started"`
	Heartbeat      string `json:"heartbeat,omitempty"`
	Host           string `json:"host,omitempty"`
	ProcessStarted string `json:"process_started,omitempty"`
}

// A heartbeat update can belong to the same lease. A new Started value
// identifies a new lease even if the same process reacquired it.
func (owner LockOwner) sameWriter(other LockOwner) bool {
	return owner.PID == other.PID && owner.Host == other.Host &&
		owner.ProcessStarted == other.ProcessStarted && owner.Started == other.Started
}

// Keep these files after Close/delete: unlinking a lock would let a second
// process lock a new inode while the first still owns the old one. Literal ID
// filenames preserve the session filesystem's case-alias semantics.
func acquireWriter(id string) (*os.File, error) {
	if err := ValidateSessionID(id); err != nil {
		return nil, err
	}
	return acquireWriterFile(id)
}

func acquireWriterFile(id string) (*os.File, error) {
	return acquireWriterLock(filepath.Join(Dir(), ".writers"), id, true)
}

func acquireWriterIn(dir, id string) (*os.File, error) {
	return acquireWriterLock(dir, id, false)
}

func acquireWriterLock(dir, id string, diagnostics bool) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, id+".lock")
	f, err := openWriterLease(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return nil, err
	}
	const maxAttempts = 3
	var lockErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lockErr = tryLockWriter(f)
		if lockErr == nil || !errors.Is(lockErr, ErrSessionBusy) {
			break
		}
		if attempt+1 < maxAttempts {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if lockErr != nil {
		var owner string
		if diagnostics && errors.Is(lockErr, ErrSessionBusy) {
			owner = formatLockOwner(f)
		}
		f.Close()
		if owner != "" {
			return nil, fmt.Errorf("session %q: %w (%s)", id, lockErr, owner)
		}
		return nil, fmt.Errorf("session %q: %w", id, lockErr)
	}
	if diagnostics {
		if err := writeLockOwner(f, newLockOwner()); err != nil {
			f.Close()
			return nil, fmt.Errorf("record writer lock owner: %w", err)
		}
	}
	return f, nil
}

func openWriterLease(path string, flags int) (*os.File, error) {
	if err := checkTranscriptPath(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, flags|metadataReadFlags, 0600)
	if err != nil {
		return nil, err
	}
	actual, statErr := f.Stat()
	named, nameErr := os.Lstat(path)
	if statErr != nil || nameErr != nil || !named.Mode().IsRegular() || !os.SameFile(actual, named) {
		f.Close()
		return nil, fmt.Errorf("session writer lease must be a regular, unaliased file")
	}
	if err := checkTranscriptLinks(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// startWriterHeartbeat periodically refreshes the lock owner's heartbeat until
// the returned stop function is called. The stop function waits for the
// goroutine to exit before returning so the caller can safely close f.
func startWriterHeartbeat(f *os.File) func() {
	if f == nil {
		return func() {}
	}
	owner, ok := parseLockOwner(f)
	if !ok || owner.PID != os.Getpid() {
		owner = newLockOwner()
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		runWriterHeartbeat(stop, f, owner)
	}()
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

// runWriterHeartbeat keeps refreshing until stop is closed. A write error is
// retried with backoff instead of ending the goroutine: one failed refresh
// must not make a live writer look stale after the TTL.
func runWriterHeartbeat(stop <-chan struct{}, f *os.File, owner LockOwner) {
	var (
		reported   bool
		failures   int
		retrying   bool
		backoff    = lockHeartbeatBackoffMin
		wait       = lockHeartbeatInterval
		refreshing = true
	)
	for {
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		err := writeLockOwnerFn(f, owner)
		if err == nil {
			failures = 0
			reported = false
			retrying = false
			backoff = lockHeartbeatBackoffMin
			wait = lockHeartbeatInterval
			refreshing = true
			continue
		}
		failures++
		if refreshing {
			retrying = true
			refreshing = false
		}
		if !reported {
			reported = true
			heartbeatFailureReport(heartbeatFailureMessage + ": " + err.Error())
		}
		if !retrying {
			continue
		}
		wait = heartbeatBackoff(failures, backoff)
		backoff = wait
	}
}

func heartbeatBackoff(failures int, current time.Duration) time.Duration {
	if failures <= 1 || current <= 0 {
		return lockHeartbeatBackoffMin
	}
	next := current * 2
	if next > lockHeartbeatBackoffMax || next <= 0 {
		return lockHeartbeatBackoffMax
	}
	return next
}

// StealSession takes a session's writer lease and reopens it as one handoff.
// The returned store already owns the lock, so another writer cannot enter
// between the steal and the resume. A live owner must be proven on this host
// and have a stale heartbeat before it is terminated.
func StealSession(id, root string, rebind bool) (*Store, error) {
	id, unlock, err := beginSteal(id, root, rebind)
	if err != nil {
		return nil, err
	}
	defer unlock()
	lease, err := claimWriterLease(id)
	if err != nil {
		return nil, err
	}
	// openLocked closes lease if it cannot finish the store. On success the
	// store owns it, so this function must not close it again.
	return openLocked(id, OpenOptions{Workspace: root, Existing: true, Rebind: rebind}, (*Store).replaceHeader, lease)
}

// StealWriterLock claims a busy lease and releases it again. It does not open
// the transcript. A later open can still race; callers that reopen must use
// StealSession so the lock never drops between the two steps.
func StealWriterLock(id, root string) error {
	id, unlock, err := beginSteal(id, root, false)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(filepath.Join(Dir(), ".writers", id+".lock")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	lease, err := claimWriterLease(id)
	if err != nil {
		return err
	}
	return lease.Close()
}

// beginSteal holds the management lock. The caller must call unlock, including
// when it returns an error only after the lock was taken; a non-nil unlock
// means the lock is held.
func beginSteal(id, root string, rebind bool) (string, func(), error) {
	if err := ValidateSessionID(id); err != nil {
		return "", nil, err
	}
	identity, err := workspace.Identify(root)
	if err != nil {
		return "", nil, err
	}
	unlock, err := lockManagement()
	if err != nil {
		return "", nil, err
	}
	id, err = prepareSteal(id, identity, rebind)
	if err != nil {
		unlock()
		return "", nil, err
	}
	return id, unlock, nil
}

func prepareSteal(id string, identity workspace.Identity, rebind bool) (string, error) {
	if _, err := recoverOperations(id); err != nil {
		return "", err
	}
	id, err := canonicalSessionID(id)
	if err != nil {
		return "", err
	}
	header, err := readArtifactHeader(filepath.Join(Dir(), id+".jsonl"))
	if err != nil {
		return "", err
	}
	if header != nil {
		if err := recoverOutputOperations(header.OutputID); err != nil {
			return "", fmt.Errorf("recover artifact family: %w", err)
		}
	}
	if !rebind {
		if err := checkBinding(header, identity, repositoryIdentity(identity.Path)); err != nil {
			return "", fmt.Errorf("session %q: %w", id, err)
		}
	}
	return id, nil
}

// claimWriterLease returns an open writer lease held by this process. The
// caller must keep it (or close it) ; dropping the file would release the lock.
func claimWriterLease(id string) (lease *os.File, err error) {
	path := filepath.Join(Dir(), ".writers", id+".lock")
	f, err := openWriterLease(path, os.O_RDWR)
	if os.IsNotExist(err) {
		acquired, err := acquireWriterFile(id)
		if err != nil {
			return nil, err
		}
		return acquired, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if lease == nil {
			f.Close()
		}
	}()
	if err := tryLockWriter(f); err == nil {
		if err := keepWriterLease(f); err != nil {
			return nil, err
		}
		return f, nil
	} else if !errors.Is(err, ErrSessionBusy) {
		return nil, err
	}
	owner, ok := parseLockOwner(f)
	if !ok || owner.PID <= 0 {
		return nil, fmt.Errorf("session %q: %w (cannot determine lock owner to steal)", id, ErrSessionBusy)
	}
	if owner.PID == os.Getpid() {
		return nil, fmt.Errorf("session %q: %w (already owned by current process pid=%d)", id, ErrSessionBusy, owner.PID)
	}
	localHost, _ := os.Hostname()
	if owner.Host != "" && (localHost == "" || owner.Host != localHost) {
		return nil, fmt.Errorf("session %q: %w (owned by remote host %q, current host %q; refusing to signal pid=%d)", id, ErrSessionBusy, owner.Host, localHost, owner.PID)
	}
	alive, proven, err := writerOwnership(owner)
	if err != nil {
		return afterWriterProcessError(f, id, owner, fmt.Errorf("cannot verify identity of recorded owner pid=%d: %w", owner.PID, err))
	}
	if !proven {
		return nil, fmt.Errorf("session %q: %w (cannot prove process identity of owner pid=%d; refusing to steal)", id, ErrSessionBusy, owner.PID)
	}
	if alive {
		if localHost == "" || owner.Host == "" || owner.Heartbeat == "" || owner.ProcessStarted == "" {
			return nil, fmt.Errorf("session %q: %w (cannot verify heartbeat and identity of owner pid=%d)", id, ErrSessionBusy, owner.PID)
		}
		if !lockOwnerStale(owner, time.Now()) {
			return nil, fmt.Errorf("session %q: %w (owner pid=%d is still active; refusing to steal)", id, ErrSessionBusy, owner.PID)
		}
		if err := tryLockWriter(f); err == nil {
			if err := keepWriterLease(f); err != nil {
				return nil, err
			}
			return f, nil
		} else if !errors.Is(err, ErrSessionBusy) {
			return nil, err
		}
		if latest, ok := parseLockOwner(f); !ok || latest != owner {
			return nil, fmt.Errorf("session %q: %w (lock owner or heartbeat changed)", id, ErrSessionBusy)
		}
		if err := terminateWriterProcess(owner); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, errWriterExited) {
			return afterWriterProcessError(f, id, owner, fmt.Errorf("cannot terminate verified stalled owner pid=%d: %w", owner.PID, err))
		}
		if lease, ok, err := waitForWriterLease(f, lockStealTermWait); err != nil {
			return nil, err
		} else if ok {
			return lease, nil
		}
		// A stopped process ignores SIGTERM. Re-read the lease before SIGKILL:
		// the owner may have caught SIGTERM and refreshed a still-stale heartbeat.
		if err := tryLockWriter(f); err == nil {
			if err := keepWriterLease(f); err != nil {
				return nil, err
			}
			return f, nil
		} else if !errors.Is(err, ErrSessionBusy) {
			return nil, err
		}
		latest, ok := parseLockOwner(f)
		if !ok || !owner.sameWriter(latest) {
			return nil, fmt.Errorf("session %q: %w (lock owner or heartbeat changed)", id, ErrSessionBusy)
		}
		if !lockOwnerStale(latest, time.Now()) {
			return nil, fmt.Errorf("session %q: %w (owner pid=%d is still active; refusing to steal)", id, ErrSessionBusy, owner.PID)
		}
		if err := escalateWriterProcess(latest); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, errWriterExited) {
			return nil, fmt.Errorf("session %q: %w (cannot terminate stalled owner pid=%d: %v)", id, ErrSessionBusy, owner.PID, err)
		}
	}
	if lease, ok, err := waitForWriterLease(f, lockStealKillWait); err != nil {
		return nil, err
	} else if ok {
		return lease, nil
	}
	return nil, fmt.Errorf("session %q: %w (timed out waiting for the kernel writer lock). Retry resume after the current writer closes", id, ErrSessionBusy)
}

// After a Windows access denial the recorded process may independently exit.
// Only retry the kernel lock: the denial never authorizes another signal.
func afterWriterProcessError(f *os.File, id string, owner LockOwner, cause error) (*os.File, error) {
	if runtime.GOOS != "windows" || !errors.Is(cause, os.ErrPermission) {
		return nil, fmt.Errorf("session %q: %w (%v)", id, ErrSessionBusy, cause)
	}
	lease, acquired, err := waitForWriterLease(f, lockStealTermWait)
	if err != nil {
		return nil, fmt.Errorf("session %q: %v (waiting for the kernel writer lock: %w)", id, cause, err)
	}
	if acquired {
		return lease, nil
	}
	refusal := fmt.Errorf("session %q: %w (%w)", id, ErrSessionBusy, cause)
	if latest, ok := parseLockOwner(f); ok && !owner.sameWriter(latest) {
		return nil, fmt.Errorf("%w. The writer record changed to pid=%d while waiting for the kernel lock. Retry resume after the current writer closes", refusal, latest.PID)
	}
	return nil, fmt.Errorf("%w. The kernel writer lock is still held. Close the session from the owning Windows account, then retry resume", refusal)
}

// waitForWriterLease polls until the OS lock is free or the deadline passes.
// A non-busy error is returned immediately. On success the lease is recorded
// as owned by this process.
func waitForWriterLease(f *os.File, timeout time.Duration) (*os.File, bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		if err := tryLockWriter(f); err == nil {
			if err := keepWriterLease(f); err != nil {
				return nil, false, err
			}
			return f, true, nil
		} else if !errors.Is(err, ErrSessionBusy) {
			return nil, false, err
		}
		if !time.Now().Before(deadline) {
			return nil, false, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func keepWriterLease(f *os.File) error {
	if err := writeLockOwner(f, newLockOwner()); err != nil {
		return fmt.Errorf("record writer lock owner: %w", err)
	}
	return nil
}

func writerProcessIdentityOrEmpty(pid int) string {
	identity, err := writerProcessIdentity(pid)
	if err != nil {
		return ""
	}
	return identity
}

func newLockOwner() LockOwner {
	host, _ := os.Hostname()
	pid := os.Getpid()
	return LockOwner{
		PID: pid, Host: host, Started: time.Now().UTC().Format(time.RFC3339Nano),
		ProcessStarted: writerProcessIdentityOrEmpty(pid),
	}
}

// writeLockOwnerFn is the heartbeat's write. Tests replace it to inject
// one failure without stopping later refreshes.
var writeLockOwnerFn = writeLockOwner

func writeLockOwner(f *os.File, owner LockOwner) error {
	owner.Heartbeat = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(owner)
	if err != nil {
		return err
	}
	return writeLockOwnerData(f, data)
}

func writeLockOwnerData(f *os.File, data []byte) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	// Reserve byte zero for the Windows writer lease so diagnostics can
	// read the record starting immediately after the locked byte.
	_, err := f.Write(append(append([]byte{'\n'}, data...), '\n'))
	return err
}

func parseLockOwner(f *os.File) (LockOwner, bool) {
	raw := readLockOwner(f)
	if raw == "" {
		return LockOwner{}, false
	}
	var owner LockOwner
	if json.Unmarshal([]byte(raw), &owner) == nil && owner.PID > 0 {
		return owner, true
	}
	// Legacy format: "pid=123 started=2026-..."
	var pid int
	var started string
	if _, err := fmt.Sscanf(raw, "pid=%d started=%s", &pid, &started); err == nil && pid > 0 {
		return LockOwner{PID: pid, Started: started}, true
	}
	return LockOwner{}, false
}

func lockOwnerStale(owner LockOwner, now time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, owner.Heartbeat)
	if err != nil {
		return false
	}
	return now.Sub(t) > lockStaleTTL
}

func formatLockOwner(f *os.File) string {
	owner, ok := parseLockOwner(f)
	if !ok {
		return readLockOwner(f)
	}
	status := "dead"
	alive, unknown := processAliveStatus(owner.PID)
	switch {
	case unknown:
		status = "unknown"
	case alive:
		status = "alive"
		if lockOwnerStale(owner, time.Now()) {
			status = "stalled"
		}
	}
	parts := []string{fmt.Sprintf("pid=%d", owner.PID), "status=" + status}
	if owner.Started != "" {
		parts = append(parts, "started="+owner.Started)
	}
	if owner.Heartbeat != "" {
		parts = append(parts, "heartbeat="+owner.Heartbeat)
	}
	return strings.Join(parts, " ")
}

func readLockOwner(f *os.File) string {
	if _, err := f.Seek(lockOwnerReadOffset, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, 512))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Owns reports whether this Store already holds the writer lease for id,
// including a case alias on filesystems that resolve it to the same file.
func (s *Store) Owns(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.file == nil || ValidateSessionID(id) != nil {
		return false
	}
	current, err := s.file.Stat()
	if err != nil {
		return false
	}
	target, err := os.Stat(filepath.Join(Dir(), id+".jsonl"))
	return err == nil && os.SameFile(current, target)
}

// Aliased transcript files cannot have independent name leases. Only harness-
// owned regular files with one link may be opened for writing; Load stays read-only.
func checkTranscriptPath(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("session transcript must be a regular file without symlinks")
	}
	return nil
}
