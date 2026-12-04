package salesforce

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// lookInterval is the least time between two looks at Salesforce started by people
// opening leads, prospects or customers, however many of them do.
const lookInterval = 2 * time.Minute

// claimLook reports whether a look is due, and if so counts this as it. It is one
// statement, so of several people opening a page together only one starts a look. It
// is never due while Salesforce is not connected or automatic sync is off.
func (s *Service) claimLook(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	now := s.now()
	tag, err := pool.Exec(ctx, `UPDATE sf_connection SET looked_at = $1
		WHERE id = 1 AND auto_sync AND (looked_at IS NULL OR looked_at <= $2)`, now, now.Add(-lookInterval))
	if err != nil {
		return false, fmt.Errorf("salesforce: claim look: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// PullIfDue brings in what Salesforce changed, unless that was done in the last
// lookInterval, and reports whether anything in StoneSuite changed. It runs when someone
// opens leads, prospects or customers, so it only receives: changes made here are sent by
// AutoSync when they are made. A connection that has expired, or another sync already
// running, is not an error: the person only wanted to see their records.
func (s *Service) PullIfDue(ctx context.Context, pool *pgxpool.Pool) (changed bool, err error) {
	due, err := s.claimLook(ctx, pool)
	if err != nil || !due {
		return false, err
	}
	res, err := s.pullNow(ctx, pool)
	switch {
	case errors.Is(err, ErrSyncInProgress), errors.Is(err, ErrNotConnected):
		err = nil
	case errors.Is(err, ErrReauthRequired):
		slog.WarnContext(ctx, "salesforce look skipped: connection expired, reconnect required")
		err = nil
	}
	return res.Received+res.Imported > 0, err
}

// pullNow is the receiving half of SyncAll.
func (s *Service) pullNow(ctx context.Context, pool *pgxpool.Pool) (pullCounts, error) {
	release, err := lockSync(ctx, pool)
	if err != nil {
		return pullCounts{}, err
	}
	defer release()
	a, err := s.prepare(ctx, pool)
	if err != nil {
		return pullCounts{}, err
	}
	return s.pullFirst(ctx, pool, a)
}
