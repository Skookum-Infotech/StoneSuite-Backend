package hubspot

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	propModified = "lastmodifieddate"
	// pollPageSize and maxPollPages bound one look for changed contacts.
	pollPageSize = 200
	maxPollPages = 20
	// pollOverlap re-reads a little before the last look, because HubSpot's search
	// lags its writes by a few seconds.
	pollOverlap = 2 * time.Minute
)

// modifiedContact is one contact that changed, and when.
type modifiedContact struct {
	ID string
	At time.Time
}

// modifiedSince lists contacts HubSpot changed at or after since, oldest first. more
// is true when the page cap cut the list short.
func (a *api) modifiedSince(ctx context.Context, since time.Time) (out []modifiedContact, more bool, err error) {
	req := map[string]any{
		"filterGroups": []any{map[string]any{"filters": []any{map[string]string{
			"propertyName": propModified, "operator": "GTE", "value": strconv.FormatInt(since.UnixMilli(), 10),
		}}}},
		"sorts":      []any{map[string]string{"propertyName": propModified, "direction": "ASCENDING"}},
		"properties": []string{propModified},
		"limit":      pollPageSize,
	}
	for page := 0; page < maxPollPages; page++ {
		var resp struct {
			Results []crmObject `json:"results"`
			Paging  struct {
				Next struct {
					After string `json:"after"`
				} `json:"next"`
			} `json:"paging"`
		}
		if err := a.call(ctx, http.MethodPost, objectPaths[ObjectContact]+"/search", req, &resp); err != nil {
			return nil, false, err
		}
		for _, o := range resp.Results {
			at, err := time.Parse(time.RFC3339, o.Properties[propModified])
			if err != nil {
				return nil, false, fmt.Errorf("hubspot: contact %s has no readable change time: %w", o.ID, err)
			}
			out = append(out, modifiedContact{o.ID, at})
		}
		if resp.Paging.Next.After == "" {
			return out, false, nil
		}
		req["after"] = resp.Paging.Next.After
	}
	return out, true, nil
}

// queueModified asks HubSpot which contacts changed since the last look and queues
// the ones linked here, so edits arrive even where webhooks cannot (a local machine,
// or before the webhook is set up) and a missed notification is made good. Contacts
// whose last change was our own push are left out.
func (s *Service) queueModified(ctx context.Context, pool *pgxpool.Pool, a *api) error {
	var since time.Time
	if err := pool.QueryRow(ctx, `SELECT COALESCE(pull_cursor, connected_at) FROM hs_connection WHERE id = 1`).Scan(&since); err != nil {
		return fmt.Errorf("hubspot: read pull cursor: %w", err)
	}
	next := s.now().Add(-pollOverlap)
	changed, more, err := a.modifiedSince(ctx, since)
	if err != nil {
		return err
	}
	if more && len(changed) > 0 {
		// Carry on from where the list was cut, unless that would not move at all.
		if last := changed[len(changed)-1].At; last.After(since) {
			next = last
		}
	}
	for _, c := range changed {
		if _, err := pool.Exec(ctx, `
			INSERT INTO hs_webhook_event (hs_id)
			SELECT $1::text WHERE (SELECT MAX(last_synced_at) FROM hs_entity_map
				WHERE object_type = $2 AND hs_id = $1::text) < $3::timestamptz
			ON CONFLICT (hs_id) WHERE processed_at IS NULL DO UPDATE SET attempts = 0`,
			c.ID, ObjectContact, c.At); err != nil {
			return fmt.Errorf("hubspot: queue changed contact: %w", err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE hs_connection SET pull_cursor = GREATEST(pull_cursor, $1::timestamptz) WHERE id = 1`, next); err != nil {
		return fmt.Errorf("hubspot: save pull cursor: %w", err)
	}
	return nil
}
