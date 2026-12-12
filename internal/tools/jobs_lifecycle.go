package tools

import (
	"context"
	"errors"
)

var ErrExecutorClosed = errors.New("bash executor is closed")

type bashRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// beginBashRun registers an active bash execution so CloseJobs can cancel and
// wait for it cleanly before shutdown.
func (e *Executor) beginBashRun(ctx context.Context) (context.Context, func(), error) {
	e.jobsMu.Lock()
	defer e.jobsMu.Unlock()
	if e.jobsClosed {
		return nil, nil, ErrExecutorClosed
	}
	ctx, cancel := context.WithCancelCause(ctx)
	run := &bashRun{cancel: func() { cancel(ErrExecutorClosed) }, done: make(chan struct{})}
	if e.activeBash == nil {
		e.activeBash = make(map[*bashRun]struct{})
	}
	e.activeBash[run] = struct{}{}
	finish := func() {
		cancel(context.Canceled)
		e.jobsMu.Lock()
		delete(e.activeBash, run)
		close(run.done)
		e.jobsMu.Unlock()
	}
	return ctx, finish, nil
}

// SessionJobs returns an existing session's jobs without selecting that session.
func (e *Executor) SessionJobs(id string) []*Job {
	e.jobsMu.Lock()
	defer e.jobsMu.Unlock()
	registry := e.sessionJobs[id]
	if id == e.sessionID {
		registry = e.jobs
	}
	if registry == nil {
		return nil
	}
	return registry.List()
}

// CloseJobs prevents new Bash runs, cancels all running commands and background
// jobs, and waits within ctx for their process groups to exit.
func (e *Executor) CloseJobs(ctx context.Context) error {
	e.jobsMu.Lock()
	e.jobsClosed = true
	registries := map[*JobRegistry]bool{}
	if e.jobs != nil {
		registries[e.jobs] = true
	}
	for _, r := range e.sessionJobs {
		if r != nil {
			registries[r] = true
		}
	}
	var jobs []*Job
	for r := range registries {
		jobs = append(jobs, r.List()...)
	}
	var runs []*bashRun
	for run := range e.activeBash {
		runs = append(runs, run)
	}
	e.jobsMu.Unlock()

	for _, job := range jobs {
		job.Cancel()
	}
	for _, run := range runs {
		run.cancel()
	}
	for _, run := range runs {
		select {
		case <-run.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, job := range jobs {
		select {
		case <-job.Done():
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
