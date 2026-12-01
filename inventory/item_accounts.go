package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Chart-of-accounts category codes (lkp_coa_category.category_code) each item
// account may come from.
const (
	categoryAssets        = 1000
	categoryRevenue       = 4000
	categoryCostOfGoods   = 5000
	categoryOperatingCost = 6000
	categoryFinanceCost   = 7000
	categoryOtherIncome   = 8000
)

var (
	incomeCategories  = []int{categoryRevenue, categoryOtherIncome}
	expenseCategories = []int{categoryCostOfGoods, categoryOperatingCost, categoryFinanceCost}
	assetCategories   = []int{categoryAssets}
)

// AccountRef is a chart-of-accounts account as an item shows it.
type AccountRef struct {
	ID   string `json:"id"`
	Code string `json:"code"`
	Name string `json:"name"`
}

// accountRefPrefix and accountRefSuffix wrap an item's account column into a
// sub-select that reads the account as {id, code, name} JSON (NULL when none).
const (
	accountRefPrefix = `(SELECT jsonb_build_object('id', ca.coa_account_uuid, 'code', ca.coa_account_code, 'name', ca.coa_account_name)
		FROM coa_account ca WHERE ca.coa_account_id = `
	accountRefSuffix = `)`
)

// itemAccounts holds an item's three account ids (nil = none).
type itemAccounts struct {
	Income, Expense, Asset *int
}

var errAccountNotAllowed = errors.New("account not allowed for this slot")

// resolveAccounts turns the account uuids on an input into ids. A nil uuid leaves
// the slot as it is in current (an older client must not clear accounts by saving);
// an empty one clears it; anything else must be a live, active, postable account
// from the categories that slot allows.
func resolveAccounts(ctx context.Context, q pgxQuerier, in CreateItemInput, current itemAccounts) (itemAccounts, error) {
	out := current
	for _, slot := range []struct {
		label      string
		uuid       *string
		categories []int
		dest       **int
	}{
		{"Income account", in.IncomeAccountID, incomeCategories, &out.Income},
		{"Expense account", in.ExpenseAccountID, expenseCategories, &out.Expense},
		{"Asset account", in.AssetAccountID, assetCategories, &out.Asset},
	} {
		if slot.uuid == nil {
			continue
		}
		id := strings.TrimSpace(*slot.uuid)
		if id == "" {
			*slot.dest = nil
			continue
		}
		accountID, err := accountIDForSlot(ctx, q, id, slot.categories)
		if err != nil {
			if errors.Is(err, errAccountNotAllowed) {
				return out, ClientError{Msg: slot.label + " must be an active, postable account of the right kind."}
			}
			return out, err
		}
		*slot.dest = &accountID
	}
	return out, nil
}

// accountIDForSlot finds the live, active, postable account with this uuid whose
// category is one of categories. An unknown, malformed or ineligible uuid is
// errAccountNotAllowed.
func accountIDForSlot(ctx context.Context, q pgxQuerier, uuid string, categories []int) (int, error) {
	var id int
	err := q.QueryRow(ctx, `
		SELECT a.coa_account_id
		FROM coa_account a
		LEFT JOIN lkp_coa_subcategory s ON s.subcategory_id = a.subcategory_id
		JOIN lkp_coa_category c ON c.category_id = COALESCE(s.category_id, a.category_id)
		WHERE a.coa_account_uuid::text = $1 AND a.coa_account_deleted_at IS NULL
		  AND a.coa_account_is_active AND a.coa_account_is_postable
		  AND c.category_code = ANY($2)`, uuid, categories).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errAccountNotAllowed
	}
	if err != nil {
		return 0, fmt.Errorf("resolve item account: %w", err)
	}
	return id, nil
}
