package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	reasonRefundMoney    = "its amount was changed in QuickBooks; a StoneSuite refund's amount is fixed once created"
	reasonRefundVoided   = "it is voided in QuickBooks, but a refund that was sent cannot be voided in StoneSuite"
	reasonNoBankAccount  = "QuickBooks has no bank account to pay a refund from"
	reasonRefundNoMethod = "StoneSuite has no payment method to give it"
)

// refundSync is one refund sync run's working state.
type refundSync struct {
	ctx       context.Context
	svc       *Service
	pool      *pgxpool.Pool
	customers *mappingIndex
	maps      *mappingIndex
	locals    map[string]localRefund
	done      map[string]bool
	res       SyncResult
	// methodQBO / methodName translate a payment method between the two systems by name;
	// methodLocal maps a lower-cased name to the StoneSuite id, and methodDefault is the
	// one an imported refund gets when QuickBooks names none StoneSuite has.
	methodQBO     map[string]string
	methodName    map[string]string
	methodLocal   map[string]int
	methodDefault int
	// itemID / bankID are the refund item and the bank account a new receipt is booked on,
	// "" until found or created.
	itemID string
	bankID string
	// hold keeps the pull cursor where it was, so a failed pull is retried.
	hold bool
	// only narrows the run to named QuickBooks records (see pullTarget).
	only pullTarget
}

// SyncRefunds brings StoneSuite's sent refunds and QuickBooks' refund receipts in step, newest
// edit winning when both changed. A refund is sent to QuickBooks only once its money has
// been returned (status Sent), and only after its customer is linked. A refund's amount
// never changes in StoneSuite, so a QuickBooks edit to it is reported, not copied. A
// refund receipt made only in QuickBooks becomes a Sent refund that is not drawn from any
// payment or credit memo. Deletes are never copied.
func (s *Service) SyncRefunds(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	return s.syncRefunds(ctx, pool, nil)
}

// syncRefunds is SyncRefunds; a non-empty only narrows it to those QuickBooks
// refunds, pushing nothing and leaving the cursor alone (see pullTarget).
func (s *Service) syncRefunds(ctx context.Context, pool *pgxpool.Pool, only pullTarget) (SyncResult, error) {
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

	c := &refundSync{ctx: ctx, svc: s, pool: pool, done: map[string]bool{}, only: only}
	if c.customers, err = loadMappings(ctx, pool, EntityCustomer); err != nil {
		return c.res, err
	}
	if c.maps, err = loadMappings(ctx, pool, EntityRefund); err != nil {
		return c.res, err
	}
	if err := c.loadMethods(); err != nil {
		return c.res, err
	}
	if c.itemID, err = s.findItemID(ctx, pool, refundItemName); err != nil {
		return c.res, err
	}
	locals, err := localRefunds(ctx, pool)
	if err != nil {
		return c.res, err
	}
	c.locals = make(map[string]localRefund, len(locals))
	for _, l := range locals {
		c.locals[l.UUID] = l
	}
	cursor, err := getCursor(ctx, pool, EntityRefund)
	if err != nil {
		return c.res, err
	}
	started := s.now()

	scope := scopeOf(ctx)
	if scope.active() {
		c.only = scope.pull(c.maps)
		only = c.only
	}
	var changed []qboRefund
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
		if err := setCursor(ctx, pool, EntityRefund, started.Add(-cursorOverlap)); err != nil {
			return c.res, err
		}
	}
	return c.res, nil
}

// loadMethods reads both sides' payment methods.
func (c *refundSync) loadMethods() error {
	local, err := paymentMethods(c.ctx, c.pool)
	if err != nil {
		return err
	}
	c.methodLocal = local
	c.methodDefault = local[fallbackMethodName]
	if c.methodDefault == 0 {
		for _, id := range local {
			if c.methodDefault == 0 || id < c.methodDefault {
				c.methodDefault = id
			}
		}
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "PaymentMethod", "select * from PaymentMethod where Active in (true, false)")
	if err != nil {
		return err
	}
	c.methodQBO, c.methodName = map[string]string{}, map[string]string{}
	for _, raw := range rows {
		var m struct {
			ID     string `json:"Id"`
			Name   string `json:"Name"`
			Active bool   `json:"Active"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("quickbooks: decode payment method: %w", err)
		}
		c.methodName[m.ID] = m.Name
		if key := strings.ToLower(strings.TrimSpace(m.Name)); m.Active && c.methodQBO[key] == "" {
			c.methodQBO[key] = m.ID
		}
	}
	return nil
}

// ensureBooking returns the refund item and the bank account a new receipt needs, creating
// the item (on the first income account) when QuickBooks has none yet. The bank account is
// the first active one, preferring a "Checking" account; it is never created.
func (c *refundSync) ensureBooking() error {
	if c.itemID == "" {
		id, err := c.svc.createPlaceholderItem(c.ctx, c.pool, refundItemName)
		if err != nil {
			return err
		}
		c.itemID = id
	}
	if c.bankID == "" {
		id, err := c.svc.firstAccountID(c.ctx, c.pool, "Bank", "checking")
		if err != nil {
			return err
		}
		if id == "" {
			return errors.New(reasonNoBankAccount)
		}
		c.bankID = id
	}
	return nil
}

// fetchChanged returns the QuickBooks refund receipts edited since cursor, oldest edit first.
func (c *refundSync) fetchChanged(cursor time.Time) ([]qboRefund, error) {
	q := "select * from RefundReceipt"
	switch {
	case c.only.targeted():
		q += " where " + c.only.idClause()
	case !cursor.IsZero():
		q += " where Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	return c.queryRefunds(q + " ORDERBY Id")
}

func (c *refundSync) queryRefunds(sql string) ([]qboRefund, error) {
	rows, err := c.svc.Query(c.ctx, c.pool, "RefundReceipt", sql)
	if err != nil {
		return nil, err
	}
	out := make([]qboRefund, 0, len(rows))
	for _, raw := range rows {
		var q qboRefund
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode refund receipt: %w", err)
		}
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MetaData.LastUpdatedTime.Before(out[j].MetaData.LastUpdatedTime) })
	return out, nil
}

func (c *refundSync) record(direction, localID, qboID, status, msg string) {
	e := LogEntry{EntityType: EntityRefund, Direction: direction, LocalID: localID, QBOID: qboID, Status: status, Message: msg}
	if err := LogSync(c.ctx, c.pool, e); err != nil {
		slog.Warn("quickbooks sync log write failed", "err", err)
	}
}

func (c *refundSync) fail(direction, localID, qboID, name string, err error) {
	c.res.Failed++
	c.hold = c.hold || direction == DirectionPull
	c.record(direction, localID, qboID, StatusError, name+": "+err.Error())
}

func (c *refundSync) skip(direction, localID, qboID, name, why string) {
	c.res.Skipped++
	c.hold = c.hold || holdsCursor(direction, localID)
	c.record(direction, localID, qboID, StatusError, "Skipped "+name+": "+why)
}

// remember saves the link, the QuickBooks SyncToken and the fingerprint of the
// content both sides now hold.
func (c *refundSync) remember(localID string, q *qboRefund, hash string) error {
	m := Mapping{EntityType: EntityRefund, LocalID: localID, QBOID: q.ID, SyncToken: q.SyncToken, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.maps.set(m)
	return nil
}

// reread reloads a local refund after it changed and returns its fields.
func (c *refundSync) reread(uuid string) (localRefund, RefundFields, error) {
	l, ok, err := localRefundByUUID(c.ctx, c.pool, uuid)
	if err != nil {
		return l, RefundFields{}, err
	}
	if !ok {
		return l, RefundFields{}, errors.New("refund disappeared during the sync")
	}
	c.locals[uuid] = l
	f, _ := l.fields(c.customers)
	return l, f, nil
}

func refundName(l localRefund) string {
	if l.Number == "" {
		return "refund"
	}
	return "refund " + l.Number
}

// pullOne handles one QuickBooks refund receipt changed since the last run.
func (c *refundSync) pullOne(q *qboRefund) {
	if m, ok := c.maps.byQBO[q.ID]; ok {
		l, ok := c.locals[m.LocalID]
		if !ok {
			return // deleted here; deletes are not copied either way
		}
		c.done[l.UUID] = true
		c.reconcile(l, q, m, false)
		return
	}
	if l, ok := c.unmappedMatch(q); ok {
		c.done[l.UUID] = true
		c.reconcile(l, q, Mapping{}, false)
		return
	}
	c.importOne(q)
}

// unmappedMatch finds a not-yet-linked StoneSuite refund that is the same refund as q:
// the same number for the same customer, or failing a number the same customer, date and amount.
func (c *refundSync) unmappedMatch(q *qboRefund) (localRefund, bool) {
	for _, l := range c.locals {
		if _, linked := c.maps.byLocal[l.UUID]; linked || !refundSyncStatuses[l.Status] {
			continue
		}
		if c.customers.byLocal[l.CustomerUUID].QBOID != q.CustomerRef.Value {
			continue
		}
		if (q.DocNumber != "" && equalFold(l.Number, q.DocNumber)) || (l.Date == q.TxnDate && toCents(l.Amount) == toCents(q.TotalAmt)) {
			return l, true
		}
	}
	return localRefund{}, false
}

// pushOne handles one StoneSuite refund the pull did not already cover.
func (c *refundSync) pushOne(l localRefund) {
	if c.done[l.UUID] || !refundSyncStatuses[l.Status] {
		return
	}
	lf, why := l.fields(c.customers)
	m, linked := c.maps.byLocal[l.UUID]
	if linked {
		if why != "" {
			c.skip(DirectionPush, l.UUID, m.QBOID, refundName(l), why)
			return
		}
		if lf.Hash() != m.ContentHash { // changed here; QuickBooks has not changed since the cursor
			c.pushLinked(l, m)
		}
		return
	}
	if why != "" {
		c.skip(DirectionPush, l.UUID, "", refundName(l), why)
		return
	}
	found, err := c.findSame(l, lf)
	if err != nil {
		c.fail(DirectionPush, l.UUID, "", refundName(l), err)
		return
	}
	if found != nil {
		c.reconcile(l, found, Mapping{}, false)
		return
	}
	c.push(l, lf, nil, false)
}

// findSame looks for a not-yet-linked QuickBooks refund receipt with this customer, date and amount.
func (c *refundSync) findSame(l localRefund, lf RefundFields) (*qboRefund, error) {
	rows, err := c.queryRefunds("select * from RefundReceipt where TxnDate = " + qboQuote(l.Date))
	if err != nil {
		return nil, err
	}
	for i := range rows {
		q := rows[i]
		if _, taken := c.maps.byQBO[q.ID]; !taken && q.CustomerRef.Value == lf.Customer && toCents(q.TotalAmt) == lf.TotalCents {
			return &q, nil
		}
	}
	return nil, nil
}

// pushLinked sends a changed, already linked refund. It reads the QuickBooks receipt first:
// that gives the current SyncToken an update needs.
func (c *refundSync) pushLinked(l localRefund, m Mapping) {
	var resp struct {
		RefundReceipt qboRefund `json:"RefundReceipt"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "refundreceipt/"+m.QBOID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, m.QBOID, refundName(l), err)
		return
	}
	c.reconcile(l, &resp.RefundReceipt, m, true)
}

// reconcile decides and carries out what one linked (or about to be linked) pair needs.
func (c *refundSync) reconcile(l localRefund, q *qboRefund, m Mapping, fresh bool) {
	name := refundName(l)
	lf, why := l.fields(c.customers)
	if why != "" {
		c.skip(DirectionPush, l.UUID, q.ID, name, why)
		return
	}
	qf := fieldsFromQBORefund(*q)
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
		c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Linked "+name+" to the QuickBooks refund receipt with the same customer, date and amount")
	}
}

// push writes the local refund to QuickBooks: a create when q is nil, else a sparse update
// of q's header fields. It reports whether it succeeded. A stale SyncToken is retried once.
func (c *refundSync) push(l localRefund, lf RefundFields, q *qboRefund, fresh bool) bool {
	name := refundName(l)
	id, token := "", ""
	if q != nil {
		if q.voided() {
			c.skip(DirectionPush, l.UUID, q.ID, name, "it is voided in QuickBooks, which cannot be changed")
			return false
		}
		id, token = q.ID, q.SyncToken
	} else if err := c.ensureBooking(); err != nil {
		c.fail(DirectionPush, l.UUID, "", name, err)
		return false
	}
	var resp struct {
		RefundReceipt qboRefund `json:"RefundReceipt"`
	}
	method := c.methodQBO[strings.ToLower(strings.TrimSpace(l.MethodName))]
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "refundreceipt", nil, refundBody(lf, l.Number, method, c.itemID, c.bankID, id, token), &resp)
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == codeStaleObject && id != "" && !fresh {
		c.retryFresh(l, id)
		return false
	}
	if err != nil {
		c.fail(DirectionPush, l.UUID, id, name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.RefundReceipt, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, resp.RefundReceipt.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, resp.RefundReceipt.ID, StatusOK, "Sent "+name+totalNote(l.Amount, resp.RefundReceipt.TotalAmt))
	return true
}

// retryFresh re-reads a QuickBooks receipt whose SyncToken went stale and reconciles again.
func (c *refundSync) retryFresh(l localRefund, qboID string) {
	var resp struct {
		RefundReceipt qboRefund `json:"RefundReceipt"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "refundreceipt/"+qboID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, qboID, refundName(l), err)
		return
	}
	c.reconcile(l, &resp.RefundReceipt, c.maps.byLocal[l.UUID], true)
}

// pull writes QuickBooks' version of a refund receipt onto the linked StoneSuite refund and
// reports whether it succeeded.
func (c *refundSync) pull(l localRefund, q *qboRefund, lf, qf RefundFields) bool {
	name := refundName(l)
	switch {
	case qf.Customer != lf.Customer:
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonNewCust)
		return false
	case q.voided():
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonRefundVoided)
		return false
	case qf.TotalCents != lf.TotalCents:
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonRefundMoney)
		return false
	}
	if err := applyPulledRefund(c.ctx, c.pool, l, qf); err != nil {
		if msg, isClient := isRefundClientError(err); isClient {
			c.skip(DirectionPull, l.UUID, q.ID, name, msg)
		} else {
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
	c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Received "+refundName(fresh))
	return true
}

// importOne creates a StoneSuite refund for a QuickBooks refund receipt that has no
// counterpart. A voided or zero one is not brought over; one that cannot be created is
// skipped with the reason logged.
func (c *refundSync) importOne(q *qboRefund) {
	label := "QuickBooks refund receipt " + q.DocNumber
	if q.voided() || q.TotalAmt <= 0 {
		return
	}
	qf := fieldsFromQBORefund(*q)
	cust, ok := c.customers.byQBO[q.CustomerRef.Value]
	if !ok {
		c.skip(DirectionPull, "", q.ID, label, "its customer is not in StoneSuite yet (sync customers first)")
		return
	}
	method := c.importMethod(q)
	if method == 0 {
		c.skip(DirectionPull, "", q.ID, label, reasonRefundNoMethod)
		return
	}
	uuid, status, err := createImportedRefund(c.ctx, c.pool, *q, qf, cust.LocalID, method)
	if err != nil {
		if msg, isClient := isRefundClientError(err); isClient {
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
	msg := "Imported " + refundName(l) + " as a StoneSuite refund"
	if status != refundStatusSent {
		msg += "; it was left at " + status + " because approvals are set up for refunds"
	}
	c.record(DirectionPull, uuid, q.ID, StatusOK, msg)
}

// importMethod picks the StoneSuite payment method for an imported refund: the one
// QuickBooks names if StoneSuite has it, else the fallback.
func (c *refundSync) importMethod(q *qboRefund) int {
	if q.PaymentMethodRef != nil {
		if id, ok := c.methodLocal[strings.ToLower(strings.TrimSpace(c.methodName[q.PaymentMethodRef.Value]))]; ok {
			return id
		}
	}
	return c.methodDefault
}
