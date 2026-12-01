package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
)

const (
	// totalTolerance is how far apart the two totals may be before the difference is reported.
	totalTolerance   = 0.005
	reasonPaidOrVoid = "it is Paid or Void in StoneSuite, which cannot be edited"
	reasonSettled    = "it has payments or credit applied in StoneSuite; unapply them first"
	reasonNewCust    = "QuickBooks moved it to another customer, which StoneSuite cannot do"
	reasonVoidedInQB = "it is voided in QuickBooks, which cannot be changed"
)

// invoiceSync is one invoice sync run's working state.
type invoiceSync struct {
	ctx       context.Context
	svc       *Service
	pool      *pgxpool.Pool
	customers *mappingIndex
	items     *mappingIndex
	maps      *mappingIndex
	locals    map[string]localInvoice
	done      map[string]bool
	res       SyncResult
	// hold keeps the pull cursor where it was, so a failed pull is retried.
	hold bool
	// only narrows the run to named QuickBooks records (see pullTarget).
	only pullTarget
}

// SyncInvoices brings StoneSuite's issued invoices and QuickBooks' in step, newest edit
// winning when both changed. Run it after customers and items: an invoice is only
// sent once its customer and every item on it are linked. Drafts and invoices still
// awaiting approval are not sent; sales tax is worked out by QuickBooks.
func (s *Service) SyncInvoices(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	return s.syncInvoices(ctx, pool, nil)
}

// syncInvoices is SyncInvoices; a non-empty only narrows it to those QuickBooks
// invoices, pushing nothing and leaving the cursor alone (see pullTarget).
func (s *Service) syncInvoices(ctx context.Context, pool *pgxpool.Pool, only pullTarget) (SyncResult, error) {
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

	c := &invoiceSync{ctx: ctx, svc: s, pool: pool, done: map[string]bool{}, only: only}
	if c.customers, err = loadMappings(ctx, pool, EntityCustomer); err != nil {
		return c.res, err
	}
	if c.items, err = loadMappings(ctx, pool, EntityItem); err != nil {
		return c.res, err
	}
	if c.maps, err = loadMappings(ctx, pool, EntityInvoice); err != nil {
		return c.res, err
	}
	locals, err := localInvoices(ctx, pool)
	if err != nil {
		return c.res, err
	}
	c.locals = make(map[string]localInvoice, len(locals))
	for _, l := range locals {
		c.locals[l.UUID] = l
	}
	cursor, err := getCursor(ctx, pool, EntityInvoice)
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
		if err := setCursor(ctx, pool, EntityInvoice, started.Add(-cursorOverlap)); err != nil {
			return c.res, err
		}
	}
	return c.res, nil
}

// fetchChanged returns the QuickBooks invoices edited since cursor, oldest edit first.
func (c *invoiceSync) fetchChanged(cursor time.Time) ([]qboInvoice, error) {
	q := "select * from Invoice"
	switch {
	case c.only.targeted():
		q += " where " + c.only.idClause()
	case !cursor.IsZero():
		q += " where Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "Invoice", q+" ORDERBY Id")
	if err != nil {
		return nil, err
	}
	out := make([]qboInvoice, 0, len(rows))
	for _, raw := range rows {
		var q qboInvoice
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode invoice: %w", err)
		}
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MetaData.LastUpdatedTime.Before(out[j].MetaData.LastUpdatedTime) })
	return out, nil
}

func (c *invoiceSync) record(direction, localID, qboID, status, msg string) {
	e := LogEntry{EntityType: EntityInvoice, Direction: direction, LocalID: localID, QBOID: qboID, Status: status, Message: msg}
	if err := LogSync(c.ctx, c.pool, e); err != nil {
		slog.Warn("quickbooks sync log write failed", "err", err)
	}
}

func (c *invoiceSync) fail(direction, localID, qboID, name string, err error) {
	c.res.Failed++
	c.hold = c.hold || direction == DirectionPull
	c.record(direction, localID, qboID, StatusError, name+": "+err.Error())
}

func (c *invoiceSync) skip(direction, localID, qboID, name, why string) {
	c.res.Skipped++
	c.hold = c.hold || holdsCursor(direction, localID)
	c.record(direction, localID, qboID, StatusError, "Skipped "+name+": "+why)
}

// remember saves the link, the QuickBooks SyncToken and the fingerprint of the
// content both sides now hold.
func (c *invoiceSync) remember(localID string, q *qboInvoice, hash string) error {
	m := Mapping{EntityType: EntityInvoice, LocalID: localID, QBOID: q.ID, SyncToken: q.SyncToken, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.maps.set(m)
	return nil
}

// reread reloads a local invoice after it changed and returns its fields.
func (c *invoiceSync) reread(uuid string) (localInvoice, InvoiceFields, error) {
	l, ok, err := localInvoiceByUUID(c.ctx, c.pool, uuid)
	if err != nil {
		return l, InvoiceFields{}, err
	}
	if !ok {
		return l, InvoiceFields{}, errors.New("invoice disappeared during the sync")
	}
	c.locals[uuid] = l
	f, _ := l.fields(c.customers, c.items)
	return l, f, nil
}

func invoiceName(l localInvoice) string {
	if l.Number == "" {
		return "invoice"
	}
	return "invoice " + l.Number
}

// totalNote says how far apart the two totals are, "" when they agree: sales tax is
// worked out by each side, so a difference is reported, not corrected.
func totalNote(stoneSuite, quickBooks float64) string {
	if math.Abs(stoneSuite-quickBooks) <= totalTolerance {
		return ""
	}
	return fmt.Sprintf(" (totals differ: StoneSuite %.2f, QuickBooks %.2f; sales tax is worked out by each side)", stoneSuite, quickBooks)
}

// pullOne handles one QuickBooks invoice changed since the last run.
func (c *invoiceSync) pullOne(q *qboInvoice) {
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

// unmappedByNumber finds a not-yet-linked StoneSuite invoice that is the same invoice
// as q: the same number, for the same customer.
func (c *invoiceSync) unmappedByNumber(q *qboInvoice) (localInvoice, bool) {
	for _, l := range c.locals {
		if _, linked := c.maps.byLocal[l.UUID]; linked || !invoiceSyncStatuses[l.Status] || q.DocNumber == "" {
			continue
		}
		if equalFold(l.Number, q.DocNumber) && c.customers.byLocal[l.CustomerUUID].QBOID == q.CustomerRef.Value {
			return l, true
		}
	}
	return localInvoice{}, false
}

// pushOne handles one StoneSuite invoice the pull did not already cover.
func (c *invoiceSync) pushOne(l localInvoice) {
	if c.done[l.UUID] || !invoiceSyncStatuses[l.Status] {
		return
	}
	lf, why := l.fields(c.customers, c.items)
	m, linked := c.maps.byLocal[l.UUID]
	if linked {
		if why != "" {
			c.skip(DirectionPush, l.UUID, m.QBOID, invoiceName(l), why)
			return
		}
		if lf.Hash() != m.ContentHash { // changed here; QuickBooks has not changed since the cursor
			c.pushLinked(l, m)
		}
		return
	}
	if l.Status == invoiceStatusVoid {
		return // never created in QuickBooks just to be voided
	}
	if why != "" {
		c.skip(DirectionPush, l.UUID, "", invoiceName(l), why)
		return
	}
	found, err := c.findByNumber(l, lf.Customer)
	if err != nil {
		c.fail(DirectionPush, l.UUID, "", invoiceName(l), err)
		return
	}
	if found != nil {
		c.reconcile(l, found, Mapping{}, false)
		return
	}
	c.push(l, lf, nil, false)
}

// pushLinked sends a changed, already linked invoice. It reads the QuickBooks invoice
// first: that gives the current SyncToken an update needs.
func (c *invoiceSync) pushLinked(l localInvoice, m Mapping) {
	var resp struct {
		Invoice qboInvoice `json:"Invoice"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "invoice/"+m.QBOID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, m.QBOID, invoiceName(l), err)
		return
	}
	c.reconcile(l, &resp.Invoice, m, true)
}

// reconcile decides and carries out what one linked (or about to be linked) pair needs.
func (c *invoiceSync) reconcile(l localInvoice, q *qboInvoice, m Mapping, fresh bool) {
	name := invoiceName(l)
	lf, why := l.fields(c.customers, c.items)
	if why != "" {
		c.skip(DirectionPush, l.UUID, q.ID, name, why)
		return
	}
	qf, qwhy := fieldsFromQBOInvoice(*q)
	if qwhy != "" {
		c.skip(DirectionPull, l.UUID, q.ID, name, qwhy)
		return
	}
	qf = qf.ignoringWhatLocalLacks(lf)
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
		if !invoiceSyncStatuses[l.Status] {
			return // not issued yet: nothing to send
		}
		done = c.push(l, lf, q, fresh)
	case actPull:
		done = c.pull(l, q, lf, qf)
	}
	if done && m.QBOID == "" {
		c.res.Linked++
		c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Linked "+name+" to the QuickBooks invoice with the same number")
	}
}

// push writes the local invoice to QuickBooks: a create when q is nil, else a sparse
// update of q (or a void). It reports whether it succeeded. A stale SyncToken is
// retried once.
func (c *invoiceSync) push(l localInvoice, lf InvoiceFields, q *qboInvoice, fresh bool) bool {
	name := invoiceName(l)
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
	var resp struct {
		Invoice qboInvoice `json:"Invoice"`
	}
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "invoice", nil, invoiceBody(lf, l.Number, id, token), &resp)
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == codeStaleObject && id != "" && !fresh {
		c.retryFresh(l, id)
		return false
	}
	if err != nil {
		c.fail(DirectionPush, l.UUID, id, name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.Invoice, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, resp.Invoice.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, resp.Invoice.ID, StatusOK, "Sent "+name+totalNote(l.Grand, resp.Invoice.TotalAmt))
	return true
}

// voidInQuickBooks voids the QuickBooks invoice that matches a voided StoneSuite one.
func (c *invoiceSync) voidInQuickBooks(l localInvoice, q *qboInvoice) bool {
	name := invoiceName(l)
	if q.voided() { // already voided there: only the link needs recording
		lf, _ := l.fields(c.customers, c.items)
		if err := c.remember(l.UUID, q, lf.Hash()); err != nil {
			c.fail(DirectionPush, l.UUID, q.ID, name, err)
			return false
		}
		return true
	}
	var resp struct {
		Invoice qboInvoice `json:"Invoice"`
	}
	body := map[string]any{"Id": q.ID, "SyncToken": q.SyncToken, "sparse": true}
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "invoice", url.Values{"operation": {"void"}}, body, &resp)
	if err != nil {
		c.fail(DirectionPush, l.UUID, q.ID, name, err)
		return false
	}
	lf, _ := l.fields(c.customers, c.items)
	if err := c.remember(l.UUID, &resp.Invoice, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, q.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, q.ID, StatusOK, "Voided "+name+" in QuickBooks")
	return true
}

// retryFresh re-reads a QuickBooks invoice whose SyncToken went stale and reconciles again.
func (c *invoiceSync) retryFresh(l localInvoice, qboID string) {
	var resp struct {
		Invoice qboInvoice `json:"Invoice"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "invoice/"+qboID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, qboID, invoiceName(l), err)
		return
	}
	c.reconcile(l, &resp.Invoice, c.maps.byLocal[l.UUID], true)
}

// findByNumber looks for a not-yet-linked QuickBooks invoice with this number for the customer.
func (c *invoiceSync) findByNumber(l localInvoice, customerQBO string) (*qboInvoice, error) {
	if l.Number == "" {
		return nil, nil
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "Invoice", "select * from Invoice where DocNumber = "+qboQuote(l.Number))
	if err != nil {
		return nil, err
	}
	for _, raw := range rows {
		var q qboInvoice
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode invoice: %w", err)
		}
		if _, taken := c.maps.byQBO[q.ID]; !taken && q.CustomerRef.Value == customerQBO {
			return &q, nil
		}
	}
	return nil, nil
}

// pull writes QuickBooks' version of an invoice onto the linked StoneSuite one and
// reports whether it succeeded.
func (c *invoiceSync) pull(l localInvoice, q *qboInvoice, lf, qf InvoiceFields) bool {
	name := invoiceName(l)
	var err error
	switch {
	case qf.Customer != lf.Customer:
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonNewCust)
		return false
	case qf.Voided:
		err = voidInvoice(c.ctx, c.pool, l.UUID)
	case invoiceLocked[l.Status]:
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonPaidOrVoid)
		return false
	default:
		err = applyPulledInvoice(c.ctx, c.pool, l, qf, !qf.sameLines(lf), c.items)
	}
	if err != nil {
		switch msg, isClient := isClientError(err); {
		case errors.Is(err, invoice.ErrVoidWithSettlement):
			c.skip(DirectionPull, l.UUID, q.ID, name, reasonSettled)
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
	c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Received "+invoiceName(fresh)+totalNote(fresh.Grand, q.TotalAmt))
	return true
}

// importOne creates a StoneSuite invoice for a QuickBooks one that has no counterpart.
// A voided one is not brought over; one that cannot be created is skipped with the
// reason logged.
func (c *invoiceSync) importOne(q *qboInvoice) {
	label := "QuickBooks invoice " + q.DocNumber
	qf, why := fieldsFromQBOInvoice(*q)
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
		if _, ok := c.items.byQBO[ln.Item]; !ok {
			c.skip(DirectionPull, "", q.ID, label, "an item on it (QuickBooks id "+ln.Item+") is not in StoneSuite yet (sync items first)")
			return
		}
	}
	uuid, status, err := createImportedInvoice(c.ctx, c.pool, *q, qf, cust.LocalID, c.items)
	if err != nil {
		if msg, isClient := isClientError(err); isClient {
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
	msg := "Imported " + invoiceName(l) + " as a StoneSuite invoice" + totalNote(l.Grand, q.TotalAmt)
	if status != invoiceStatusSent {
		msg += "; it was left as a Draft because it could not be issued (approvals or posting)"
	}
	c.record(DirectionPull, uuid, q.ID, StatusOK, msg)
}
