package controllers

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/globalsearch"
)

const (
	// entitySearchCap is how many matches an entity-name search reads.
	entitySearchCap = 6
	// entityMaxListed is how many candidate names a "which one" question offers.
	entityMaxListed = 5
	// entityNameMaxLen caps a user-supplied name echoed back in an answer.
	entityNameMaxLen = 80
)

// entityKind names one resolvable party type and the wording its clarifying questions use.
type entityKind struct {
	providerKey string // globalsearch provider key
	noun        string // "customer"
	collection  string // "Customers": where the user can pick one from
}

var (
	kindCustomer = entityKind{providerKey: "customer", noun: "customer", collection: "Customers"}
	kindVendor   = entityKind{providerKey: "vendor", noun: "vendor", collection: "Vendors"}
)

// entityPick is the outcome of resolving a name: a record, or a clarifying question.
type entityPick struct {
	id      string
	name    string
	clarify string
}

// resolved reports whether the name resolved to exactly one record.
func (p entityPick) resolved() bool { return p.clarify == "" }

// pickEntity chooses the record a typed name refers to: exactly one
// case-insensitive exact DisplayName match, else the only result, else a
// clarifying question (none found, or which of several).
func pickEntity(kind entityKind, name string, results []globalsearch.Result) entityPick {
	if len(results) == 0 {
		return entityPick{clarify: fmt.Sprintf(`I couldn't find a %s named "%s". Check the spelling or pick one from %s.`, kind.noun, cleanEntityName(name), kind.collection)}
	}
	var exact []globalsearch.Result
	for _, r := range results {
		if strings.EqualFold(strings.TrimSpace(r.DisplayName), strings.TrimSpace(name)) {
			exact = append(exact, r)
		}
	}
	switch {
	case len(exact) == 1:
		return entityPick{id: exact[0].ID, name: exact[0].DisplayName}
	case len(exact) == 0 && len(results) == 1:
		return entityPick{id: results[0].ID, name: results[0].DisplayName}
	}
	candidates := results
	if len(exact) > 1 {
		candidates = exact
	}
	names := make([]string, 0, entityMaxListed)
	for _, r := range candidates {
		if len(names) == entityMaxListed {
			break
		}
		names = append(names, cleanEntityName(r.DisplayName))
	}
	return entityPick{clarify: fmt.Sprintf("Which %s did you mean: %s?", kind.noun, joinNames(names))}
}

// joinNames renders ["a"] as "a", ["a","b"] as "a or b" and ["a","b","c"] as "a, b or c".
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	default:
		return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
	}
}

// cleanEntityName makes a name safe to quote in an answer: quotes and line
// breaks removed, whitespace collapsed, length capped.
func cleanEntityName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '"', '\'', '`', '\n', '\r', '\t':
			return ' '
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	if runes := []rune(name); len(runes) > entityNameMaxLen {
		name = string(runes[:entityNameMaxLen])
	}
	return name
}

// searchEntityUnderScope searches the kind's provider under the caller's own
// read scope. A caller without read permission gets no matches, exactly like a
// name that does not exist.
func searchEntityUnderScope(ctx context.Context, pool *pgxpool.Pool, identityID string, kind entityKind, name string) ([]globalsearch.Result, error) {
	for _, p := range globalsearch.All() {
		if p.Key != kind.providerKey {
			continue
		}
		decision, err := authz.Check(ctx, pool, identityID, p.Resource, authz.ActionRead)
		if err != nil {
			return nil, fmt.Errorf("check %s read: %w", kind.noun, err)
		}
		if !decision.Allowed {
			// Logged, but answered exactly like an unknown name; the name itself is never logged.
			slog.WarnContext(ctx, "security event", "security_event", "permission_denied",
				"source", "ai_router", "resource", p.Resource, "action", authz.ActionRead, "identity_id", identityID)
			return nil, nil
		}
		results, _, err := p.Search(ctx, pool, decision.Scope, identityID, name, entitySearchCap)
		if err != nil {
			return nil, fmt.Errorf("search %ss: %w", kind.noun, err)
		}
		return results, nil
	}
	return nil, fmt.Errorf("no %s search provider registered", kind.noun)
}
