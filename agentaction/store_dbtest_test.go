//go:build dbtest

package agentaction

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"stonesuite-backend/authz"
	"stonesuite-backend/crmactivity"
	"stonesuite-backend/proposedaction"
)

const (
	envDSN        = "TEST_DATABASE_URL"
	missingCustID = "99999999-9999-9999-9999-999999999999"
	sourceRefTest = "00000000-0000-0000-0000-000000000001:aa_test"
)

func dbPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(envDSN)
	if dsn == "" {
		t.Skipf("%s not set; skipping DB-backed test", envDSN)
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// seedCaller creates an identity+user holding customer read at own scope, plus the user's employee row.
func seedCaller(t *testing.T, pool *pgxpool.Pool) (proposedaction.Caller, int) {
	t.Helper()
	ctx := context.Background()
	var identity, userID, roleID string
	var empID int
	require.NoError(t, pool.QueryRow(ctx, `SELECT gen_random_uuid()`).Scan(&identity))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO users (identity_id, email) VALUES ($1::uuid, $1::text || '@aa.test') RETURNING id`, identity).Scan(&userID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO roles (key, name) VALUES ('aa_' || $1::text, 'aa_' || $1::text) RETURNING id`, identity).Scan(&roleID))
	_, err := pool.Exec(ctx, `INSERT INTO role_permissions (role_id, resource, action, scope) VALUES ($1, $2, 'read', 'own')`,
		roleID, string(authz.ResourceCustomer))
	require.NoError(t, err)
	require.NoError(t, authz.AssignRole(ctx, pool, userID, roleID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO employee (employee_user_id, employee_email, employee_created_by)
		VALUES ($1, $2, 1) RETURNING employee_id`, userID, identity+"@aa.test").Scan(&empID))
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM roles WHERE id = $1`, roleID) })
	return proposedaction.Caller{IdentityID: identity, UserID: userID}, empID
}

// seedOwnedCustomer inserts a live customer owned by employee ownerEmpID.
func seedOwnedCustomer(t *testing.T, pool *pgxpool.Pool, ownerEmpID int) string {
	t.Helper()
	var typeID int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT record_type_id FROM lkp_record_type WHERE record_type_code = 'CUST'`).Scan(&typeID))
	var custUUID string
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO customer (record_type, customer_name, customer_crm_owner_user_id, customer_created_by)
		VALUES ($1, $2, $3, 1) RETURNING customer_uuid::text`,
		typeID, fmt.Sprintf("AA Customer %d", time.Now().UnixNano()), ownerEmpID).Scan(&custUUID))
	return custUUID
}

func taskPayload(t *testing.T, custID string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(crmTaskPayload{SourceRef: sourceRefTest, CustomerID: custID, Subject: "Follow up"})
	require.NoError(t, err)
	return raw
}

func TestCRMActivity_InScope(t *testing.T) {
	pool := dbPool(t)
	ctx := context.Background()
	callerA, empA := seedCaller(t, pool)
	callerB, _ := seedCaller(t, pool)
	custID := seedOwnedCustomer(t, pool, empA)
	exec := crmActivityExecutor{}

	okA, err := exec.InScope(ctx, pool, authz.ScopeOwn, callerA, proposedaction.KindCreate, taskPayload(t, custID))
	require.NoError(t, err)
	assert.True(t, okA, "owner passes own scope")

	okB, err := exec.InScope(ctx, pool, authz.ScopeOwn, callerB, proposedaction.KindCreate, taskPayload(t, custID))
	require.NoError(t, err)
	assert.False(t, okB, "non-owner fails own scope")

	okMissing, err := exec.InScope(ctx, pool, authz.ScopeOwn, callerA, proposedaction.KindCreate, taskPayload(t, missingCustID))
	require.NoError(t, err)
	assert.False(t, okMissing, "unknown customer is out of scope")
}

func TestCRMActivity_ExecuteCreatesTask(t *testing.T) {
	pool := dbPool(t)
	ctx := context.Background()
	caller, emp := seedCaller(t, pool)
	custID := seedOwnedCustomer(t, pool, emp)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	ref, err := crmActivityExecutor{}.Execute(ctx, tx, caller, taskPayload(t, custID))
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	assert.Equal(t, string(authz.ResourceCRMActivity), ref.Resource)
	got, err := crmactivity.Get(ctx, pool, ref.RecordID)
	require.NoError(t, err)
	assert.Equal(t, crmactivity.ActivityTypeTask, got.ActivityType)
	assert.Equal(t, custID, got.RecordID)
	assert.Equal(t, "Follow up", got.Subject)
}

func TestPurchaseOrder_ExecuteCreatesDraft(t *testing.T) {
	pool := dbPool(t)
	ctx := context.Background()
	caller, _ := seedCaller(t, pool)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	var typeID, statusID int
	require.NoError(t, pool.QueryRow(ctx, `SELECT record_type_id FROM lkp_record_type WHERE record_type_code = 'VNDR'`).Scan(&typeID))
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT record_status_id FROM lkp_record_status
		WHERE record_status_record_type = $1 AND record_status_code = 'ACT_'`, typeID).Scan(&statusID))
	var vendorUUID string
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO vendor (record_type, vendor_status, vendor_type, vendor_legal_name, vendor_created_by)
		VALUES ($1, $2, 'Organization', $3, 1) RETURNING vendor_uuid::text`,
		typeID, statusID, "AA Vendor "+suffix).Scan(&vendorUUID))
	itemUUIDs := make([]string, 2)
	for i := range itemUUIDs {
		require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO inventory_item (inventory_item_sku, inventory_item_name, inventory_item_unit_id, inventory_item_unit_price,
				inventory_item_purchase_unit_price, inventory_item_created_by)
			VALUES ($1, $2, 1, 40.00, 25.00, 1) RETURNING inventory_item_uuid::text`,
			fmt.Sprintf("AASKU-%s-%d", suffix, i), fmt.Sprintf("AA Item %s %d", suffix, i)).Scan(&itemUUIDs[i]))
	}
	raw, err := json.Marshal(poPayload{SourceRef: sourceRefTest, VendorID: vendorUUID, Lines: []poLinePayload{
		{ItemID: itemUUIDs[0], Qty: 3, UnitPrice: 10},
		{ItemID: itemUUIDs[1], Qty: 5, UnitPrice: 0},
	}})
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	ref, err := purchaseOrderExecutor{}.Execute(ctx, tx, caller, raw)
	require.NoError(t, err)
	assert.Equal(t, string(authz.ResourcePurchaseOrder), ref.Resource)

	var lines int
	require.NoError(t, tx.QueryRow(ctx, `
		SELECT count(*) FROM purchase_order_item poi
		JOIN purchase_order po ON po.purchase_order_id = poi.purchase_order_id
		WHERE po.purchase_order_uuid::text = $1`, ref.RecordID).Scan(&lines))
	assert.Equal(t, 2, lines)
}
