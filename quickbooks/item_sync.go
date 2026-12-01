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
)

const (
	// missingIncomeAccount is why an item with no income account is not sent: QuickBooks
	// will not create a sellable item without one.
	missingIncomeAccount = "set an income account on the item first (QuickBooks needs one)"
	// unmatchedAccount is why an item whose account QuickBooks lacks is not sent.
	unmatchedAccount = "an account on this item has no matching QuickBooks account (accounts match by account number, then name)"
)

// itemSync is one item sync run's working state.
type itemSync struct {
	ctx    context.Context
	svc    *Service
	pool   *pgxpool.Pool
	acc    *accountMatcher
	maps   *mappingIndex
	locals map[string]localItem
	done   map[string]bool
	res    SyncResult
	// hold keeps the pull cursor where it was, so a failed pull is retried.
	hold bool
	// only narrows the run to named QuickBooks records (see pullTarget).
	only pullTarget
}

// SyncItems brings StoneSuite's items and QuickBooks' in step, newest edit winning
// when both changed. Items are created in QuickBooks as NonInventory (no quantity:
// StoneSuite keeps the stock). Their income and expense accounts are matched to
// QuickBooks accounts by account number, then name; accounts are never created.
func (s *Service) SyncItems(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	return s.syncItems(ctx, pool, nil)
}

// syncItems is SyncItems; a non-empty only narrows it to those QuickBooks items,
// pushing nothing and leaving the cursor alone (see pullTarget).
func (s *Service) syncItems(ctx context.Context, pool *pgxpool.Pool, only pullTarget) (SyncResult, error) {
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

	c := &itemSync{ctx: ctx, svc: s, pool: pool, done: map[string]bool{}, only: only}
	if c.acc, err = loadAccountMatcher(ctx, s, pool); err != nil {
		return c.res, err
	}
	locals, err := localItems(ctx, pool)
	if err != nil {
		return c.res, err
	}
	c.locals = make(map[string]localItem, len(locals))
	for _, l := range locals {
		c.locals[l.UUID] = l
	}
	if c.maps, err = loadMappings(ctx, pool, EntityItem); err != nil {
		return c.res, err
	}
	cursor, err := getCursor(ctx, pool, EntityItem)
	if err != nil {
		return c.res, err
	}
	started := s.now()

	scope := scopeOf(ctx)
	if scope.active() {
		c.only = scope.pull(c.maps)
		only = c.only
	}
	var changed []qboItem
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
	for _, l := range locals {
		if err := ctx.Err(); err != nil {
			return c.res, err
		}
		if scope.keeps(l.UUID) {
			c.pushOne(c.locals[l.UUID])
		}
	}
	if !c.hold && !scope.leavesCursor() {
		if err := setCursor(ctx, pool, EntityItem, started.Add(-cursorOverlap)); err != nil {
			return c.res, err
		}
	}
	return c.res, nil
}

// fetchChanged returns the QuickBooks items (active or not) edited since cursor.
func (c *itemSync) fetchChanged(cursor time.Time) ([]qboItem, error) {
	q := "select * from Item where Active in (true, false)"
	switch {
	case c.only.targeted():
		q += " and " + c.only.idClause()
	case !cursor.IsZero():
		q += " and Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "Item", q+" ORDERBY Id")
	if err != nil {
		return nil, err
	}
	out := make([]qboItem, 0, len(rows))
	for _, raw := range rows {
		var q qboItem
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode item: %w", err)
		}
		if q.syncable() {
			out = append(out, q)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MetaData.LastUpdatedTime.Before(out[j].MetaData.LastUpdatedTime) })
	return out, nil
}

func (c *itemSync) record(direction, localID, qboID, status, msg string) {
	e := LogEntry{EntityType: EntityItem, Direction: direction, LocalID: localID, QBOID: qboID, Status: status, Message: msg}
	if err := LogSync(c.ctx, c.pool, e); err != nil {
		slog.Warn("quickbooks sync log write failed", "err", err)
	}
}

func (c *itemSync) fail(direction, localID, qboID, name string, err error) {
	c.res.Failed++
	c.hold = c.hold || direction == DirectionPull
	c.record(direction, localID, qboID, StatusError, name+": "+err.Error())
}

func (c *itemSync) skip(direction, localID, qboID, name, why string) {
	c.res.Skipped++
	c.hold = c.hold || holdsCursor(direction, localID)
	c.record(direction, localID, qboID, StatusError, "Skipped "+name+": "+why)
}

// remember saves the link, the QuickBooks SyncToken and the fingerprint of the
// content both sides now hold.
func (c *itemSync) remember(localID string, q *qboItem, hash string) error {
	m := Mapping{EntityType: EntityItem, LocalID: localID, QBOID: q.ID, SyncToken: q.SyncToken, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.maps.set(m)
	return nil
}

// reread reloads a local item after it changed and returns its fields.
func (c *itemSync) reread(uuid string) (localItem, ItemFields, error) {
	l, ok, err := localItemByUUID(c.ctx, c.pool, uuid)
	if err != nil {
		return l, ItemFields{}, err
	}
	if !ok {
		return l, ItemFields{}, errors.New("item disappeared during the sync")
	}
	c.locals[uuid] = l
	f, _ := l.fields(c.acc)
	return l, f, nil
}

// pullOne handles one QuickBooks item changed since the last run.
func (c *itemSync) pullOne(q *qboItem) {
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

// unmappedByName finds a not-yet-linked StoneSuite item that is the same item as q.
func (c *itemSync) unmappedByName(q *qboItem) (localItem, bool) {
	name := trimDeletedSuffix(q.Name, q.Active)
	for _, l := range c.locals {
		if _, linked := c.maps.byLocal[l.UUID]; !linked && equalFold(SanitizeItemName(l.Name), name) {
			return l, true
		}
	}
	return localItem{}, false
}

// pushOne handles one StoneSuite item the pull did not already cover.
func (c *itemSync) pushOne(l localItem) {
	if c.done[l.UUID] {
		return
	}
	lf, accErr := l.fields(c.acc)
	m, linked := c.maps.byLocal[l.UUID]
	if linked {
		if lf.Hash() != m.ContentHash { // changed here; QuickBooks has not changed since the cursor
			c.pushLinked(l, lf, m)
		}
		return
	}
	if lf.IncomeQBOID == "" {
		c.skip(DirectionPush, l.UUID, "", l.Name, c.missingIncomeAccountReason(l, accErr))
		return
	}
	if accErr != nil {
		c.skip(DirectionPush, l.UUID, "", l.Name, c.acc.unmatchedReason(l))
		return
	}
	found, err := c.findByName(lf.Name)
	if err != nil {
		c.fail(DirectionPush, l.UUID, "", l.Name, err)
		return
	}
	if found != nil {
		c.reconcile(l, found, Mapping{}, false)
		return
	}
	c.push(l, lf, nil, false)
}

// missingIncomeAccountReason explains why an item has no usable income account.
func (c *itemSync) missingIncomeAccountReason(l localItem, accErr error) string {
	if accErr != nil && l.IncomeUUID != "" {
		return c.acc.unmatchedReason(l)
	}
	return missingIncomeAccount
}

// pushLinked sends a changed, already linked item. It reads the QuickBooks item
// first: that gives the current SyncToken and type an update needs.
func (c *itemSync) pushLinked(l localItem, lf ItemFields, m Mapping) {
	if lf.IncomeQBOID == "" && l.IncomeUUID != "" {
		c.skip(DirectionPush, l.UUID, m.QBOID, l.Name, c.acc.unmatchedReason(l))
		return
	}
	var resp struct {
		Item qboItem `json:"Item"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "item/"+m.QBOID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, m.QBOID, l.Name, err)
		return
	}
	c.reconcile(l, &resp.Item, m, true)
}

// reconcile decides and carries out what one linked (or about to be linked) pair needs.
func (c *itemSync) reconcile(l localItem, q *qboItem, m Mapping, fresh bool) {
	lf, accErr := l.fields(c.acc)
	if accErr != nil {
		c.skip(DirectionPush, l.UUID, q.ID, l.Name, c.acc.unmatchedReason(l))
		return
	}
	// What QuickBooks lacks (a SKU it dropped, an account it cannot map) is not an edit.
	qf := fieldsFromQBOItem(*q).withBlanksFrom(lf)
	var done bool
	switch decide(decideInput{LocalHash: lf.Hash(), QBOHash: qf.Hash(), Stored: m.ContentHash, LocalAt: l.UpdatedAt, QBOAt: q.MetaData.LastUpdatedTime}) {
	case actNone:
		if m.SyncToken != q.SyncToken {
			if err := c.remember(l.UUID, q, m.ContentHash); err != nil {
				c.fail(DirectionPull, l.UUID, q.ID, l.Name, err)
			}
		}
		return
	case actRecord:
		if err := c.remember(l.UUID, q, lf.Hash()); err != nil {
			c.fail(DirectionPull, l.UUID, q.ID, l.Name, err)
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
		c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Linked "+l.Name+" to the QuickBooks item with the same name")
	}
}

// push writes the local item to QuickBooks: a create when q is nil, else a sparse
// update of q. It reports whether it succeeded. A stale SyncToken is retried once.
func (c *itemSync) push(l localItem, lf ItemFields, q *qboItem, fresh bool) bool {
	id, token, qboType := "", "", ""
	if q != nil {
		id, token, qboType = q.ID, q.SyncToken, q.Type
	}
	var resp struct {
		Item qboItem `json:"Item"`
	}
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "item", nil, itemBody(lf, id, token, qboType), &resp)
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Code == codeStaleObject && id != "" && !fresh:
			c.retryFresh(l, id)
			return false
		case ae.Code == codeDuplicateName && id == "":
			if found, ferr := c.findByName(lf.Name); ferr == nil && found != nil {
				c.reconcile(l, found, Mapping{}, true)
				return false
			}
			err = fmt.Errorf("the name is already used by another QuickBooks item or category: %w", err)
		}
	}
	if err != nil {
		c.fail(DirectionPush, l.UUID, id, l.Name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.Item, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, resp.Item.ID, l.Name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, resp.Item.ID, StatusOK, "Sent "+l.Name)
	return true
}

// retryFresh re-reads a QuickBooks item whose SyncToken went stale and reconciles again.
func (c *itemSync) retryFresh(l localItem, qboID string) {
	var resp struct {
		Item qboItem `json:"Item"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "item/"+qboID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, qboID, l.Name, err)
		return
	}
	c.reconcile(l, &resp.Item, c.maps.byLocal[l.UUID], true)
}

// findByName looks for a not-yet-linked QuickBooks item with this name.
func (c *itemSync) findByName(name string) (*qboItem, error) {
	rows, err := c.svc.Query(c.ctx, c.pool, "Item",
		"select * from Item where Active in (true, false) and Name = "+qboQuote(name))
	if err != nil {
		return nil, err
	}
	for _, raw := range rows {
		var q qboItem
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode item: %w", err)
		}
		if _, taken := c.maps.byQBO[q.ID]; !taken && q.syncable() {
			return &q, nil
		}
	}
	return nil, nil
}

// pull writes QuickBooks' version of an item onto the linked StoneSuite one and
// reports whether it succeeded.
func (c *itemSync) pull(l localItem, q *qboItem, qf ItemFields) bool {
	if err := applyPulledItem(c.ctx, c.pool, c.acc, l, qf); err != nil {
		switch {
		case errors.Is(err, errItemNameTaken):
			c.skip(DirectionPull, l.UUID, q.ID, l.Name, "QuickBooks renamed it to a name another StoneSuite item already has")
		case errors.Is(err, errSKUTaken):
			c.skip(DirectionPull, l.UUID, q.ID, l.Name, "QuickBooks gave it a SKU another StoneSuite item already has")
		default:
			c.fail(DirectionPull, l.UUID, q.ID, l.Name, err)
		}
		return false
	}
	// Remember what StoneSuite now holds, not what QuickBooks sent: anything it could
	// not take must not read as a change on the next run.
	fresh, ff, err := c.reread(l.UUID)
	if err == nil {
		err = c.remember(l.UUID, q, ff.Hash())
	}
	if err != nil {
		c.fail(DirectionPull, l.UUID, q.ID, l.Name, err)
		return false
	}
	c.res.Received++
	c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Received "+fresh.Name)
	return true
}

// importOne creates a StoneSuite item for a QuickBooks one that has no counterpart.
// Inactive ones are not brought over; one that cannot be created (name or SKU taken)
// is skipped with the reason logged.
func (c *itemSync) importOne(q *qboItem) {
	qf := fieldsFromQBOItem(*q)
	if !qf.Active || qf.Name == "" {
		return
	}
	uuid, err := createImportedItem(c.ctx, c.pool, c.acc, *q, qf)
	if err != nil {
		c.skip(DirectionPull, "", q.ID, qf.Name, err.Error())
		return
	}
	l, lf, err := c.reread(uuid)
	if err == nil {
		err = c.remember(uuid, q, lf.Hash())
	}
	if err != nil {
		c.fail(DirectionPull, uuid, q.ID, qf.Name, err)
		return
	}
	c.done[uuid] = true
	c.res.Imported++
	c.record(DirectionPull, uuid, q.ID, StatusOK, "Imported "+l.Name+" as a StoneSuite item")
}
