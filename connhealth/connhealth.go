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
//
// A second, different failure is the provider refusing StoneSuite's own app: the
// app was deleted at the provider or its client secret was rotated without the new
// one reaching our config. That hits every tenant at once and no tenant can fix it
// by reconnecting, so it is kept apart (app_refused_at, MarkAppRefused) and logged
// as an error for us to act on. It clears by itself once a check works again.
package connhealth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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

// ErrAppRefused means the provider no longer accepts StoneSuite's own app
// credentials (client id or secret). Each integration wraps it together with its
// own ErrReauthRequired, so code that only stops work on a refused connection
// keeps doing so; the status and the messages check ErrAppRefused first.
var ErrAppRefused = errors.New("the provider no longer accepts StoneSuite's app credentials")

// RefusesApp reports whether a token endpoint's answer to a refresh means the
// provider rejected StoneSuite's app rather than the tenant's grant. OAuth 2.0
// answers a bad client with 401 and "invalid_client" (Salesforce also uses
// "invalid_client_id"); HubSpot's own codes start with "BAD_CLIENT". A refused
// grant is "invalid_grant" or, at HubSpot, "BAD_REFRESH_TOKEN", and stays a
// tenant disconnect.
func RefusesApp(status int, body []byte) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	b := bytes.ToLower(body)
	return bytes.Contains(b, []byte("invalid_client")) || bytes.Contains(b, []byte("bad_client"))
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

// MarkAppRefused records that the provider refused StoneSuite's own app. The first
// time is kept, and only that first time is logged as an error: it is an outage
// for every tenant on this provider and needs us, not the tenant, to act. It
// outlives the caller's context, like a refusal worth remembering should.
func MarkAppRefused(ctx context.Context, pool *pgxpool.Pool, t Table, cause error) {
	if err := t.valid(); err != nil {
		slog.WarnContext(ctx, "connhealth: app refusal not recorded", "err", err)
		return
	}
	tag, err := pool.Exec(context.WithoutCancel(ctx),
		`UPDATE `+string(t)+` SET app_refused_at = NOW() WHERE id = 1 AND app_refused_at IS NULL`)
	if err != nil {
		slog.WarnContext(ctx, "connhealth: app refusal not recorded", "table", string(t), "err", err)
		return
	}
	if tag.RowsAffected() == 1 {
		slog.ErrorContext(ctx, "integration provider refused StoneSuite's app credentials: check the app and its client secret in the server config",
			"table", string(t), "err", cause)
	}
}

// Clear records that the connection works: the provider answered a check, or the
// tenant connected again.
func Clear(ctx context.Context, pool *pgxpool.Pool, t Table) error {
	if err := t.valid(); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `UPDATE `+string(t)+` SET lost_at = NULL, app_refused_at = NULL, checked_at = NOW() WHERE id = 1`); err != nil {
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
// its error means the provider refused the connection. A refused app is marked as
// such (ErrAppRefused, see MarkAppRefused); any other refusal is marked (the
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
	case errors.Is(err, ErrAppRefused):
		MarkAppRefused(ctx, pool, t, err)
		return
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
