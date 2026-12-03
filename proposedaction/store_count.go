package proposedaction

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrEmptyIdentity is returned when a count is requested without an identity id.
var ErrEmptyIdentity = errors.New("identity id is required")

// CountSince counts every proposal (any status) the identity created at or after since.
func (s *Store) CountSince(ctx context.Context, q Querier, identityID string, since time.Time) (int, error) {
	if identityID == "" {
		return 0, ErrEmptyIdentity
	}
	var n int
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM ai_proposed_action WHERE identity_id = $1 AND created_at >= $2`,
		identityID, since).Scan(&n); err != nil {
		return 0, fmt.Errorf("count proposed actions since: %w", err)
	}
	return n, nil
}
