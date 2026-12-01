//go:build darwin

package session

import (
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDarwinSignalsRecheckIdentity(t *testing.T) {
	self, err := writerProcessIdentity(os.Getpid())
	if err != nil || !strings.Contains(self, ":") {
		t.Fatalf("self identity = %q err %v", self, err)
	}
	owner := LockOwner{PID: os.Getpid(), ProcessStarted: "0:0"}
	if err := signalVerifiedDarwinWriter(owner, unix.SIGCONT); err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("mismatched SIGCONT = %v", err)
	}
	if err := signalVerifiedDarwinWriter(owner, unix.SIGTERM); err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("mismatched SIGTERM = %v", err)
	}
	if err := signalVerifiedDarwinWriter(owner, unix.SIGKILL); err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("mismatched SIGKILL = %v", err)
	}
	missing := LockOwner{PID: 1<<30 - 1, ProcessStarted: self}
	if err := signalVerifiedDarwinWriter(missing, unix.SIGTERM); err != nil && !errors.Is(err, errWriterExited) {
		t.Fatalf("missing pid = %v", err)
	}
}
