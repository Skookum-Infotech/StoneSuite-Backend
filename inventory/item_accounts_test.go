package inventory

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func uuidPtr(s string) *string { return &s }

func TestResolveAccountsWithoutLookups(t *testing.T) {
	income, expense := 7, 8
	current := itemAccounts{Income: &income, Expense: &expense}

	// Neither case touches the database, so a nil querier proves no lookup happens.
	got, err := resolveAccounts(context.Background(), nil, CreateItemInput{}, current)
	require.NoError(t, err)
	assert.Equal(t, current, got, "absent ids leave the accounts as they are (an older client must not clear them)")

	got, err = resolveAccounts(context.Background(), nil,
		CreateItemInput{IncomeAccountID: uuidPtr(""), AssetAccountID: uuidPtr("  ")}, current)
	require.NoError(t, err)
	assert.Nil(t, got.Income, "an empty id clears the account")
	assert.Equal(t, &expense, got.Expense, "an account not mentioned is kept")
	assert.Nil(t, got.Asset)
}

func TestItemAccountCategories(t *testing.T) {
	assert.Equal(t, []int{4000, 8000}, incomeCategories)
	assert.Equal(t, []int{5000, 6000, 7000}, expenseCategories)
	assert.Equal(t, []int{1000}, assetCategories)
}
