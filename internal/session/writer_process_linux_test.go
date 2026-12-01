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
	// A pre-boot-id record is only the start ticks. It must not prove the
	// current task, or a reboot could match a recycled start time.
	alive, proven, err = writerOwnership(LockOwner{PID: os.Getpid(), ProcessStarted: ticks})
	if err != nil || alive || !proven {
		t.Fatalf("legacy identity = alive %v proven %v err %v", alive, proven, err)
	}
}
