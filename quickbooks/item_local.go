package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/inventory"
)

// Column limits and codes of the item tables; QuickBooks values are cut to fit.
const (
	maxLocalItemSKU   = 50
	maxLocalItemName  = 150
	pgUniqueViolation = "23505"
	// itemHistoryAction / itemHistoryField label the audit row a pull writes.
	itemHistoryAction = "update"
	itemHistoryField  = "quickbooks"
	itemHistoryNote   = "Updated from QuickBooks"
	// defaultUnitCode is the unit an imported item gets ("Each").
	defaultUnitCode = "EA"
)

var (
	// errItemNameTaken means a pulled rename would duplicate another item's name.
	errItemNameTaken = errors.New("another StoneSuite item already has that name")
	// errSKUTaken means a pulled SKU is already another item's.
	errSKUTaken = errors.New("another StoneSuite item already has that SKU")
	// errAccountUnmatched means an item's account has no QuickBooks counterpart.
	errAccountUnmatched = errors.New("an account on this item has no matching QuickBooks account")
)

// localItem is a StoneSuite item as the sync sees it. The account uuids are the
// StoneSuite chart-of-accounts accounts ("" = none).
type localItem struct {
	ID          int
	UUID        string
	SKU         string
	Name        string
	Description string
	SellCents   int64
	BuyCents    int64
	Active      bool
	IncomeUUID  string
	ExpenseUUID string
	UpdatedAt   time.Time
}

// fields reduces the item to the compared fields, its accounts as QuickBooks ids.
// A local account with no QuickBooks counterpart is an errAccountUnmatched, with
// the fields otherwise filled in.
func (l localItem) fields(a *accountMatcher) (ItemFields, error) {
	f := ItemFields{
		Name: l.Name, SKU: l.SKU, Description: l.Description,
		SellCents: l.SellCents, BuyCents: l.BuyCents, Active: l.Active,
	}
	var err error
	if l.IncomeUUID != "" {
		if f.IncomeQBOID = a.toQBO[l.IncomeUUID]; f.IncomeQBOID == "" {
			err = errAccountUnmatched
		}
	}
	if l.ExpenseUUID != "" {
		if f.ExpenseQBOID = a.toQBO[l.ExpenseUUID]; f.ExpenseQBOID == "" {
			err = errAccountUnmatched
		}
	}
	return f.normalized(), err
}

const localItemSelect = `
	SELECT i.inventory_item_id, i.inventory_item_uuid::text, i.inventory_item_sku, i.inventory_item_name,
	       i.inventory_item_description, i.inventory_item_unit_price, i.inventory_item_purchase_unit_price,
	       i.inventory_item_is_active, i.inventory_item_updated_at,
	       COALESCE(ia.coa_account_uuid::text, ''), COALESCE(ea.coa_account_uuid::text, '')
	FROM inventory_item i
	LEFT JOIN coa_account ia ON ia.coa_account_id = i.inventory_item_income_account_id
	LEFT JOIN coa_account ea ON ea.coa_account_id = i.inventory_item_expense_account_id
	WHERE i.inventory_item_deleted_at IS NULL`

func scanLocalItem(row pgx.Row) (localItem, error) {
	var (
		l          localItem
		sell, buy  float64
		updatedUTC time.Time
	)
	if err := row.Scan(&l.ID, &l.UUID, &l.SKU, &l.Name, &l.Description, &sell, &buy,
		&l.Active, &updatedUTC, &l.IncomeUUID, &l.ExpenseUUID); err != nil {
		return l, err
	}
	l.SellCents, l.BuyCents, l.UpdatedAt = toCents(sell), toCents(buy), updatedUTC
	return l, nil
}

// localItems lists every live StoneSuite item.
func localItems(ctx context.Context, pool *pgxpool.Pool) ([]localItem, error) {
	rows, err := pool.Query(ctx, localItemSelect+` ORDER BY i.inventory_item_id`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list items: %w", err)
	}
	defer rows.Close()
	var out []localItem
	for rows.Next() {
		l, err := scanLocalItem(rows)
		if err != nil {
			return nil, fmt.Errorf("quickbooks: scan item: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// localItemByUUID re-reads one item; ok is false when it is gone.
func localItemByUUID(ctx context.Context, pool *pgxpool.Pool, uuid string) (localItem, bool, error) {
	l, err := scanLocalItem(pool.QueryRow(ctx, localItemSelect+` AND i.inventory_item_uuid = $1::uuid`, uuid))
	if errors.Is(err, pgx.ErrNoRows) {
		return l, false, nil
	}
	if err != nil {
		return l, false, fmt.Errorf("quickbooks: read item: %w", err)
	}
	return l, true, nil
}

// applyPulledItem writes the QuickBooks values onto the linked StoneSuite item:
// only the synced columns, with an audit row. An account QuickBooks names that has
// no StoneSuite counterpart leaves the item's account as it is.
func applyPulledItem(ctx context.Context, pool *pgxpool.Pool, a *accountMatcher, cur localItem, f ItemFields) error {
	if f.Name != strings.TrimSpace(cur.Name) {
		var taken bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM inventory_item x
				WHERE x.inventory_item_deleted_at IS NULL AND x.inventory_item_uuid <> $1::uuid
				  AND lower(btrim(x.inventory_item_name)) = lower(btrim($2)))`, cur.UUID, f.Name).Scan(&taken); err != nil {
			return fmt.Errorf("quickbooks: check item name: %w", err)
		}
		if taken {
			return errItemNameTaken
		}
	}
	var income, expense any
	if l, ok := a.toLocal[f.IncomeQBOID]; ok {
		income = l.ID
	}
	if l, ok := a.toLocal[f.ExpenseQBOID]; ok {
		expense = l.ID
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("quickbooks: begin item update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `
		UPDATE inventory_item SET
			inventory_item_name = $2, inventory_item_sku = $3, inventory_item_description = $4,
			inventory_item_unit_price = $5, inventory_item_purchase_unit_price = $6,
			inventory_item_is_active = $7,
			inventory_item_income_account_id = COALESCE($8, inventory_item_income_account_id),
			inventory_item_expense_account_id = COALESCE($9, inventory_item_expense_account_id),
			inventory_item_updated_at = NOW(),
			inventory_item_record_version = inventory_item_record_version + 1
		WHERE inventory_item_uuid = $1::uuid AND inventory_item_deleted_at IS NULL`,
		cur.UUID, clipRunes(f.Name, maxLocalItemName), clipRunes(f.SKU, maxLocalItemSKU), f.Description,
		fromCents(f.SellCents), fromCents(f.BuyCents), f.Active, income, expense)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == pgUniqueViolation {
		return errSKUTaken
	}
	if err != nil {
		return fmt.Errorf("quickbooks: update item: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO inventory_item_history (inventory_item_id, history_action, history_field, history_new_value)
		VALUES ($1, $2, $3, $4)`, cur.ID, itemHistoryAction, itemHistoryField, itemHistoryNote); err != nil {
		return fmt.Errorf("quickbooks: write item history: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("quickbooks: commit item update: %w", err)
	}
	return nil
}

// createImportedItem creates a StoneSuite item for a QuickBooks one, through the
// normal create path (name and SKU checks, history). The unit is "Each"; a Service
// item is created as not stock-tracked.
func createImportedItem(ctx context.Context, pool *pgxpool.Pool, a *accountMatcher, q qboItem, f ItemFields) (string, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("quickbooks: begin item import: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var unitID int
	if err := tx.QueryRow(ctx, `SELECT unit_id FROM lkp_unit WHERE unit_code = $1`, defaultUnitCode).Scan(&unitID); err != nil {
		return "", fmt.Errorf("quickbooks: find the default unit: %w", err)
	}
	sku := f.SKU
	if sku == "" {
		sku = qboItemSKUFallback + q.ID
	}
	sell, buy, tracked := fromCents(f.SellCents), fromCents(f.BuyCents), q.Type != itemTypeService
	in := inventory.CreateItemInput{
		SKU: clipRunes(sku, maxLocalItemSKU), Name: clipRunes(f.Name, maxLocalItemName), Description: f.Description,
		UnitID: unitID, UnitPrice: &sell, PurchaseUnitPrice: &buy, TrackStock: &tracked,
	}
	if l, ok := a.toLocal[f.IncomeQBOID]; ok {
		in.IncomeAccountID = &l.UUID
	}
	if l, ok := a.toLocal[f.ExpenseQBOID]; ok {
		in.ExpenseAccountID = &l.UUID
	}
	uuid, err := inventory.CreateTx(ctx, tx, in, 0)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("quickbooks: commit item import: %w", err)
	}
	return uuid, nil
}
