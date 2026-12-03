// purchaseorder/store_last_vendor.go
package purchaseorder

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// LastVendor is the vendor and unit price of an item's most recent PO line.
type LastVendor struct {
	VendorUUID string
	VendorName string
	UnitPrice  float64
}

// LastVendorForItems maps each inventory item uuid to the vendor and unit
// price of its most recent live PO line. Items with no history are absent.
// It is unscoped: callers must first hold replenishment read at scope all.
func LastVendorForItems(ctx context.Context, pool *pgxpool.Pool, itemUUIDs []string) (map[string]LastVendor, error) {
	out := map[string]LastVendor{}
	if len(itemUUIDs) == 0 {
		return out, nil
	}
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT ON (ii.inventory_item_id)
		       ii.inventory_item_uuid::text, v.vendor_uuid::text, po.purchase_order_vendor_name, poi.unit_price
		FROM purchase_order_item poi
		JOIN purchase_order po ON po.purchase_order_id = poi.purchase_order_id
		JOIN inventory_item ii ON ii.inventory_item_id = poi.inventory_item_id
		JOIN vendor v ON v.vendor_id = po.purchase_order_vendor_id
		WHERE ii.inventory_item_uuid::text = ANY($1)
		  AND poi.item_deleted_at IS NULL AND po.purchase_order_deleted_at IS NULL
		  AND v.vendor_deleted_at IS NULL AND ii.inventory_item_deleted_at IS NULL
		ORDER BY ii.inventory_item_id, po.purchase_order_date DESC, po.purchase_order_id DESC, poi.line_number DESC`,
		itemUUIDs)
	if err != nil {
		return nil, fmt.Errorf("last vendor for items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var itemUUID string
		var lv LastVendor
		if err := rows.Scan(&itemUUID, &lv.VendorUUID, &lv.VendorName, &lv.UnitPrice); err != nil {
			return nil, fmt.Errorf("scan last vendor: %w", err)
		}
		out[itemUUID] = lv
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("last vendor for items: %w", err)
	}
	return out, nil
}
