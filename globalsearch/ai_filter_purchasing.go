package globalsearch

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/query"
)

var purchaseOrderFilterSpec = aiFilterSpec{statusKey: fieldStatusCode, vendorKey: "vendor_uuid", dueKey: "expected_date"}

func aiFilterPurchaseOrder(ctx context.Context, pool *pgxpool.Pool, scope authz.Scope, identityID string, f AIFilter, limit int) ([]AIFilterRow, bool, error) {
	cl, err := aiFilterClauses(purchaseOrderFilterSpec, f, nil)
	if err != nil {
		return nil, false, err
	}
	return aiFilterRun(ctx, cl, limit, func(ctx context.Context, req query.Request) ([]AIFilterRow, string, bool, error) {
		page, err := purchaseorder.Search(ctx, pool, string(scope), identityID, req)
		if err != nil {
			return nil, "", false, fmt.Errorf("filter purchase orders: %w", err)
		}
		rows := make([]AIFilterRow, len(page.Records))
		for i, r := range page.Records {
			rows[i] = AIFilterRow{ID: r.ID, Number: r.Number, Party: r.Vendor.Name, PartyID: r.Vendor.ID, StatusCode: r.StatusCode,
				Total: r.GrandTotal, Date: r.CreatedAt}
		}
		return rows, page.NextCursor, page.HasMore, nil
	})
}
