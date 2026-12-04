package tenancy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrHubNotLinked means no tenant in the registry owns that HubSpot account.
var ErrHubNotLinked = errors.New("hubspot account is not linked to a tenant")

// LinkHubSpotHub records that tenantID owns a HubSpot account. An account belongs to
// one tenant at a time: linking it again moves it.
func (c *ControlPlane) LinkHubSpotHub(ctx context.Context, hubID int64, tenantID string) error {
	if hubID == 0 || tenantID == "" {
		return errors.New("tenancy: hub link needs a hub id and a tenant id")
	}
	if _, err := c.pool.Exec(ctx, `
		INSERT INTO hs_hub_tenant (hub_id, tenant_id, updated_at) VALUES ($1, $2, NOW())
		ON CONFLICT (hub_id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, updated_at = NOW()`,
		hubID, tenantID); err != nil {
		return fmt.Errorf("tenancy: link hubspot hub: %w", err)
	}
	return nil
}

// UnlinkHubSpotHubsFor forgets every HubSpot account linked to a tenant. No row is
// not an error.
func (c *ControlPlane) UnlinkHubSpotHubsFor(ctx context.Context, tenantID string) error {
	if _, err := c.pool.Exec(ctx, `DELETE FROM hs_hub_tenant WHERE tenant_id = $1`, tenantID); err != nil {
		return fmt.Errorf("tenancy: unlink hubspot hubs: %w", err)
	}
	return nil
}

// TenantIDForHubSpotHub returns the tenant that owns a HubSpot account, or ErrHubNotLinked.
func (c *ControlPlane) TenantIDForHubSpotHub(ctx context.Context, hubID int64) (string, error) {
	var tenantID string
	err := c.pool.QueryRow(ctx, `SELECT tenant_id FROM hs_hub_tenant WHERE hub_id = $1`, hubID).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrHubNotLinked
	}
	if err != nil {
		return "", fmt.Errorf("tenancy: look up hubspot hub: %w", err)
	}
	return tenantID, nil
}
