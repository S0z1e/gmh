package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"minimalharness/internal/agent"
	"minimalharness/internal/session"
)

// SetBeforeSessionRelease installs a one-shot hook for the next session
// handoff. The caller clears it. fn runs only when the previous writer is
// about to be released for a different session.
func (a *App) SetBeforeSessionRelease(fn func(oldID, newID string)) {
	if a == nil {
		return
	}
	a.beforeSessionRelease = fn
}

// HoldStore keeps store open beside the current session, the same way an
// undelivered background job does.
func (a *App) HoldStore(store *session.Store) {
	if a == nil || store == nil {
		return
	}
	a.orphansMu.Lock()
	defer a.orphansMu.Unlock()
	if a.retainedStores == nil {
		a.retainedStores = map[*session.Store]struct{}{}
	}
	a.retainedStores[store] = struct{}{}
}

func (a *App) releasePreviousSession(old *session.Store, newID string) {
	if a.beforeSessionRelease != nil && old != nil && old.ID != "" && old.ID != newID {
		a.beforeSessionRelease(old.ID, newID)
	}
	a.retainOrClose(old)
}

func (a *App) retainOrClose(store *session.Store) {
	if store == nil {
		return
	}
	if a.Cfg != nil && a.Cfg.Exec != nil {
		for _, job := range a.Cfg.Exec.SessionJobs(store.ID) {
			if !job.Delivered() {
				a.orphansMu.Lock()
				if a.retainedStores == nil {
					a.retainedStores = make(map[*session.Store]struct{})
				}
				a.retainedStores[store] = struct{}{}
				a.orphansMu.Unlock()
				return
			}
		}
	}
	_ = store.Close()
}

// VisitRetained calls fn for each store this process still holds beside the
// current one. fn must not switch or close sessions.
func (a *App) VisitRetained(fn func(*session.Store)) {
	if a == nil || fn == nil {
		return
	}
	a.orphansMu.Lock()
	defer a.orphansMu.Unlock()
	for store := range a.retainedStores {
		fn(store)
	}
}

// Close stops commands and saves finished results to their original sessions
// before releasing writers. Call after the active Runner has stopped. Failed
// saves retain their writers and undelivered results for a later retry.
func (a *App) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return a.CloseContext(ctx)
}

func (a *App) CloseContext(ctx context.Context) error {
	var cleanupErr error
	if a.Cfg != nil && a.Cfg.Exec != nil {
		cleanupErr = a.Cfg.Exec.CloseJobs(ctx)
	}
	closeErr := cleanupErr
	stores := map[*session.Store]bool{}
	a.orphansMu.Lock()
	if a.Store != nil {
		stores[a.Store] = true
	}
	for store := range a.retainedStores {
		stores[store] = true
	}
	a.orphansMu.Unlock()
	for store := range stores {
		unfinished := false
		if a.Cfg != nil && a.Cfg.Exec != nil {
			jobs := a.Cfg.Exec.SessionJobs(store.ID)
			if err := agent.SaveJobResults(store, jobs); err != nil {
				closeErr = errors.Join(closeErr, fmt.Errorf("save session %s jobs: %w", store.ID, err))
				continue
			}
			for _, job := range jobs {
				if !job.Delivered() {
					unfinished = true
				}
			}
		}
		// Raw synchronous runs have no session registry entry. Until
		// cleanup succeeds, conservatively retain all writer leases.
		if unfinished || cleanupErr != nil {
			continue
		}
		closeErr = errors.Join(closeErr, store.Close())
		a.orphansMu.Lock()
		delete(a.retainedStores, store)
		a.orphansMu.Unlock()
	}
	return closeErr
}
