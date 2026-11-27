package quickbooks

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// geo resolves QuickBooks' free-text country and state codes against the
// tenant's country and state lookup tables.
type geo struct {
	country   map[string]string // lower-case name / 2-letter / 3-letter -> 3-letter code
	countryID map[string]int    // 3-letter code -> id
	stateID   map[string]int    // "USA|CA" -> id
	stateAny  map[string]int    // "CA" -> id of the first state with that code
}

func loadGeo(ctx context.Context, pool *pgxpool.Pool) (*geo, error) {
	g := &geo{country: map[string]string{}, countryID: map[string]int{}, stateID: map[string]int{}, stateAny: map[string]int{}}
	rows, err := pool.Query(ctx, `
		SELECT country_id, country_name, country_code2, country_code3 FROM lkp_country
		WHERE country_deleted_at IS NULL ORDER BY country_id`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: load countries: %w", err)
	}
	for rows.Next() {
		var id int
		var name, c2, c3 string
		if err := rows.Scan(&id, &name, &c2, &c3); err != nil {
			rows.Close()
			return nil, fmt.Errorf("quickbooks: scan country: %w", err)
		}
		c3 = strings.ToUpper(c3)
		g.countryID[c3] = id
		for _, k := range []string{name, c2, c3} {
			g.country[strings.ToLower(strings.TrimSpace(k))] = c3
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("quickbooks: read countries: %w", err)
	}
	srows, err := pool.Query(ctx, `
		SELECT s.state_id, UPPER(s.state_code), UPPER(c.country_code3)
		FROM lkp_state s JOIN lkp_country c ON c.country_id = s.state_country_id
		WHERE s.state_deleted_at IS NULL ORDER BY s.state_id`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: load states: %w", err)
	}
	defer srows.Close()
	for srows.Next() {
		var id int
		var code, c3 string
		if err := srows.Scan(&id, &code, &c3); err != nil {
			return nil, fmt.Errorf("quickbooks: scan state: %w", err)
		}
		g.stateID[c3+"|"+code] = id
		if _, seen := g.stateAny[code]; !seen {
			g.stateAny[code] = id
		}
	}
	if err := srows.Err(); err != nil {
		return nil, fmt.Errorf("quickbooks: read states: %w", err)
	}
	return g, nil
}

// countryCode normalises QuickBooks' Country text to a 3-letter code; text it
// cannot place is kept (upper-cased) so it still compares consistently.
func (g *geo) countryCode(s string) string {
	t := strings.TrimSpace(s)
	if t == "" {
		return ""
	}
	if c, ok := g.country[strings.ToLower(t)]; ok {
		return c
	}
	return strings.ToUpper(t)
}

// countryIDOf returns the country's id as a SQL value, or nil when unknown.
func (g *geo) countryIDOf(code3 string) any {
	if id, ok := g.countryID[strings.ToUpper(code3)]; ok {
		return id
	}
	return nil
}

// stateIDOf returns the state's id as a SQL value, or nil when unknown. With no
// country it falls back to the first state carrying that code.
func (g *geo) stateIDOf(country3, state string) any {
	state = strings.ToUpper(strings.TrimSpace(state))
	if id, ok := g.stateID[strings.ToUpper(country3)+"|"+state]; ok {
		return id
	}
	if country3 == "" {
		if id, ok := g.stateAny[state]; ok {
			return id
		}
	}
	return nil
}
