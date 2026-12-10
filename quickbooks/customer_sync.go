package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/syncrule"
)

const (
	// cursorOverlap re-reads a little before the last run, so an edit made while
	// that run was in flight (or a clock difference) is not missed. Re-reading is
	// safe: unchanged customers are recognised by their fingerprint.
	cursorOverlap = 2 * time.Minute
	// QBO fault codes the sync reacts to.
	codeDuplicateName = "6240"
	codeStaleObject   = "5010"
	// qboTimeLayout is the timestamp format QBO queries accept.
	qboTimeLayout = "2006-01-02T15:04:05-07:00"
)

var errParentUnsynced = errors.New("its parent customer is not in QuickBooks yet")

// SyncResult counts what one customer sync did.
type SyncResult struct {
	Sent     int `json:"sent"`     // StoneSuite changes written to QuickBooks
	Received int `json:"received"` // QuickBooks changes written to StoneSuite
	Imported int `json:"imported"` // QuickBooks-only customers created here as Draft
	Linked   int `json:"linked"`   // existing pairs matched by name for the first time
	Skipped  int `json:"skipped"`  // not synced, with the reason in the activity log
	Failed   int `json:"failed"`   // errors, with the reason in the activity log
}

// customerSync is one run's working state.
type customerSync struct {
	ctx    context.Context
	svc    *Service
	pool   *pgxpool.Pool
	g      *geo
	actor  string
	maps   *mappingIndex
	locals map[string]localCustomer
	done   map[string]bool
	res    SyncResult
	// hold keeps the pull cursor where it was, so a failed pull is retried.
	hold bool
	// only narrows the run to named QuickBooks records (see pullTarget).
	only pullTarget
	// noPull is set when the customer sync rule names another source (or none):
	// QuickBooks then receives customers but does not change or import them.
	noPull bool
}

// SyncCustomers brings StoneSuite's customers and QuickBooks' in step, newest
// edit winning when both changed. Draft customers are left alone. actorIdentityID
// is recorded as the creator of customers imported from QuickBooks.
func (s *Service) SyncCustomers(ctx context.Context, pool *pgxpool.Pool, actorIdentityID string) (SyncResult, error) {
	return s.syncCustomers(ctx, pool, actorIdentityID, nil)
}

// syncCustomers is SyncCustomers; a non-empty only narrows it to those QuickBooks
// customers, pushing nothing and leaving the cursor alone (see pullTarget).
func (s *Service) syncCustomers(ctx context.Context, pool *pgxpool.Pool, actorIdentityID string, only pullTarget) (SyncResult, error) {
	res, err := s.syncCustomersOnce(ctx, pool, actorIdentityID, only)
	if res.Received+res.Imported > 0 && s.customerPulled != nil {
		s.customerPulled(pool) // QuickBooks edits go on to HubSpot and Salesforce
	}
	return res, err
}

func (s *Service) syncCustomersOnce(ctx context.Context, pool *pgxpool.Pool, actorIdentityID string, only pullTarget) (SyncResult, error) {
	st, err := s.Status(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	if !st.Connected {
		return SyncResult{}, ErrNotConnected
	}
	release, err := lockSync(ctx, pool)
	if err != nil {
		return SyncResult{}, err
	}
	defer release()

	c := &customerSync{ctx: ctx, svc: s, pool: pool, actor: actorIdentityID, done: map[string]bool{}, only: only}
	mayPull, err := syncrule.MayChange(ctx, pool, syncrule.EntityCustomer, syncrule.SourceQuickBooks)
	if err != nil {
		return c.res, err
	}
	c.noPull = !mayPull
	if c.g, err = loadGeo(ctx, pool); err != nil {
		return c.res, err
	}
	locals, err := localCustomers(ctx, pool)
	if err != nil {
		return c.res, err
	}
	c.locals = make(map[string]localCustomer, len(locals))
	for _, l := range locals {
		c.locals[l.UUID] = l
	}
	if c.maps, err = loadMappings(ctx, pool, EntityCustomer); err != nil {
		return c.res, err
	}
	cursor, err := getCursor(ctx, pool, EntityCustomer)
	if err != nil {
		return c.res, err
	}
	started := s.now()

	scope := scopeOf(ctx)
	if scope.active() {
		c.only = scope.pull(c.maps)
		only = c.only
	}
	var changed []qboCustomer
	if !scope.skipsPull(only) {
		if changed, err = c.fetchChanged(cursor); err != nil {
			return c.res, err
		}
	}
	for i := range changed {
		if err := ctx.Err(); err != nil {
			return c.res, err
		}
		c.pullOne(&changed[i])
	}
	if scope.endsAfterPull(only) {
		return c.res, nil
	}
	sort.SliceStable(locals, func(i, j int) bool { return c.localDepth(locals[i]) < c.localDepth(locals[j]) })
	for _, l := range locals {
		if err := ctx.Err(); err != nil {
			return c.res, err
		}
		if scope.keeps(l.UUID) {
			c.pushOne(c.locals[l.UUID])
		}
	}
	if !c.hold && !scope.leavesCursor() {
		if err := setCursor(ctx, pool, EntityCustomer, started.Add(-cursorOverlap)); err != nil {
			return c.res, err
		}
	}
	return c.res, nil
}

// fetchChanged returns the QuickBooks customers (active or not) edited since
// cursor, parents before their sub-customers.
func (c *customerSync) fetchChanged(cursor time.Time) ([]qboCustomer, error) {
	q := "select * from Customer where Active in (true, false)"
	switch {
	case c.only.targeted():
		q += " and " + c.only.idClause()
	case !cursor.IsZero():
		q += " and Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "Customer", q+" ORDERBY Id")
	if err != nil {
		return nil, err
	}
	out := make([]qboCustomer, 0, len(rows))
	for _, raw := range rows {
		var q qboCustomer
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode customer: %w", err)
		}
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].depth() < out[j].depth() })
	return out, nil
}

// localDepth is how many parents a customer has, so parents are pushed first.
func (c *customerSync) localDepth(l localCustomer) int {
	depth := 0
	for l.ParentUUID != "" && depth < maxParentDepth {
		p, ok := c.locals[l.ParentUUID]
		if !ok {
			break
		}
		l, depth = p, depth+1
	}
	return depth
}

// maxParentDepth stops a parent loop; QuickBooks itself allows five levels.
const maxParentDepth = 10

func (c *customerSync) record(direction, localID, qboID, status, msg string) {
	e := LogEntry{EntityType: EntityCustomer, Direction: direction, LocalID: localID, QBOID: qboID, Status: status, Message: msg}
	if err := LogSync(c.ctx, c.pool, e); err != nil {
		slog.Warn("quickbooks sync log write failed", "err", err)
	}
}

func (c *customerSync) fail(direction, localID, qboID, name string, err error) {
	c.res.Failed++
	c.hold = c.hold || direction == DirectionPull
	c.record(direction, localID, qboID, StatusError, name+": "+err.Error())
}

func (c *customerSync) skip(direction, localID, qboID, name, why string) {
	c.res.Skipped++
	c.hold = c.hold || holdsCursor(direction, localID)
	c.record(direction, localID, qboID, StatusError, "Skipped "+name+": "+why)
}

// localFields is the local customer's compared fields, parent resolved to its
// QuickBooks id.
func (c *customerSync) localFields(l localCustomer) (CustomerFields, error) {
	f := l.Fields
	if l.ParentUUID != "" {
		pm, ok := c.maps.byLocal[l.ParentUUID]
		if !ok {
			return f, errParentUnsynced
		}
		f.ParentQBOID = pm.QBOID
	}
	return f, nil
}

// remember saves the link, the QuickBooks SyncToken and the fingerprint of the
// content both sides now hold.
func (c *customerSync) remember(localID string, q *qboCustomer, hash string) error {
	m := Mapping{EntityType: EntityCustomer, LocalID: localID, QBOID: q.ID, SyncToken: q.SyncToken, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.maps.set(m)
	return nil
}

// reread reloads a local customer after it changed and returns its fields.
func (c *customerSync) reread(uuid string) (localCustomer, CustomerFields, error) {
	l, ok, err := localCustomerByUUID(c.ctx, c.pool, uuid)
	if err != nil {
		return l, CustomerFields{}, err
	}
	if !ok {
		return l, CustomerFields{}, errors.New("customer disappeared during the sync")
	}
	c.locals[uuid] = l
	f, err := c.localFields(l)
	return l, f, err
}

// pullOne handles one QuickBooks customer changed since the last run.
func (c *customerSync) pullOne(q *qboCustomer) {
	if m, ok := c.maps.byQBO[q.ID]; ok {
		l, ok := c.locals[m.LocalID]
		if !ok {
			return // deleted here; deletes are not copied either way
		}
		c.done[l.UUID] = true
		c.reconcile(l, q, m, false)
		return
	}
	if l, ok := c.unmappedByName(q); ok {
		c.done[l.UUID] = true
		c.reconcile(l, q, Mapping{}, false)
		return
	}
	c.importOne(q)
}

// unmappedByName finds a not-yet-linked StoneSuite customer that is the same
// customer as q: same name under the same parent.
func (c *customerSync) unmappedByName(q *qboCustomer) (localCustomer, bool) {
	wantParent := ""
	if q.ParentRef != nil {
		wantParent = q.ParentRef.Value
	}
	for _, l := range c.locals {
		if _, linked := c.maps.byLocal[l.UUID]; linked || !equalFold(l.Fields.Name, qboNameOf(*q)) {
			continue
		}
		if f, err := c.localFields(l); err == nil && f.ParentQBOID == wantParent {
			return l, true
		}
	}
	return localCustomer{}, false
}

// pushOne handles one StoneSuite customer the pull did not already cover.
func (c *customerSync) pushOne(l localCustomer) {
	if c.done[l.UUID] || !l.syncable() {
		return
	}
	lf, err := c.localFields(l)
	if errors.Is(err, errParentUnsynced) {
		c.skip(DirectionPush, l.UUID, "", l.Fields.Name, err.Error())
		return
	}
	m, linked := c.maps.byLocal[l.UUID]
	if linked && m.SyncToken == syncTokenStale {
		// QuickBooks changed it while it was Draft or the rule refused it. While the
		// rule still refuses, only a StoneSuite edit (which overwrites QuickBooks) needs a fetch.
		if !c.noPull || lf.Hash() != m.ContentHash {
			c.catchUp(l, m)
		}
		return
	}
	if linked {
		if lf.Hash() != m.ContentHash { // changed here; QuickBooks has not changed since the cursor
			c.push(l, lf, &qboCustomer{ID: m.QBOID, SyncToken: m.SyncToken}, false)
		}
		return
	}
	found, err := c.findByName(lf.Name, lf.ParentQBOID)
	if err != nil {
		c.fail(DirectionPush, l.UUID, "", l.Fields.Name, err)
		return
	}
	if found != nil {
		c.reconcile(l, found, Mapping{}, false)
		return
	}
	c.push(l, lf, nil, false)
}

// reconcile decides and carries out what one linked (or about to be linked) pair needs.
func (c *customerSync) reconcile(l localCustomer, q *qboCustomer, m Mapping, fresh bool) {
	if !l.syncable() {
		c.waitForActive(l, q, m)
		return
	}
	lf, err := c.localFields(l)
	if err != nil {
		c.skip(DirectionPush, l.UUID, q.ID, l.Fields.Name, err.Error())
		return
	}
	qf := fieldsFromQBO(*q, c.g)
	var done bool
	in := decideInput{LocalHash: lf.Hash(), QBOHash: qf.Hash(), Stored: m.ContentHash, LocalAt: l.UpdatedAt, QBOAt: q.MetaData.LastUpdatedTime}
	act := decide(in)
	if c.noPull && act == actPull {
		act = withoutPull(act, in)
		if act == actNone && m.QBOID != "" {
			c.markStale(l, q, m, ruleRefusedReason) // kept for when the rule lets QuickBooks in
			return
		}
	}
	switch act {
	case actNone:
		if m.SyncToken != q.SyncToken {
			if err := c.remember(l.UUID, q, m.ContentHash); err != nil {
				c.fail(DirectionPull, l.UUID, q.ID, l.Fields.Name, err)
			}
		}
		return
	case actRecord:
		if err := c.remember(l.UUID, q, lf.Hash()); err != nil {
			c.fail(DirectionPull, l.UUID, q.ID, l.Fields.Name, err)
			return
		}
		done = true
	case actPush:
		done = c.push(l, lf, q, fresh)
	case actPull:
		done = c.pull(l, q, qf)
	}
	if done && m.QBOID == "" {
		c.res.Linked++
		c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Linked "+l.Fields.Name+" to the QuickBooks customer with the same name")
	}
}

// push writes the local customer to QuickBooks: a create when q is nil, else a
// sparse update of q. It reports whether it succeeded. When QuickBooks says
// the object changed meanwhile (stale SyncToken) it re-reads it once and decides again.
func (c *customerSync) push(l localCustomer, lf CustomerFields, q *qboCustomer, fresh bool) bool {
	id, token := "", ""
	if q != nil {
		id, token = q.ID, q.SyncToken
	}
	var resp struct {
		Customer qboCustomer `json:"Customer"`
	}
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "customer", nil, customerBody(lf, id, token), &resp)
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Code == codeStaleObject && id != "" && !fresh:
			c.retryFresh(l, id)
			return false
		case ae.Code == codeDuplicateName && id == "":
			if found, ferr := c.findByName(lf.Name, lf.ParentQBOID); ferr == nil && found != nil {
				c.reconcile(l, found, Mapping{}, true)
				return false
			}
			err = fmt.Errorf("the name is already used by a vendor or employee in QuickBooks: %w", err)
		}
	}
	if err != nil {
		c.fail(DirectionPush, l.UUID, id, l.Fields.Name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.Customer, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, resp.Customer.ID, l.Fields.Name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, resp.Customer.ID, StatusOK, "Sent "+l.Fields.Name)
	return true
}

// retryFresh re-reads a QuickBooks customer whose SyncToken went stale and
// reconciles again with its current state.
func (c *customerSync) retryFresh(l localCustomer, qboID string) {
	var resp struct {
		Customer qboCustomer `json:"Customer"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "customer/"+qboID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, qboID, l.Fields.Name, err)
		return
	}
	c.reconcile(l, &resp.Customer, c.maps.byLocal[l.UUID], true)
}

// findByName looks for a QuickBooks customer with this display name under the same parent.
func (c *customerSync) findByName(name, parentQBO string) (*qboCustomer, error) {
	rows, err := c.svc.Query(c.ctx, c.pool, "Customer",
		"select * from Customer where Active in (true, false) and DisplayName = "+qboQuote(name))
	if err != nil {
		return nil, err
	}
	for _, raw := range rows {
		var q qboCustomer
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode customer: %w", err)
		}
		parent := ""
		if q.ParentRef != nil {
			parent = q.ParentRef.Value
		}
		if _, taken := c.maps.byQBO[q.ID]; !taken && parent == parentQBO {
			return &q, nil
		}
	}
	return nil, nil
}
