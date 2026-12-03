package agentaction

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"stonesuite-backend/authz"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/workflow"
)

// Audit labels. Table names match the ones the HTTP create paths use.
const (
	auditActionCreate     = "create"
	auditTableCRMActivity = "crm_activity"
	auditTablePurchase    = "purchase_order"
	auditMetaSourceRef    = "source_ref"
)

// Field limits in runes. crm_activity.subject is VARCHAR(200); the body is
// TEXT but capped lower for agent-written content.
const (
	maxSourceRef = 100
	maxSubject   = 200
	maxBody      = 2000
	maxName      = 150
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Register adds the crm_activity and purchase_order create executors.
//
// Neither fires post-commit side effects (task-logged email, PO notification):
// proposedaction has no post-commit hook and the confirm tx must stay atomic.
func Register(reg *proposedaction.Registry) error {
	for _, e := range []proposedaction.Executor{crmActivityExecutor{}, purchaseOrderExecutor{}} {
		if err := reg.Register(proposedaction.KindCreate, e); err != nil {
			return fmt.Errorf("register agent action executors: %w", err)
		}
	}
	return nil
}

// invalid builds a ValidationError; msg must never contain payload values.
func invalid(format string, args ...any) error {
	return &proposedaction.ValidationError{Message: fmt.Sprintf(format, args...)}
}

// strictDecode decodes one JSON object into dst, rejecting unknown fields and trailing data.
func strictDecode(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return invalid("payload is not a valid object for this action")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return invalid("payload has trailing data")
	}
	return nil
}

// checkText validates one string field. field is a code constant, never a value.
func checkText(field, s string, maxRunes int, required, allowNewlines bool) error {
	t := strings.TrimSpace(s)
	if t == "" {
		if required {
			return invalid("%s is required", field)
		}
		return nil
	}
	for _, r := range t {
		if allowNewlines && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return invalid("%s contains invalid characters", field)
		}
	}
	if utf8.RuneCountInString(t) > maxRunes {
		return invalid("%s is too long", field)
	}
	return nil
}

// checkUUID validates a required uuid-shaped id.
func checkUUID(field, s string) error {
	if !uuidPattern.MatchString(s) {
		return invalid("%s is not a valid id", field)
	}
	return nil
}

// actorEmployeeID resolves the caller's employee id; 0 when there is none.
func actorEmployeeID(ctx context.Context, tx pgx.Tx, userID string) (int, error) {
	if userID == "" {
		return 0, nil
	}
	var id int
	err := tx.QueryRow(ctx, `
		SELECT employee_id FROM employee
		WHERE employee_user_id = $1 AND employee_deleted_at IS NULL`, userID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("resolve actor employee: %w", err)
	}
	return id, nil
}

// auditCreate writes the create audit row on tx; provenance (via) comes from ctx.
func auditCreate(ctx context.Context, tx pgx.Tx, caller proposedaction.Caller, resource authz.Resource, table, id, sourceRef string, snapshot map[string]any) error {
	err := workflow.LogAuditFull(ctx, tx, caller.UserID, auditActionCreate, string(resource), id, table,
		nil, snapshot, map[string]any{auditMetaSourceRef: sourceRef}, "", "", "")
	if err != nil {
		return fmt.Errorf("audit proposed %s create: %w", resource, err)
	}
	return nil
}
