//go:build dbtest

package globalsearch

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/authz"
	"stonesuite-backend/invoice"
)

// TestAIFilterInvoice_ScopeComposition proves the filter only narrows the
// caller's permitted set: an "own" caller with no employee sees nothing, while
// an "all" caller sees the seeded invoice for the same filter.
func TestAIFilterInvoice_ScopeComposition(t *testing.T) {
	pool := vendorSearchPool(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	var custTypeID int
	require.NoError(t, pool.QueryRow(ctx, `SELECT record_type_id FROM lkp_record_type WHERE record_type_code = 'CUST'`).Scan(&custTypeID))
	var custUUID string
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO customer (record_type, customer_name, customer_created_by)
		VALUES ($1, $2, 1) RETURNING customer_uuid`, custTypeID, "Filter Customer "+suffix).Scan(&custUUID))
	var itemUUID string
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO inventory_item (inventory_item_sku, inventory_item_name, inventory_item_unit_id, inventory_item_unit_price, inventory_item_created_by)
		VALUES ($1, 'Filter Item', 1, 42.00, 1) RETURNING inventory_item_uuid`, "FLT-"+suffix).Scan(&itemUUID))
	inv, err := invoice.Create(ctx, pool, invoice.CreateInvoiceInput{
		CustomerUUID: custUUID,
		Items:        []invoice.InvoiceLineInput{{LineNumber: 1, InventoryItemUUID: itemUUID, Quantity: 1, UnitPrice: 10}},
	}, 1)
	require.NoError(t, err)

	custID, err := ResolveCustomerInternalID(ctx, pool, custUUID)
	require.NoError(t, err)
	f := AIFilter{CustomerID: custID, StatusCodes: []string{"DRFT"}}

	rows, more, err := aiFilterInvoice(ctx, pool, authz.ScopeAll, "no-such-identity", f, 10)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, rows, 1)
	assert.Equal(t, inv.ID, rows[0].ID)

	rows, _, err = aiFilterInvoice(ctx, pool, authz.ScopeOwn, "00000000-0000-0000-0000-000000000000", f, 10)
	require.NoError(t, err)
	assert.Empty(t, rows)

	// Only an invoice that still owes money counts as unpaid or overdue: a void
	// or draft one keeps its balance but is not a receivable.
	today := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `UPDATE invoice SET invoice_due_date = '2026-11-01' WHERE invoice_uuid = $1`, inv.ID)
	require.NoError(t, err)
	for status, want := range map[string]int{"DRFT": 0, "SENT": 1, "VOID": 0} {
		_, err = pool.Exec(ctx, `
			UPDATE invoice SET invoice_status = (
				SELECT s.record_status_id FROM lkp_record_status s
				JOIN lkp_record_type t ON t.record_type_id = s.record_status_record_type
				WHERE t.record_type_code = 'INVC' AND s.record_status_code = $2)
			WHERE invoice_uuid = $1`, inv.ID, status)
		require.NoError(t, err)
		for name, owed := range map[string]AIFilter{
			"unpaid":  {CustomerID: custID, Unpaid: true},
			"overdue": {CustomerID: custID, Overdue: true, Today: today},
		} {
			rows, _, err = aiFilterInvoice(ctx, pool, authz.ScopeAll, "no-such-identity", owed, 10)
			require.NoError(t, err)
			assert.Len(t, rows, want, "%s %s", status, name)
		}
	}
}
