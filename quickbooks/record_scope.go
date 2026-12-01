package quickbooks

import "context"

// recordScope narrows one entity's sync run to a single StoneSuite record. The zero
// value is "not scoped": the ordinary full run.
//
// A scoped run reconciles that record with its QuickBooks counterpart (when it is
// linked) and pushes it if it is not, in the same code paths a full run uses, so a
// record is judged exactly as it would be there. What it does not do is anything about
// the rest of the window: it does not pull what QuickBooks changed since the cursor,
// push other records, or move the cursor — the next full run still owes all of that.
type recordScope struct {
	localID string
	set     bool
}

type recordScopeKey struct{}

// withRecordScope returns a context that makes the entity sync it is passed to cover
// only the StoneSuite record with this uuid.
func withRecordScope(ctx context.Context, localID string) context.Context {
	return context.WithValue(ctx, recordScopeKey{}, recordScope{localID: localID, set: true})
}

// scopeOf reads the scope a context carries; the zero value when it has none.
func scopeOf(ctx context.Context) recordScope {
	r, _ := ctx.Value(recordScopeKey{}).(recordScope)
	return r
}

// active reports whether the run is scoped to one record.
func (r recordScope) active() bool { return r.set }

// keeps reports whether the record with this uuid is part of the run.
func (r recordScope) keeps(localID string) bool { return !r.set || localID == r.localID }

// pull is the QuickBooks record a scoped run reconciles against: the linked one, or
// none when the record has never been sent.
func (r recordScope) pull(maps *mappingIndex) pullTarget {
	if m, ok := maps.byLocal[r.localID]; ok && m.QBOID != "" {
		return pullTarget{m.QBOID}
	}
	return nil
}

// skipsPull reports whether the pull phase has nothing to do: the run is scoped and
// the record has no QuickBooks counterpart, so there is nothing to look up.
func (r recordScope) skipsPull(only pullTarget) bool { return r.set && !only.targeted() }

// endsAfterPull reports whether the run stops once the pull phase is done: a
// webhook-style targeted run does, a scoped run goes on to push its one record.
func (r recordScope) endsAfterPull(only pullTarget) bool { return only.targeted() && !r.set }

// leavesCursor reports whether the run must leave the pull cursor where it was.
func (r recordScope) leavesCursor() bool { return r.set }
