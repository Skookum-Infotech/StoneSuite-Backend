// Package payonline holds what every pay-online provider (Square, ...) needs to know
// about an invoice: what it owes, which statuses can take money, and how to keep two
// callers from making a link for the same invoice at once.
package payonline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
	"stonesuite-backend/services"
)

const (
	// DefaultCurrency is used for an invoice with no currency, which prints in dollars.
	DefaultCurrency = "usd"
	// StatusApproved is an invoice not yet marked Sent. "Send to Customer" emails it
	// first and moves it after, so its link must be able to exist before the move.
	StatusApproved = "APPV"
	StatusSent     = "SENT"
)

// ErrInvoiceNotFound means there is no live invoice with that id.
var ErrInvoiceNotFound = errors.New("payonline: invoice not found")

// PayableCodes are the invoice statuses that can be paid.
func PayableCodes() []string {
	codes := make([]string, 0, len(invoice.PayableStatuses))
	for code := range invoice.PayableStatuses {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// LinkCodes are the statuses a link may stand for: payable, or approved and emailed.
func LinkCodes() []string { return append(PayableCodes(), StatusApproved) }

// Owed is what an invoice currently asks to be paid.
type Owed struct {
	Number, CustomerID, CustomerEmail, Currency, StatusCode string
	Balance                                                 float64
	Deleted                                                 bool
}

// Chargeable says a link may stand on this invoice.
func (o Owed) Chargeable() bool {
	return !o.Deleted && (invoice.PayableStatuses[o.StatusCode] || o.StatusCode == StatusApproved) &&
		ToMinor(o.Balance, o.Currency) > 0
}

// LoadOwed reads what the invoice owes. Currency is lower case.
func LoadOwed(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (Owed, error) {
	var o Owed
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(i.invoice_number, ''), c.customer_uuid::text,
		       COALESCE(NULLIF(c.customer_accounts_email, ''), c.customer_contact_email),
		       LOWER(COALESCE(cur.currency_code, $2)), rs.record_status_code, i.invoice_balance_due,
		       i.invoice_deleted_at IS NOT NULL
		FROM invoice i
		JOIN customer c ON c.customer_id = i.invoice_customer_id
		JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		LEFT JOIN lkp_currency cur ON cur.currency_id = i.invoice_currency
		WHERE i.invoice_uuid = $1`, invoiceUUID, DefaultCurrency,
	).Scan(&o.Number, &o.CustomerID, &o.CustomerEmail, &o.Currency, &o.StatusCode, &o.Balance, &o.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return Owed{}, ErrInvoiceNotFound
	}
	if err != nil {
		return Owed{}, fmt.Errorf("payonline: load invoice: %w", err)
	}
	return o, nil
}

// LockInvoice serialises link changes for one invoice within a provider's lock space.
func LockInvoice(ctx context.Context, pool *pgxpool.Pool, space int32, invoiceUUID string) (release func(), err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("payonline: acquire connection: %w", err)
	}
	key := strings.ToLower(invoiceUUID)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1, hashtext($2))`, space, key); err != nil {
		conn.Release()
		return nil, fmt.Errorf("payonline: lock invoice link: %w", err)
	}
	return func() {
		// Unlock on a fresh context: the request's may already be cancelled.
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1, hashtext($2))`, space, key)
		conn.Release()
	}, nil
}

// zeroDecimal lists the currencies taken in whole units, not hundredths.
var zeroDecimal = map[string]bool{
	"bif": true, "clp": true, "djf": true, "gnf": true, "jpy": true, "kmf": true, "krw": true, "mga": true,
	"pyg": true, "rwf": true, "ugx": true, "vnd": true, "vuv": true, "xaf": true, "xof": true, "xpf": true,
}

func minorPerUnit(currency string) float64 {
	if zeroDecimal[strings.ToLower(currency)] {
		return 1
	}
	return 100
}

// ToMinor converts an amount to the integer a payment provider expects.
func ToMinor(amount float64, currency string) int64 {
	return int64(math.Round(amount * minorPerUnit(currency)))
}

// FromMinor converts a provider's integer amount back to currency units.
func FromMinor(minor int64, currency string) float64 {
	return float64(minor) / minorPerUnit(currency)
}

// SuperAdmins are the people to tell when an integration needs attention.
func SuperAdmins(ctx context.Context, pool *pgxpool.Pool) ([]services.RecipientTarget, error) {
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT u.identity_id::text, u.email, u.full_name
		FROM users u
		JOIN user_roles ur ON ur.user_id = u.id
		JOIN roles r ON r.id = ur.role_id
		WHERE r.key = 'super_admin' AND u.status = 'active' AND u.identity_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("payonline: find administrators: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (services.RecipientTarget, error) {
		var t services.RecipientTarget
		err := row.Scan(&t.UserID, &t.Email, &t.Name)
		return t, err
	})
}
