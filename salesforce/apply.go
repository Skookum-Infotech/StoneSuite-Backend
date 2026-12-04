package salesforce

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"stonesuite-backend/workflow"
)

// applyIncoming writes the values onto the record: only the synced columns, never
// its stage, status or approval state. It returns what was taken and why the rest
// was not.
func applyIncoming(ctx context.Context, q workflow.Querier, r localRecord, in map[string]string) (took, refused []string, err error) {
	p := planText(r, in)
	if p.NewName != "" && p.NewName != r.Name {
		taken := false
		if r.TypeCode == typeCustomer {
			if taken, err = customerNameTaken(ctx, q, r.UUID, p.NewName); err != nil {
				return nil, nil, err
			}
		}
		if taken {
			p.Refused = append(p.Refused, "another StoneSuite customer is already called "+p.NewName)
			p.Took = slices.DeleteFunc(p.Took, func(name string) bool { return name == fCompany })
		} else {
			p.Cols = append(p.Cols, columnChange{"customer_name", p.NewName})
		}
	}
	if err := planGeo(ctx, q, r, in, &p); err != nil {
		return nil, nil, err
	}
	if len(p.Cols) == 0 {
		return nil, p.Refused, nil
	}
	sets := make([]string, 0, len(p.Cols))
	args := []any{r.UUID}
	for _, c := range p.Cols {
		args = append(args, c.Value)
		sets = append(sets, fmt.Sprintf("%s = $%d", c.Column, len(args))) // column names are constants
	}
	if _, err := q.Exec(ctx, `UPDATE customer SET `+strings.Join(sets, ", ")+`,
		customer_updated_at = NOW(), customer_record_version = customer_record_version + 1
		WHERE customer_uuid = $1::uuid AND customer_deleted_at IS NULL`, args...); err != nil {
		return nil, nil, fmt.Errorf("update record: %w", err)
	}
	return p.Took, p.Refused, nil
}

func customerNameTaken(ctx context.Context, q workflow.Querier, uuid, name string) (bool, error) {
	var taken bool
	if err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM customer x
			JOIN lkp_record_type rt ON rt.record_type_id = x.record_type AND rt.record_type_code = $3
			WHERE x.customer_deleted_at IS NULL AND x.customer_uuid <> $1::uuid
			  AND lower(btrim(x.customer_name)) = lower(btrim($2::text)))`, uuid, name, typeCustomer).Scan(&taken); err != nil {
		return false, fmt.Errorf("check customer name: %w", err)
	}
	return taken, nil
}

// planGeo resolves Salesforce's country and state text to StoneSuite's lists. A state
// only means something inside its country, so a new country drops a state that is not
// one of its own.
func planGeo(ctx context.Context, q workflow.Querier, r localRecord, in map[string]string, p *textPlan) error {
	country, newCountry := r.Country, false
	if v, ok := in[fCountry]; ok {
		id, name, err := findCountry(ctx, q, v)
		if err != nil {
			return err
		}
		switch {
		case id == 0:
			p.Refused = append(p.Refused, "StoneSuite has no country called "+v)
		case name != r.Country:
			p.Cols = append(p.Cols, columnChange{"customer_addr_country", id})
			p.Took = append(p.Took, fCountry)
			country, newCountry = name, true
		}
	}
	state, gotState := in[fState]
	if !gotState {
		if !newCountry || r.State == "" {
			return nil
		}
		state = r.State
	}
	id, name, err := findState(ctx, q, country, state)
	if err != nil {
		return err
	}
	if id == 0 {
		if gotState {
			p.Refused = append(p.Refused, "StoneSuite has no state called "+state)
		}
		if newCountry {
			p.Cols = append(p.Cols, columnChange{"customer_addr_state", nil})
		}
		return nil
	}
	if newCountry || name != r.State {
		p.Cols = append(p.Cols, columnChange{"customer_addr_state", id})
		if gotState {
			p.Took = append(p.Took, fState)
		}
	}
	return nil
}

// findCountry matches a name or a 2- or 3-letter code. id is 0 when there is none.
func findCountry(ctx context.Context, q workflow.Querier, text string) (id int, name string, err error) {
	err = q.QueryRow(ctx, `
		SELECT country_id, country_name FROM lkp_country
		WHERE country_deleted_at IS NULL
		  AND lower($1::text) IN (lower(country_name), lower(country_code2), lower(country_code3))
		ORDER BY country_id LIMIT 1`, localCountry(text)).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("look up country: %w", err)
	}
	return id, name, nil
}

// findState matches a state's name or code within the named country (any country
// when there is none). id is 0 when there is no match.
func findState(ctx context.Context, q workflow.Querier, country, text string) (id int, name string, err error) {
	err = q.QueryRow(ctx, `
		SELECT s.state_id, s.state_name FROM lkp_state s JOIN lkp_country c ON c.country_id = s.state_country_id
		WHERE s.state_deleted_at IS NULL AND ($1::text = '' OR c.country_name = $1::text)
		  AND lower($2::text) IN (lower(s.state_name), lower(s.state_code))
		ORDER BY s.state_id LIMIT 1`, country, text).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("look up state: %w", err)
	}
	return id, name, nil
}
