package quickbooks

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/connhealth"
)

// accessToken is lockedAccessToken, plus: when the provider refuses the refresh
// token — the tenant removed StoneSuite on the provider's side, or the grant
// expired — the connection is marked lost, so its status stops reading
// "Connected" (see connhealth).
func (s *Service) accessToken(ctx context.Context, pool *pgxpool.Pool, force bool) (token, realmID string, err error) {
	token, realmID, err = s.lockedAccessToken(ctx, pool, force)
	switch {
	case errors.Is(err, connhealth.ErrAppRefused):
		// StoneSuite's app was refused, not the tenant's grant: reconnecting won't help.
		connhealth.MarkAppRefused(ctx, pool, connhealth.QuickBooks, err)
	case errors.Is(err, ErrReauthRequired):
		s.markLost(ctx, pool)
	}
	return token, realmID, err
}

// markLost records a refused connection. It outlives the caller's context, since
// the refusal is worth remembering even when the request that hit it was cancelled.
func (s *Service) markLost(ctx context.Context, pool *pgxpool.Pool) {
	if err := connhealth.Mark(context.WithoutCancel(ctx), pool, connhealth.QuickBooks); err != nil {
		slog.WarnContext(ctx, "quickbooks: could not mark the connection lost", "err", err)
	}
}

// Verify asks the provider whether the connection still works, at most once per
// connhealth.CheckEvery, so a status read notices a disconnect made on the
// provider's side. It never fails: the status is read either way.
func (s *Service) Verify(ctx context.Context, pool *pgxpool.Pool) {
	connhealth.Verify(ctx, pool, connhealth.QuickBooks, func(c context.Context) error {
		_, err := s.Check(c, pool)
		return err
	}, func(err error) bool { return errors.Is(err, ErrReauthRequired) })
}

// MarkWorking clears a lost mark after the provider answered a check, so a
// connection that recovered reads "Connected" again straight away.
func (s *Service) MarkWorking(ctx context.Context, pool *pgxpool.Pool) {
	if err := connhealth.Clear(ctx, pool, connhealth.QuickBooks); err != nil {
		slog.WarnContext(ctx, "quickbooks: could not clear the lost-connection mark", "err", err)
	}
}
