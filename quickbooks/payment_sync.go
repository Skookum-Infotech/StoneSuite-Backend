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
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/payment"
)

const (
	reasonPayVoidDeposited = "it is already deposited in StoneSuite, which cannot be voided"
	reasonPayMoneyChanged  = "its amount or the invoices it pays were changed in QuickBooks; StoneSuite keeps those fixed, so void the payment and enter it again"
	reasonPayNoMethod      = "StoneSuite has no payment method to give it"
)

// paymentSync is one payment sync run's working state.
type paymentSync struct {
	ctx       context.Context
	svc       *Service
	pool      *pgxpool.Pool
	customers *mappingIndex
	invoices  *mappingIndex
	maps      *mappingIndex
	locals    map[string]localPayment
	done      map[string]bool
	res       SyncResult
	// methodQBO / methodName translate a payment method between the two systems by name;
	// methodLocal maps a lower-cased name to the StoneSuite id, and methodDefault is the
	// one an imported payment gets when QuickBooks names none StoneSuite has.
	methodQBO     map[string]string
	methodName    map[string]string
	methodLocal   map[string]int
	methodDefault int
	// hold keeps the pull cursor where it was, so a failed pull is retried.
	hold bool
	// only narrows the run to named QuickBooks records (see pullTarget).
	only pullTarget
}

// SyncPayments brings StoneSuite's approved customer payments and QuickBooks' in step,
// newest edit winning when both changed. Run it after customers and invoices: a
// payment is only sent once its customer and every invoice it pays are linked. A
// payment's amount and the invoices it pays never change in StoneSuite after it is
// entered, so a QuickBooks edit to those is reported, not copied; voids are copied.
func (s *Service) SyncPayments(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	return s.syncPayments(ctx, pool, nil)
}

// syncPayments is SyncPayments; a non-empty only narrows it to those QuickBooks
// payments, pushing nothing and leaving the cursor alone (see pullTarget).
func (s *Service) syncPayments(ctx context.Context, pool *pgxpool.Pool, only pullTarget) (SyncResult, error) {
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

	c := &paymentSync{ctx: ctx, svc: s, pool: pool, done: map[string]bool{}, only: only}
	if c.customers, err = loadMappings(ctx, pool, EntityCustomer); err != nil {
		return c.res, err
	}
	if c.invoices, err = loadMappings(ctx, pool, EntityInvoice); err != nil {
		return c.res, err
	}
	if c.maps, err = loadMappings(ctx, pool, EntityPayment); err != nil {
		return c.res, err
	}
	if err := c.loadMethods(); err != nil {
		return c.res, err
	}
	locals, err := localPayments(ctx, pool)
	if err != nil {
		return c.res, err
	}
	c.locals = make(map[string]localPayment, len(locals))
	for _, l := range locals {
		c.locals[l.UUID] = l
	}
	cursor, err := getCursor(ctx, pool, EntityPayment)
	if err != nil {
		return c.res, err
	}
	started := s.now()

	scope := scopeOf(ctx)
	if scope.active() {
		c.only = scope.pull(c.maps)
		only = c.only
	}
	var changed []qboPayment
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
		if err := setCursor(ctx, pool, EntityPayment, started.Add(-cursorOverlap)); err != nil {
			return c.res, err
		}
	}
	return c.res, nil
}

// loadMethods reads both sides' payment methods.
func (c *paymentSync) loadMethods() error {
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

// fetchChanged returns the QuickBooks payments edited since cursor, oldest edit first.
func (c *paymentSync) fetchChanged(cursor time.Time) ([]qboPayment, error) {
	q := "select * from Payment"
	switch {
	case c.only.targeted():
		q += " where " + c.only.idClause()
	case !cursor.IsZero():
		q += " where Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	return c.queryPayments(q + " ORDERBY Id")
}

func (c *paymentSync) queryPayments(sql string) ([]qboPayment, error) {
	rows, err := c.svc.Query(c.ctx, c.pool, "Payment", sql)
	if err != nil {
		return nil, err
	}
	out := make([]qboPayment, 0, len(rows))
	for _, raw := range rows {
		var q qboPayment
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, fmt.Errorf("quickbooks: decode payment: %w", err)
		}
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MetaData.LastUpdatedTime.Before(out[j].MetaData.LastUpdatedTime) })
	return out, nil
}

func (c *paymentSync) record(direction, localID, qboID, status, msg string) {
	e := LogEntry{EntityType: EntityPayment, Direction: direction, LocalID: localID, QBOID: qboID, Status: status, Message: msg}
	if err := LogSync(c.ctx, c.pool, e); err != nil {
		slog.Warn("quickbooks sync log write failed", "err", err)
	}
}

func (c *paymentSync) fail(direction, localID, qboID, name string, err error) {
	c.res.Failed++
	c.hold = c.hold || direction == DirectionPull
	c.record(direction, localID, qboID, StatusError, name+": "+err.Error())
}

func (c *paymentSync) skip(direction, localID, qboID, name, why string) {
	c.res.Skipped++
	c.hold = c.hold || holdsCursor(direction, localID)
	c.record(direction, localID, qboID, StatusError, "Skipped "+name+": "+why)
}

// remember saves the link, the QuickBooks SyncToken and the fingerprint of the
// content both sides now hold.
func (c *paymentSync) remember(localID string, q *qboPayment, hash string) error {
	m := Mapping{EntityType: EntityPayment, LocalID: localID, QBOID: q.ID, SyncToken: q.SyncToken, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.maps.set(m)
	return nil
}

// reread reloads a local payment after it changed and returns its fields.
func (c *paymentSync) reread(uuid string) (localPayment, PaymentFields, error) {
	l, ok, err := localPaymentByUUID(c.ctx, c.pool, uuid)
	if err != nil {
		return l, PaymentFields{}, err
	}
	if !ok {
		return l, PaymentFields{}, errors.New("payment disappeared during the sync")
	}
	c.locals[uuid] = l
	f, _ := l.fields(c.customers, c.invoices)
	return l, f, nil
}

func paymentName(l localPayment) string {
	if l.Number == "" {
		return "payment"
	}
	return "payment " + l.Number
}

// pullOne handles one QuickBooks payment changed since the last run.
func (c *paymentSync) pullOne(q *qboPayment) {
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

// unmappedMatch finds a not-yet-linked StoneSuite payment that is the same payment as
// q: the same customer, date and amount. Payments carry no number QuickBooks keeps, so
// this is what stops a reconnect from sending every payment a second time.
func (c *paymentSync) unmappedMatch(q *qboPayment) (localPayment, bool) {
	for _, l := range c.locals {
		if _, linked := c.maps.byLocal[l.UUID]; linked || !paymentSyncStatuses[l.Status] || l.Status == paymentStatusVoid {
			continue
		}
		if c.customers.byLocal[l.CustomerUUID].QBOID == q.CustomerRef.Value && l.Date == q.TxnDate && toCents(l.Amount) == toCents(q.TotalAmt) {
			return l, true
		}
	}
	return localPayment{}, false
}

// pushOne handles one StoneSuite payment the pull did not already cover.
func (c *paymentSync) pushOne(l localPayment) {
	if c.done[l.UUID] || !paymentSyncStatuses[l.Status] {
		return
	}
	lf, why := l.fields(c.customers, c.invoices)
	m, linked := c.maps.byLocal[l.UUID]
	if linked {
		if why != "" {
			c.skip(DirectionPush, l.UUID, m.QBOID, paymentName(l), why)
			return
		}
		if lf.Hash() != m.ContentHash { // changed here; QuickBooks has not changed since the cursor
			c.pushLinked(l, m)
		}
		return
	}
	if l.Status == paymentStatusVoid {
		return // never created in QuickBooks just to be voided
	}
	if why != "" {
		c.skip(DirectionPush, l.UUID, "", paymentName(l), why)
		return
	}
	found, err := c.findSame(l, lf)
	if err != nil {
		c.fail(DirectionPush, l.UUID, "", paymentName(l), err)
		return
	}
	if found != nil {
		c.reconcile(l, found, Mapping{}, false)
		return
	}
	c.push(l, lf, nil, false)
}

// findSame looks for a not-yet-linked QuickBooks payment with this customer, date and amount.
func (c *paymentSync) findSame(l localPayment, lf PaymentFields) (*qboPayment, error) {
	rows, err := c.queryPayments("select * from Payment where TxnDate = " + qboQuote(l.Date))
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

// pushLinked sends a changed, already linked payment. It reads the QuickBooks payment
// first: that gives the current SyncToken an update needs.
func (c *paymentSync) pushLinked(l localPayment, m Mapping) {
	var resp struct {
		Payment qboPayment `json:"Payment"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "payment/"+m.QBOID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, m.QBOID, paymentName(l), err)
		return
	}
	c.reconcile(l, &resp.Payment, m, true)
}

// reconcile decides and carries out what one linked (or about to be linked) pair needs.
func (c *paymentSync) reconcile(l localPayment, q *qboPayment, m Mapping, fresh bool) {
	name := paymentName(l)
	lf, why := l.fields(c.customers, c.invoices)
	if why != "" {
		c.skip(DirectionPush, l.UUID, q.ID, name, why)
		return
	}
	qf, qwhy := fieldsFromQBOPayment(*q)
	if qwhy == reasonPayCreditApp {
		return
	}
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
		c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Linked "+name+" to the QuickBooks payment with the same customer, date and amount")
	}
}

// push writes the local payment to QuickBooks: a create when q is nil, else a sparse
// update of q (or a void). It reports whether it succeeded. A stale SyncToken is
// retried once.
func (c *paymentSync) push(l localPayment, lf PaymentFields, q *qboPayment, fresh bool) bool {
	name := paymentName(l)
	if lf.Voided {
		return q != nil && c.voidInQuickBooks(l, q)
	}
	id, token := "", ""
	if q != nil {
		if q.voided() {
			c.skip(DirectionPush, l.UUID, q.ID, name, "it is voided in QuickBooks, which cannot be changed")
			return false
		}
		id, token = q.ID, q.SyncToken
	}
	var resp struct {
		Payment qboPayment `json:"Payment"`
	}
	method := c.methodQBO[strings.ToLower(strings.TrimSpace(l.MethodName))]
	err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "payment", nil, paymentBody(lf, method, id, token), &resp)
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == codeStaleObject && id != "" && !fresh {
		c.retryFresh(l, id)
		return false
	}
	if err != nil {
		c.fail(DirectionPush, l.UUID, id, name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.Payment, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, resp.Payment.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, resp.Payment.ID, StatusOK, "Sent "+name)
	return true
}

// paymentVoidParams are the query parameters that void a QuickBooks payment: a sparse
// update with include=void. A Payment is not voided with operation=void the way an
// invoice is; QuickBooks answers that with a misleading "can't void this credit card
// amount" business error.
func paymentVoidParams() url.Values {
	return url.Values{"operation": {"update"}, "include": {"void"}}
}

// voidInQuickBooks voids the QuickBooks payment that matches a voided StoneSuite one.
func (c *paymentSync) voidInQuickBooks(l localPayment, q *qboPayment) bool {
	name := paymentName(l)
	lf, _ := l.fields(c.customers, c.invoices)
	if q.voided() { // already voided there: only the link needs recording
		if err := c.remember(l.UUID, q, lf.Hash()); err != nil {
			c.fail(DirectionPush, l.UUID, q.ID, name, err)
			return false
		}
		return true
	}
	var resp struct {
		Payment qboPayment `json:"Payment"`
	}
	body := map[string]any{"Id": q.ID, "SyncToken": q.SyncToken, "sparse": true}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "payment", paymentVoidParams(), body, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, q.ID, name, err)
		return false
	}
	if err := c.remember(l.UUID, &resp.Payment, lf.Hash()); err != nil {
		c.fail(DirectionPush, l.UUID, q.ID, name, err)
		return false
	}
	c.res.Sent++
	c.record(DirectionPush, l.UUID, q.ID, StatusOK, "Voided "+name+" in QuickBooks")
	return true
}

// retryFresh re-reads a QuickBooks payment whose SyncToken went stale and reconciles again.
func (c *paymentSync) retryFresh(l localPayment, qboID string) {
	var resp struct {
		Payment qboPayment `json:"Payment"`
	}
	if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "payment/"+qboID, nil, nil, &resp); err != nil {
		c.fail(DirectionPush, l.UUID, qboID, paymentName(l), err)
		return
	}
	c.reconcile(l, &resp.Payment, c.maps.byLocal[l.UUID], true)
}

// pull writes QuickBooks' version of a payment onto the linked StoneSuite one and
// reports whether it succeeded.
func (c *paymentSync) pull(l localPayment, q *qboPayment, lf, qf PaymentFields) bool {
	name := paymentName(l)
	var err error
	switch {
	case qf.Customer != lf.Customer:
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonNewCust)
		return false
	case qf.Voided:
		err = voidPayment(c.ctx, c.pool, l.UUID)
	case lf.Voided:
		c.skip(DirectionPull, l.UUID, q.ID, name, "it is voided in StoneSuite, which cannot be changed")
		return false
	case !qf.sameMoney(lf):
		c.skip(DirectionPull, l.UUID, q.ID, name, reasonPayMoneyChanged)
		return false
	default:
		err = applyPulledPayment(c.ctx, c.pool, l, qf)
	}
	if err != nil {
		switch msg, isClient := isPaymentClientError(err); {
		case errors.Is(err, payment.ErrInvalidTransition):
			c.skip(DirectionPull, l.UUID, q.ID, name, reasonPayVoidDeposited)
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
	c.record(DirectionPull, l.UUID, q.ID, StatusOK, "Received "+paymentName(fresh))
	return true
}

// importOne creates a StoneSuite payment for a QuickBooks one that has no counterpart.
// A voided one is not brought over; one that cannot be created is skipped with the
// reason logged.
func (c *paymentSync) importOne(q *qboPayment) {
	label := "QuickBooks payment " + q.ID
	qf, why := fieldsFromQBOPayment(*q)
	if qf.Voided || why == reasonPayCreditApp {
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
	for _, a := range qf.Apps {
		if _, ok := c.invoices.byQBO[a.Invoice]; !ok {
			c.skip(DirectionPull, "", q.ID, label, "an invoice it pays (QuickBooks id "+a.Invoice+") is not in StoneSuite yet (sync invoices first)")
			return
		}
	}
	method := c.importMethod(q)
	if method == 0 {
		c.skip(DirectionPull, "", q.ID, label, reasonPayNoMethod)
		return
	}
	uuid, err := createImportedPayment(c.ctx, c.pool, qf, cust.LocalID, method, c.invoices)
	if err != nil {
		if msg, isClient := isPaymentClientError(err); isClient {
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
	c.record(DirectionPull, uuid, q.ID, StatusOK, "Imported "+paymentName(l)+" as a StoneSuite payment")
}

// importMethod picks the StoneSuite payment method for an imported payment: the one
// QuickBooks names if StoneSuite has it, else the fallback.
func (c *paymentSync) importMethod(q *qboPayment) int {
	if q.PaymentMethodRef != nil {
		if id, ok := c.methodLocal[strings.ToLower(strings.TrimSpace(c.methodName[q.PaymentMethodRef.Value]))]; ok {
			return id
		}
	}
	return c.methodDefault
}
