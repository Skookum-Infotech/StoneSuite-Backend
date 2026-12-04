//go:build dbtest

package creditmemo

import (
	"context"
	"errors"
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

// plIncome is the Profit & Loss income over all time.
func plIncome(t *testing.T, pool *pgxpool.Pool) float64 {
	t.Helper()
	pl, err := reports.ProfitAndLoss(context.Background(), pool, time.Time{}, time.Time{})
	require.NoError(t, err)
	return pl.Income
}

// draftMemo creates a Draft credit memo for 100 plus 10% sales tax.
func draftMemo(t *testing.T, pool *pgxpool.Pool) *CreditMemo {
	t.Helper()
	cm, err := Create(context.Background(), pool, CreateCreditMemoInput{
		CustomerUUID: seedCustomer(t, pool), Amount: 100, SalesTaxPercent: 10,
	}, 1)
	require.NoError(t, err)
	return cm
}

func assertEntries(t *testing.T, pool *pgxpool.Pool, uuid string, wantLive, wantReversals int) {
	t.Helper()
	live, reversals := dbtestutil.LedgerEntries(t, pool, glpost.SourceCreditMemo, uuid)
	assert.Equal(t, wantLive, live, "live entries")
	assert.Equal(t, wantReversals, reversals, "reversal entries")
}

func TestLedger_ApprovedMemoReducesProfitAndLossIncome(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	before := plIncome(t, pool)

	cm := draftMemo(t, pool)
	assertEntries(t, pool, cm.ID, 0, 0)

	_, err := Transition(ctx, pool, cm.ID, "APPV", 1)
	require.NoError(t, err)
	assertEntries(t, pool, cm.ID, 1, 0)

	lines := dbtestutil.EntryLines(t, pool, glpost.SourceCreditMemo, cm.ID)
	assert.InDelta(t, 100, lines[glpost.SlotSalesReturns], ledgerDelta)
	assert.InDelta(t, 10, lines[glpost.SlotTaxPayable], ledgerDelta)
	assert.InDelta(t, -110, lines[glpost.SlotAR], ledgerDelta)
	assert.InDelta(t, -100, plIncome(t, pool)-before, ledgerDelta)
}

func TestLedger_ApproverSignOffPostsTheMemo(t *testing.T) {
	pool := testPool(t)
	configureApprover(t, pool)
	cm := draftMemo(t, pool)

	_, err := Approve(context.Background(), pool, cm.ID, 1, false)
	require.NoError(t, err)
	assertEntries(t, pool, cm.ID, 1, 0)
}

func TestLedger_VoidOrDeleteReversesTheMemo(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	tests := []struct {
		name string
		undo func(id string) error
	}{
		{"void", func(id string) error { _, err := Transition(ctx, pool, id, "VOID", 1); return err }},
		{"delete while approved", func(id string) error { return SoftDelete(ctx, pool, id, 1) }},
		{"void then delete reverses once", func(id string) error {
			if _, err := Transition(ctx, pool, id, "VOID", 1); err != nil {
				return err
			}
			return SoftDelete(ctx, pool, id, 1)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := plIncome(t, pool)
			cm := draftMemo(t, pool)
			_, err := Transition(ctx, pool, cm.ID, "APPV", 1)
			require.NoError(t, err)

			require.NoError(t, tt.undo(cm.ID))
			assertEntries(t, pool, cm.ID, 1, 1)
			assert.InDelta(t, 0, plIncome(t, pool)-before, ledgerDelta)
		})
	}
}

// Money a customer overpaid was never revenue, so handing it back as a credit
// must not lower profit.
func TestLedger_MemoFromOverpaymentPostsNothing(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	cm, err := memoFromPayment(pool, custUUID, seedOverpayment(t, pool, custUUID, 500), 200)
	require.NoError(t, err)

	_, err = Transition(ctx, pool, cm.ID, "APPV", 1)
	require.NoError(t, err)
	assertEntries(t, pool, cm.ID, 0, 0)
}

// A refused posting must leave the memo a Draft, with a message the user can act on.
func TestLedger_UnmappedAccountRefusesTheApproval(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	var accountID *int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT coa_account_id FROM coa_default_mapping WHERE slot_key = $1`, glpost.SlotSalesReturns).Scan(&accountID))
	setSlot := func(id *int) {
		_, err := pool.Exec(ctx, `UPDATE coa_default_mapping SET coa_account_id = $1 WHERE slot_key = $2`, id, glpost.SlotSalesReturns)
		require.NoError(t, err)
	}
	setSlot(nil)
	defer setSlot(accountID)

	cm := draftMemo(t, pool)
	_, err := Transition(ctx, pool, cm.ID, "APPV", 1)
	var clientErr ClientError
	require.True(t, errors.As(err, &clientErr), "got %T: %v", err, err)
	assert.Contains(t, clientErr.Msg, "Sales Returns")

	after, err := Get(ctx, pool, cm.ID)
	require.NoError(t, err)
	assert.Equal(t, "DRFT", after.StatusCode)
}
