package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/payment"
)

// StoneSuite payment status codes the sync keys on.
const (
	paymentStatusVoid = "VOID"
	// fallbackMethodName is the payment method an imported payment gets when
	// QuickBooks names none StoneSuite has.
	fallbackMethodName = "other"
)

// paymentSyncStatuses are the payment statuses that go to QuickBooks. A payment still
// pending approval has not been accepted yet.
var paymentSyncStatuses = map[string]bool{"APPV": true, "DEPO": true, "VOID": true}

type localPaymentApp struct {
	InvoiceUUID   string
	InvoiceNumber string
	Amount        float64
}

// localPayment is a StoneSuite payment as the sync sees it.
type localPayment struct {
	ID           int
	UUID         string
	Number       string
	Status       string
	CustomerUUID string
	Date         string
	Ref          string
	Memo         string
	MethodName   string
	Amount       float64
	UpdatedAt    time.Time
	Apps         []localPaymentApp
}

// fields reduces the payment to the compared fields, with the customer and invoices as
// QuickBooks ids. The string says why it cannot be sent ("" when it can).
func (l localPayment) fields(customers, invoices *mappingIndex) (PaymentFields, string) {
	custQBO := customers.byLocal[l.CustomerUUID].QBOID
	if custQBO == "" {
		return PaymentFields{}, reasonNoCustomer
	}
	if l.Status == paymentStatusVoid {
		return PaymentFields{Customer: custQBO, Voided: true}.normalized(), ""
	}
	f := PaymentFields{Customer: custQBO, Date: l.Date, Ref: l.Ref, Memo: l.Memo, TotalCents: toCents(l.Amount), Apps: []PaymentApp{}}
	for _, a := range l.Apps {
		invQBO := invoices.byLocal[a.InvoiceUUID].QBOID
		if invQBO == "" {
			return f, "invoice " + a.InvoiceNumber + " is not in QuickBooks yet (sync invoices first)"
		}
		f.Apps = append(f.Apps, PaymentApp{Invoice: invQBO, Cents: toCents(a.Amount)})
	}
	return f.normalized(), ""
}

const localPaymentSelect = `
	SELECT p.payment_id, p.payment_uuid::text, COALESCE(p.payment_number, ''), rs.record_status_code,
	       c.customer_uuid::text, to_char(p.payment_date, 'YYYY-MM-DD'), p.payment_reference_number, p.payment_memo,
	       COALESCE(m.payment_method_name, ''), p.payment_amount, p.payment_updated_at
	FROM payment p
	JOIN lkp_record_status rs ON rs.record_status_id = p.payment_status
	JOIN customer c ON c.customer_id = p.payment_customer_id
	LEFT JOIN lkp_payment_method m ON m.payment_method_id = p.payment_method
	WHERE p.payment_deleted_at IS NULL`

// loadPayments reads the payments matching extra (an AND clause, or "") with their applications.
func loadPayments(ctx context.Context, pool *pgxpool.Pool, extra string, args ...any) ([]localPayment, error) {
	rows, err := pool.Query(ctx, localPaymentSelect+extra+` ORDER BY p.payment_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list payments: %w", err)
	}
	var out []localPayment
	byID := map[int]int{}
	var ids []int
	for rows.Next() {
		var l localPayment
		if err := rows.Scan(&l.ID, &l.UUID, &l.Number, &l.Status, &l.CustomerUUID, &l.Date, &l.Ref, &l.Memo,
			&l.MethodName, &l.Amount, &l.UpdatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("quickbooks: scan payment: %w", err)
		}
		byID[l.ID] = len(out)
		ids = append(ids, l.ID)
		out = append(out, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return out, nil
	}
	apps, err := pool.Query(ctx, `
		SELECT pa.payment_id, i.invoice_uuid::text, COALESCE(i.invoice_number, ''), pa.application_amount
		FROM payment_application pa
		JOIN invoice i ON i.invoice_id = pa.invoice_id
		WHERE pa.application_deleted_at IS NULL AND i.invoice_deleted_at IS NULL AND pa.payment_id = ANY($1)
		ORDER BY pa.payment_id, pa.application_id`, ids)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list payment applications: %w", err)
	}
	defer apps.Close()
	for apps.Next() {
		var id int
		var a localPaymentApp
		if err := apps.Scan(&id, &a.InvoiceUUID, &a.InvoiceNumber, &a.Amount); err != nil {
			return nil, fmt.Errorf("quickbooks: scan payment application: %w", err)
		}
		i := byID[id]
		out[i].Apps = append(out[i].Apps, a)
	}
	return out, apps.Err()
}

// localPayments lists every live payment.
func localPayments(ctx context.Context, pool *pgxpool.Pool) ([]localPayment, error) {
	return loadPayments(ctx, pool, "")
}

// localPaymentByUUID re-reads one payment; ok is false when it is gone.
func localPaymentByUUID(ctx context.Context, pool *pgxpool.Pool, uuid string) (localPayment, bool, error) {
	got, err := loadPayments(ctx, pool, ` AND p.payment_uuid = $1::uuid`, uuid)
	if err != nil || len(got) == 0 {
		return localPayment{}, false, err
	}
	return got[0], true, nil
}

// paymentMethods maps a payment method's lower-cased name to its StoneSuite id.
func paymentMethods(ctx context.Context, pool *pgxpool.Pool) (map[string]int, error) {
	rows, err := pool.Query(ctx, `
		SELECT payment_method_id, payment_method_name FROM lkp_payment_method
		WHERE payment_method_deleted_at IS NULL AND payment_method_is_active ORDER BY payment_method_id`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list payment methods: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("quickbooks: scan payment method: %w", err)
		}
		if _, dup := out[strings.ToLower(strings.TrimSpace(name))]; !dup {
			out[strings.ToLower(strings.TrimSpace(name))] = id
		}
	}
	return out, rows.Err()
}

// applyPulledPayment writes QuickBooks' date, reference and memo onto the linked
// StoneSuite payment through the normal update path. The amount and the invoices it
// pays are not touched: a StoneSuite payment's amount is fixed once created.
func applyPulledPayment(ctx context.Context, pool *pgxpool.Pool, cur localPayment, f PaymentFields) error {
	p, err := payment.Get(ctx, pool, cur.UUID)
	if err != nil {
		return fmt.Errorf("quickbooks: read payment: %w", err)
	}
	date := p.PaymentDate.Time
	if d, perr := time.Parse(dateLayout, f.Date); perr == nil {
		date = d
	}
	in := payment.UpdatePaymentInput{
		MethodID: p.MethodID, ReferenceNumber: f.Ref, PaymentDate: &date, CurrencyID: p.CurrencyID,
		OwnerEmployeeID: p.OwnerEmployeeID, Memo: f.Memo, InternalNotes: p.InternalNotes, CustomFields: p.CustomFields,
	}
	_, err = payment.Update(ctx, pool, cur.UUID, in, 0)
	return err
}

// voidPayment voids a linked StoneSuite payment because QuickBooks voided it. Voiding
// takes its applications off the invoices.
func voidPayment(ctx context.Context, pool *pgxpool.Pool, uuid string) error {
	_, err := payment.Transition(ctx, pool, uuid, paymentStatusVoid, 0)
	return err
}

// createImportedPayment creates a StoneSuite payment for a QuickBooks one, through the
// normal create path with its applications. methodID is the StoneSuite method.
func createImportedPayment(ctx context.Context, pool *pgxpool.Pool, f PaymentFields, customerUUID string, methodID int, invoices *mappingIndex) (string, error) {
	date, err := time.Parse(dateLayout, f.Date)
	if err != nil {
		return "", fmt.Errorf("quickbooks: payment date %q: %w", f.Date, err)
	}
	in := payment.CreatePaymentInput{
		CustomerUUID: customerUUID, MethodID: methodID, ReferenceNumber: f.Ref, PaymentDate: &date,
		Amount: fromCents(f.TotalCents), Memo: f.Memo,
	}
	for _, a := range f.Apps {
		in.Applications = append(in.Applications, payment.ApplicationInput{InvoiceUUID: invoices.byQBO[a.Invoice].LocalID, Amount: fromCents(a.Cents)})
	}
	created, err := payment.Create(ctx, pool, in, 0)
	if err != nil {
		return "", err
	}
	return created.ID, nil
}

// isPaymentClientError reports whether err is a StoneSuite validation refusal and returns its message.
func isPaymentClientError(err error) (string, bool) {
	var ce payment.ClientError
	if errors.As(err, &ce) {
		return ce.Msg, true
	}
	return "", false
}
