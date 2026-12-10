//go:build dbtest

package quickbooks

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// The same failure on every sync must not fill the log: it refreshes its row. A
// success, or a different failure, is a new row.
func TestLogSync_RepeatedFailureRefreshesItsRow(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping dbtest")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	clear := func() { _, _ = pool.Exec(ctx, `DELETE FROM qbo_sync_log WHERE local_id = 'zz-log-test'`) }
	clear()
	t.Cleanup(clear)

	count := func() int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM qbo_sync_log WHERE local_id = 'zz-log-test'`).Scan(&n))
		return n
	}
	skip := LogEntry{EntityType: EntityInvoice, Direction: DirectionPush, LocalID: "zz-log-test", QBOID: "", Status: StatusError, Message: "Skipped X: no customer"}

	require.NoError(t, LogSync(ctx, pool, skip))
	require.NoError(t, LogSync(ctx, pool, skip))
	require.NoError(t, LogSync(ctx, pool, skip))
	require.Equal(t, 1, count(), "a word-for-word repeat refreshes the row")

	other := skip
	other.Message = "Skipped X: no items"
	require.NoError(t, LogSync(ctx, pool, other))
	require.Equal(t, 2, count(), "a different failure is a new row")

	ok := skip
	ok.Status, ok.Message = StatusOK, "Sent X"
	require.NoError(t, LogSync(ctx, pool, ok))
	require.NoError(t, LogSync(ctx, pool, ok))
	require.Equal(t, 4, count(), "successes are always logged")

	require.NoError(t, LogSync(ctx, pool, skip))
	require.Equal(t, 5, count(), "a failure coming back after a success is a new row")
}
