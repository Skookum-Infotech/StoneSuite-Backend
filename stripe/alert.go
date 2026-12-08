package stripe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/services"
)

const (
	// settingsLink is the app page an alert opens.
	settingsLink = "/config/integrations/stripe"
	channelEmail = "email"

	eventAuthError = "integration.stripe_auth_error"
	eventPayment   = "integration.stripe_payment_attention"
	alertResource  = "integration"
)

const authErrorMessage = "Stripe refused the saved key. Enter a new one to keep taking online payments."

// noteFailure records a refused key and tells the tenant's administrators, once. It
// returns err unchanged.
func (s *Service) noteFailure(ctx context.Context, pool *pgxpool.Pool, err error) error {
	if !errors.Is(err, ErrAuth) {
		return err
	}
	var tenantID string
	uerr := pool.QueryRow(ctx, `UPDATE stripe_connection SET state = $1, state_message = $2, updated_at = NOW()
		WHERE id = 1 AND state <> $1 RETURNING tenant_id`, StateAuthError, authErrorMessage).Scan(&tenantID)
	switch {
	case errors.Is(uerr, pgx.ErrNoRows): // already known
	case uerr != nil:
		slog.WarnContext(ctx, "stripe: refused key not recorded", "err", uerr)
	default:
		s.alertAdmins(ctx, pool, tenantID, services.NotificationRequest{
			EventType: eventAuthError, ResourceID: tenantID, Title: "Stripe connection stopped working",
			Body: authErrorMessage, Link: settingsLink,
		})
	}
	return err
}

// alertAdmins sends req to the tenant's super admins. Best effort: a failure is logged.
func (s *Service) alertAdmins(ctx context.Context, pool *pgxpool.Pool, tenantID string, req services.NotificationRequest) {
	recipients, err := superAdmins(ctx, pool)
	if err != nil || len(recipients) == 0 {
		slog.WarnContext(ctx, "stripe: nobody to alert", "title", req.Title, "err", err)
		return
	}
	req.TenantID, req.Recipients = tenantID, recipients
	req.Resource, req.Channels = alertResource, []string{channelEmail}
	if err := s.notify(ctx, req); err != nil {
		slog.WarnContext(ctx, "stripe: alert not sent", "title", req.Title, "err", err)
	}
}

func superAdmins(ctx context.Context, pool *pgxpool.Pool) ([]services.RecipientTarget, error) {
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT u.identity_id::text, u.email, u.full_name
		FROM users u
		JOIN user_roles ur ON ur.user_id = u.id
		JOIN roles r ON r.id = ur.role_id
		WHERE r.key = 'super_admin' AND u.status = 'active' AND u.identity_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("stripe: find administrators: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (services.RecipientTarget, error) {
		var t services.RecipientTarget
		err := row.Scan(&t.UserID, &t.Email, &t.Name)
		return t, err
	})
}
