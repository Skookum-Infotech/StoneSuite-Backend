package inventory

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/duplicate"
)

// Update overwrites an item's editable fields in place (SKU included — the
// active-row unique index still guards collisions) and records a field-level
// diff in history.
func Update(ctx context.Context, pool *pgxpool.Pool, uuid string, in CreateItemInput, actorEmployeeID int) error {
	if err := validateItemInput(&in); err != nil {
		return err
	}
	custom := in.CustomFields
	if custom == nil {
		custom = map[string]any{}
	}
	if err := validateCustom(ctx, pool, custom); err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin update inventory item: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the row and read the pre-image in one statement, so the diff written
	// to history is the state this update actually replaced rather than a value
	// a concurrent writer changed in between.
	var (
		itemID         int
		before         Item
		beforeAccounts itemAccounts
	)
	err = tx.QueryRow(ctx, `
		SELECT inventory_item_id, inventory_item_sku, inventory_item_name, inventory_item_unit_price,
		       inventory_item_tracking, inventory_item_thickness_mm, inventory_item_is_active,
		       inventory_item_track_stock, inventory_item_purchase_unit_price,
		       inventory_item_dimension_unit, inventory_item_length_mm, inventory_item_width_mm,
		       inventory_item_thickness_unit,
		       inventory_item_income_account_id, inventory_item_expense_account_id,
		       inventory_item_asset_account_id
		FROM inventory_item
		WHERE inventory_item_uuid = $1 AND inventory_item_deleted_at IS NULL
		FOR UPDATE`, uuid).Scan(
		&itemID, &before.SKU, &before.Name, &before.UnitPrice,
		&before.Tracking, &before.ThicknessMM, &before.IsActive, &before.TrackStock,
		&before.PurchaseUnitPrice, &before.DimensionUnit,
		&before.LengthMM, &before.WidthMM, &before.ThicknessUnit,
		&beforeAccounts.Income, &beforeAccounts.Expense, &beforeAccounts.Asset)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		if isInvalidTextRepresentation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("lock inventory item: %w", err)
	}

	// Only a real rename is checked, so an item that already shares its name
	// with another can still be edited for anything else.
	if duplicate.Key(in.Name) != duplicate.Key(before.Name) {
		if err := checkItemNameFree(ctx, tx, in.Name, uuid); err != nil {
			return err
		}
	}

	if err := applyUnitTracking(ctx, tx, &in); err != nil {
		return err
	}
	if err := refuseUnitChangeUnderSlabs(ctx, tx, itemID, before.Tracking, in.Tracking); err != nil {
		return err
	}

	// An omitted trackStock leaves the item as it is: this is a whole-object
	// write, so reading "absent" as "off" would silently switch tracking off for
	// every client that predates the field. (A slab-tracked item was already
	// forced on by validateItemInput.)
	trackStock := before.TrackStock
	if in.TrackStock != nil {
		trackStock = *in.TrackStock
	}
	in.TrackStock = &trackStock

	// Likewise an omitted length/width unit leaves the item's unit as it is.
	if in.DimensionUnit == "" {
		in.DimensionUnit = before.DimensionUnit
	}

	// Likewise an omitted thickness unit.
	if in.ThicknessUnit == "" {
		in.ThicknessUnit = before.ThicknessUnit
	}

	accounts, err := resolveAccounts(ctx, tx, in, beforeAccounts)
	if err != nil {
		return err
	}

	tag, err := tx.Exec(ctx, `
		UPDATE inventory_item SET
			inventory_item_sku = $2, inventory_item_name = $3, inventory_item_description = $4,
			inventory_item_unit_id = $5, inventory_item_unit_price = $6,
			inventory_item_currency_id = $7, inventory_item_tax_rate_id = $8,
			inventory_item_custom_fields = $9,
			inventory_item_tracking = $10, inventory_item_material_id = $11,
			inventory_item_color_id = $12, inventory_item_finish_id = $13,
			inventory_item_thickness_mm = $14, inventory_item_origin_country_id = $15,
			inventory_item_barcode = $16, inventory_item_default_warehouse_id = $17,
			inventory_item_track_stock = $18,
			inventory_item_updated_at = NOW(), inventory_item_updated_by = $19,
			inventory_item_purchase_unit_price = $20,
			inventory_item_dimension_unit = $21,
			inventory_item_length_mm = $22, inventory_item_width_mm = $23,
			inventory_item_thickness_unit = $24,
			inventory_item_income_account_id = $25, inventory_item_expense_account_id = $26,
			inventory_item_asset_account_id = $27,
			inventory_item_record_version = inventory_item_record_version + 1
		WHERE inventory_item_uuid = $1 AND inventory_item_deleted_at IS NULL`,
		uuid, in.SKU, in.Name, in.Description, in.UnitID, *in.UnitPrice,
		nullableIntPtr(in.CurrencyID), nullableIntPtr(in.TaxRateID), custom,
		in.Tracking, nullableIntPtr(in.MaterialID), nullableIntPtr(in.ColorID),
		nullableIntPtr(in.FinishID), in.ThicknessMM, nullableIntPtr(in.OriginCountryID),
		in.Barcode, nullableIntPtr(in.DefaultWarehouseID), trackStock,
		nullableInt(actorEmployeeID), *in.PurchaseUnitPrice, in.DimensionUnit,
		in.LengthMM, in.WidthMM, in.ThicknessUnit,
		accounts.Income, accounts.Expense, accounts.Asset)
	if err != nil {
		return mapItemWriteErr(err, "update")
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}

	for _, d := range itemDiff(before, in) {
		if err := writeItemHistory(ctx, tx, itemID, "update", d.field, d.old, d.new, actorEmployeeID); err != nil {
			return err
		}
	}
	if in.KitIDs != nil {
		if err := setItemKits(ctx, tx, itemID, in.KitIDs, actorEmployeeID); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit update inventory item: %w", err)
	}
	return nil
}

type fieldDiff struct{ field, old, new string }

// itemDiff reports the user-meaningful field changes between the pre-image and
// the submitted input. Only the fields worth an audit line are compared —
// description and custom fields churn on every save and would bury the rest.
func itemDiff(before Item, in CreateItemInput) []fieldDiff {
	var out []fieldDiff
	add := func(field, oldV, newV string) {
		if oldV != newV {
			out = append(out, fieldDiff{field, oldV, newV})
		}
	}
	add("sku", before.SKU, in.SKU)
	add("name", before.Name, in.Name)
	// Validation has already refused a nil price; the guards keep the diff safe
	// for a caller that builds an input by hand.
	if in.UnitPrice != nil {
		add("unitPrice", strconv.FormatFloat(before.UnitPrice, 'f', 2, 64),
			strconv.FormatFloat(*in.UnitPrice, 'f', 2, 64))
	}
	if in.PurchaseUnitPrice != nil {
		add("purchaseUnitPrice", strconv.FormatFloat(before.PurchaseUnitPrice, 'f', 2, 64),
			strconv.FormatFloat(*in.PurchaseUnitPrice, 'f', 2, 64))
	}
	add("tracking", before.Tracking, in.Tracking)
	add("dimensionUnit", before.DimensionUnit, in.DimensionUnit)
	if in.TrackStock != nil {
		add("trackStock", strconv.FormatBool(before.TrackStock), strconv.FormatBool(*in.TrackStock))
	}
	add("thicknessMm", strconv.FormatFloat(before.ThicknessMM, 'f', 2, 64),
		strconv.FormatFloat(in.ThicknessMM, 'f', 2, 64))
	add("lengthMm", strconv.FormatFloat(before.LengthMM, 'f', 2, 64),
		strconv.FormatFloat(in.LengthMM, 'f', 2, 64))
	add("widthMm", strconv.FormatFloat(before.WidthMM, 'f', 2, 64),
		strconv.FormatFloat(in.WidthMM, 'f', 2, 64))
	add("thicknessUnit", before.ThicknessUnit, in.ThicknessUnit)
	return out
}

// SetActive flips an item's availability for new transactions and records it.
func SetActive(ctx context.Context, pool *pgxpool.Pool, uuid string, active bool, actorEmployeeID int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin set item active: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id, err := itemIDByUUID(ctx, tx, uuid)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE inventory_item
		SET inventory_item_is_active = $2, inventory_item_updated_at = NOW(),
		    inventory_item_updated_by = $3,
		    inventory_item_record_version = inventory_item_record_version + 1
		WHERE inventory_item_id = $1`, id, active, nullableInt(actorEmployeeID)); err != nil {
		return fmt.Errorf("set item active: %w", err)
	}
	action := "deactivate"
	if active {
		action = "activate"
	}
	if err := writeItemHistory(ctx, tx, id, action, "isActive", strconv.FormatBool(!active), strconv.FormatBool(active), actorEmployeeID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit set item active: %w", err)
	}
	return nil
}
