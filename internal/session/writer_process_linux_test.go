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
	// A pre-boot-id record is only the start ticks. Both a tick match and a
	// tick mismatch stay unproven while this PID exists, so neither is
	// signalled or treated as a dead owner.
	for _, recorded := range []string{ticks, ticks + "1"} {
		alive, proven, err = writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: recorded})
		if err != nil || alive || proven {
			t.Fatalf("legacy identity %q = alive %v proven %v err %v", recorded, alive, proven, err)
		}
	}
	alive, proven, err = writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: "not-these-ticks"})
	if err != nil || alive || !proven {
		t.Fatalf("malformed identity = alive %v proven %v err %v", alive, proven, err)
	}
	alive, proven, err = writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: "other-boot:" + ticks})
	if err != nil || alive || !proven {
		t.Fatalf("boot-id mismatch = alive %v proven %v err %v", alive, proven, err)
	}
}
