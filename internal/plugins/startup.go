package plugins

import (
	"context"
	"fmt"
	"os"
	"time"
)

const (
	discoveryTimeout = 15 * time.Second
	maxInitialLoads  = 4
)

var (
	errDiscoveryTimeout = fmt.Errorf("plugin discovery reached its %s total deadline: %w", discoveryTimeout, context.DeadlineExceeded)
	errInitialTimeout   = fmt.Errorf("initial load timed out after %s: %w", initialLoadTimeout, context.DeadlineExceeded)
	errInitialCapacity  = fmt.Errorf("all %d plugin initialization slots are in use", maxInitialLoads)

	// A blocked initializer keeps its slot across Setup calls. Directory
	// scans have a separate allowance so a later Setup can still list each
	// skipped plugin when all initializer slots are occupied.
	initialSlots = make(chan struct{}, maxInitialLoads)
	scanSlots    = make(chan struct{}, maxInitialLoads)

	// Tests can hold a completed candidate before it hands back its registrations.
	initializeAtStartup = loadOne
)

// A result and a timer may become ready together. At or past the deadline,
// wait for the timer's cause even if the scheduler delivered the result first.
func startupCause(ctx context.Context) error {
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		<-ctx.Done()
	}
	return context.Cause(ctx)
}

func readStartupDir(ctx context.Context, dir string) ([]os.DirEntry, error) {
	select {
	case scanSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	type listing struct {
		entries []os.DirEntry
		err     error
	}
	done := make(chan listing, 1)
	go func() {
		result := listing{err: startupCause(ctx)}
		if result.err == nil {
			result.entries, result.err = os.ReadDir(dir)
		}
		<-scanSlots
		done <- result
	}()
	select {
	case result := <-done:
		return result.entries, result.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func loadInitial(ctx context.Context, dir string, manifestOnly bool) loadResult {
	if err := startupCause(ctx); err != nil {
		return loadResult{err: err}
	}
	select {
	case initialSlots <- struct{}{}:
	default:
		return loadResult{err: errInitialCapacity}
	}
	// Keep the discovery (or caller) cause when its deadline comes first.
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > initialLoadTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, initialLoadTimeout, errInitialTimeout)
		defer cancel()
	}
	done := make(chan loadResult)
	go func() {
		result := loadResult{err: startupCause(ctx)}
		if result.err == nil {
			if manifestOnly {
				result.manifest, result.err = readManifest(dir)
			} else {
				// The candidate can reach the live registry only after acceptance.
				result = initializeAtStartup(ctx, nil, dir)
			}
		}
		select {
		case done <- result: // The receiver now owns the result and the slot.
		case <-ctx.Done():
			result.discard()
			<-initialSlots
		}
	}()
	select {
	case result := <-done:
		defer func() { <-initialSlots }()
		if err := startupCause(ctx); err != nil {
			result.discard()
			return loadResult{err: err}
		}
		return result
	case <-ctx.Done():
		return loadResult{err: context.Cause(ctx)}
	}
}

func (result loadResult) discard() {
	if result.plugin != nil {
		closeRuntime(result.plugin.rt)
	}
}
