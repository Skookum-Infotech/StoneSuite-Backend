package quickbooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"stonesuite-backend/creditmemo"
)

// EntityCreditApp is the qbo_entity_map / sync log entity type for where a credit memo was
// applied to an invoice. QuickBooks holds one as a payment of nothing that links the two.
const EntityCreditApp = "credit_application"

const (
	reasonAppAmount = "its amount was changed in QuickBooks; change it here by unapplying and applying the credit memo again"
	reasonAppShape  = "it is not a plain credit memo applied to one invoice"
)

// localCreditApp is one live application of a StoneSuite credit memo to an invoice.
type localCreditApp struct {
	UUID          string
	MemoUUID      string
	InvoiceUUID   string
	MemoNumber    string
	InvoiceNumber string
	CustomerUUID  string
	MemoStatus    string
	Date          string
	Amount        float64
	CreatedAt     time.Time
}

const localCreditAppSelect = `
	SELECT ca.application_uuid::text, cm.credit_memo_uuid::text, i.invoice_uuid::text,
	       COALESCE(cm.credit_memo_number, ''), COALESCE(i.invoice_number, ''), c.customer_uuid::text,
	       rs.record_status_code, to_char(ca.application_created_at, 'YYYY-MM-DD'), ca.application_amount, ca.application_created_at
	FROM credit_memo_application ca
	JOIN credit_memo cm ON cm.credit_memo_id = ca.credit_memo_id
	JOIN lkp_record_status rs ON rs.record_status_id = cm.credit_memo_status
	JOIN invoice i ON i.invoice_id = ca.invoice_id
	JOIN customer c ON c.customer_id = cm.credit_memo_customer_id
	WHERE ca.application_deleted_at IS NULL AND cm.credit_memo_deleted_at IS NULL AND i.invoice_deleted_at IS NULL`

func (c *creditSync) localApps(extra string, args ...any) ([]localCreditApp, error) {
	rows, err := c.pool.Query(c.ctx, localCreditAppSelect+extra+` ORDER BY ca.application_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list credit applications: %w", err)
	}
	defer rows.Close()
	var out []localCreditApp
	for rows.Next() {
		var a localCreditApp
		if err := rows.Scan(&a.UUID, &a.MemoUUID, &a.InvoiceUUID, &a.MemoNumber, &a.InvoiceNumber, &a.CustomerUUID,
			&a.MemoStatus, &a.Date, &a.Amount, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("quickbooks: scan credit application: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func appName(a localCreditApp) string {
	return "credit " + a.MemoNumber + " applied to invoice " + a.InvoiceNumber
}

// appHash fingerprints an application: which credit memo and invoice, and how much.
func appHash(memoQBO, invoiceQBO string, cents int64) string {
	return fmt.Sprintf("%s>%s:%d", memoQBO, invoiceQBO, cents)
}

// qboCreditApp is a QuickBooks payment of nothing that applies one credit memo to one invoice.
type qboCreditApp struct {
	PaymentID string
	Token     string
	Customer  string
	Memo      string
	Invoice   string
	Cents     int64
	At        time.Time
}

// creditAppFromQBO reads a QBO payment as a credit application. ok is false when it
// does not involve a credit memo at all (an ordinary payment, left to the payment sync);
// the string says why a credit one cannot be held ("" when it can).
func creditAppFromQBO(q qboPayment) (app qboCreditApp, ok bool, why string) {
	var invoices, memos []string
	var invCents int64
	for _, l := range q.Line {
		for _, t := range l.LinkedTxn {
			switch t.TxnType {
			case linkedInvoice:
				invoices = append(invoices, t.TxnID)
				invCents += toCents(l.Amount)
			case linkedCreditMemo:
				memos = append(memos, t.TxnID)
			}
		}
	}
	if len(memos) == 0 {
		return qboCreditApp{}, false, ""
	}
	if q.TotalAmt != 0 || len(invoices) != 1 || len(memos) != 1 {
		return qboCreditApp{}, true, reasonAppShape
	}
	return qboCreditApp{PaymentID: q.ID, Token: q.SyncToken, Customer: q.CustomerRef.Value, Memo: memos[0], Invoice: invoices[0],
		Cents: invCents, At: q.MetaData.LastUpdatedTime}, true, ""
}

// creditAppBody builds the QBO body for an application: a payment of nothing with one
// line linking the invoice and the credit memo. A non-empty id makes it a sparse update.
func creditAppBody(customer, memo, invoice, date string, cents int64, id, token string) map[string]any {
	body := map[string]any{
		"CustomerRef": qboRef{Value: customer}, "TotalAmt": 0, "TxnDate": date,
		"Line": []map[string]any{{
			"Amount":    fromCents(cents),
			"LinkedTxn": []qboLinkedTxn{{TxnID: invoice, TxnType: linkedInvoice}, {TxnID: memo, TxnType: linkedCreditMemo}},
		}},
	}
	if id != "" {
		body["Id"], body["SyncToken"], body["sparse"] = id, token, true
	}
	return body
}

// removeUndoneApplications deletes, in QuickBooks, the applications that were undone (or
// whose credit memo or invoice went away) here.
func (c *creditSync) removeUndoneApplications() error {
	live, err := c.localApps("")
	if err != nil {
		return err
	}
	have := make(map[string]bool, len(live))
	for _, a := range live {
		have[a.UUID] = true
	}
	for localID, m := range c.apps.byLocal {
		if have[localID] {
			continue
		}
		if err := c.ctx.Err(); err != nil {
			return err
		}
		c.deleteInQuickBooks(localID, m)
	}
	return nil
}

// deleteInQuickBooks removes the QuickBooks payment behind an application undone here
// and forgets the link. A payment already gone there just loses the link.
func (c *creditSync) deleteInQuickBooks(localID string, m Mapping) {
	var resp struct {
		Payment qboPayment `json:"Payment"`
	}
	err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "payment/"+m.QBOID, nil, nil, &resp)
	var ae *APIError
	gone := errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusBadRequest)
	if err != nil && !gone {
		c.failEntity(EntityCreditApp, DirectionPush, localID, m.QBOID, "undone credit application", err)
		return
	}
	if err == nil {
		body := map[string]any{"Id": resp.Payment.ID, "SyncToken": resp.Payment.SyncToken}
		if err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "payment", url.Values{"operation": {"delete"}}, body, nil); err != nil {
			c.failEntity(EntityCreditApp, DirectionPush, localID, m.QBOID, "undone credit application", err)
			return
		}
	}
	if err := DeleteMapping(c.ctx, c.pool, EntityCreditApp, localID); err != nil {
		c.failEntity(EntityCreditApp, DirectionPush, localID, m.QBOID, "undone credit application", err)
		return
	}
	delete(c.apps.byLocal, localID)
	delete(c.apps.byQBO, m.QBOID)
	c.res.Sent++
	c.record(EntityCreditApp, DirectionPush, localID, m.QBOID, StatusOK, "Removed an undone credit application in QuickBooks")
}

func (c *creditSync) rememberApp(localID, qboID, token, hash string) error {
	m := Mapping{EntityType: EntityCreditApp, LocalID: localID, QBOID: qboID, SyncToken: token, ContentHash: hash}
	if err := UpsertMapping(c.ctx, c.pool, m); err != nil {
		return err
	}
	c.apps.set(m)
	return nil
}

// syncApplications brings where credit was applied in step, both ways.
func (c *creditSync) syncApplications() error {
	locals, err := c.localApps("")
	if err != nil {
		return err
	}
	byUUID := make(map[string]localCreditApp, len(locals))
	for _, a := range locals {
		byUUID[a.UUID] = a
	}
	cursor, err := getCursor(c.ctx, c.pool, EntityCreditApp)
	if err != nil {
		return err
	}
	started := c.svc.now()
	q := "select * from Payment"
	if !cursor.IsZero() {
		q += " where Metadata.LastUpdatedTime > " + qboQuote(cursor.UTC().Format(qboTimeLayout))
	}
	rows, err := c.svc.Query(c.ctx, c.pool, "Payment", q+" ORDERBY Id")
	if err != nil {
		return err
	}
	handled := map[string]bool{}
	hold := false
	for _, raw := range rows {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		var p qboPayment
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("quickbooks: decode payment: %w", err)
		}
		app, isCredit, why := creditAppFromQBO(p)
		if !isCredit {
			continue
		}
		if why != "" {
			c.skipEntity(EntityCreditApp, DirectionPull, "", p.ID, "QuickBooks payment "+p.ID, why)
			continue
		}
		if !c.pullApp(app, locals, byUUID, handled) {
			hold = true
		}
	}
	for _, a := range locals {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if !handled[a.UUID] {
			c.pushApp(a)
		}
	}
	if !hold {
		return setCursor(c.ctx, c.pool, EntityCreditApp, started.Add(-cursorOverlap))
	}
	return nil
}

// pullApp handles one QuickBooks credit application changed since the last run. It
// reports false when a failure means the cursor must not move past it.
func (c *creditSync) pullApp(app qboCreditApp, locals []localCreditApp, byUUID map[string]localCreditApp, handled map[string]bool) bool {
	label := "QuickBooks credit application " + app.PaymentID
	var local localCreditApp
	var found bool
	if m, ok := c.apps.byQBO[app.PaymentID]; ok {
		local, found = byUUID[m.LocalID]
		if !found {
			return true // undone here; removeUndoneApplications deals with it
		}
	} else {
		memo, mok := c.maps.byQBO[app.Memo]
		inv, iok := c.invoices.byQBO[app.Invoice]
		if !mok || !iok {
			c.skipEntity(EntityCreditApp, DirectionPull, "", app.PaymentID, label, "its credit memo or invoice is not in StoneSuite yet (sync those first)")
			return true
		}
		for _, a := range locals {
			if _, linked := c.apps.byLocal[a.UUID]; !linked && a.MemoUUID == memo.LocalID && a.InvoiceUUID == inv.LocalID {
				local, found = a, true
				break
			}
		}
		if !found {
			return c.importApp(app, memo.LocalID, inv.LocalID, label)
		}
	}
	handled[local.UUID] = true
	memoQBO, invQBO := c.maps.byLocal[local.MemoUUID].QBOID, c.invoices.byLocal[local.InvoiceUUID].QBOID
	lh, qh := appHash(memoQBO, invQBO, toCents(local.Amount)), appHash(app.Memo, app.Invoice, app.Cents)
	stored := c.apps.byQBO[app.PaymentID].ContentHash
	switch decide(decideInput{LocalHash: lh, QBOHash: qh, Stored: stored, LocalAt: local.CreatedAt, QBOAt: app.At}) {
	case actNone:
		if m := c.apps.byQBO[app.PaymentID]; m.SyncToken != app.Token {
			if err := c.rememberApp(local.UUID, app.PaymentID, app.Token, stored); err != nil {
				c.failEntity(EntityCreditApp, DirectionPull, local.UUID, app.PaymentID, appName(local), err)
				return false
			}
		}
	case actRecord:
		if err := c.rememberApp(local.UUID, app.PaymentID, app.Token, lh); err != nil {
			c.failEntity(EntityCreditApp, DirectionPull, local.UUID, app.PaymentID, appName(local), err)
			return false
		}
		if stored == "" {
			c.res.Linked++
			c.record(EntityCreditApp, DirectionPull, local.UUID, app.PaymentID, StatusOK, "Linked "+appName(local)+" to the QuickBooks payment that applies it")
		}
	case actPush:
		c.pushApp(local)
	case actPull:
		c.skipEntity(EntityCreditApp, DirectionPull, local.UUID, app.PaymentID, appName(local), reasonAppAmount)
	}
	return true
}

// importApp applies a credit memo to an invoice here because QuickBooks has it applied.
func (c *creditSync) importApp(app qboCreditApp, memoUUID, invoiceUUID, label string) bool {
	_, err := creditmemo.Apply(c.ctx, c.pool, memoUUID, invoiceUUID, fromCents(app.Cents), 0)
	if err != nil {
		if msg, isClient := isCreditMemoClientError(err); isClient {
			c.skipEntity(EntityCreditApp, DirectionPull, "", app.PaymentID, label, msg)
			return true
		}
		c.failEntity(EntityCreditApp, DirectionPull, "", app.PaymentID, label, err)
		return false
	}
	apps, err := c.localApps(` AND cm.credit_memo_uuid = $1::uuid AND i.invoice_uuid = $2::uuid`, memoUUID, invoiceUUID)
	if err != nil || len(apps) == 0 {
		c.failEntity(EntityCreditApp, DirectionPull, "", app.PaymentID, label, errors.Join(err, errors.New("the new application was not found")))
		return false
	}
	a := apps[0]
	if err := c.rememberApp(a.UUID, app.PaymentID, app.Token, appHash(app.Memo, app.Invoice, toCents(a.Amount))); err != nil {
		c.failEntity(EntityCreditApp, DirectionPull, a.UUID, app.PaymentID, label, err)
		return false
	}
	c.res.Imported++
	c.record(EntityCreditApp, DirectionPull, a.UUID, app.PaymentID, StatusOK, "Imported "+appName(a))
	return true
}

// pushApp sends one StoneSuite credit application to QuickBooks: a create when it is not
// linked yet, an update when its amount changed since the last sync.
func (c *creditSync) pushApp(a localCreditApp) {
	memoQBO, invQBO := c.maps.byLocal[a.MemoUUID].QBOID, c.invoices.byLocal[a.InvoiceUUID].QBOID
	custQBO := c.customers.byLocal[a.CustomerUUID].QBOID
	if !creditMemoSyncStatuses[a.MemoStatus] {
		return
	}
	if memoQBO == "" || invQBO == "" || custQBO == "" {
		c.skipEntity(EntityCreditApp, DirectionPush, a.UUID, "", appName(a), "its credit memo or invoice is not in QuickBooks yet (sync those first)")
		return
	}
	hash := appHash(memoQBO, invQBO, toCents(a.Amount))
	m, linked := c.apps.byLocal[a.UUID]
	if linked && m.ContentHash == hash {
		return
	}
	id, token := "", ""
	if linked {
		var cur struct {
			Payment qboPayment `json:"Payment"`
		}
		if err := c.svc.Call(c.ctx, c.pool, http.MethodGet, "payment/"+m.QBOID, nil, nil, &cur); err != nil {
			c.failEntity(EntityCreditApp, DirectionPush, a.UUID, m.QBOID, appName(a), err)
			return
		}
		id, token = cur.Payment.ID, cur.Payment.SyncToken
	}
	var resp struct {
		Payment qboPayment `json:"Payment"`
	}
	body := creditAppBody(custQBO, memoQBO, invQBO, a.Date, toCents(a.Amount), id, token)
	if err := c.svc.Call(c.ctx, c.pool, http.MethodPost, "payment", nil, body, &resp); err != nil {
		c.failEntity(EntityCreditApp, DirectionPush, a.UUID, id, appName(a), err)
		return
	}
	if err := c.rememberApp(a.UUID, resp.Payment.ID, resp.Payment.SyncToken, hash); err != nil {
		c.failEntity(EntityCreditApp, DirectionPush, a.UUID, resp.Payment.ID, appName(a), err)
		return
	}
	c.res.Sent++
	c.record(EntityCreditApp, DirectionPush, a.UUID, resp.Payment.ID, StatusOK, "Sent "+appName(a))
}
