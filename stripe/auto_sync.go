package stripe

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/safego"
)

const (
	// triggerDelay lets a burst of saves become one run.
	triggerDelay = 2 * time.Second
	// triggerRunTimeout bounds one run of up to maxLinksPerRun invoices.
	triggerRunTimeout = 5 * time.Minute
)

// AutoSyncTrigger brings payment links up to date shortly after an invoice, payment or
// credit memo changes. Calls for the same tenant database are coalesced, and the work
// happens in the background so it never slows the save. This is ramp.AutoSyncTrigger
// with Stripe's run.
type AutoSyncTrigger struct {
	ctx    context.Context
	cancel context.CancelFunc
	run    func(ctx context.Context, pool *pgxpool.Pool) error
	delay  time.Duration

	mu     sync.Mutex
	active map[*pgxpool.Pool]*triggerState
	wg     sync.WaitGroup
}

// triggerState is one tenant's pending work; again means "run once more after this one".
type triggerState struct{ again bool }

// NewAutoSyncTrigger builds a trigger that updates links through svc. Stop it at shutdown.
func NewAutoSyncTrigger(svc *Service) *AutoSyncTrigger {
	return newAutoSyncTrigger(svc.SyncPending, triggerDelay)
}

func newAutoSyncTrigger(run func(context.Context, *pgxpool.Pool) error, delay time.Duration) *AutoSyncTrigger {
	ctx, cancel := context.WithCancel(context.Background())
	return &AutoSyncTrigger{ctx: ctx, cancel: cancel, run: run, delay: delay, active: map[*pgxpool.Pool]*triggerState{}}
}

// Trigger asks for a push of the tenant database behind pool. A nil trigger ignores it.
func (a *AutoSyncTrigger) Trigger(pool *pgxpool.Pool) {
	if a == nil || pool == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if st, ok := a.active[pool]; ok {
		st.again = true
		return
	}
	st := &triggerState{}
	a.active[pool] = st
	a.wg.Add(1)
	safego.Go(a.ctx, "stripe.auto_sync", func() {
		defer a.wg.Done()
		a.loop(pool, st)
	})
}

// loop waits, pushes, and repeats while changes arrived during the run.
func (a *AutoSyncTrigger) loop(pool *pgxpool.Pool, st *triggerState) {
	for {
		select {
		case <-a.ctx.Done():
			a.finish(pool)
			return
		case <-time.After(a.delay):
		}
		a.mu.Lock()
		st.again = false
		a.mu.Unlock()

		ctx, cancel := context.WithTimeout(a.ctx, triggerRunTimeout)
		if err := a.run(ctx, pool); err != nil {
			slog.Warn("stripe triggered sync failed", "err", err)
		}
		cancel()

		a.mu.Lock()
		if !st.again {
			delete(a.active, pool)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
	}
}

func (a *AutoSyncTrigger) finish(pool *pgxpool.Pool) {
	a.mu.Lock()
	delete(a.active, pool)
	a.mu.Unlock()
}

// Stop cancels waiting pushes and blocks until running ones have exited.
func (a *AutoSyncTrigger) Stop() {
	a.cancel()
	a.wg.Wait()
}

// NewAutoSyncTriggerFor builds a trigger that runs run instead of this package's own
// sync, so one trigger can bring every pay-online provider's links up to date.
func NewAutoSyncTriggerFor(run func(context.Context, *pgxpool.Pool) error) *AutoSyncTrigger {
	return newAutoSyncTrigger(run, triggerDelay)
}
