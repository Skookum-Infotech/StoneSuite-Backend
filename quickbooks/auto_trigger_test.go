package quickbooks

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
)

const testWait = 2 * time.Second

func TestTriggerCoalescesABurstIntoOneRun(t *testing.T) {
	var runs atomic.Int32
	done := make(chan struct{}, 4)
	a := newAutoSyncTrigger(func(context.Context, *pgxpool.Pool) error {
		runs.Add(1)
		done <- struct{}{}
		return nil
	}, 20*time.Millisecond)
	defer a.Stop()

	pool := &pgxpool.Pool{} // used only as a map key
	for i := 0; i < 5; i++ {
		a.Trigger(pool)
	}
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("sync never ran")
	}
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 1, runs.Load(), "five quick triggers should become one sync")
}

func TestTriggerDuringARunSchedulesOneMore(t *testing.T) {
	var runs atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	a := newAutoSyncTrigger(func(context.Context, *pgxpool.Pool) error {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}, 10*time.Millisecond)
	defer a.Stop()

	pool := &pgxpool.Pool{}
	a.Trigger(pool)
	select {
	case <-started:
	case <-time.After(testWait):
		t.Fatal("sync never started")
	}
	a.Trigger(pool) // a change lands while the first sync is running
	close(release)

	assert.Eventually(t, func() bool { return runs.Load() == 2 }, testWait, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 2, runs.Load())
}

func TestTriggerKeepsTenantsApart(t *testing.T) {
	var runs atomic.Int32
	a := newAutoSyncTrigger(func(context.Context, *pgxpool.Pool) error { runs.Add(1); return nil }, 10*time.Millisecond)
	defer a.Stop()
	a.Trigger(&pgxpool.Pool{})
	a.Trigger(&pgxpool.Pool{})
	assert.Eventually(t, func() bool { return runs.Load() == 2 }, testWait, 10*time.Millisecond)
}

func TestStopCancelsAWaitingSync(t *testing.T) {
	var runs atomic.Int32
	a := newAutoSyncTrigger(func(context.Context, *pgxpool.Pool) error { runs.Add(1); return nil }, time.Hour)
	a.Trigger(&pgxpool.Pool{})
	a.Stop() // must return, not wait out the hour
	assert.EqualValues(t, 0, runs.Load())
	assert.Empty(t, a.active)
}
