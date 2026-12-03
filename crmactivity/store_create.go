package crmactivity

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/approvalchain"
)

// querier is the read subset shared by *pgxpool.Pool and pgx.Tx.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Create inserts a new activity against the CRM record identified by
// recordUUID (a lead/prospect/customer, all backed by the `customer` table).
// A task additionally emails a confirmation to its creator after commit.
func Create(ctx context.Context, pool *pgxpool.Pool, recordUUID string, in CreateActivityInput, actorEmployeeID int) (*Activity, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin activity create: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	act, err := CreateTx(ctx, tx, recordUUID, in, actorEmployeeID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit activity create: %w", err)
	}
	if in.ActivityType == ActivityTypeTask {
		approvalchain.NotifyActorCreated(ctx, pool, approvalchain.ActorCreated{
			EventType: createdEventType, Resource: createdResource, RecordUUID: act.ID,
			ActorEmployeeID: actorEmployeeID,
			Title:           "Task logged: " + strings.TrimSpace(in.Subject),
			Body:            "A task was logged against a CRM record.",
		})
	}
	return act, nil
}

// CreateTx inserts a new activity inside the caller's transaction and sends
// no notification; the caller owns commit and any post-commit side effects.
func CreateTx(ctx context.Context, tx pgx.Tx, recordUUID string, in CreateActivityInput, actorEmployeeID int) (*Activity, error) {
	custInternalID, err := resolveCustomerInternalID(ctx, tx, recordUUID)
	if err != nil {
		return nil, err
	}
	occurred, err := validateFields(in.activityFields)
	if err != nil {
		return nil, err
	}

	var newUUID string
	err = tx.QueryRow(ctx, `
		INSERT INTO crm_activity (customer_id, activity_type, occurred_at, author_employee_id, subject, body, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $4)
		RETURNING crm_activity_uuid`,
		custInternalID, in.ActivityType, occurred, nullableInt(actorEmployeeID),
		strings.TrimSpace(in.Subject), in.Body,
	).Scan(&newUUID)
	if err != nil {
		return nil, fmt.Errorf("insert activity: %w", err)
	}
	return getActivity(ctx, tx, newUUID)
}
