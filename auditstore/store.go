// Package auditstore is the tenant-scoped read model for the audit trail
// (audit_logs). It is a browse/list surface — distinct from the workflow/CRM
// record filter engine in query/ — with parameterized filters, RBAC scope
// narrowing on the actor, and opaque keyset pagination. It is append-only from
// the reader's side: no writes live here.
package auditstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxLimit / DefaultLimit bound the page size, mirroring the record query engine.
const (
	MaxLimit     = 100
	DefaultLimit = 25
)

// Scope values narrow which actors' entries are visible. Precedence all>own.
const (
	ScopeAll = "all"
	ScopeOwn = "own"
)

// ErrInvalidCursor is returned when a pagination cursor cannot be decoded.
var ErrInvalidCursor = errors.New("invalid pagination cursor")

// Entry is one audit-log row in the browse view.
type Entry struct {
	ID          string          `json:"id"`
	ActorUserID *string         `json:"actor_user_id"`
	Action      string          `json:"action"`
	Resource    string          `json:"resource"`
	ResourceID  string          `json:"resource_id"`
	Details     json.RawMessage `json:"details"`
	CreatedAt   time.Time       `json:"created_at"`
	// ActorEmail and RecordNumber are "" when unknown.
	ActorEmail   string `json:"actor_email"`
	RecordNumber string `json:"record_number"`
	// RecordDeleted is true when the record has since been deleted.
	RecordDeleted bool `json:"record_deleted"`
}

// Filter is the parameterized query surface for the audit browser.
type Filter struct {
	Resource string     // optional exact match
	Actions  []string   // optional; any of these
	Search   string     // optional; part of anything the log shows (see searchSQL)
	TimeZone string     // IANA zone for dates typed into Search; "" means UTC
	Actor    string     // optional actor_user_id exact match
	From     *time.Time // optional created_at >=
	To       *time.Time // optional created_at <=
	Limit    int        // clamped to [1, MaxLimit]; 0 -> DefaultLimit
	Cursor   string     // opaque keyset cursor from a previous page

	// Scope narrows visible actors; CallerUserID is the tenant users.id of the
	// requester (required for own scope).
	Scope        string
	CallerUserID string
}

// detailsWithOldSQL selects the details column with the row's before-snapshot
// folded in under "old". LogAuditFull stores the before-snapshot in the
// old_value column and only "new" in details, so without this the browse view
// could never show what an update changed — the client diffs details.old
// against details.new. Rows with no old_value (creates, legacy rows) come back
// unchanged.
const detailsWithOldSQL = `CASE WHEN a.old_value IS NULL THEN a.details
			ELSE COALESCE(a.details, '{}'::jsonb) || jsonb_build_object('old', a.old_value) END`

// List returns a page of audit entries newest-first and an opaque cursor for the
// next page ("" when the page is the last one).
func List(ctx context.Context, pool *pgxpool.Pool, f Filter) ([]Entry, string, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}

	conds, args := conditions(f)
	param := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	// Keyset: created_at DESC, id DESC. "after" the cursor means strictly less.
	if f.Cursor != "" {
		ts, id, err := decodeCursor(f.Cursor)
		if err != nil {
			return nil, "", err
		}
		tsP, idP := param(ts), param(id)
		conds = append(conds, "(a.created_at < "+tsP+" OR (a.created_at = "+tsP+" AND a.id < "+idP+"))")
	}

	where := whereSQL(conds)
	// Fetch limit+1 to detect whether another page follows.
	sql := `SELECT a.id, a.actor_user_id, a.action, a.resource, a.resource_id,
		CASE WHEN a.action = 'delete' THEN NULL ELSE ` + detailsWithOldSQL + ` END,
		a.created_at, ` + actorEmailSQL + `, ` + recordNumberSQL() + `, ` + recordDeletedSQL + fromSQL + where + `
		ORDER BY a.created_at DESC, a.id DESC
		LIMIT ` + param(limit+1)

	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, "", fmt.Errorf("list audit logs: %w", err)
	}
	defer rows.Close()

	entries := make([]Entry, 0, limit)
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.ActorUserID, &e.Action, &e.Resource, &e.ResourceID, &e.Details, &e.CreatedAt, &e.ActorEmail, &e.RecordNumber, &e.RecordDeleted); err != nil {
			return nil, "", fmt.Errorf("scan audit log: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list audit logs: %w", err)
	}

	next := ""
	if len(entries) > limit {
		last := entries[limit-1]
		entries = entries[:limit]
		next = encodeCursor(last.CreatedAt, last.ID)
	}
	return entries, next, nil
}

// Count is the number of entries matching f across all pages.
func Count(ctx context.Context, pool *pgxpool.Pool, f Filter) (int, error) {
	conds, args := conditions(f)
	var total int
	if err := pool.QueryRow(ctx, "SELECT count(*)"+fromSQL+whereSQL(conds), args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count audit logs: %w", err)
	}
	return total, nil
}

// conditions builds the parameterized filter and scope clauses, without the
// pagination cursor.
func conditions(f Filter) ([]string, []any) {
	var conds []string
	var args []any
	param := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	if f.Resource != "" {
		conds = append(conds, "a.resource = "+param(f.Resource))
	}
	if len(f.Actions) > 0 {
		conds = append(conds, "a.action = ANY("+param(f.Actions)+")")
	}
	if f.Actor != "" {
		p := param(f.Actor)
		conds = append(conds, "(a.actor_user_id = "+p+" OR e.employee_user_id = "+p+")")
	}
	if f.From != nil {
		conds = append(conds, "a.created_at >= "+param(*f.From))
	}
	if f.To != nil {
		conds = append(conds, "a.created_at <= "+param(*f.To))
	}

	// Scope narrows the actor set. ScopeAll adds nothing.
	switch f.Scope {
	case ScopeOwn:
		conds = append(conds, "a.actor_user_id = "+param(f.CallerUserID))
	}

	if f.Search != "" {
		tz := f.TimeZone
		if tz == "" {
			tz = "UTC"
		}
		conds = append(conds, searchSQL(param("%"+escapeLike(f.Search)+"%"), param(tz)))
	}
	return conds, args
}

func whereSQL(conds []string) string {
	if len(conds) == 0 {
		return ""
	}
	return "WHERE " + strings.Join(conds, " AND ")
}

// encodeCursor builds an opaque base64 cursor from the last row's sort key.
func encodeCursor(ts time.Time, id string) string {
	raw := ts.UTC().Format(time.RFC3339Nano) + "|" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeCursor reverses encodeCursor.
func decodeCursor(cursor string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, "", ErrInvalidCursor
	}
	ts, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", ErrInvalidCursor
	}
	return ts, parts[1], nil
}
