//go:build linux

package session

import (
	"os"
	"strings"
	"testing"
)

func TestLinuxWriterIdentityIncludesBootID(t *testing.T) {
	self, err := writerProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	boot, err := linuxWriterBootID()
	if err != nil || boot == "" {
		t.Fatalf("boot id = %q err %v", boot, err)
	}
	prefix, ticks, ok := strings.Cut(self, ":")
	if !ok || prefix != boot || ticks == "" {
		t.Fatalf("identity = %q, want %s:<start>", self, boot)
	}
	alive, proven, err := writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: self})
	if err != nil || !alive || !proven {
		t.Fatalf("self ownership = alive %v proven %v err %v", alive, proven, err)
	}
	// A pre-boot-id record is only the start ticks. Matching ticks identify
	// the upgrade case, but the owner stays unproven so it is not signalled.
	alive, proven, err = writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: ticks})
	if err != nil || alive || proven {
		t.Fatalf("legacy identity = alive %v proven %v err %v", alive, proven, err)
	}
	alive, proven, err = writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: "not-these-ticks"})
	if err != nil || alive || !proven {
		t.Fatalf("mismatched identity = alive %v proven %v err %v", alive, proven, err)
	}
}
