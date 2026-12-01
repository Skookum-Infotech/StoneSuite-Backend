package automation

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/quickbooks"
)

// quickBooksSyncJobName identifies the QuickBooks sync in logs.
const quickBooksSyncJobName = "quickbooks_sync"

// QuickBooksSyncer runs the unattended customer sync for one tenant database
// (implemented by quickbooks.Service). It must do nothing, without error, for a
// tenant that is not connected or has automatic sync switched off.
type QuickBooksSyncer interface {
	AutoSync(ctx context.Context, pool *pgxpool.Pool) (quickbooks.SyncResult, error)
	DrainWebhookEvents(ctx context.Context, pool *pgxpool.Pool) (quickbooks.SyncResult, error)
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
	sysCtx := WithSystemActor(ctx)
	// Webhook events first: they name exactly what QuickBooks changed, so draining
	// them is cheaper than the full sync and leaves it less to reconcile. This is
	// also the backstop for a machine that stopped before its webhook finished.
	res, err := j.deps.QuickBooks.DrainWebhookEvents(sysCtx, pool)
	if err != nil {
		// A stuck queue must not stop the sync that would fix it.
		slog.WarnContext(ctx, "quickbooks webhook drain failed; continuing with the full sync", "err", err)
		res = quickbooks.SyncResult{}
	}
	full, err := j.deps.QuickBooks.AutoSync(sysCtx, pool)
	res.Sent += full.Sent
	res.Received += full.Received
	res.Imported += full.Imported
	res.Linked += full.Linked
	res.Skipped += full.Skipped
	res.Failed += full.Failed
	out := Result{Transitioned: res.Sent + res.Received + res.Imported + res.Linked, Skipped: res.Skipped, Failed: res.Failed}
	if err != nil {
		return out, fmt.Errorf("quickbooks customer sync: %w", err)
	}
	return out, nil
}
