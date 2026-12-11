package workflow

import (
	"encoding/json"
	"reflect"
)

// fullSnapshotResources are the resources whose audit old/new values carry
// every field of the record, so two equal snapshots mean nothing was changed.
// A resource with a partial snapshot must not be listed: a real edit to a field
// it leaves out would go unrecorded.
var fullSnapshotResources = map[string]bool{
	"lead": true, "prospect": true, "customer": true,
	"estimate": true, "quote": true, "sales_order": true, "invoice": true,
	"payment": true, "credit_memo": true, "refund": true, "cash_transfer": true,
	"vendor": true, "requisition": true, "purchase_order": true,
	"item_receipt": true, "vendor_bill": true, "vendor_payment": true,
	"vendor_credit": true, "expense": true,
}

// rewrittenKeys change on every save without the user changing anything.
var rewrittenKeys = map[string]bool{
	"updatedAt": true, "updated_at": true, "recordVersion": true,
}

// unchangedSave reports whether an update saved a record exactly as it was.
func unchangedSave(action, resource string, oldVal, newVal, extraMeta map[string]any) bool {
	if action != "update" || len(extraMeta) > 0 || !fullSnapshotResources[resource] {
		return false
	}
	if oldVal == nil || newVal == nil {
		return false
	}
	before, okBefore := comparableSnapshot(oldVal)
	after, okAfter := comparableSnapshot(newVal)
	return okBefore && okAfter && reflect.DeepEqual(before, after)
}

// comparableSnapshot round-trips v through JSON so equal values have equal types, then
// drops what a save rewrites.
func comparableSnapshot(v map[string]any) (any, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return stripRewritten(out, false), true
}

// stripRewritten removes bookkeeping keys, and the ids of list entries, which
// are issued anew when a document's lines are saved.
func stripRewritten(v any, inList bool) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if rewrittenKeys[k] || (inList && k == "id") {
				delete(t, k)
				continue
			}
			t[k] = stripRewritten(child, false)
		}
	case []any:
		for i, child := range t {
			t[i] = stripRewritten(child, true)
		}
	}
	return v
}
