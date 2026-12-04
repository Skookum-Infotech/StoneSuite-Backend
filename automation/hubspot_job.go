package automation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// hubSpotSyncJobName identifies the HubSpot sync in logs.
const hubSpotSyncJobName = "hubspot_sync"

// HubSpotSyncer runs the unattended HubSpot sync for one tenant database
// (implemented by hubspot.Service). It must do nothing, without error, for a tenant
// that is not connected or has automatic sync switched off.
type HubSpotSyncer interface {
	AutoSync(ctx context.Context, pool *pgxpool.Pool) error
}

// HubSpotSync is the daily catch-up for anything the change trigger or the webhook
// missed. A tenant with no HubSpot connection costs one primary-key read.
type HubSpotSync struct {
	deps Deps
}

// Name identifies the job in logs.
func (*HubSpotSync) Name() string { return hubSpotSyncJobName }

// Run syncs the tenant as the system actor. What it did is in the tenant's own
// HubSpot activity log, so no counts are reported here.
func (j *HubSpotSync) Run(ctx context.Context, pool *pgxpool.Pool, _ JobEnv) (Result, error) {
	if j.deps.HubSpot == nil {
		return Result{}, nil
	}
	if err := j.deps.HubSpot.AutoSync(WithSystemActor(ctx), pool); err != nil {
		return Result{}, fmt.Errorf("hubspot sync: %w", err)
	}
	return Result{}, nil
}
