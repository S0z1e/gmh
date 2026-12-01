//go:build unix

package session

import (
	"os"
	"os/signal"
	"syscall"
	"time"
)

func resistWriterTermination(owner LockOwner, write func(LockOwner) error) {
	// Stay stale until SIGTERM arrives. Refreshing earlier would let the
	// initial check refuse the steal before the post-SIGTERM revalidation.
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	go func() {
		<-term
		signal.Stop(term)
		for {
			refreshed := newLockOwner()
			refreshed.Started = owner.Started
			refreshed.ProcessStarted = owner.ProcessStarted
			_ = write(refreshed)
			time.Sleep(20 * time.Millisecond)
		}
	}()
}
