//go:build dbtest

package vendorcredit

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/dbtestutil"
	"stonesuite-backend/glpost"
	"stonesuite-backend/reports"
)

const ledgerDelta = 0.005

// plExpenses is the Profit & Loss expense total over all time.
func plExpenses(t *testing.T, pool *pgxpool.Pool) float64 {
	t.Helper()
	pl, err := reports.ProfitAndLoss(context.Background(), pool, time.Time{}, time.Time{})
	require.NoError(t, err)
	return pl.Expenses
}

func draftCredit(t *testing.T, pool *pgxpool.Pool) *VendorCredit {
	t.Helper()
	vc, err := Create(context.Background(), pool, CreateVendorCreditInput{
		VendorUUID: seedVendor(t, pool), Reason: "Returned goods", Amount: 100,
	}, 1)
	require.NoError(t, err)
	return vc
}

func assertEntries(t *testing.T, pool *pgxpool.Pool, uuid string, wantLive, wantReversals int) {
	t.Helper()
	live, reversals := dbtestutil.LedgerEntries(t, pool, glpost.SourceVendorCredit, uuid)
	assert.Equal(t, wantLive, live, "live entries")
	assert.Equal(t, wantReversals, reversals, "reversal entries")
}

func TestLedger_ApprovedCreditReducesProfitAndLossExpenses(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	before := plExpenses(t, pool)

	vc := draftCredit(t, pool)
	assertEntries(t, pool, vc.ID, 0, 0)

	_, err := Transition(ctx, pool, vc.ID, "APPV", 1)
	require.NoError(t, err)
	assertEntries(t, pool, vc.ID, 1, 0)

	lines := dbtestutil.EntryLines(t, pool, glpost.SourceVendorCredit, vc.ID)
	assert.InDelta(t, 100, lines[glpost.SlotAP], ledgerDelta)
	assert.InDelta(t, -100, lines[glpost.SlotCOGS], ledgerDelta)
	assert.InDelta(t, -100, plExpenses(t, pool)-before, ledgerDelta)
}

func TestLedger_ApproverSignOffPostsTheCredit(t *testing.T) {
	pool := testPool(t)
	configureApprover(t, pool)
	vc := draftCredit(t, pool)

	_, err := Approve(context.Background(), pool, vc.ID, 1, false)
	require.NoError(t, err)
	assertEntries(t, pool, vc.ID, 1, 0)
}

func TestLedger_VoidOrDeleteReversesTheCredit(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	tests := []struct {
		name string
		undo func(id string) error
	}{
		{"void", func(id string) error { _, err := Transition(ctx, pool, id, "VOID", 1); return err }},
		{"delete while approved", func(id string) error { return SoftDelete(ctx, pool, id, 1) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := plExpenses(t, pool)
			vc := draftCredit(t, pool)
			_, err := Transition(ctx, pool, vc.ID, "APPV", 1)
			require.NoError(t, err)

			require.NoError(t, tt.undo(vc.ID))
			assertEntries(t, pool, vc.ID, 1, 1)
			assert.InDelta(t, 0, plExpenses(t, pool)-before, ledgerDelta)
		})
	}
}
