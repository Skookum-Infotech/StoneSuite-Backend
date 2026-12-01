package quickbooks

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// maxPullTargetIDs caps one targeted query. QuickBooks limits how long a query may
// be, and a webhook drain splits a larger batch into several runs.
const maxPullTargetIDs = 50

// pullTarget narrows one sync run to named QuickBooks records. The empty target is
// the ordinary full run: everything QuickBooks changed since the cursor, then every
// local record pushed.
//
// A targeted run is what a webhook event asks for. It pulls only the records it
// names, pushes nothing, and leaves the pull cursor where it was — the webhook said
// nothing about the rest of the window, so the next full run must still cover it.
// Pulling the same record twice is harmless: the content hash makes the second a
// no-op.
type pullTarget []string

// targeted reports whether this run is narrowed to named records.
func (t pullTarget) targeted() bool { return len(t) > 0 }

// idClause is the query restriction naming the wanted records, with no leading
// "where" or "and" — for example `Id in ('130', '131')`.
func (t pullTarget) idClause() string {
	quoted := make([]string, 0, len(t))
	for _, id := range t {
		quoted = append(quoted, qboQuote(id))
	}
	return "Id in (" + strings.Join(quoted, ", ") + ")"
}

// chunk splits the target into runs of at most maxPullTargetIDs ids.
func (t pullTarget) chunk() []pullTarget {
	var out []pullTarget
	for start := 0; start < len(t); start += maxPullTargetIDs {
		out = append(out, t[start:min(start+maxPullTargetIDs, len(t))])
	}
	return out
}

// PullByQBOID pulls the named QuickBooks records of one entity type into StoneSuite,
// without pushing anything back or moving the pull cursor. It is how a webhook event
// is applied; entityType is one of the Entity* constants. Each sync takes the tenant's
// sync lock, so a run during a full sync returns ErrSyncInProgress and the caller
// leaves the events pending for the next drain.
func (s *Service) PullByQBOID(ctx context.Context, pool *pgxpool.Pool, entityType string, ids []string) (SyncResult, error) {
	run, ok := map[string]func(context.Context, *pgxpool.Pool, pullTarget) (SyncResult, error){
		EntityCustomer: func(c context.Context, p *pgxpool.Pool, t pullTarget) (SyncResult, error) {
			return s.syncCustomers(c, p, "", t)
		},
		EntityItem:       s.syncItems,
		EntityInvoice:    s.syncInvoices,
		EntityPayment:    s.syncPayments,
		EntityCreditMemo: s.syncCreditMemos,
		EntityRefund:     s.syncRefunds,
	}[entityType]
	if !ok {
		return SyncResult{}, fmt.Errorf("quickbooks: %q is not a synced entity type", entityType)
	}
	var total SyncResult
	for _, batch := range pullTarget(ids).chunk() {
		res, err := run(ctx, pool, batch)
		total.add(res)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
