package automation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// rampSyncJobName identifies the Ramp sync in logs.
const rampSyncJobName = "ramp_sync"

// RampSyncer runs the unattended Ramp sync for one tenant database
// (implemented by ramp.Service). It must do nothing, without error, for a tenant
// that is not connected or has automatic sync switched off.
type RampSyncer interface {
	AutoSync(ctx context.Context, pool *pgxpool.Pool) error
}

// RampSync is the daily catch-up for anything the change trigger missed,
// and for edits made in Ramp while nothing changed here. A tenant with
// no Ramp connection costs one primary-key read.
type RampSync struct {
	deps Deps
}

// Name identifies the job in logs.
func (*RampSync) Name() string { return rampSyncJobName }

// Run syncs the tenant as the system actor. What it did is in the tenant's own
// Ramp activity log, so no counts are reported here.
func (j *RampSync) Run(ctx context.Context, pool *pgxpool.Pool, _ JobEnv) (Result, error) {
	if j.deps.Ramp == nil {
		return Result{}, nil
	}
	if err := j.deps.Ramp.AutoSync(WithSystemActor(ctx), pool); err != nil {
		return Result{}, fmt.Errorf("ramp sync: %w", err)
	}
	return Result{}, nil
}
