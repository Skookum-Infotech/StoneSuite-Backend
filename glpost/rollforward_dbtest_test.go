//go:build dbtest

package glpost

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/accountingperiod"
)

// With only the current fiscal year set up, a document dated early next year
// still posts.
func TestPostOnce_PostsIntoAFiscalYearNotYetGenerated(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping dbtest")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	reset := func() {
		for _, q := range []string{
			`DELETE FROM accounting_period_history`, `DELETE FROM accounting_period`,
			`DELETE FROM fiscal_quarter`, `DELETE FROM fiscal_year`,
			`UPDATE accounting_settings SET fiscal_year_start_month = NULL, base_period_start = NULL,
				accounting_calendar_configured_at = NULL, books_closed_through = NULL`,
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatalf("reset calendar: %v", err)
			}
		}
	}
	reset()
	t.Cleanup(reset)

	thisYear := time.Date(time.Now().UTC().Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
	if _, err := accountingperiod.Setup(ctx, pool, accountingperiod.SetupInput{
		FiscalYearStartMonth: 1, BasePeriodStart: &thisYear,
	}, 0); err != nil {
		t.Fatalf("set up calendar: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1 January of next year: past the calendar and inside the horizon.
	posting := invoicePosting(newSourceID(t, ctx, tx))
	posting.Date = thisYear.AddDate(1, 0, 0)
	if posted, err := PostOnce(ctx, tx, posting); err != nil || !posted {
		t.Fatalf("PostOnce next year = %v, %v; want a posted entry", posted, err)
	}
}
