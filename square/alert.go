package square

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/payonline"
	"stonesuite-backend/services"
)

const (
	// settingsLink is the app page an alert opens.
	settingsLink = "/config/integrations/square"
	channelEmail = "email"

	eventAuthError = "integration.square_auth_error"
	eventPayment   = "integration.square_payment_attention"
	alertResource  = "integration"
)

const authErrorMessage = "Square refused the saved access token. Enter a new one to keep taking online payments."

// noteFailure records a refused token and tells the tenant's administrators, once. It
// returns err unchanged.
func (s *Service) noteFailure(ctx context.Context, pool *pgxpool.Pool, err error) error {
	if !errors.Is(err, ErrAuth) {
		return err
	}
	var tenantID string
	uerr := pool.QueryRow(ctx, `UPDATE square_connection SET state = $1, state_message = $2, updated_at = NOW()
		WHERE id = 1 AND state <> $1 RETURNING tenant_id`, StateAuthError, authErrorMessage).Scan(&tenantID)
	switch {
	case errors.Is(uerr, pgx.ErrNoRows): // already known
	case uerr != nil:
		slog.WarnContext(ctx, "square: refused token not recorded", "err", uerr)
	default:
		s.alertAdmins(ctx, pool, tenantID, services.NotificationRequest{
			EventType: eventAuthError, ResourceID: tenantID, Title: "Square connection stopped working",
			Body: authErrorMessage, Link: settingsLink,
		})
	}
	return err
}

// alertAdmins sends req to the tenant's super admins. Best effort: a failure is logged.
func (s *Service) alertAdmins(ctx context.Context, pool *pgxpool.Pool, tenantID string, req services.NotificationRequest) {
	recipients, err := payonline.SuperAdmins(ctx, pool)
	if err != nil || len(recipients) == 0 {
		slog.WarnContext(ctx, "square: nobody to alert", "title", req.Title, "err", err)
		return
	}
	req.TenantID, req.Recipients = tenantID, recipients
	req.Resource, req.Channels = alertResource, []string{channelEmail}
	if err := s.notify(ctx, req); err != nil {
		slog.WarnContext(ctx, "square: alert not sent", "title", req.Title, "err", err)
	}
}
