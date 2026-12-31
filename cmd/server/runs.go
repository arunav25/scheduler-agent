package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arunav25/scheduler-agent/internal/agent"
	"github.com/arunav25/scheduler-agent/internal/store"
)

// manager owns the background runs. A run is driven on the manager's own
// context, so a client that disconnects never cancels it. At most cap runs are
// driven at once, because each holds database connections.
type manager struct {
	agent    *agent.Agent
	store    *store.Store
	log      *slog.Logger
	hasModel bool

	slots    chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	sweeping atomic.Bool
}

func newManager(ctx context.Context, a *agent.Agent, st *store.Store, log *slog.Logger, hasModel bool, maxRuns int) *manager {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &manager{agent: a, store: st, log: log, hasModel: hasModel,
		slots: make(chan struct{}, maxRuns), ctx: runCtx, cancel: cancel}
}

// Reserve takes a run slot without waiting. The caller must call release or
// pass it to Go.
func (m *manager) Reserve() (release func(), ok bool) {
	select {
	case m.slots <- struct{}{}:
		return func() { <-m.slots }, true
	default:
		return nil, false
	}
}

// Go drives a started run in the background and frees the slot and the run
// lock at the end. A panic is logged, and the run stays running for the next
// sweep.
func (m *manager) Go(release func(), s *agent.Started) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer release()
		defer s.Release()
		defer m.recoverPanic()
		m.drive(func() (agent.Outcome, error) { return s.Drive(m.ctx) })
	}()
}

func (m *manager) recoverPanic() {
	if p := recover(); p != nil {
		m.log.Error("run panicked", "panic", true)
	}
}

func (m *manager) drive(fn func() (agent.Outcome, error)) {
	out, err := fn()
	switch {
	case err == nil:
		m.log.Info("run finished", "run", out.RunID, "status", string(out.Status))
	case errors.Is(err, agent.ErrRunBusy), m.ctx.Err() != nil:
		// Another caller drives it, or the server stops: the next start resumes.
	default:
		m.log.Warn("run failed", "error_kind", "drive")
	}
}

// Kick starts a sweep in the background unless one is running.
func (m *manager) Kick() {
	if !m.sweeping.CompareAndSwap(false, true) {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.sweeping.Store(false)
		defer m.recoverPanic()
		m.Sweep(m.ctx)
	}()
}

// Sweep finishes approved drafts whose write is not confirmed, then resumes
// every running run that nobody drives. A run waiting for the user is left
// alone. Without a model it only finishes drafts.
func (m *manager) Sweep(ctx context.Context) {
	if err := m.agent.Recover(ctx); err != nil && ctx.Err() == nil {
		m.log.Warn("recover failed", "error_kind", "recover")
	}
	if !m.hasModel {
		return
	}
	runs, err := m.store.RunningRuns(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("list running runs failed", "error_kind", "store")
		}
		return
	}
	for _, run := range runs {
		select { // wait for a slot, so a restart cannot take every connection
		case m.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer func() { <-m.slots }()
			defer m.recoverPanic()
			m.drive(func() (agent.Outcome, error) { return m.agent.Resume(m.ctx, run) })
		}()
	}
}

// Loop sweeps now and then every interval until ctx ends.
func (m *manager) Loop(ctx context.Context, every time.Duration) {
	m.Kick()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			m.Kick()
		case <-ctx.Done():
			return
		}
	}
}

// Shutdown cancels the runs and waits for them until ctx ends. Interrupted
// runs stay running and resume at the next start.
func (m *manager) Shutdown(ctx context.Context) {
	m.cancel()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		m.log.Warn("runs did not stop within the grace period")
	}
}
