package crmstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/duplicate"
	"stonesuite-backend/workflow"
)

// relationalStore is the DesignV2 implementation: a single customer table
// keyed by record_type (LEAD/PROS/CUST), with statuses and transitions driven
// by lkp_crm_status. Lead/Prospect/Customer are views of one table; advancing a
// record to a status of a later type relocates it to that listing (forward-only).
// See ADR-002 — this supersedes the earlier crm_record master table.
type relationalStore struct{}

// customerKey is the CRM workflow key of the customer stage.
const customerKey = "customer"

// leadKey is the CRM workflow key of the lead stage.
const leadKey = "lead"

var _ Store = (*relationalStore)(nil)

// CRM stage ranks: a record may only advance to an equal-or-higher rank.
var crmKeyToCode = map[string]string{"lead": "LEAD", "prospect": "PROS", "customer": "CUST"}
var crmCodeToKey = map[string]string{"LEAD": "lead", "PROS": "prospect", "CUST": "customer"}
var crmCodeRank = map[string]int{"LEAD": 1, "PROS": 2, "CUST": 3}

// CRMWorkflowKeys returns the CRM workflow keys ("lead", "prospect",
// "customer") in stage order, for callers that need to enumerate every CRM
// record type regardless of design version (e.g. the RAG index reconciliation
// sweep and reindex trigger).
func CRMWorkflowKeys() []string { return []string{"lead", "prospect", "customer"} }

// RecordTypeCodeForKey maps a CRM workflow key ("lead"|"prospect"|"customer")
// to its v2 relational record_type_code ("LEAD"|"PROS"|"CUST"), for callers
// (e.g. the workflow-scoped approver config endpoints) that only have the
// workflow's key, not a record id, to resolve from.
func RecordTypeCodeForKey(key string) (string, bool) {
	code, ok := crmKeyToCode[key]
	return code, ok
}

// fkind is the storage kind of a customer column, controlling how it is scanned
// from and written to the database and represented in the CoreFields map.
type fkind int

const (
	kStr  fkind = iota // VARCHAR/TEXT — round-tripped as a string
	kFK                // nullable INTEGER FK — CoreFields holds the id as a string
	kInt               // nullable plain INTEGER — CoreFields holds it as a string
	kBool              // NOT NULL BOOLEAN
	kDec               // nullable DECIMAL — CoreFields holds it as a string
	kDate              // nullable DATE — CoreFields holds 'YYYY-MM-DD'
)

// cfield maps a CoreFields key to a customer column. The registry is the single
// source of truth for the SELECT/INSERT/UPDATE column lists, so adding a field
// is a one-line change. always=true keeps a string field present in CoreFields
// even when empty (the six built-in text fields the frontend always expects).
type cfield struct {
	core   string
	col    string
	kind   fkind
	always bool
}

// customerFields is the full customer column registry (ADR-002). The first six
// (always) are the built-in contact fields; the rest map the workbook's rich
// fields. record_type, statuses, owner, approval, lineage and audit columns are
// handled explicitly (not in this registry).
var customerFields = []cfield{
	// core key == col: frontend always sends the DB column name as the field key.
	{"customer_name", "customer_name", kStr, true},
	{"customer_authorized_person_fname", "customer_authorized_person_fname", kStr, true},
	{"customer_authorized_person_lname", "customer_authorized_person_lname", kStr, true},
	{"customer_contact_email", "customer_contact_email", kStr, true},
	{"customer_primary_phonenum", "customer_primary_phonenum", kStr, true},
	{"customer_addr_line1", "customer_addr_line1", kStr, true},

	{"customer_type", "customer_type", kFK, false},
	{"customer_ar_status", "customer_ar_status", kFK, false},
	{"customer_payment_terms", "customer_payment_terms", kFK, false},
	{"customer_currency", "customer_currency", kFK, false},
	{"customer_addr_country", "customer_addr_country", kFK, false},
	{"customer_addr_state", "customer_addr_state", kFK, false},
	{"customer_lead_source", "customer_lead_source", kFK, false},
	{"customer_preferred_contact_method", "customer_preferred_contact_method", kFK, false},

	{"customer_dba_name", "customer_dba_name", kStr, false},
	{"customer_tax_id", "customer_tax_id", kStr, false},
	{"customer_is_child", "customer_is_child", kBool, false},
	{"customer_parent_company", "customer_parent_company", kFK, false},
	{"customer_accounts_email", "customer_accounts_email", kStr, false},
	{"customer_addl_email", "customer_addl_email", kStr, false},
	{"customer_alt_phonenum", "customer_alt_phonenum", kStr, false},
	{"customer_faxnum", "customer_faxnum", kStr, false},
	{"customer_cmpny_website", "customer_cmpny_website", kStr, false},
	{"customer_addr_line2", "customer_addr_line2", kStr, false},
	{"customer_addr_suitenum", "customer_addr_suitenum", kStr, false},
	{"customer_addr_city", "customer_addr_city", kStr, false},
	{"customer_addr_zip", "customer_addr_zip", kStr, false},

	{"customer_is_bill_as_primary", "customer_is_bill_as_primary", kBool, false},
	{"customer_bill_addr_line1", "customer_bill_addr_line1", kStr, false},
	{"customer_bill_addr_line2", "customer_bill_addr_line2", kStr, false},
	{"customer_bill_addr_suitenum", "customer_bill_addr_suitenum", kStr, false},
	{"customer_bill_addr_city", "customer_bill_addr_city", kStr, false},
	{"customer_bill_addr_state", "customer_bill_addr_state", kFK, false},
	{"customer_bill_addr_zip", "customer_bill_addr_zip", kStr, false},
	{"customer_bill_addr_country", "customer_bill_addr_country", kFK, false},

	{"customer_is_ship_as_primary", "customer_is_ship_as_primary", kBool, false},
	{"customer_ship_addr_line1", "customer_ship_addr_line1", kStr, false},
	{"customer_ship_addr_line2", "customer_ship_addr_line2", kStr, false},
	{"customer_ship_addr_suitenum", "customer_ship_addr_suitenum", kStr, false},
	{"customer_ship_addr_city", "customer_ship_addr_city", kStr, false},
	{"customer_ship_addr_state", "customer_ship_addr_state", kFK, false},
	{"customer_ship_addr_zip", "customer_ship_addr_zip", kStr, false},
	{"customer_ship_addr_country", "customer_ship_addr_country", kFK, false},

	{"customer_lead_score", "customer_lead_score", kInt, false},
	{"customer_expected_close_date", "customer_expected_close_date", kDate, false},
	{"customer_expected_deal_value", "customer_expected_deal_value", kDec, false},
	{"customer_last_contacted_date", "customer_last_contacted_date", kDate, false},
	{"customer_do_not_contact", "customer_do_not_contact", kBool, false},
	{"customer_internal_notes", "customer_internal_notes", kStr, false},

	{"customer_sales_rep", "customer_sales_rep_user_id", kFK, false},
	{"customer_price_level", "customer_price_level", kFK, false},
	{"customer_is_tax_exempt", "customer_is_tax_exempt", kBool, false},
	{"customer_tax_exempt_reason", "customer_tax_exempt_reason", kStr, false},
	{"customer_tax_exempt_cert_num", "customer_tax_exempt_cert_num", kStr, false},
	{"customer_tax_exempt_cert_file_id", "customer_tax_exempt_cert_file_id", kStr, false},
	{"customer_tax_exempt_expiry_date", "customer_tax_exempt_expiry_date", kDate, false},
	{"customer_sales_tax_percent", "customer_sales_tax_percent", kDec, false},
	{"customer_credit_limit", "customer_credit_limit", kDec, false},
	{"customer_is_credit_lock", "customer_is_credit_lock", kBool, false},
	{"customer_credit_lock_reason", "customer_credit_lock_reason", kStr, false},

	{"customer_total_balance", "customer_total_balance", kDec, false},
	{"customer_deposit_balance", "customer_deposit_balance", kDec, false},
	{"customer_overdue_balance", "customer_overdue_balance", kDec, false},
	{"customer_days_overdue", "customer_days_overdue", kInt, false},
}

// The CoreFields keys the workbook marks mandatory for LEAD/PROS records are:
// customer_lead_source, customer_lead_score, customer_expected_close_date,
// customer_expected_deal_value, customer_last_contacted_date,
// customer_preferred_contact_method.
// Enforcement is deferred until the frontend collects them (the forms are a
// separate follow-up); kept here as the single reference.

// KnownCoreFieldKeys returns the CoreFields keys DesignV2 actually persists —
// the customerFields registry above, which is also what writeArg's INSERT/
// UPDATE column list is built from. A CoreFields key outside this set is not
// rejected anywhere on the write path; relationalStore.insertCustomer simply
// never looks at it, so the value is accepted, silently never stored, and the
// caller sees a normal success response. Exposed so a caller assembling
// CoreFields from an external source (e.g. importer.ValidateMapping) can
// catch a typo'd key before that happens, instead of after.
//
// DesignV1's core_fields is unrestricted JSONB with no fixed schema (see this
// package's doc comment) — there is no V1 analogue, and none should be
// invented; V1 workflows are intentionally free to use whatever core keys
// they like.
func KnownCoreFieldKeys() map[string]bool {
	known := make(map[string]bool, len(customerFields))
	for _, f := range customerFields {
		known[f.core] = true
	}
	return known
}

// selectExpr returns the SELECT expression for a registry column, normalising
// nullable text/decimal/date to non-null strings so scanning is uniform.
func selectExpr(f cfield) string {
	switch f.kind {
	case kStr:
		return "COALESCE(c." + f.col + ",'')"
	case kDec:
		return "COALESCE(c." + f.col + "::text,'')"
	case kDate:
		return "COALESCE(to_char(c." + f.col + ",'YYYY-MM-DD'),'')"
	default: // kFK, kInt, kBool
		return "c." + f.col
	}
}

// placeholder returns the bind placeholder for a registry column, adding a cast
// for date/decimal so a string/number argument lands in the right column type.
func placeholder(i int, kind fkind) string {
	switch kind {
	case kDate:
		return fmt.Sprintf("$%d::date", i)
	case kDec:
		return fmt.Sprintf("$%d::numeric", i)
	default:
		return fmt.Sprintf("$%d", i)
	}
}

// recordSelect is the column list + joins shared by all record reads. The fixed
// leading columns must stay in lock-step with the fixed targets in scanRecord;
// the registry columns follow in registry order.
var recordSelect = buildRecordSelect()

func buildRecordSelect() string {
	cols := []string{
		"c.customer_uuid", "rt.record_type_code",
		"c.customer_crm_status", "COALESCE(cs.crm_status_code,'')", "COALESCE(cs.crm_status_name,'')",
		"COALESCE(c.customer_doc_num,'')", "COALESCE(ou.id::text,'')", "COALESCE(p.customer_uuid::text,'')",
		"c.customer_custom_fields", "c.customer_is_approved", "c.customer_approval_status",
		"c.customer_created_at", "c.customer_updated_at",
	}
	for _, f := range customerFields {
		cols = append(cols, selectExpr(f))
	}
	return `
		SELECT ` + strings.Join(cols, ", ") + `
		FROM customer c
		JOIN lkp_record_type rt ON rt.record_type_id = c.record_type
		LEFT JOIN lkp_crm_status cs ON cs.crm_status_id = c.customer_crm_status
		LEFT JOIN customer p ON p.customer_id = c.customer_parent_id
		LEFT JOIN employee oe ON oe.employee_id = c.customer_crm_owner_user_id
		LEFT JOIN users ou ON ou.id = oe.employee_user_id`
}

// scanHolder retains a typed scan target so its value can be read back after Scan.
type scanHolder struct {
	kind fkind
	str  *string
	iptr **int
	b    *bool
}

func scanRecord(row pgx.Row) (*workflow.Record, error) {
	var (
		uuid, typeCode, statusCode, statusName        string
		docNum, ownerUserID, parentUUID, approvalStat string
		crmStatusID                                   *int
		isApproved                                    bool
		custom                                        map[string]any
		rec                                           workflow.Record
	)
	targets := []any{
		&uuid, &typeCode, &crmStatusID, &statusCode, &statusName,
		&docNum, &ownerUserID, &parentUUID,
		&custom, &isApproved, &approvalStat,
		&rec.CreatedAt, &rec.UpdatedAt,
	}
	holders := make([]scanHolder, len(customerFields))
	for i, f := range customerFields {
		switch f.kind {
		case kStr, kDec, kDate:
			p := new(string)
			holders[i] = scanHolder{kind: f.kind, str: p}
			targets = append(targets, p)
		case kFK, kInt:
			p := new(*int)
			holders[i] = scanHolder{kind: f.kind, iptr: p}
			targets = append(targets, p)
		case kBool:
			p := new(bool)
			holders[i] = scanHolder{kind: f.kind, b: p}
			targets = append(targets, p)
		}
	}
	if err := row.Scan(targets...); err != nil {
		return nil, err
	}

	rec.ID = uuid
	rec.WorkflowID = crmCodeToKey[typeCode]
	rec.RecordNumber = docNum
	rec.ParentRecordID = parentUUID
	rec.OwnerUserID = ownerUserID
	if crmStatusID != nil {
		rec.CurrentStateID = strconv.Itoa(*crmStatusID)
	}
	if custom == nil {
		custom = map[string]any{}
	}
	rec.CustomFields = custom

	core := map[string]any{
		"record_type":     crmCodeToKey[typeCode],
		"crm_status_code": statusCode,
		"crm_status_name": statusName,
		"is_approved":     isApproved,
		"approval_status": approvalStat,
	}
	for i, f := range customerFields {
		h := holders[i]
		switch f.kind {
		case kStr:
			if v := *h.str; v != "" || f.always {
				core[f.core] = v
			}
		case kDec, kDate:
			if v := *h.str; v != "" {
				core[f.core] = v
			}
		case kFK, kInt:
			if ip := *h.iptr; ip != nil {
				core[f.core] = strconv.Itoa(*ip)
			}
		case kBool:
			core[f.core] = *h.b
		}
	}
	rec.CoreFields = core
	return &rec, nil
}

// ----- status reads ----------------------------------------------------------

func (s *relationalStore) AllStatuses(ctx context.Context, pool *pgxpool.Pool) ([]workflow.StatusInfo, error) {
	return s.statusesForTypeCodes(ctx, pool, []string{"LEAD", "PROS", "CUST"})
}

func (s *relationalStore) Statuses(ctx context.Context, pool *pgxpool.Pool, key string) ([]workflow.StatusInfo, error) {
	code, ok := crmKeyToCode[key]
	if !ok {
		return nil, ClientError{Msg: "Unknown CRM workflow: " + key}
	}
	return s.statusesForTypeCodes(ctx, pool, []string{code})
}

// AvailableTransitions lists the statuses the record may pick from its status
// dropdown: every candidate in its own or a later stage, narrowed by
// crmTransitionAllowed -- the same predicate TransitionRecord enforces -- and
// minus the action-only statuses (Pending Conversion, and a customer's Active,
// Inactive and Credit Hold), which a button sets instead. TransitionRecord still
// accepts those, so a customer's list is always empty.
func (s *relationalStore) AvailableTransitions(ctx context.Context, pool *pgxpool.Pool, id string) ([]workflow.StatusInfo, error) {
	_, typeCode, statusID, _, err := s.recordKeyInfo(ctx, pool, id)
	if err != nil {
		return nil, err
	}
	statusCode, err := s.statusCodeByID(ctx, pool, statusID)
	if err != nil {
		return nil, err
	}
	candidates, err := s.statusesForTypeCodes(ctx, pool, reachableCRMCodes(crmCodeRank[typeCode]))
	if err != nil {
		return nil, err
	}
	return filterCRMTargets(typeCode, statusCode, candidates), nil
}

// reachableCRMCodes returns the record-type codes a record at the given rank
// may transition to: its own stage (so status can change without escalating)
// plus every later stage. Never includes earlier stages — moves are forward-only.
func reachableCRMCodes(rank int) []string {
	var codes []string
	for code, r := range crmCodeRank {
		if r >= rank {
			codes = append(codes, code)
		}
	}
	return codes
}

// statusesForTypeCodes loads lkp_crm_status rows for the given record-type
// codes, each stage's initial status first, then by id.
func (s *relationalStore) statusesForTypeCodes(ctx context.Context, pool *pgxpool.Pool, codes []string) ([]workflow.StatusInfo, error) {
	rows, err := pool.Query(ctx, `
		SELECT cs.crm_status_id, cs.crm_status_code, cs.crm_status_name,
		       rt.record_type_code, rt.record_type_name
		FROM lkp_crm_status cs
		JOIN lkp_record_type rt ON rt.record_type_id = cs.crm_status_record_type
		WHERE rt.record_type_code = ANY($1) AND cs.crm_status_deleted_at IS NULL AND cs.crm_status_is_active
		ORDER BY cs.crm_status_record_type, (cs.crm_status_code = ANY($2)) DESC, cs.crm_status_id`,
		codes, crmInitialStatusCodes())
	if err != nil {
		return nil, fmt.Errorf("list crm statuses: %w", err)
	}
	defer rows.Close()
	out := []workflow.StatusInfo{}
	for rows.Next() {
		var (
			id                       int
			code, name, tCode, tName string
		)
		if err := rows.Scan(&id, &code, &name, &tCode, &tName); err != nil {
			return nil, err
		}
		out = append(out, workflow.StatusInfo{
			StateID:      strconv.Itoa(id),
			StateKey:     code,
			StatusLabel:  name,
			WorkflowKey:  crmCodeToKey[tCode],
			WorkflowName: tName,
			IsTerminal:   crmStatusIsTerminal(tCode, code, name),
			SortOrder:    id,
		})
	}
	return markInitialStatuses(out), rows.Err()
}

// ----- record reads ----------------------------------------------------------

func (s *relationalStore) KeyForRecord(ctx context.Context, pool *pgxpool.Pool, id string) (string, error) {
	_, typeCode, _, _, err := s.recordKeyInfo(ctx, pool, id)
	if err != nil {
		return "", err
	}
	return crmCodeToKey[typeCode], nil
}

func (s *relationalStore) GetRecord(ctx context.Context, pool *pgxpool.Pool, id string) (*workflow.Record, error) {
	return s.getRecord(ctx, pool, id)
}

// getRecord reads one live record through any Querier (pool or open tx).
func (s *relationalStore) getRecord(ctx context.Context, q workflow.Querier, id string) (*workflow.Record, error) {
	rec, err := scanRecord(q.QueryRow(ctx, recordSelect+`
		WHERE c.customer_uuid = $1 AND c.customer_deleted_at IS NULL`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRecordNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get customer record: %w", err)
	}
	return rec, nil
}

func (s *relationalStore) ListRecords(ctx context.Context, pool *pgxpool.Pool, key, scope, actorIdentityID string, limit int) ([]workflow.Record, error) {
	code, ok := crmKeyToCode[key]
	if !ok {
		return nil, ClientError{Msg: "Unknown CRM workflow: " + key}
	}
	q := recordSelect + ` WHERE rt.record_type_code = $1 AND c.customer_deleted_at IS NULL`
	args := []any{code}
	// Fail-closed: only "all" skips narrowing; every other scope value
	// (including the retired "team") narrows to the caller's own rows.
	if scope != string(authz.ScopeAll) {
		empID, found := s.employeeIDByIdentity(ctx, pool, actorIdentityID)
		if !found {
			return []workflow.Record{}, nil
		}
		q += ` AND c.customer_crm_owner_user_id = $2`
		args = append(args, empID)
	}
	q += ` ORDER BY c.customer_created_at DESC`
	if limit > 0 {
		args = append(args, limit)
		q += fmt.Sprintf(` LIMIT $%d`, len(args))
	}
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list customer records: %w", err)
	}
	defer rows.Close()
	out := []workflow.Record{}
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

// CountRecords returns how many customer rows of key exist under scope,
// without fetching rows. Mirrors ListRecords' WHERE/scope clauses exactly
// (including v2's pre-existing "team" == "own" behavior) so counts stay
// consistent with what ListRecords would return for the same scope.
func (s *relationalStore) CountRecords(ctx context.Context, pool *pgxpool.Pool, key, scope, actorIdentityID string) (int, error) {
	return s.CountRecordsBetween(ctx, pool, key, scope, actorIdentityID, time.Time{}, time.Time{})
}

// CountRecordsSince is CountRecords narrowed to records created at or after
// since (a zero time.Time means unbounded, identical to CountRecords). Used
// by the Pipeline mix dashboard widget's date-range filter.
func (s *relationalStore) CountRecordsSince(ctx context.Context, pool *pgxpool.Pool, key, scope, actorIdentityID string, since time.Time) (int, error) {
	return s.CountRecordsBetween(ctx, pool, key, scope, actorIdentityID, since, time.Time{})
}

// CountRecordsBetween is CountRecords narrowed to records created in
// [since, until) (a zero since/until is unbounded on that side). Used by the
// KPI strip dashboard widget's delta-window and sparkline-bucket
// computations.
func (s *relationalStore) CountRecordsBetween(ctx context.Context, pool *pgxpool.Pool, key, scope, actorIdentityID string, since, until time.Time) (int, error) {
	code, ok := crmKeyToCode[key]
	if !ok {
		return 0, ClientError{Msg: "Unknown CRM workflow: " + key}
	}
	q := `SELECT COUNT(*)
		FROM customer c
		JOIN lkp_record_type rt ON rt.record_type_id = c.record_type
		WHERE rt.record_type_code = $1 AND c.customer_deleted_at IS NULL`
	args := []any{code}
	if !since.IsZero() {
		args = append(args, since)
		q += fmt.Sprintf(" AND c.customer_created_at >= $%d", len(args))
	}
	if !until.IsZero() {
		args = append(args, until)
		q += fmt.Sprintf(" AND c.customer_created_at < $%d", len(args))
	}
	// Fail-closed: see ListRecords.
	if scope != string(authz.ScopeAll) {
		empID, found := s.employeeIDByIdentity(ctx, pool, actorIdentityID)
		if !found {
			return 0, nil
		}
		args = append(args, empID)
		q += fmt.Sprintf(" AND c.customer_crm_owner_user_id = $%d", len(args))
	}
	var n int
	if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count customer records: %w", err)
	}
	return n, nil
}

// ----- record writes ---------------------------------------------------------

// insertCustomer inserts a customer row from the registry-mapped core map plus
// the explicit stage/status/owner/approval columns, generates its document
// number, and returns the new external uuid. workflowID is the target stage's
// workflows.id (Lead/Prospect/Customer), used to honor that workflow's
// Record Numbering config if one is enabled.
func (s *relationalStore) insertCustomer(ctx context.Context, pool workflow.Querier,
	typeID, statusID, ownerEmp int, approvalStatus, typeCode, workflowID string,
	parentInternalID *int, core, custom map[string]any) (string, error) {

	// A status with no configured approver auto-approves on entry (see
	// entryApprovalStatus), so a brand-new record can already be approved the
	// moment it's created or converted in — set is_approved/approved_at here
	// rather than leaving them at their FALSE/NULL column defaults.
	isApproved := approvalStatus == "approved"
	var approvedAt any
	if isApproved {
		approvedAt = time.Now()
	}

	cols := []string{
		"record_type", "customer_crm_status", "customer_crm_owner_user_id",
		"customer_approval_status", "customer_is_approved", "customer_approved_at",
		"customer_custom_fields", "customer_created_by",
	}
	args := []any{typeID, statusID, nullableInt(ownerEmp), approvalStatus, isApproved, approvedAt, custom, nullableInt(ownerEmp)}
	if parentInternalID != nil {
		cols = append(cols, "customer_parent_id")
		args = append(args, *parentInternalID)
	}
	phs := make([]string, len(args))
	for i := range args {
		phs[i] = fmt.Sprintf("$%d", i+1)
	}
	for _, f := range customerFields {
		cols = append(cols, f.col)
		args = append(args, writeArg(f, core))
		phs = append(phs, placeholder(len(args), f.kind))
	}

	var newUUID string
	var newID int
	q := `INSERT INTO customer (` + strings.Join(cols, ", ") + `)
		VALUES (` + strings.Join(phs, ", ") + `)
		RETURNING customer_uuid, customer_id`
	if err := pool.QueryRow(ctx, q, args...).Scan(&newUUID, &newID); err != nil {
		return "", fmt.Errorf("insert customer: %w", err)
	}
	// Honor the workflow's configured numbering (prefix/suffix/digits/next#) if
	// enabled; otherwise fall back to the legacy stage-code + serial id format
	// (e.g. LEAD-000001).
	docNum, err := workflow.GenerateRecordNumber(ctx, pool, workflowID)
	if err != nil {
		return "", fmt.Errorf("generate record number: %w", err)
	}
	if docNum == "" {
		docNum = fmt.Sprintf("%s-%06d", typeCode, newID)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE customer SET customer_doc_num = $1 WHERE customer_id = $2`, docNum, newID); err != nil {
		return "", fmt.Errorf("set customer doc number: %w", err)
	}
	return newUUID, nil
}

// requireContactEmailForCustomer enforces that a record newly entering CUST
// stage carries a contact email, regardless of which of the three paths gets
// it there (direct create, explicit convert, or a status transition whose
// target status is itself CUST-typed). The customer
// portal's auto-invite (controllers/crm.go's ApproveRecord) sends to exactly
// this field the moment the record is approved; a CUST record without one
// would approve successfully and simply never invite anyone, silently.
// No-ops for any other target stage — lead/prospect records are unaffected.
func requireContactEmailForCustomer(targetCode, contactEmail string) error {
	if targetCode != "CUST" || contactEmail != "" {
		return nil
	}
	return ClientError{Msg: "A contact email is required to create a customer — it's used to invite them to the customer portal."}
}

func (s *relationalStore) CreateRecord(ctx context.Context, pool *pgxpool.Pool, key string, in CreateInput) (*workflow.Record, error) {
	return s.createRecord(ctx, pool, key, in)
}

// CreateCustomerTx creates a customer-stage record through q (typically an open
// pgx.Tx) using the same sequence as CreateRecord, and returns the record read
// back through q so uncommitted rows are visible to the caller.
func CreateCustomerTx(ctx context.Context, q workflow.Querier, in CreateInput) (*workflow.Record, error) {
	return (&relationalStore{}).createRecord(ctx, q, customerKey, in)
}

// CreateLeadTx is CreateCustomerTx for a lead-stage record.
func CreateLeadTx(ctx context.Context, q workflow.Querier, in CreateInput) (*workflow.Record, error) {
	return (&relationalStore{}).createRecord(ctx, q, leadKey, in)
}

// createRecord is the shared create implementation behind CreateRecord and CreateCustomerTx.
func (s *relationalStore) createRecord(ctx context.Context, pool workflow.Querier, key string, in CreateInput) (*workflow.Record, error) {
	code, ok := crmKeyToCode[key]
	if !ok {
		return nil, ClientError{Msg: "Unknown CRM workflow: " + key}
	}
	core := in.CoreFields
	if core == nil {
		core = map[string]any{}
	}
	if getStr(core, "customer_name") == "" {
		return nil, ClientError{Msg: "Company name is required."}
	}
	if err := requireContactEmailForCustomer(code, getStr(core, "customer_contact_email")); err != nil {
		return nil, err
	}
	typeID, err := s.typeIDByCode(ctx, pool, code)
	if err != nil {
		return nil, err
	}
	if code == customerTypeCode {
		if err := s.checkCustomerNameFree(ctx, pool, typeID, getStr(core, "customer_name"), ""); err != nil {
			return nil, err
		}
	}
	// A new record always starts in its stage's initial status (Lead New /
	// Prospect New / Customer Draft); the caller does not choose it.
	statusID, err := s.initialStatusID(ctx, pool, typeID, code)
	if err != nil {
		return nil, err
	}
	if err := s.validateCustom(ctx, pool, key, in.CustomFields); err != nil {
		return nil, err
	}
	wf, err := workflow.GetWorkflowByKey(ctx, pool, key)
	if err != nil {
		return nil, fmt.Errorf("resolve workflow for numbering: %w", err)
	}
	custom := in.CustomFields
	if custom == nil {
		custom = map[string]any{}
	}
	ownerEmp := s.ownerEmployee(ctx, pool, in.OwnerUserID, in.ActorIdentityID)
	approvalStatus, err := s.entryApprovalStatus(ctx, pool, code)
	if err != nil {
		return nil, err
	}
	newUUID, err := s.insertCustomer(ctx, pool, typeID, statusID, ownerEmp, approvalStatus, code, wf.ID, nil, core, custom)
	if err != nil {
		return nil, err
	}
	s.writeHistory(ctx, pool, newUUID, "create", ownerEmp)
	return s.getRecord(ctx, pool, newUUID)
}

func (s *relationalStore) UpdateRecord(ctx context.Context, pool *pgxpool.Pool, id string, core, custom map[string]any) error {
	rec, err := s.GetRecord(ctx, pool, id)
	if err != nil {
		return err
	}
	// A record awaiting approval is locked: approvers should sign off on the
	// record they actually reviewed. The one exception is editing a REJECTED
	// record, which is how its owner resubmits it — handled below, after the
	// field update succeeds. required comes from the live active-approver
	// count, not the stored approval-status column alone — see
	// checkTransitionGate — so removing the last configured approver unlocks
	// records already sitting pending instead of stranding them.
	priorApprovalStatus, _ := rec.CoreFields["approval_status"].(string)
	if priorApprovalStatus == StatusPending {
		required, err := s.activeApproverCount(ctx, pool, id)
		if err != nil {
			return err
		}
		if required > 0 {
			return ErrLockedPendingApproval
		}
	}
	// The stored values, copied before the merges below: rec.CoreFields and
	// rec.CustomFields are the very maps the update is merged into, so without a
	// copy there would be nothing left to tell whether the edit changed anything.
	beforeCore := maps.Clone(rec.CoreFields)
	beforeCustom := maps.Clone(rec.CustomFields)
	key := rec.WorkflowID // record_type key (lead/prospect/customer)
	merged := rec.CustomFields
	if merged == nil {
		merged = map[string]any{}
	}
	for k, v := range custom {
		merged[k] = v
	}
	if err := s.validateCustom(ctx, pool, key, merged); err != nil {
		return err
	}
	c := rec.CoreFields
	for k, v := range core {
		c[k] = v
	}

	sets := make([]string, 0, len(customerFields)+3)
	args := []any{id}
	for _, f := range customerFields {
		sets = append(sets, fmt.Sprintf("%s = %s", f.col, placeholder(len(args)+1, f.kind)))
		args = append(args, writeArg(f, c))
	}
	// An edit puts a customer back in Draft (see crmEditedStatusCode), so it stops
	// being usable on other records until it is made Active again. Only a real
	// change counts: saving an untouched form leaves the status alone. A blank
	// resetTo keeps the record's current status (settledStatusSQL's fallback).
	internalID, typeCode, statusID, _, err := s.recordKeyInfo(ctx, pool, id)
	if err != nil {
		return err
	}
	curStatusCode, err := s.statusCodeByID(ctx, pool, statusID)
	if err != nil {
		return err
	}
	// Only a real rename is checked, so a customer that already shares its name
	// with another can still be edited for anything else.
	if typeCode == customerTypeCode && duplicate.Key(getStr(c, "customer_name")) != duplicate.Key(getStr(beforeCore, "customer_name")) {
		typeID, err := s.typeIDByCode(ctx, pool, typeCode)
		if err != nil {
			return err
		}
		if err := s.checkCustomerNameFree(ctx, pool, typeID, getStr(c, "customer_name"), id); err != nil {
			return err
		}
	}
	fieldsChanged := crmFieldsChanged(beforeCore, c, beforeCustom, merged)
	resetTo := editedStatusReset(typeCode, curStatusCode, fieldsChanged)
	sets = append(sets, "customer_crm_status = "+settledStatusSQL(fmt.Sprintf("$%d", len(args)+1)))
	args = append(args, resetTo)

	// Resubmission for approval: a REJECTED record that is edited goes back in
	// front of approvers, and so does a record an edit just sent back to Draft --
	// otherwise it could be made Active by hand without them. Re-derives the
	// approval status (rather than hardcoding "pending") so a stage whose
	// approvers were removed comes back "approved", not stuck forever.
	resubmit := priorApprovalStatus == StatusRejected || resetTo != ""
	newApprovalStatus := ""
	if resubmit {
		if newApprovalStatus, err = s.entryApprovalStatus(ctx, pool, crmKeyToCode[key]); err != nil {
			return err
		}
	}

	// One transaction, so an edit can never leave a customer in Draft with its old
	// approval standing.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin update customer record: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := `UPDATE customer SET ` + strings.Join(sets, ", ") + `,
		customer_updated_at = NOW(),
		customer_edited_at = CASE WHEN $` + fmt.Sprint(len(args)+1) + `::boolean THEN NOW() ELSE customer_edited_at END,
		customer_record_version = customer_record_version + 1
		WHERE customer_uuid = $1 AND customer_deleted_at IS NULL`
	args = append(args, fieldsChanged)
	if _, err = tx.Exec(ctx, q, args...); err != nil {
		return fmt.Errorf("update customer record: %w", err)
	}

	if resubmit {
		if _, err := tx.Exec(ctx, `
			UPDATE customer SET
				customer_approval_status = $2, customer_is_approved = ($2::varchar = 'approved'),
				customer_approved_by = NULL, customer_approved_at = NULL,
				customer_rejected_by = NULL, customer_rejected_at = NULL, customer_rejection_reason = ''
			WHERE customer_uuid = $1`, id, newApprovalStatus); err != nil {
			return fmt.Errorf("reset record for resubmission: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM customer_approval WHERE customer_id = $1`, internalID); err != nil {
			return fmt.Errorf("clear stale approvals: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit update customer record: %w", err)
	}
	return nil
}

func (s *relationalStore) DeleteRecord(ctx context.Context, pool *pgxpool.Pool, id string) error {
	tag, err := pool.Exec(ctx, `
		UPDATE customer
		SET customer_deleted_at = NOW(), customer_deleted_by = 1
		WHERE customer_uuid = $1 AND customer_deleted_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("delete customer record: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrRecordNotFound
	}
	return nil
}

func (s *relationalStore) TransitionRecord(ctx context.Context, pool *pgxpool.Pool, id, toStatusID, actorIdentityID string) (*workflow.Record, error) {
	internalID, curTypeCode, curStatusID, curApprovalStatus, err := s.recordKeyInfo(ctx, pool, id)
	if err != nil {
		return nil, err
	}
	statusID, err := strconv.Atoi(toStatusID)
	if err != nil {
		return nil, ClientError{Msg: "Invalid status id."}
	}
	targetTypeCode, targetStatusCode, err := s.statusTypeAndCode(ctx, pool, statusID)
	if err != nil {
		return nil, err
	}
	if crmCodeRank[targetTypeCode] < crmCodeRank[curTypeCode] {
		return nil, ClientError{Msg: "CRM records can only move forward (lead → prospect → customer), not backward."}
	}
	// The stage's own status rules (see crmTransitionAllowed) -- the same
	// predicate AvailableTransitions filters by, so anything the dropdown
	// never offered is refused here too. Checked before the approval gate: a
	// move that is never legal should not surface as "needs approval".
	curStatusCode, err := s.statusCodeByID(ctx, pool, curStatusID)
	if err != nil {
		return nil, err
	}
	if !crmTransitionAllowed(curTypeCode, curStatusCode, targetTypeCode, targetStatusCode) {
		return nil, ClientError{Msg: "That status change isn't allowed from this record's current status."}
	}
	targetTypeID, err := s.typeIDByCode(ctx, pool, targetTypeCode)
	if err != nil {
		return nil, err
	}
	// A record newly crossing into CUST must already have a contact email —
	// checked only on the crossing transition (curTypeCode != "CUST"), not on
	// every later status change within CUST, since re-validating on each
	// internal transition would block unrelated edits to an already-live
	// customer. See requireContactEmailForCustomer.
	if targetTypeCode == "CUST" && curTypeCode != "CUST" {
		var contactEmail string
		if err := pool.QueryRow(ctx,
			`SELECT customer_contact_email FROM customer WHERE customer_uuid = $1`, id,
		).Scan(&contactEmail); err != nil {
			return nil, fmt.Errorf("load contact email for transition: %w", err)
		}
		if err := requireContactEmailForCustomer(targetTypeCode, contactEmail); err != nil {
			return nil, err
		}
	}
	// AD-8-style gate: a record awaiting (or rejected from) approval at its
	// CURRENT stage may not leave it, except through this stage's own lost/
	// unqualified exit — see checkTransitionGate. required comes from the
	// live active-approver count, not the stored approval-status column
	// alone, so removing the last configured approver un-gates records
	// already sitting pending instead of stranding them.
	required, err := s.activeApproverCount(ctx, pool, id)
	if err != nil {
		return nil, err
	}
	if err := checkTransitionGate(required, curApprovalStatus, targetStatusCode); err != nil {
		return nil, err
	}

	// Approval is scoped to the STAGE (record type), not to each individual
	// status inside it — see relational_approval.go's package doc. Only a
	// stage crossing re-evaluates and resets it; a within-stage status change
	// carries the existing approval forward untouched.
	crossingStage := targetTypeCode != curTypeCode
	if crossingStage {
		newApprovalStatus, err := s.entryApprovalStatus(ctx, pool, targetTypeCode)
		if err != nil {
			return nil, err
		}
		_, err = pool.Exec(ctx, `
			UPDATE customer SET
				record_type = $2, customer_crm_status = $3,
				customer_updated_at = NOW(),
				customer_record_version = customer_record_version + 1,
				customer_approval_status = $4,
				customer_is_approved = ($4::varchar = 'approved'),
				customer_approved_by = NULL, customer_approved_at = NULL,
				customer_rejected_by = NULL, customer_rejected_at = NULL, customer_rejection_reason = ''
			WHERE customer_uuid = $1 AND customer_deleted_at IS NULL`,
			id, targetTypeID, statusID, newApprovalStatus)
		if err != nil {
			return nil, fmt.Errorf("transition customer record: %w", err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM customer_approval WHERE customer_id = $1`, internalID); err != nil {
			return nil, fmt.Errorf("clear stale approvals: %w", err)
		}
	} else {
		q := `UPDATE customer SET
				customer_crm_status = ` + creditLockRedirectSQL(targetTypeCode, curStatusCode, targetStatusCode, "$2") + `,
				customer_updated_at = NOW(),
				customer_record_version = customer_record_version + 1` +
			creditLockSQLSet(targetTypeCode, curStatusCode, targetStatusCode) + `
			WHERE customer_uuid = $1 AND customer_deleted_at IS NULL`
		_, err = pool.Exec(ctx, q, id, statusID)
		if err != nil {
			return nil, fmt.Errorf("transition customer record: %w", err)
		}
	}
	// When the record moves to a new stage, regenerate the document number so
	// its prefix matches the new stage (e.g. LEAD-000042 → PROS-000042),
	// honoring the target stage's Record Numbering config if one is enabled.
	// This is best-effort: the record is already moved, so we do not surface
	// any error from this secondary update — any failure to resolve the
	// workflow or claim a configured number just falls back to the legacy
	// stage-code + serial id format.
	if crossingStage {
		newDocNum := fmt.Sprintf("%s-%06d", targetTypeCode, internalID)
		if wf, wfErr := workflow.GetWorkflowByKey(ctx, pool, crmCodeToKey[targetTypeCode]); wfErr == nil {
			if generated, genErr := workflow.GenerateRecordNumber(ctx, pool, wf.ID); genErr == nil && generated != "" {
				newDocNum = generated
			}
		}
		_, _ = pool.Exec(ctx,
			`UPDATE customer SET customer_doc_num = $1 WHERE customer_uuid = $2`,
			newDocNum, id)
	}
	action := "transition"
	if crossingStage {
		action = "convert"
	}
	s.writeHistory(ctx, pool, id, action, s.employeeIDOrZero(ctx, pool, actorIdentityID))
	return s.GetRecord(ctx, pool, id)
}

// ConvertRecord creates a record in a later stage as a copy of the source
// (Lead → Prospect, Prospect → Customer), starting in that stage's initial
// status and carrying the source as its parent. created is false when the
// source had already been converted: the record made from it is returned
// instead of a duplicate.
func (s *relationalStore) ConvertRecord(ctx context.Context, pool *pgxpool.Pool, id, targetKey string, core, custom map[string]any, actorIdentityID string) (*workflow.Record, string, bool, error) {
	source, err := s.GetRecord(ctx, pool, id)
	if err != nil {
		return nil, "", false, err
	}
	code, ok := crmKeyToCode[targetKey]
	if !ok {
		return nil, "", false, ClientError{Msg: "Unknown target workflow: " + targetKey}
	}
	if crmCodeRank[code] <= crmCodeRank[crmKeyToCode[source.WorkflowID]] {
		return nil, "", false, ClientError{Msg: "Conversion must move forward to a later stage."}
	}
	// The source's internal id: the lineage FK for the new record, and the key
	// for the already-converted lookup below.
	parentInternalID, sourceTypeCode, _, _, err := s.recordKeyInfo(ctx, pool, id)
	if err != nil {
		return nil, "", false, err
	}
	// Idempotent: a source that already has a live descendant at (or past) the
	// target stage hands that record back rather than minting a duplicate. Runs
	// before the qualification and approval checks, so a lead converted long ago
	// still resolves to its prospect whatever state it is in now.
	existingID, found, err := s.findConvertedChild(ctx, pool, parentInternalID, code)
	if err != nil {
		return nil, "", false, err
	}
	if found {
		existing, getErr := s.GetRecord(ctx, pool, existingID)
		if getErr != nil {
			return nil, "", false, getErr
		}
		return existing, id, false, nil
	}
	sourceStatusCode, _ := source.CoreFields["crm_status_code"].(string)
	if err := checkConvertFrom(sourceTypeCode, sourceStatusCode); err != nil {
		return nil, "", false, err
	}
	// Converting always crosses to a strictly later stage (checked above), so
	// there is no CRM "lost" exit code that can apply here — gate every
	// conversion while the source is awaiting or rejected from approval, same
	// as TransitionRecord's stage-crossing gate.
	sourceApprovalStatus, _ := source.CoreFields["approval_status"].(string)
	sourceRequired, err := s.activeApproverCount(ctx, pool, id)
	if err != nil {
		return nil, "", false, err
	}
	if err := checkTransitionGate(sourceRequired, sourceApprovalStatus, ""); err != nil {
		return nil, "", false, err
	}
	typeID, err := s.typeIDByCode(ctx, pool, code)
	if err != nil {
		return nil, "", false, err
	}
	statusID, err := s.initialStatusID(ctx, pool, typeID, code)
	if err != nil {
		return nil, "", false, err
	}
	wf, err := workflow.GetWorkflowByKey(ctx, pool, targetKey)
	if err != nil {
		return nil, "", false, fmt.Errorf("resolve workflow for numbering: %w", err)
	}
	// Seed core/custom from source where the caller did not override.
	if core == nil {
		core = map[string]any{}
	}
	for k, v := range source.CoreFields {
		if _, exists := core[k]; !exists {
			core[k] = v
		}
	}
	if custom == nil {
		custom = map[string]any{}
	}
	for k, v := range source.CustomFields {
		if _, exists := custom[k]; !exists {
			custom[k] = v
		}
	}
	if err := requireContactEmailForCustomer(code, getStr(core, "customer_contact_email")); err != nil {
		return nil, "", false, err
	}
	// A prospect converts into a customer under the same name, so this is where
	// converting one that is really an existing customer is caught.
	if code == customerTypeCode {
		if err := s.checkCustomerNameFree(ctx, pool, typeID, getStr(core, "customer_name"), ""); err != nil {
			return nil, "", false, err
		}
	}
	ownerEmp := s.employeeIDOrZero(ctx, pool, actorIdentityID)
	approvalStatus, err := s.entryApprovalStatus(ctx, pool, code)
	if err != nil {
		return nil, "", false, err
	}
	newUUID, err := s.insertCustomer(ctx, pool, typeID, statusID, ownerEmp, approvalStatus, code, wf.ID, &parentInternalID, core, custom)
	if err != nil {
		return nil, "", false, err
	}
	s.writeHistory(ctx, pool, newUUID, "convert", ownerEmp)
	newRec, err := s.GetRecord(ctx, pool, newUUID)
	if err != nil {
		return nil, "", false, err
	}
	return newRec, id, true, nil
}

// Approve, Reject, GetApprovalInfo, PendingApprovals, entryApprovalStatus and
// their supporting queries (isConfiguredApprover, activeApproverCount, etc.)
// live in relational_approval.go.

// ----- helpers ---------------------------------------------------------------

// recordKeyInfo returns (internalID, typeCode, crmStatusID, approvalStatus)
// for a customer uuid.
func (s *relationalStore) recordKeyInfo(ctx context.Context, pool *pgxpool.Pool, uuid string) (int, string, int, string, error) {
	var (
		id             int
		typeCode       string
		statusID       *int
		approvalStatus string
	)
	err := pool.QueryRow(ctx, `
		SELECT c.customer_id, rt.record_type_code, c.customer_crm_status, c.customer_approval_status
		FROM customer c JOIN lkp_record_type rt ON rt.record_type_id = c.record_type
		WHERE c.customer_uuid = $1 AND c.customer_deleted_at IS NULL`, uuid,
	).Scan(&id, &typeCode, &statusID, &approvalStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", 0, "", ErrRecordNotFound
	}
	if err != nil {
		return 0, "", 0, "", fmt.Errorf("record key info: %w", err)
	}
	sid := 0
	if statusID != nil {
		sid = *statusID
	}
	return id, typeCode, sid, approvalStatus, nil
}

func (s *relationalStore) typeIDByCode(ctx context.Context, pool workflow.Querier, code string) (int, error) {
	var id int
	err := pool.QueryRow(ctx,
		`SELECT record_type_id FROM lkp_record_type WHERE record_type_code = $1`, code).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("record type %q: %w", code, err)
	}
	return id, nil
}

func (s *relationalStore) statusTypeAndCode(ctx context.Context, pool *pgxpool.Pool, statusID int) (string, string, error) {
	var typeCode, code string
	err := pool.QueryRow(ctx, `
		SELECT rt.record_type_code, cs.crm_status_code
		FROM lkp_crm_status cs JOIN lkp_record_type rt ON rt.record_type_id = cs.crm_status_record_type
		WHERE cs.crm_status_id = $1`, statusID).Scan(&typeCode, &code)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ClientError{Msg: "Unknown status."}
	}
	if err != nil {
		return "", "", fmt.Errorf("status lookup: %w", err)
	}
	return typeCode, code, nil
}

// validateCustom reuses the workflow field definitions for the matching CRM
// workflow to validate dynamic fields (<=15, typed) before save.
func (s *relationalStore) validateCustom(ctx context.Context, pool workflow.Querier, key string, custom map[string]any) error {
	wf, err := workflow.GetWorkflowByKey(ctx, pool, key)
	if errors.Is(err, workflow.ErrWorkflowNotFound) {
		return nil // no definition: accept as-is
	}
	if err != nil {
		return err
	}
	def, err := workflow.LoadDefinition(ctx, pool, wf.ID)
	if err != nil {
		return err
	}
	if custom == nil {
		return nil
	}
	if err := workflow.ValidateCustomFieldsPartial(def.Fields, custom); err != nil {
		return ClientError{Msg: err.Error()}
	}
	return nil
}

// employeeIDByIdentity resolves a control-plane identity to a tenant employee_id.
func (s *relationalStore) employeeIDByIdentity(ctx context.Context, pool workflow.Querier, identityID string) (int, bool) {
	if identityID == "" {
		return 0, false
	}
	var id int
	err := pool.QueryRow(ctx, `
		SELECT e.employee_id FROM employee e
		JOIN users u ON u.id = e.employee_user_id
		WHERE u.identity_id = $1 AND e.employee_deleted_at IS NULL`, identityID).Scan(&id)
	if err != nil {
		return 0, false
	}
	return id, true
}

func (s *relationalStore) employeeIDOrZero(ctx context.Context, pool workflow.Querier, identityID string) int {
	id, _ := s.employeeIDByIdentity(ctx, pool, identityID)
	return id
}

// ownerEmployee picks the owning employee: explicit user → employee, else caller.
func (s *relationalStore) ownerEmployee(ctx context.Context, pool workflow.Querier, ownerUserID, actorIdentityID string) int {
	if ownerUserID != "" {
		var id int
		if err := pool.QueryRow(ctx,
			`SELECT employee_id FROM employee WHERE employee_user_id = $1 AND employee_deleted_at IS NULL`,
			ownerUserID).Scan(&id); err == nil {
			return id
		}
	}
	return s.employeeIDOrZero(ctx, pool, actorIdentityID)
}

func (s *relationalStore) writeHistory(ctx context.Context, pool workflow.Querier, uuid, action string, actorEmp int) {
	_, _ = pool.Exec(ctx, `
		INSERT INTO customer_history (customer_id, to_type_id, to_crm_status_id, action, actor_employee_id)
		SELECT customer_id, record_type, customer_crm_status, $2, $3
		FROM customer WHERE customer_uuid = $1`, uuid, action, nullableInt(actorEmp))
}

func getStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
		if v != nil {
			return fmt.Sprintf("%v", v)
		}
	}
	return ""
}

// getBool reads a boolean CoreFields value, tolerating string forms ("true"/"1").
func getBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	switch t := m[key].(type) {
	case bool:
		return t
	case string:
		return t == "true" || t == "1" || t == "t" || t == "yes"
	default:
		return false
	}
}

func nullableInt(v int) any {
	if v <= 0 {
		return nil
	}
	return v
}

// writeArg converts a CoreFields value to the SQL argument for a registry column.
func writeArg(f cfield, m map[string]any) any {
	switch f.kind {
	case kStr:
		return getStr(m, f.core)
	case kBool:
		return getBool(m, f.core)
	case kDec:
		return nullableNumFromCore(m, f.core)
	case kDate:
		return nullableDateFromCore(m, f.core)
	default: // kFK, kInt
		return nullableIntFromCore(m, f.core)
	}
}

// nullableIntFromCore extracts an integer lookup id stored under key in a
// CoreFields map (as a numeric string or number) for writing to a FK column.
// Returns nil (SQL NULL) if the key is missing, empty, or unparsable.
func nullableIntFromCore(core map[string]any, key string) any {
	if core == nil {
		return nil
	}
	v, ok := core[key]
	if !ok || v == nil {
		return nil
	}
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		n, err := strconv.Atoi(t)
		if err != nil {
			return nil
		}
		return n
	case float64:
		return int(t)
	case int:
		return t
	default:
		return nil
	}
}

// nullableNumFromCore extracts a decimal value (number or numeric string) for a
// DECIMAL column. Returns nil if missing, empty, or unparsable.
func nullableNumFromCore(core map[string]any, key string) any {
	if core == nil {
		return nil
	}
	v, ok := core[key]
	if !ok || v == nil {
		return nil
	}
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return t
	case string:
		if t == "" {
			return nil
		}
		n, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return nil
		}
		return n
	default:
		return nil
	}
}

// nullableDateFromCore returns a 'YYYY-MM-DD' string (cast to date in SQL) or nil
// when the value is missing or empty.
func nullableDateFromCore(core map[string]any, key string) any {
	if core == nil {
		return nil
	}
	v, ok := core[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	return s
}
