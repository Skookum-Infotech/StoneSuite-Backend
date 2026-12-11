package auditstore

import "strings"

// numberKeys maps a resource to the snapshot key holding its record number.
// Resources not listed use "number" (money modules) or "recordNumber" (CRM).
var numberKeys = []struct{ resource, key string }{
	{"estimate", "estimateNumber"},
	{"quote", "quoteNumber"},
	{"sales_order", "salesOrderNumber"},
	{"purchase_order", "purchaseOrderNumber"},
	{"requisition", "requisitionNumber"},
	{"expense", "expenseNumber"},
	{"item_receipt", "itemReceiptNumber"},
	{"vendor", "vendorNumber"},
	{"vendor_bill", "vendorBillNumber"},
	{"vendor_credit", "vendorCreditNumber"},
}

// numberSQL is the record number of the audit_logs row aliased alias, read from
// its saved snapshot; NULL when the snapshot has none.
func numberSQL(alias string) string {
	snap := "COALESCE(" + alias + ".new_value, " + alias + ".old_value)"
	var b strings.Builder
	b.WriteString("COALESCE(CASE " + alias + ".resource")
	for _, k := range numberKeys {
		b.WriteString(" WHEN '" + k.resource + "' THEN " + snap + "->>'" + k.key + "'")
	}
	b.WriteString(" END, " + snap + "->>'number', " + snap + "->>'recordNumber')")
	return b.String()
}

// recordNumberSQL is numberSQL for row "a", falling back to another row of the
// same record for rows saved without a snapshot (e.g. document.sent).
func recordNumberSQL() string {
	return "COALESCE(" + numberSQL("a") + `,
		(SELECT ` + numberSQL("x") + ` FROM audit_logs x
		 WHERE x.resource = a.resource AND x.resource_id = a.resource_id AND ` + numberSQL("x") + ` IS NOT NULL
		 LIMIT 1),
		(SELECT ` + numberSQL("s") + ` FROM audit_logs s
		 WHERE a.resource = 'document_send' AND s.resource = a.details->>'workflowKey'
		 AND s.resource_id::text = a.details->>'recordId' AND ` + numberSQL("s") + ` IS NOT NULL
		 LIMIT 1), '')`
}

// recordDeletedSQL is true when row "a"'s record has a delete in the trail.
const recordDeletedSQL = `EXISTS (SELECT 1 FROM audit_logs d
	WHERE d.resource = a.resource AND d.resource_id = a.resource_id AND d.action = 'delete')`

// actorEmailSQL is the acting user's email. Older money rows carry only an
// employee id, so it falls back to that employee.
const actorEmailSQL = `COALESCE(u.email, eu.email, e.employee_email, '')`

// fromSQL joins audit_logs to the acting user, directly or through the employee
// recorded in details.
const fromSQL = ` FROM audit_logs a
	LEFT JOIN users u ON u.id = a.actor_user_id
	LEFT JOIN employee e ON a.actor_user_id IS NULL AND e.employee_id::text = a.details->>'employee_id'
	LEFT JOIN users eu ON eu.id = e.employee_user_id `

// recordTypeSQL is the record type as the UI labels it.
const recordTypeSQL = `CASE a.resource
	WHEN 'cash_transfer' THEN 'Journal Entry'
	WHEN 'document_send' THEN 'Document Sent'
	WHEN 'record_attachment' THEN 'Attachment'
	WHEN 'record_email_attachment' THEN 'Email Attachment'
	ELSE translate(a.resource, '_.', '  ') END`

// activitySQL is the Activity column; it mirrors activityOf in the web app.
const activitySQL = `CASE
	WHEN a.action IN ('create', 'convert', 'created_from_document') THEN 'Created'
	WHEN a.action = 'delete' THEN 'Deleted'
	ELSE 'Updated' END`

// snapshotSQL is a saved snapshot as a flat object, with coreFields and
// customFields lifted to the top so each field compares on its own.
func snapshotSQL(expr string) string {
	obj := "(CASE WHEN jsonb_typeof(" + expr + ") = 'object' THEN " + expr + " ELSE '{}'::jsonb END)"
	nested := func(key string) string {
		return "(CASE WHEN jsonb_typeof(" + obj + "->'" + key + "') = 'object' THEN " + obj + "->'" + key + "' ELSE '{}'::jsonb END)"
	}
	return "((" + obj + " - 'coreFields' - 'customFields') || " + nested("coreFields") + " || " + nested("customFields") + ")"
}

// changedValueSQL is true when a text or number in a field this save changed,
// old or new, matches pattern.
func changedValueSQL(pattern string) string {
	before := snapshotSQL("COALESCE(a.old_value, a.details->'old')")
	after := snapshotSQL("COALESCE(a.new_value, a.details->'new')")
	side := func(from, other string) string {
		return "SELECT f.value FROM jsonb_each(" + from + ") f WHERE f.value IS DISTINCT FROM " + other + "->f.key"
	}
	return "EXISTS (SELECT 1 FROM (" + side(after, before) + " UNION ALL " + side(before, after) + `) c,
		jsonb_path_query(c.value, '$.**') v
		WHERE jsonb_typeof(v) IN ('string', 'number') AND v #>> '{}' ILIKE ` + pattern + ")"
}

// searchSQL matches pattern against everything the log shows. A delete entry
// shows no values, so its values are not searched.
func searchSQL(pattern, timeZone string) string {
	shown := []string{
		recordNumberSQL(),
		recordTypeSQL,
		activitySQL,
		"COALESCE(NULLIF(" + actorEmailSQL + ", ''), 'System')",
		"to_char(a.created_at AT TIME ZONE " + timeZone + "::text, 'DD-MM-YYYY, HH12:MI AM')",
	}
	var conds []string
	for _, expr := range shown {
		conds = append(conds, expr+" ILIKE "+pattern)
	}
	conds = append(conds, "(a.action <> 'delete' AND "+changedValueSQL(pattern)+")")
	// Who a document was emailed to.
	conds = append(conds, "(a.action = 'document.sent' AND a.details->>'to' ILIKE "+pattern+")")
	return "(" + strings.Join(conds, " OR ") + ")"
}

// escapeLike makes s match literally inside an ILIKE pattern.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
