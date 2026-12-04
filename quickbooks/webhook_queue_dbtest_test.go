//go:build dbtest

package quickbooks

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// An event that was given up on must not swallow later changes to its record.
func TestQueueWebhookEvents_NewChangeRevivesAGivenUpRecord(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping dbtest")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	clear := func() { _, _ = pool.Exec(ctx, `DELETE FROM qbo_webhook_event`) }
	clear()
	t.Cleanup(clear)

	change := []WebhookEvent{{RealmID: "r1", EntityType: EntityInvoice, QBOID: "42", Operation: "Update"}}
	_, err = QueueWebhookEvents(ctx, pool, change)
	require.NoError(t, err)
	for range maxEventAttempts {
		require.NoError(t, markWebhookEvents(ctx, pool, EntityInvoice, []string{"42"}, errors.New("boom")))
	}
	pending, _, err := PendingWebhookEvents(ctx, pool, 0)
	require.NoError(t, err)
	require.Empty(t, pending, "an event that failed %d times is given up on", maxEventAttempts)

	_, err = QueueWebhookEvents(ctx, pool, change)
	require.NoError(t, err)
	pending, _, err = PendingWebhookEvents(ctx, pool, 0)
	require.NoError(t, err)
	require.Len(t, pending, 1, "a new change must be pulled")

	var attempts int
	var lastError string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT attempts, last_error FROM qbo_webhook_event WHERE processed_at IS NULL`).Scan(&attempts, &lastError))
	require.Zero(t, attempts)
	require.Empty(t, lastError)
}
