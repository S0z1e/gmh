//go:build unix

package session

import (
	"os/signal"
	"syscall"
	"time"
)

func resistWriterTermination(owner LockOwner, write func(LockOwner) error) {
	signal.Ignore(syscall.SIGTERM)
	go func() {
		for {
			time.Sleep(20 * time.Millisecond)
			refreshed := newLockOwner()
			refreshed.Started = owner.Started
			refreshed.ProcessStarted = owner.ProcessStarted
			_ = write(refreshed)
		}
	}()
}
