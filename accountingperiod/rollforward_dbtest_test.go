//go:build dbtest

package accountingperiod

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/journal"
)

func TestRollForward_GeneratesTheNextYearOnce(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	freshCalendar(t, pool)
	setupCalendarYear(t, pool)
	jan4, today := day(2027, 1, 4), day(2026, 12, 4)
	years := func() (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM fiscal_year`).Scan(&n))
		return n
	}
	roll := func() {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		require.NoError(t, rollForward(ctx, tx, jan4, today, 0))
		require.NoError(t, tx.Commit(ctx))
	}

	require.ErrorIs(t, journal.CheckPeriodOpen(ctx, pool, jan4), journal.ErrNoAccountingPeriod)
	roll()
	assert.NoError(t, journal.CheckPeriodOpen(ctx, pool, jan4))
	assert.Equal(t, 2, years())
	roll()
	assert.Equal(t, 2, years(), "a second posting must not add another year")
}

func TestRollForward_LeavesATenantWithoutACalendarAlone(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	freshCalendar(t, pool)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, rollForward(ctx, tx, day(2027, 1, 4), day(2026, 12, 4), 0))
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT COUNT(*) FROM fiscal_year`).Scan(&n))
	assert.Zero(t, n)
}
