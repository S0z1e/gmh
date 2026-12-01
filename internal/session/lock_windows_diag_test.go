//go:build windows

package session

import (
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestFormatLockOwnerAccessDeniedIsUnknown(t *testing.T) {
	dir := t.TempDir()
	f, err := os.OpenFile(dir+"\\owner.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	owner := newLockOwner()
	if err := writeLockOwner(f, owner); err != nil {
		t.Fatal(err)
	}
	orig := openWriterProcessFn
	t.Cleanup(func() { openWriterProcessFn = orig })
	openWriterProcessFn = func(pid, access int) (syscall.Handle, error) {
		if access == windowsProcessSynchronize {
			return 0, syscall.Errno(5) // ERROR_ACCESS_DENIED
		}
		return orig(pid, access)
	}
	got := formatLockOwner(f)
	if !strings.Contains(got, "status=unknown") || strings.Contains(got, "status=dead") {
		t.Fatalf("access denied formatted as %q", got)
	}

	openWriterProcessFn = func(pid, access int) (syscall.Handle, error) {
		if access == windowsProcessSynchronize {
			return 0, syscall.Errno(87) // ERROR_INVALID_PARAMETER: PID does not exist
		}
		return orig(pid, access)
	}
	got = formatLockOwner(f)
	if !strings.Contains(got, "status=dead") {
		t.Fatalf("missing pid formatted as %q", got)
	}
}
