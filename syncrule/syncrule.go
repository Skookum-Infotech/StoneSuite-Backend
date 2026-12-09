// Package syncrule decides which connected integration may change a kind of
// StoneSuite record. Every integration still receives the records it syncs; the
// rule only says whose edits come back. Two kinds of record are shared:
//
//   - customer: QuickBooks, HubSpot and Salesforce all have it. Automatic follows
//     what is connected: QuickBooks (its behaviour before this rule existed), else
//     HubSpot, else Salesforce, else nobody.
//   - lead (leads and prospects, one chain of records): HubSpot and Salesforce
//     both have it. Automatic lets whichever connected CRM changed it last win, as
//     before this rule existed; the admin can pin it to one CRM instead.
//
// Every other synced record comes back from one integration only (QuickBooks
// items, invoices, payments, credit memos and refunds; Ramp bills), so it needs
// no rule. A connection whose provider refused it (lost_at, see connhealth)
// counts as not connected.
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
const (
	EntityCustomer = "customer"
	EntityLead     = "lead" // leads and prospects
)

// Sources a rule can name. SourceAuto is stored as "no row".
const (
	SourceAuto       = "auto"
	SourceQuickBooks = "quickbooks"
	SourceHubSpot    = "hubspot"
	SourceSalesforce = "salesforce"
	SourceNone       = "none" // only StoneSuite changes it; integrations receive it
	// SourceLatest is never stored: it is what Automatic resolves to for a
	// latest-wins entity while more than one of its integrations is connected.
	SourceLatest = "latest"
)

// ErrUnknownEntity and ErrUnknownSource reject a rule nobody can apply.
var (
	ErrUnknownEntity = errors.New("syncrule: unknown entity")
	ErrUnknownSource = errors.New("syncrule: unknown source")
)

// entities lists the rules the UI shows, in order.
var entities = []string{EntityCustomer, EntityLead}

// spec is what one entity's rule may name.
type spec struct {
	// sources are the integrations that can change the entity, in Automatic's
	// order of preference.
	sources []string
	// latestWins makes Automatic let every connected source change it, the last
	// edit winning, instead of preferring the first connected one.
	latestWins bool
}

var specs = map[string]spec{
	EntityCustomer: {sources: []string{SourceQuickBooks, SourceHubSpot, SourceSalesforce}},
	EntityLead:     {sources: []string{SourceHubSpot, SourceSalesforce}, latestWins: true},
}

// Rule is one entity's setting and what it resolves to right now.
type Rule struct {
	Entity string `json:"entity"`
	// Choice is what the admin picked: auto, none or one of Sources.
	Choice string `json:"choice"`
	// Effective is the source actually used: one of Sources, none, or latest (every
	// connected one, last edit wins). It differs from Choice on Automatic, or when
	// the chosen integration is not connected.
	Effective string `json:"effective"`
	// Sources are the integrations that can change this entity, in Automatic's order.
	Sources   []string   `json:"sources"`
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
		SELECT EXISTS (SELECT 1 FROM qbo_connection WHERE id = 1 AND lost_at IS NULL),
		       EXISTS (SELECT 1 FROM hs_connection WHERE id = 1 AND lost_at IS NULL),
		       EXISTS (SELECT 1 FROM sf_connection WHERE id = 1 AND lost_at IS NULL)`).Scan(&qbo, &hs, &sf)
	if err != nil {
		return nil, fmt.Errorf("syncrule: read connections: %w", err)
	}
	return map[string]bool{SourceQuickBooks: qbo, SourceHubSpot: hs, SourceSalesforce: sf}, nil
}

// has reports whether list contains v.
func has(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// resolve turns an entity's choice into the source in force, given what is connected.
func resolve(entity, choice string, connected map[string]bool) string {
	sp := specs[entity]
	if choice == SourceNone {
		return SourceNone
	}
	if choice != SourceAuto && has(sp.sources, choice) && connected[choice] {
		return choice
	}
	var on []string
	for _, src := range sp.sources {
		if connected[src] {
			on = append(on, src)
		}
	}
	switch {
	case len(on) == 0:
		return SourceNone
	case len(on) > 1 && sp.latestWins:
		return SourceLatest
	default:
		return on[0]
	}
}

// effective resolves a customer choice against what is connected.
func effective(choice string, connected map[string]bool) string {
	return resolve(EntityCustomer, choice, connected)
}

// allows reports whether source may change an entity whose rule resolved to eff.
func allows(eff, source string, connected map[string]bool) bool {
	return eff == source || (eff == SourceLatest && connected[source])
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
		r.Effective = resolve(e, r.Choice, conn)
		r.Sources = specs[e].sources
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
	return allows(resolve(entity, r.Choice, conn), source, conn), nil
}

// validEntity and validSource guard Set.
func validEntity(e string) bool { return has(entities, e) }

func validSource(entity, s string) bool {
	return s == SourceAuto || s == SourceNone || has(specs[entity].sources, s)
}

// Set stores the admin's choice for entity; auto removes it. userID may be "".
func Set(ctx context.Context, pool *pgxpool.Pool, entity, source, userID string) error {
	if !validEntity(entity) {
		return ErrUnknownEntity
	}
	if !validSource(entity, source) {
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
