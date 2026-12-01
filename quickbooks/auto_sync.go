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

// add folds another run's counts into r.
func (r *SyncResult) add(o SyncResult) {
	r.Sent += o.Sent
	r.Received += o.Received
	r.Imported += o.Imported
	r.Linked += o.Linked
	r.Skipped += o.Skipped
	r.Failed += o.Failed
}

// AutoSync is the unattended sync (the daily tick and the on-change trigger): customers,
// then items, invoices, payments, credit memos and refunds. It does nothing, without error, when the tenant is not connected, has
// switched automatic sync off, or another sync is already running; an expired
// connection is logged and left for a person to reconnect. A failure in one entity
// does not stop the next; the errors are returned together.
func (s *Service) AutoSync(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	on, err := autoSyncOn(ctx, pool)
	if err != nil || !on {
		return SyncResult{}, err
	}
	steps := []struct {
		name string
		run  func() (SyncResult, error)
	}{
		{"customers", func() (SyncResult, error) { return s.SyncCustomers(ctx, pool, "") }},
		{"items", func() (SyncResult, error) { return s.SyncItems(ctx, pool) }},
		// Invoices last: one is sent only once its customer and items are linked.
		{"invoices", func() (SyncResult, error) { return s.SyncInvoices(ctx, pool) }},
		// Payments after invoices: one is sent only once the invoices it pays are linked.
		{"payments", func() (SyncResult, error) { return s.SyncPayments(ctx, pool) }},
		// Credit memos last: they and where they were applied need the invoices linked.
		{"credit memos", func() (SyncResult, error) { return s.SyncCreditMemos(ctx, pool) }},
		{"refunds", func() (SyncResult, error) { return s.SyncRefunds(ctx, pool) }},
	}
	var (
		total SyncResult
		errs  []error
	)
	for _, step := range steps {
		res, err := step.run()
		total.add(res)
		switch {
		case errors.Is(err, ErrSyncInProgress), errors.Is(err, ErrNotConnected):
			return total, nil
		case errors.Is(err, ErrReauthRequired):
			slog.WarnContext(ctx, "quickbooks automatic sync skipped: connection expired, reconnect required")
			return total, nil
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", step.name, err))
		}
	}
	return total, errors.Join(errs...)
}
