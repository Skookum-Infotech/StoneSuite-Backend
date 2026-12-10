package workflow

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
)

// auditReadTimeout bounds the before-state read, which uses a second pool
// connection while the caller's transaction is open: it must give up rather
// than wait on an exhausted pool.
const auditReadTimeout = 2 * time.Second

// snapshotNoise are bookkeeping fields that are not user changes.
var snapshotNoise = []string{
	"createdAt", "updatedAt", "recordVersion", "expectedVersion", "nextStatusCodes",
	"nextCursor", "hasMore", "approvalStatus", "statusCode", "allowDuplicate",
}

// snapshotParties are related records reduced to their identity, so contact
// details are not copied into the audit trail.
var snapshotParties = []string{"customer", "vendor"}

var snapshotPartyKeys = []string{"id", "name", "customerName", "displayName", "companyName"}

// DocumentSnapshot is the audit old/new value of a document: every field of doc
// (so any edit shows up), with summary's keys taking precedence.
func DocumentSnapshot(doc any, summary map[string]any) map[string]any {
	out := map[string]any{}
	raw, err := json.Marshal(doc)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		slog.Warn("audit snapshot: falling back to summary", "error", err)
		return summary
	}
	for _, k := range snapshotNoise {
		delete(out, k)
	}
	for _, k := range snapshotParties {
		party, ok := out[k].(map[string]any)
		if !ok {
			continue
		}
		slim := map[string]any{}
		for _, pk := range snapshotPartyKeys {
			if v, found := party[pk]; found {
				slim[pk] = v
			}
		}
		out[k] = slim
	}
	for k, v := range summary {
		out[k] = v
	}
	return out
}

// ReadBeforeAudit loads a record's committed state, i.e. as it was before the
// caller's still-open transaction. ok is false when ctx carries no reader or
// the read fails; the audit row is then written without a before value.
func ReadBeforeAudit[T any](ctx context.Context, id string, get func(context.Context, Querier, string) (*T, error)) (*T, bool) {
	req, ok := AuditRequestFrom(ctx)
	if !ok || req.Reader == nil {
		return nil, false
	}
	readCtx, cancel := context.WithTimeout(ctx, auditReadTimeout)
	defer cancel()
	before, err := get(readCtx, req.Reader, id)
	if err != nil {
		slog.WarnContext(ctx, "audit: before value unavailable", "record", id, "error", err)
		return nil, false
	}
	return before, true
}
