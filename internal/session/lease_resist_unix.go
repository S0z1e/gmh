//go:build unix

package session

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func resistWriterTermination(owner LockOwner, write func(LockOwner) error) {
	// Install the handler before the helper says it is ready. Refreshing
	// earlier would let the initial check refuse the steal, and announcing
	// ready first can let SIGTERM arrive with no handler.
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	go func() {
		<-term
		signal.Stop(term)
		refreshed := newLockOwner()
		refreshed.Started = owner.Started
		refreshed.ProcessStarted = owner.ProcessStarted
		if err := write(refreshed); err != nil {
			fmt.Println("refresh-failed")
			return
		}
		fmt.Println("refreshed")
	}()
}
