// Package syncrule decides which connected integration may change a kind of
// StoneSuite record. Every integration still receives the records it syncs; the
// rule only says whose edits come back. Today the one shared record is the
// customer (QuickBooks, HubSpot and Salesforce all have it); leads and prospects
// exist only in HubSpot and Salesforce, whose latest edit wins, so they need no rule.
//
// The tenant admin picks a source per entity, or leaves it on Automatic, which
// follows what is connected: QuickBooks when it is connected (its behaviour
// before this rule existed), else HubSpot, else Salesforce,
// else nobody.
package syncrule

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Entities a rule can be set for.
const EntityCustomer = "customer"

// Sources a rule can name. SourceAuto is stored as "no row".
const (
	SourceAuto       = "auto"
	SourceQuickBooks = "quickbooks"
	SourceHubSpot    = "hubspot"
	SourceSalesforce = "salesforce"
	SourceNone       = "none" // only StoneSuite changes it; integrations receive it
)

// ErrUnknownEntity and ErrUnknownSource reject a rule nobody can apply.
var (
	ErrUnknownEntity = errors.New("syncrule: unknown entity")
	ErrUnknownSource = errors.New("syncrule: unknown source")
)

// entities lists the rules the UI shows, in order.
var entities = []string{EntityCustomer}

// Rule is one entity's setting and what it resolves to right now.
type Rule struct {
	Entity string `json:"entity"`
	// Choice is what the admin picked: auto, quickbooks, hubspot, salesforce or none.
	Choice string `json:"choice"`
	// Effective is the source actually used: quickbooks, hubspot, salesforce or none. It differs
	// from Choice on Automatic, or when the chosen integration is not connected.
	Effective string     `json:"effective"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	UpdatedBy string     `json:"updatedBy,omitempty"`
}

// Rules is every rule plus which integrations are connected.
type Rules struct {
	Rules     []Rule   `json:"rules"`
	Connected []string `json:"connected"`
}

// connections reports which integrations the tenant has connected.
func connections(ctx context.Context, pool *pgxpool.Pool) (map[string]bool, error) {
	var qbo, hs, sf bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM qbo_connection WHERE id = 1),
		       EXISTS (SELECT 1 FROM hs_connection WHERE id = 1),
		       EXISTS (SELECT 1 FROM sf_connection WHERE id = 1)`).Scan(&qbo, &hs, &sf)
	if err != nil {
		return nil, fmt.Errorf("syncrule: read connections: %w", err)
	}
	return map[string]bool{SourceQuickBooks: qbo, SourceHubSpot: hs, SourceSalesforce: sf}, nil
}

// effective resolves a choice against what is connected.
func effective(choice string, connected map[string]bool) string {
	switch {
	case choice == SourceNone:
		return SourceNone
	case choice != SourceAuto && connected[choice]:
		return choice
	case connected[SourceQuickBooks]:
		return SourceQuickBooks
	case connected[SourceHubSpot]:
		return SourceHubSpot
	case connected[SourceSalesforce]:
		return SourceSalesforce
	default:
		return SourceNone
	}
}

// load reads one entity's stored choice (auto when none is stored).
func load(ctx context.Context, pool *pgxpool.Pool, entity string) (Rule, error) {
	r := Rule{Entity: entity, Choice: SourceAuto}
	var (
		at time.Time
		by *string
	)
	err := pool.QueryRow(ctx, `
		SELECT s.source, s.updated_at, u.email
		FROM integration_sync_rule s LEFT JOIN users u ON u.id = s.updated_by
		WHERE s.entity = $1`, entity).Scan(&r.Choice, &at, &by)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil
	}
	if err != nil {
		return r, fmt.Errorf("syncrule: load %s rule: %w", entity, err)
	}
	r.UpdatedAt = &at
	if by != nil {
		r.UpdatedBy = *by
	}
	return r, nil
}

// List returns every rule, resolved.
func List(ctx context.Context, pool *pgxpool.Pool) (Rules, error) {
	conn, err := connections(ctx, pool)
	if err != nil {
		return Rules{}, err
	}
	out := Rules{Connected: []string{}}
	for _, src := range []string{SourceQuickBooks, SourceHubSpot, SourceSalesforce} {
		if conn[src] {
			out.Connected = append(out.Connected, src)
		}
	}
	for _, e := range entities {
		r, err := load(ctx, pool, e)
		if err != nil {
			return Rules{}, err
		}
		r.Effective = effective(r.Choice, conn)
		out.Rules = append(out.Rules, r)
	}
	return out, nil
}

// MayChange reports whether the integration named source may change StoneSuite
// records of entity right now.
func MayChange(ctx context.Context, pool *pgxpool.Pool, entity, source string) (bool, error) {
	conn, err := connections(ctx, pool)
	if err != nil {
		return false, err
	}
	r, err := load(ctx, pool, entity)
	if err != nil {
		return false, err
	}
	return effective(r.Choice, conn) == source, nil
}

// validEntity and validSource guard Set.
func validEntity(e string) bool {
	for _, k := range entities {
		if k == e {
			return true
		}
	}
	return false
}

func validSource(s string) bool {
	switch s {
	case SourceAuto, SourceQuickBooks, SourceHubSpot, SourceSalesforce, SourceNone:
		return true
	}
	return false
}

// Set stores the admin's choice for entity; auto removes it. userID may be "".
func Set(ctx context.Context, pool *pgxpool.Pool, entity, source, userID string) error {
	if !validEntity(entity) {
		return ErrUnknownEntity
	}
	if !validSource(source) {
		return ErrUnknownSource
	}
	if source == SourceAuto {
		if _, err := pool.Exec(ctx, `DELETE FROM integration_sync_rule WHERE entity = $1`, entity); err != nil {
			return fmt.Errorf("syncrule: clear %s rule: %w", entity, err)
		}
		return nil
	}
	var by *string
	if userID != "" {
		by = &userID
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO integration_sync_rule (entity, source, updated_by) VALUES ($1, $2, $3::uuid)
		ON CONFLICT (entity) DO UPDATE
		SET source = EXCLUDED.source, updated_by = EXCLUDED.updated_by, updated_at = NOW()`,
		entity, source, by); err != nil {
		return fmt.Errorf("syncrule: save %s rule: %w", entity, err)
	}
	return nil
}
