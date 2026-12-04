package automation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// salesforceSyncJobName identifies the Salesforce sync in logs.
const salesforceSyncJobName = "salesforce_sync"

// SalesforceSyncer runs the unattended Salesforce sync for one tenant database
// (implemented by salesforce.Service). It must do nothing, without error, for a tenant
// that is not connected or has automatic sync switched off.
type SalesforceSyncer interface {
	AutoSync(ctx context.Context, pool *pgxpool.Pool) error
}

// SalesforceSync is the daily catch-up for anything the change trigger missed,
// and for edits made in Salesforce while nothing changed here. A tenant with
// no Salesforce connection costs one primary-key read.
type SalesforceSync struct {
	deps Deps
}

// Name identifies the job in logs.
func (*SalesforceSync) Name() string { return salesforceSyncJobName }

// Run syncs the tenant as the system actor. What it did is in the tenant's own
// Salesforce activity log, so no counts are reported here.
func (j *SalesforceSync) Run(ctx context.Context, pool *pgxpool.Pool, _ JobEnv) (Result, error) {
	if j.deps.Salesforce == nil {
		return Result{}, nil
	}
	if err := j.deps.Salesforce.AutoSync(WithSystemActor(ctx), pool); err != nil {
		return Result{}, fmt.Errorf("salesforce sync: %w", err)
	}
	return Result{}, nil
}
