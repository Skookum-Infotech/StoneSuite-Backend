//go:build dbtest

package purchaseorder

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLastVendorForItems(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	vendorUUID, itemUUID := seedVendorAndItem(t, pool)

	got, err := LastVendorForItems(ctx, pool, nil)
	require.NoError(t, err)
	assert.Empty(t, got)

	got, err = LastVendorForItems(ctx, pool, []string{itemUUID})
	require.NoError(t, err)
	assert.Empty(t, got, "no PO history yet")

	in := baseCreateInput(vendorUUID, itemUUID)
	in.Items[0].UnitPrice = 12.5
	_, err = Create(ctx, pool, in, 1)
	require.NoError(t, err)

	got, err = LastVendorForItems(ctx, pool, []string{itemUUID})
	require.NoError(t, err)
	require.Contains(t, got, itemUUID)
	assert.Equal(t, vendorUUID, got[itemUUID].VendorUUID)
	assert.NotEmpty(t, got[itemUUID].VendorName)
	assert.InDelta(t, 12.5, got[itemUUID].UnitPrice, 1e-9)
}
