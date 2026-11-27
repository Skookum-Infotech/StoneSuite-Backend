package inventory

// scan.go — row scanners and parameter helpers shared across the store files.

import (
	"github.com/jackc/pgx/v5"
)

// itemSelect is the canonical item projection. Every read path uses it so the
// column order and scanItem cannot drift apart.
const itemSelect = `
	SELECT inventory_item_uuid, inventory_item_sku, inventory_item_name, inventory_item_description,
	       inventory_item_unit_id, inventory_item_unit_price, inventory_item_currency_id, inventory_item_tax_rate_id,
	       inventory_item_is_active, inventory_item_custom_fields,
	       inventory_item_tracking, inventory_item_material_id, inventory_item_color_id,
	       inventory_item_finish_id, inventory_item_thickness_mm, inventory_item_origin_country_id,
	       inventory_item_barcode, inventory_item_default_warehouse_id, inventory_item_track_stock,
	       inventory_item_created_at, inventory_item_updated_at,
	       inventory_item_purchase_unit_price, inventory_item_dimension_unit,
	       inventory_item_length_mm, inventory_item_width_mm, inventory_item_thickness_unit,
	       ` + accountRefPrefix + "inventory_item_income_account_id" + accountRefSuffix + `,
	       ` + accountRefPrefix + "inventory_item_expense_account_id" + accountRefSuffix + `,
	       ` + accountRefPrefix + "inventory_item_asset_account_id" + accountRefSuffix + `
	FROM inventory_item`

func scanItem(row pgx.Row) (*Item, error) {
	var (
		it     Item
		custom map[string]any
	)
	if err := row.Scan(
		&it.ID, &it.SKU, &it.Name, &it.Description,
		&it.UnitID, &it.UnitPrice, &it.CurrencyID, &it.TaxRateID,
		&it.IsActive, &custom,
		&it.Tracking, &it.MaterialID, &it.ColorID,
		&it.FinishID, &it.ThicknessMM, &it.OriginCountryID,
		&it.Barcode, &it.DefaultWarehouseID, &it.TrackStock,
		&it.CreatedAt, &it.UpdatedAt,
		&it.PurchaseUnitPrice, &it.DimensionUnit,
		&it.LengthMM, &it.WidthMM, &it.ThicknessUnit,
		&it.IncomeAccount, &it.ExpenseAccount, &it.AssetAccount,
	); err != nil {
		return nil, err
	}
	// custom_fields is NOT NULL DEFAULT '{}' in the schema, but a nil map here
	// would marshal to JSON null and, on the write path, encode as SQL NULL and
	// violate the NOT NULL. Normalising in one place is what keeps every PATCH
	// that omits customFields from 500ing.
	if custom == nil {
		custom = map[string]any{}
	}
	it.CustomFields = custom
	return &it, nil
}

// nullableInt converts a non-positive id to SQL NULL, matching crmstore's
// convention (employee id 0/unresolved => NULL).
//
// NOT for *_deleted_by columns: every one of them in this package is paired
// with its *_deleted_at by a strict CHECK, so NULL there is not a lost
// attribution but a constraint violation — a 500 on every soft delete, and the
// common case rather than an edge one, because resolveEmployeeID returns 0 for
// callers whose employee_user_id has never been populated. Use actorOrSystem
// (store.go) instead.
func nullableInt(v int) any {
	if v <= 0 {
		return nil
	}
	return v
}

// nullableIntPtr passes a nil or non-positive optional id through as SQL NULL.
// Distinct from nullableInt because the caller's zero value is a real absence
// rather than an unresolved lookup.
func nullableIntPtr(v *int) any {
	if v == nil || *v <= 0 {
		return nil
	}
	return *v
}
