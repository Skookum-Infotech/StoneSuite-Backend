// Package connhealth remembers when an OAuth integration's connection stopped
// working. A tenant can remove StoneSuite from inside QuickBooks, HubSpot,
// Salesforce or Ramp without telling us: the connection row stays, so on its own
// the integration would keep reporting "Connected" while every sync fails.
//
// Each integration marks its connection lost when the provider refuses the
// refresh token (Mark), clears the mark when a check or a reconnect works
// (Clear), and lets a status read run a live check at most once per CheckEvery
// (Claim), so opening the Integrations hub notices a disconnect within minutes
// without any background probe waking the backend.
package connhealth

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Table names one integration's single-row connection table. Only the constants
// below exist, so the name is never user input.
type Table string

// The OAuth connection tables that carry lost_at and checked_at.
const (
	QuickBooks Table = "qbo_connection"
	HubSpot    Table = "hs_connection"
	Salesforce Table = "sf_connection"
	Ramp       Table = "ramp_connection"
)

// CheckEvery is how often a status read may ask the provider whether the
// connection still works.
const CheckEvery = 5 * time.Minute

// CheckTimeout bounds that live check, so a slow provider never stalls the page.
const CheckTimeout = 8 * time.Second

// valid guards against a Table built from anything but the constants.
func (t Table) valid() error {
	switch t {
	case QuickBooks, HubSpot, Salesforce, Ramp:
		return nil
	}
	return fmt.Errorf("connhealth: unknown connection table %q", string(t))
}

// Mark records that the provider refused the connection. The first time is kept,
// so the page can say since when.
func Mark(ctx context.Context, pool *pgxpool.Pool, t Table) error {
	if err := t.valid(); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `UPDATE `+string(t)+` SET lost_at = COALESCE(lost_at, NOW()) WHERE id = 1`); err != nil {
		return fmt.Errorf("connhealth: mark %s lost: %w", t, err)
	}
	return nil
}

// Clear records that the connection works: the provider answered a check, or the
// tenant connected again.
func Clear(ctx context.Context, pool *pgxpool.Pool, t Table) error {
	if err := t.valid(); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `UPDATE `+string(t)+` SET lost_at = NULL, checked_at = NOW() WHERE id = 1`); err != nil {
		return fmt.Errorf("connhealth: clear %s: %w", t, err)
	}
	return nil
}

// Claim reports whether a live check is due, and if so takes it: checked_at moves
// to now in the same statement, so two status reads at once run one check.
func Claim(ctx context.Context, pool *pgxpool.Pool, t Table) (bool, error) {
	if err := t.valid(); err != nil {
		return false, err
	}
	tag, err := pool.Exec(ctx, `
		UPDATE `+string(t)+` SET checked_at = NOW()
		WHERE id = 1 AND (checked_at IS NULL OR checked_at < NOW() - make_interval(secs => $1))`,
		CheckEvery.Seconds())
	if err != nil {
		return false, fmt.Errorf("connhealth: claim %s check: %w", t, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Verify asks the provider whether the connection still works, when a check is
// due. check is the integration's own connection check; refused reports whether
// its error means the provider refused the connection. A refusal is marked (the
// token code has usually marked it already); a success clears any mark; any other
// failure — a network error, a provider outage — changes nothing, since it says
// nothing about whether the tenant disconnected. It never fails the caller: a
// status read must still answer when the check cannot run.
func Verify(ctx context.Context, pool *pgxpool.Pool, t Table, check func(context.Context) error, refused func(error) bool) {
	due, err := Claim(ctx, pool, t)
	if err != nil || !due {
		if err != nil {
			slog.WarnContext(ctx, "connection check skipped", "table", string(t), "err", err)
		}
		return
	}
	cctx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	err = check(cctx)
	switch {
	case err == nil:
		err = Clear(ctx, pool, t)
	case refused(err):
		err = Mark(ctx, pool, t)
	default:
		slog.InfoContext(ctx, "connection check inconclusive", "table", string(t), "err", err)
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "connection check not recorded", "table", string(t), "err", err)
	}
}
