package crmstore

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/workflow"
)

// ActivateCustomer moves a Draft customer to Active through the same transition
// a person's Make Active uses, so the stage's approval gate still applies: with
// customer approvers configured it returns ErrApprovalRequired and the customer
// stays Draft. Making a customer Active grants no portal access (that is a
// separate, staff-initiated action).
func ActivateCustomer(ctx context.Context, pool *pgxpool.Pool, uuid, actorIdentityID string) (*workflow.Record, error) {
	var statusID int
	err := pool.QueryRow(ctx, `
		SELECT cs.crm_status_id
		FROM lkp_crm_status cs
		JOIN lkp_record_type rt ON rt.record_type_id = cs.crm_status_record_type
		WHERE rt.record_type_code = $1 AND cs.crm_status_code = $2
		  AND cs.crm_status_is_active AND cs.crm_status_deleted_at IS NULL`,
		customerTypeCode, statusCustomerActive).Scan(&statusID)
	if err != nil {
		return nil, fmt.Errorf("find the customer Active status: %w", err)
	}
	return (&relationalStore{}).TransitionRecord(ctx, pool, uuid, strconv.Itoa(statusID), actorIdentityID)
}
