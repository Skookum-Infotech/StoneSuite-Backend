package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/creditmemo"
)

const (
	reasonMemoMoney   = "its lines or amount were changed in QuickBooks; a StoneSuite credit memo cannot change once approved, so void it and issue a new one"
	reasonMemoApplied = "it is already fully applied in StoneSuite, which cannot be changed"
	reasonNoIncomeAcc = "QuickBooks has no income account to book a credit against"
)

// creditSync is one credit memo sync run's working state. It covers the memos and the
// applications of memos to invoices.
type creditSync struct {
	ctx       context.Context
	svc       *Service
	pool      *pgxpool.Pool
	customers *mappingIndex
	items     *mappingIndex
	invoices  *mappingIndex
	maps      *mappingIndex
	apps      *mappingIndex
	locals    map[string]localCreditMemo
	done      map[string]bool
	res       SyncResult
	// creditItem is the QuickBooks id of the credit item, "" until found or created.
	creditItem string
	// hold keeps the pull cursor where it was, so a failed pull is retried.
	hold bool
	// only narrows the run to named QuickBooks records (see pullTarget).
	only pullTarget
}

// SyncCreditMemos brings StoneSuite's approved credit memos and QuickBooks' in step, newest
// edit winning when both changed, then does the same for where each credit was applied
// (a QuickBooks payment of nothing that links a credit memo to an invoice). Run it after
// customers, items and invoices. An approved credit memo's lines and amount never change in
// StoneSuite, so a QuickBooks edit to those is reported, not copied; voids are copied.
func (s *Service) SyncCreditMemos(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	return s.syncCreditMemos(ctx, pool, nil)
}

// syncCreditMemos is SyncCreditMemos; a non-empty only narrows it to those QuickBooks
// credit memos, pushing nothing and leaving the cursor alone (see pullTarget).
func (s *Service) syncCreditMemos(ctx context.Context, pool *pgxpool.Pool, only pullTarget) (SyncResult, error) {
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

	c := &creditSync{ctx: ctx, svc: s, pool: pool, done: map[string]bool{}, only: only}
	for _, load := range []struct {
		dst    **mappingIndex
		entity string
	}{{&c.customers, EntityCustomer}, {&c.items, EntityItem}, {&c.invoices, EntityInvoice}, {&c.maps, EntityCreditMemo}, {&c.apps, EntityCreditApp}} {
		if *load.dst, err = loadMappings(ctx, pool, load.entity); err != nil {
			return c.res, err
		}
	}
	if err := c.findCreditItem(); err != nil {
		return c.res, err
	}
	// Applications that were undone here go first: QuickBooks will not void or change a
	// credit memo that is still linked to an invoice.
	if err := c.removeUndoneApplications(); err != nil {
		return c.res, err
	}
	locals, err := localCreditMemos(ctx, pool)
	if err != nil {
		return c.res, err
	}
	c.locals = make(map[string]localCreditMemo, len(locals))
	for _, l := range locals {
		c.locals[l.UUID] = l
	}
	cursor, err := getCursor(ctx, pool, EntityCreditMemo)
	if err != nil {
		return c.res, err
	}
	started := s.now()

	scope := scopeOf(ctx)
	if scope.active() {
		c.only = scope.pull(c.maps)
		only = c.only
	}
	var changed []qboInvoice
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
	// A targeted run stops here: pushing, the cursor and the application
	// reconciliation all belong to a full run (see pullTarget).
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
	if scope.leavesCursor() {
		return c.res, nil // the cursor and the applications are the full run's
	}
	if !c.hold {
		if err := setCursor(ctx, pool, EntityCreditMemo, started.Add(-cursorOverlap)); err != nil {
			return c.res, err
		}
	}
	if err := c.syncApplications(); err != nil {
		return c.res, err
	}
	return c.res, nil
}

// findCreditItem looks for the credit item in QuickBooks; it is created later, only if a
// memo needs it.
func (c *creditSync) findCreditItem() error {
	id, err := c.svc.findItemID(c.ctx, c.pool, creditItemName)
	c.creditItem = id
	return err
}

// ensureCreditItem returns the credit item's id, creating the item on an income account
// when QuickBooks has none yet.
func (c *creditSync) ensureCreditItem() (string, error) {
	if c.creditItem == "" {
		id, err := c.svc.createPlaceholderItem(c.ctx, c.pool, creditItemName)
		if err != nil {
			return "", err
		}
		c.creditItem = id
	}
	return c.creditItem, nil
}

// fetchChanged returns the QuickBooks credit memos edited since cursor, oldest edit first.
func (c *creditSync) fetchChanged(cursor time.Time) ([]qboInvoice, error) {
	q := "select * from CreditMemo"
	switch {
	case c.only.targeted():
		q += " where " + c.only.idClause()
	case !cursor.IsZero():
		q += " where Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "CreditMemo", q+" ORDERBY Id")
	if err != nil {
		return nil, err
	}
	out := make([]qboInvoice, 0, len(rows))
	for _, raw := range rows {
		var q qboInvoice
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode credit memo: %w", err)
		}
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MetaData.LastUpdatedTime.Before(out[j].MetaData.LastUpdatedTime) })
	return out, nil
}

func (c *creditSync) record(entity, direction, localID, qboID, status, msg string) {
	e := LogEntry{EntityType: entity, Direction: direction, LocalID: localID, QBOID: qboID, Status: status, Message: msg}
	if err := LogSync(c.ctx, c.pool, e); err != nil {
		slog.Warn("quickbooks sync log write failed", "err", err)
	}
}

func (c *creditSync) fail(direction, localID, qboID, name string, err error) {
	c.failEntity(EntityCreditMemo, direction, localID, qboID, name, err)
}

func (c *creditSync) failEntity(entity, direction, localID, qboID, name string, err error) {
	c.res.Failed++
	c.hold = c.hold || direction == DirectionPull
	c.record(entity, direction, localID, qboID, StatusError, name+": "+err.Error())
}

func (c *creditSync) skip(direction, localID, qboID, name, why string) {
	c.hold = c.hold || holdsCursor(direction, localID)
	c.skipEntity(EntityCreditMemo, direction, localID, qboID, name, why)
}

func (c *creditSync) skipEntity(entity, direction, localID, qboID, name, why string) {
	c.res.Skipped++
	c.record(entity, direction, localID, qboID, StatusError, "Skipped "+name+": "+why)
}

// remember saves the link, the QuickBooks SyncToken and the fingerprint of the
// content both sides now hold.
func (c *creditSync) remember(localID string, q *qboInvoice, hash string) error {
	m := Mapping{EntityType: EntityCreditMemo, LocalID: localID, QBOID: q.ID, SyncToken: q.SyncToken, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.maps.set(m)
	return nil
}

// reread reloads a local credit memo after it changed and returns its fields.
func (c *creditSync) reread(uuid string) (localCreditMemo, InvoiceFields, error) {
	l, ok, err := localCreditMemoByUUID(c.ctx, c.pool, uuid)
	if err != nil {
		return l, InvoiceFields{}, err
	}
	if !ok {
		return l, InvoiceFields{}, errors.New("credit memo disappeared during the sync")
	}
	c.locals[uuid] = l
	f, _ := l.fields(c.customers, c.items)
	return l, f, nil
}

func creditMemoName(l localCreditMemo) string {
	if l.Number == "" {
		return "credit memo"
	}
	return "credit memo " + l.Number
}

// pullOne handles one QuickBooks credit memo changed since the last run.
func (c *creditSync) pullOne(q *qboInvoice) {
	if m, ok := c.maps.byQBO[q.ID]; ok {
		l, ok := c.locals[m.LocalID]
		if !ok {
			return // deleted here; deletes are not copied either way
		}
		c.done[l.UUID] = true
		c.reconcile(l, q, m, false)
		return
	}
	if l, ok := c.unmappedByNumber(q); ok {
		c.done[l.UUID] = true
		c.reconcile(l, q, Mapping{}, false)
		return
	}
	c.importOne(q)
}

// unmappedByNumber finds a not-yet-linked StoneSuite credit memo that is the same one as
// q: the same number, for the same customer.
func (c *creditSync) unmappedByNumber(q *qboInvoice) (localCreditMemo, bool) {
	for _, l := range c.locals {
		if _, linked := c.maps.byLocal[l.UUID]; linked || !creditMemoSyncStatuses[l.Status] || q.DocNumber == "" {
			continue
		}
		if equalFold(l.Number, q.DocNumber) && c.customers.byLocal[l.CustomerUUID].QBOID == q.CustomerRef.Value {
			return l, true
		}
	}
	return localCreditMemo{}, false
}

// pushOne handles one StoneSuite credit memo the pull did not already cover.
func (c *creditSync) pushOne(l localCreditMemo) {
	if c.done[l.UUID] || !creditMemoSyncStatuses[l.Status] {
		return
	}
	lf, why := l.fields(c.customers, c.items)
	m, linked := c.maps.byLocal[l.UUID]
	if linked {
		if why != "" {
			c.skip(DirectionPush, l.UUID, m.QBOID, creditMemoName(l), why)
			return
		}
		if lf.Hash() != m.ContentHash { // changed here; QuickBooks has not changed since the cursor
			c.pushLinked(l, m)
		}
		return
	}
	if l.Status == creditStatusVoid {
		return // never created in QuickBooks just to be voided
	}
	if why != "" {
		c.skip(DirectionPush, l.UUID, "", creditMemoName(l), why)
		return
	}
	found, err := c.findByNumber(l, lf.Customer)
	if err != nil {
		c.fail(DirectionPush, l.UUID, "", creditMemoName(l), err)
		return
	}
	if found != nil {
		c.reconcile(l, found, Mapping{}, false)
		return
	}
	c.push(l, lf, nil, false)
}

// pushLinked sends a changed, already linked credit memo. It reads the QuickBooks one first:
// that gives the current SyncToken an update needs.
func (c *creditSync) pushLinked(l localCreditMemo, m Mapping) {
	var resp struct {
		CreditMemo qboInvoice `json:"CreditMemo"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "creditmemo/"+m.QBOID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, m.QBOID, creditMemoName(l), err)
		return
	}
	c.reconcile(l, &resp.CreditMemo, m, true)
}

// reconcile decides and carries out what one linked (or about to be linked) pair needs.
func (c *creditSync) reconcile(l localCreditMemo, q *qboInvoice, m Mapping, fresh bool) {
	name := creditMemoName(l)
	lf, why := l.fields(c.customers, c.items)
	if why != "" {
		c.skip(DirectionPush, l.UUID, q.ID, name, why)
		return
	}
	qf, qwhy := fieldsFromQBOCreditMemo(*q, c.creditItem)
	if qwhy != "" {
		c.skip(DirectionPull, l.UUID, q.ID, name, qwhy)
		return
	}
	var done bool
	switch decide(decideInput{LocalHash: lf.Hash(), QBOHash: qf.Hash(), Stored: m.ContentHash, LocalAt: l.UpdatedAt, QBOAt: q.MetaData.LastUpdatedTime}) {
	case actNone:
		if m.SyncToken != q.SyncToken {
			if err := c.remember(l.UUID, q, m.ContentHash); err != nil {
				c.fail(DirectionPull, l.UUID, q.ID, name, err)
			}
		}
		return
	case actRecord:
		if err := c.remember(l.UUID, q, lf.Hash()); err != nil {
			c.fail(DirectionPull, l.UUID, q.ID, name, err)
			return
		}
		done = true
	case actPush:
		done = c.push(l, lf, q, fresh)
	case actPull:
		done = c.pull(l, q, lf, qf)
	}
	if done && m.QBOID == "" {
		c.res.Linked++
		c.record(EntityCreditMemo, DirectionPull, l.UUID, q.ID, StatusOK, "Linked "+name+" to the QuickBooks credit memo with the same number")
	}
}

// push writes the local credit memo to QuickBooks: a create when q is nil, else a sparse
// update of q (or a void). It reports whether it succeeded. A stale SyncToken is retried once.
func (c *creditSync) push(l localCreditMemo, lf InvoiceFields, q *qboInvoice, fresh bool) bool {
	name := creditMemoName(l)
	if lf.Voided {
		return q != nil && c.voidInQuickBooks(l, q)
	}
	id, token := "", ""
	if q != nil {
		if q.voided() {
			c.skip(DirectionPush, l.UUID, q.ID, name, reasonVoidedInQB)
			return false
		}
		id, token = q.ID, q.SyncToken
	}
	creditItem := c.creditItem
	if lf.needsCreditItem() {
		var err error
		if creditItem, err = c.ensureCreditItem(); err != nil {
			c.fail(DirectionPush, l.UUID, id, name, err)
			return false
		}
	}
	var resp struct {
		CreditMemo qboInvoice `json:"CreditMemo"`
	}
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "creditmemo", nil, creditMemoBody(lf, l.Number, id, token, creditItem), &resp)
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == codeStaleObject && id != "" && !fresh {
		c.retryFresh(l, id)
		return false
	}
	if err != nil {
		c.fail(DirectionPush, l.UUID, id, name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.CreditMemo, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, resp.CreditMemo.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(EntityCreditMemo, DirectionPush, l.UUID, resp.CreditMemo.ID, StatusOK, "Sent "+name+totalNote(l.Grand, resp.CreditMemo.TotalAmt))
	return true
}

// voidInQuickBooks voids the QuickBooks credit memo that matches a voided StoneSuite one.
func (c *creditSync) voidInQuickBooks(l localCreditMemo, q *qboInvoice) bool {
	name := creditMemoName(l)
	lf, _ := l.fields(c.customers, c.items)
	if q.voided() { // already voided there: only the link needs recording
		if err := c.remember(l.UUID, q, lf.Hash()); err != nil {
			c.fail(DirectionPush, l.UUID, q.ID, name, err)
			return false
		}
		return true
	}
	var resp struct {
		CreditMemo qboInvoice `json:"CreditMemo"`
	}
	body := map[string]any{"Id": q.ID, "SyncToken": q.SyncToken, "sparse": true}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "creditmemo", url.Values{"operation": {"void"}}, body, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, q.ID, name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.CreditMemo, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, q.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(EntityCreditMemo, DirectionPush, l.UUID, q.ID, StatusOK, "Voided "+name+" in QuickBooks")
	return true
}

// retryFresh re-reads a QuickBooks credit memo whose SyncToken went stale and reconciles again.
func (c *creditSync) retryFresh(l localCreditMemo, qboID string) {
	var resp struct {
		CreditMemo qboInvoice `json:"CreditMemo"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "creditmemo/"+qboID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, qboID, creditMemoName(l), err)
		return
	}
	c.reconcile(l, &resp.CreditMemo, c.maps.byLocal[l.UUID], true)
}

// findByNumber looks for a not-yet-linked QuickBooks credit memo with this number for the customer.
func (c *creditSync) findByNumber(l localCreditMemo, customerQBO string) (*qboInvoice, error) {
	if l.Number == "" {
		return nil, nil
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "CreditMemo", "select * from CreditMemo where DocNumber = "+qboQuote(l.Number))
	if err != nil {
		return nil, err
	}
	for _, raw := range rows {
		var q qboInvoice
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode credit memo: %w", err)
		}
		if _, taken := c.maps.byQBO[q.ID]; !taken && q.CustomerRef.Value == customerQBO {
			return &q, nil
		}
	}
	return nil, nil
}

// pull writes QuickBooks' version of a credit memo onto the linked StoneSuite one and
// reports whether it succeeded.
func (c *creditSync) pull(l localCreditMemo, q *qboInvoice, lf, qf InvoiceFields) bool {
	name := creditMemoName(l)
	var err error
	switch {
	case qf.Customer != lf.Customer:
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonNewCust)
		return false
	case qf.Voided:
		err = voidCreditMemo(c.ctx, c.pool, l.UUID)
	case lf.Voided:
		c.skip(DirectionPull, l.UUID, q.ID, name, "it is voided in StoneSuite, which cannot be changed")
		return false
	case !qf.sameLines(lf):
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonMemoMoney)
		return false
	default:
		err = applyPulledCreditMemo(c.ctx, c.pool, l, qf)
	}
	if err != nil {
		switch msg, isClient := isCreditMemoClientError(err); {
		case errors.Is(err, creditmemo.ErrInvalidTransition):
			c.skip(DirectionPull, l.UUID, q.ID, name, reasonMemoApplied)
		case isClient:
			c.skip(DirectionPull, l.UUID, q.ID, name, msg)
		default:
			c.fail(DirectionPull, l.UUID, q.ID, name, err)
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
		c.fail(DirectionPull, l.UUID, q.ID, name, err)
		return false
	}
	c.res.Received++
	c.record(EntityCreditMemo, DirectionPull, l.UUID, q.ID, StatusOK, "Received "+creditMemoName(fresh))
	return true
}

// importOne creates a StoneSuite credit memo for a QuickBooks one that has no counterpart.
// A voided one is not brought over; one that cannot be created is skipped with the reason logged.
func (c *creditSync) importOne(q *qboInvoice) {
	label := "QuickBooks credit memo " + q.DocNumber
	qf, why := fieldsFromQBOCreditMemo(*q, c.creditItem)
	if qf.Voided {
		return
	}
	if why != "" {
		c.skip(DirectionPull, "", q.ID, label, why)
		return
	}
	cust, ok := c.customers.byQBO[q.CustomerRef.Value]
	if !ok {
		c.skip(DirectionPull, "", q.ID, label, "its customer is not in StoneSuite yet (sync customers first)")
		return
	}
	for _, ln := range qf.Lines {
		if _, ok := c.items.byQBO[ln.Item]; ln.Item != creditLineItem && !ok {
			c.skip(DirectionPull, "", q.ID, label, "an item on it (QuickBooks id "+ln.Item+") is not in StoneSuite yet (sync items first)")
			return
		}
	}
	uuid, status, err := createImportedCreditMemo(c.ctx, c.pool, *q, qf, cust.LocalID, c.items)
	if err != nil {
		if msg, isClient := isCreditMemoClientError(err); isClient {
			c.skip(DirectionPull, "", q.ID, label, msg)
		} else {
			c.fail(DirectionPull, "", q.ID, label, err)
		}
		return
	}
	l, lf, err := c.reread(uuid)
	if err == nil {
		err = c.remember(uuid, q, lf.Hash())
	}
	if err != nil {
		c.fail(DirectionPull, uuid, q.ID, label, err)
		return
	}
	c.done[uuid] = true
	c.res.Imported++
	msg := "Imported " + creditMemoName(l) + " as a StoneSuite credit memo" + totalNote(l.Grand, q.TotalAmt)
	if status != creditStatusApproved {
		msg += "; it was left as a Draft because it could not be approved (approvals are set up for credit memos)"
	}
	c.record(EntityCreditMemo, DirectionPull, uuid, q.ID, StatusOK, msg)
}
