//go:build unix

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestSecondInterruptDuringStartupTerminates(t *testing.T) {
	const firstInterrupt = "first interrupt cancelled startup"
	if os.Getenv("VELORAX_STARTUP_INTERRUPT_CHILD") == "1" {
		ctx, stop := StartupInterruptContext()
		defer stop()
		interrupt := func() {
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
		}
		interrupt()
		<-ctx.Done()
		fmt.Println(firstInterrupt)
		interrupt()
		select {} // Setup may still be blocked in non-cancellable I/O.
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecondInterruptDuringStartupTerminates$")
	cmd.Env = append(os.Environ(), "VELORAX_STARTUP_INTERRUPT_CHILD=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT ||
		!bytes.Contains(out, []byte(firstInterrupt)) {
		t.Fatalf("expected termination by second SIGINT, got %v (timeout: %v)\n%s", err, ctx.Err(), out)
	}
}
