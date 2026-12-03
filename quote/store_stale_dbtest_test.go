//go:build dbtest

package quote

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaleSent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID, itemUUID := seedCustomerAndItem(t, pool)

	q, err := Create(ctx, pool, baseCreateInput(custUUID, itemUUID), 1)
	require.NoError(t, err)
	setStatus(t, pool, q.ID, "SENT")
	sentAt := time.Now().UTC().AddDate(0, 0, -10)
	_, err = pool.Exec(ctx, `
		INSERT INTO quote_history (quote_id, to_status_id, action, at)
		SELECT qt.quote_id, qt.quote_status, 'transition', $2 FROM quote qt WHERE qt.quote_uuid = $1`, q.ID, sentAt)
	require.NoError(t, err)

	find := func(rows []StaleQuote) *StaleQuote {
		for i := range rows {
			if rows[i].ID == q.ID {
				return &rows[i]
			}
		}
		return nil
	}

	got, err := StaleSent(ctx, pool, "all", "", time.Now().UTC().AddDate(0, 0, -7), StaleSentMaxRows)
	require.NoError(t, err)
	hit := find(got)
	require.NotNil(t, hit, "a quote sent 10 days ago is stale at a 7-day cutoff")
	assert.Equal(t, custUUID, hit.CustomerUUID)
	assert.Equal(t, q.Number, hit.Number)

	got, err = StaleSent(ctx, pool, "all", "", time.Now().UTC().AddDate(0, 0, -30), StaleSentMaxRows)
	require.NoError(t, err)
	assert.Nil(t, find(got), "not stale at a 30-day cutoff")

	got, err = StaleSent(ctx, pool, "own", "00000000-0000-0000-0000-000000000000", time.Now().UTC(), 0)
	require.NoError(t, err)
	assert.Empty(t, got, "own scope with an unknown identity sees nothing")
}
