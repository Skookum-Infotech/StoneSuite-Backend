package tenancy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrRealmNotLinked means no tenant in the registry owns that QuickBooks company.
var ErrRealmNotLinked = errors.New("quickbooks realm is not linked to a tenant")

// LinkQBORealm records that tenantID owns the QuickBooks company realmID. A realm
// belongs to one tenant at a time: re-linking it moves it, which is what happens
// when a company is disconnected from one workspace and connected to another.
func (c *ControlPlane) LinkQBORealm(ctx context.Context, realmID, tenantID, environment string) error {
	if realmID == "" || tenantID == "" {
		return errors.New("tenancy: realm link needs a realm id and a tenant id")
	}
	if _, err := c.pool.Exec(ctx, `
		INSERT INTO qbo_realm_tenant (realm_id, tenant_id, environment, updated_at)
		VALUES ($1, $2, $3, NOW())
		ON CONFLICT (realm_id) DO UPDATE SET tenant_id = EXCLUDED.tenant_id,
			environment = EXCLUDED.environment, updated_at = NOW()`,
		realmID, tenantID, environment); err != nil {
		return fmt.Errorf("tenancy: link quickbooks realm: %w", err)
	}
	return nil
}

// UnlinkQBORealmsFor forgets every realm linked to a tenant. It is keyed on the
// tenant rather than the realm because a disconnect has already deleted the
// tenant's qbo_connection row by the time it runs, so the realm id may be gone.
// No row is not an error.
func (c *ControlPlane) UnlinkQBORealmsFor(ctx context.Context, tenantID string) error {
	if tenantID == "" {
		return nil
	}
	if _, err := c.pool.Exec(ctx, `DELETE FROM qbo_realm_tenant WHERE tenant_id = $1`, tenantID); err != nil {
		return fmt.Errorf("tenancy: unlink quickbooks realms: %w", err)
	}
	return nil
}

// TenantIDForQBORealm returns the tenant that owns a QuickBooks company, or
// ErrRealmNotLinked. Callers handling a webhook treat that error as "not ours".
func (c *ControlPlane) TenantIDForQBORealm(ctx context.Context, realmID string) (string, error) {
	if realmID == "" {
		return "", ErrRealmNotLinked
	}
	var tenantID string
	err := c.pool.QueryRow(ctx, `SELECT tenant_id FROM qbo_realm_tenant WHERE realm_id = $1`, realmID).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrRealmNotLinked
	}
	if err != nil {
		return "", fmt.Errorf("tenancy: look up quickbooks realm: %w", err)
	}
	return tenantID, nil
}

// LinkedQBORealms returns every realm the index knows, keyed by realm id. Used to
// tell which tenants a rebuild has already covered.
func (c *ControlPlane) LinkedQBORealms(ctx context.Context) (map[string]string, error) {
	rows, err := c.pool.Query(ctx, `SELECT realm_id, tenant_id FROM qbo_realm_tenant`)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list quickbooks realms: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var realmID, tenantID string
		if err := rows.Scan(&realmID, &tenantID); err != nil {
			return nil, fmt.Errorf("tenancy: scan quickbooks realm: %w", err)
		}
		out[realmID] = tenantID
	}
	return out, rows.Err()
}
