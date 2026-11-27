package automation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/quickbooks"
)

// quickBooksSyncJobName identifies the QuickBooks sync in logs.
const quickBooksSyncJobName = "quickbooks_sync"

// QuickBooksSyncer runs the unattended customer sync for one tenant database
// (implemented by quickbooks.Service). It must do nothing, without error, for a
// tenant that is not connected or has automatic sync switched off.
type QuickBooksSyncer interface {
	AutoSyncCustomers(ctx context.Context, pool *pgxpool.Pool) (quickbooks.CustomerSyncResult, error)
}

// QuickBooksSync keeps customers in step with QuickBooks on every tick. It rides
// the existing daily tick (and its platform switch) rather than adding a clock:
// a tenant with no QuickBooks connection costs one primary-key read.
type QuickBooksSync struct {
	deps Deps
}

// Name identifies the job in logs.
func (*QuickBooksSync) Name() string { return quickBooksSyncJobName }

// Run syncs the tenant's customers as the system actor. With no QuickBooks wired
// in (local dev without credentials) it does nothing.
func (j *QuickBooksSync) Run(ctx context.Context, pool *pgxpool.Pool, _ JobEnv) (Result, error) {
	if j.deps.QuickBooks == nil {
		return Result{}, nil
	}
	res, err := j.deps.QuickBooks.AutoSyncCustomers(WithSystemActor(ctx), pool)
	out := Result{Transitioned: res.Sent + res.Received + res.Imported + res.Linked, Skipped: res.Skipped, Failed: res.Failed}
	if err != nil {
		return out, fmt.Errorf("quickbooks customer sync: %w", err)
	}
	return out, nil
}
