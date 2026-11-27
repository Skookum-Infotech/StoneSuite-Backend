package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SetAutoSync switches automatic syncing on or off for the tenant's connection.
func (s *Service) SetAutoSync(ctx context.Context, pool *pgxpool.Pool, enabled bool) error {
	tag, err := pool.Exec(ctx, `UPDATE qbo_connection SET auto_sync = $1 WHERE id = 1`, enabled)
	if err != nil {
		return fmt.Errorf("quickbooks: set auto sync: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotConnected
	}
	return nil
}

// autoSyncOn reports whether the tenant is connected with automatic syncing on.
func autoSyncOn(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var on bool
	err := pool.QueryRow(ctx, `SELECT auto_sync FROM qbo_connection WHERE id = 1`).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("quickbooks: read auto sync: %w", err)
	}
	return on, nil
}

// AutoSyncCustomers is the unattended customer sync (the daily tick and the
// on-approval trigger). It does nothing, without error, when the tenant is not
// connected, has switched automatic sync off, or another sync is already running;
// an expired connection is logged for the activity page and left for a person to
// reconnect. Anything else is returned.
func (s *Service) AutoSyncCustomers(ctx context.Context, pool *pgxpool.Pool) (CustomerSyncResult, error) {
	on, err := autoSyncOn(ctx, pool)
	if err != nil || !on {
		return CustomerSyncResult{}, err
	}
	res, err := s.SyncCustomers(ctx, pool, "")
	switch {
	case errors.Is(err, ErrSyncInProgress), errors.Is(err, ErrNotConnected):
		return res, nil
	case errors.Is(err, ErrReauthRequired):
		slog.WarnContext(ctx, "quickbooks automatic sync skipped: connection expired, reconnect required")
		return res, nil
	}
	return res, err
}
