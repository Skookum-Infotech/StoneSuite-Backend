//go:build dbtest

package crmstore

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func customerStatusCode(ctx context.Context, t *testing.T, uuid string) string {
	t.Helper()
	var code string
	require.NoError(t, testPool(t).QueryRow(ctx, `
		SELECT cs.crm_status_code FROM customer c
		JOIN lkp_crm_status cs ON cs.crm_status_id = c.customer_crm_status
		WHERE c.customer_uuid = $1`, uuid).Scan(&code))
	return code
}

func TestActivateCustomer_DraftBecomesActive(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	rec, err := CreateCustomerTx(ctx, pool, CreateInput{CoreFields: coreFor(uniqueName("Activate"))})
	require.NoError(t, err)
	require.Equal(t, statusCustomerDraft, customerStatusCode(ctx, t, rec.ID))

	_, err = ActivateCustomer(ctx, pool, rec.ID, "")
	require.NoError(t, err)
	assert.Equal(t, statusCustomerActive, customerStatusCode(ctx, t, rec.ID))
}

func TestActivateCustomer_AlreadyActiveIsAClientError(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	rec, err := CreateCustomerTx(ctx, pool, CreateInput{CoreFields: coreFor(uniqueName("ActivateTwice"))})
	require.NoError(t, err)
	_, err = ActivateCustomer(ctx, pool, rec.ID, "")
	require.NoError(t, err)

	_, err = ActivateCustomer(ctx, pool, rec.ID, "")
	var ce ClientError
	assert.True(t, errors.As(err, &ce), "want a ClientError, got %v", err)
	assert.Equal(t, statusCustomerActive, customerStatusCode(ctx, t, rec.ID))
}
