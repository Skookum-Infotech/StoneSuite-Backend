package stripe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
	"stonesuite-backend/payonline"
)

const (
	// defaultCurrency is used for an invoice with no currency, which prints in dollars.
	defaultCurrency = "usd"
	// maxLinksPerRun bounds how many invoices one background run brings up to date.
	maxLinksPerRun = 25
	// linkLockSpace separates this package's advisory locks from others'.
	linkLockSpace int32 = 0x53545250 // "STRP"
)

// Approved is an invoice not yet marked Sent. "Send to Customer" emails it first and
// moves it after, so its link must be able to exist before the move.
const (
	statusApproved = "APPV"
	statusSent     = "SENT"
)

// ErrInvoiceNotFound means there is no live invoice with that id.
var ErrInvoiceNotFound = errors.New("stripe: invoice not found")

// payableCodes are the invoice statuses that can be paid.
func payableCodes() []string {
	codes := make([]string, 0, len(invoice.PayableStatuses))
	for code := range invoice.PayableStatuses {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// linkCodes are the statuses a link may stand for: payable, or approved and emailed.
func linkCodes() []string { return append(payableCodes(), statusApproved) }

// owed is what an invoice currently asks to be paid.
type owed struct {
	Number, CustomerID, CustomerEmail, Currency, StatusCode string
	Balance                                                 float64
	Deleted                                                 bool
}

// chargeable says an existing link may stay on this invoice.
func (o owed) chargeable() bool {
	return !o.Deleted && (invoice.PayableStatuses[o.StatusCode] || o.StatusCode == statusApproved) &&
		ToMinor(o.Balance, o.Currency) > 0
}

func loadOwed(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (owed, error) {
	var o owed
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(i.invoice_number, ''), c.customer_uuid::text,
		       COALESCE(NULLIF(c.customer_accounts_email, ''), c.customer_contact_email),
		       LOWER(COALESCE(cur.currency_code, $2)), rs.record_status_code, i.invoice_balance_due,
		       i.invoice_deleted_at IS NOT NULL
		FROM invoice i
		JOIN customer c ON c.customer_id = i.invoice_customer_id
		JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		LEFT JOIN lkp_currency cur ON cur.currency_id = i.invoice_currency
		WHERE i.invoice_uuid = $1`, invoiceUUID, defaultCurrency,
	).Scan(&o.Number, &o.CustomerID, &o.CustomerEmail, &o.Currency, &o.StatusCode, &o.Balance, &o.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return owed{}, ErrInvoiceNotFound
	}
	if err != nil {
		return owed{}, fmt.Errorf("stripe: load invoice: %w", err)
	}
	return o, nil
}

// lockInvoiceLink serialises link changes for one invoice, so two callers cannot both
// make a link for it.
func lockInvoiceLink(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (release func(), err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("stripe: acquire connection: %w", err)
	}
	key := strings.ToLower(invoiceUUID)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1, hashtext($2))`, linkLockSpace, key); err != nil {
		conn.Release()
		return nil, fmt.Errorf("stripe: lock invoice link: %w", err)
	}
	return func() {
		// Unlock on a fresh context: the request's may already be cancelled.
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1, hashtext($2))`, linkLockSpace, key)
		conn.Release()
	}, nil
}

// SyncInvoice makes the invoice's pay link match what is owed: makes one for an unpaid
// issued invoice, replaces one for a different amount, and retires one for an invoice
// that no longer takes money. It returns the link now in force, or nil. Without a ready
// connection it does nothing. When the tenant's pay link setting leaves Stripe out, it
// only retires.
func (s *Service) SyncInvoice(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (*Link, error) {
	return s.sync(ctx, pool, invoiceUUID, false)
}

// SendURL is the pay address to put in the email sending this invoice, making the link
// if need be, including for an approved invoice about to become Sent. "" means none.
func (s *Service) SendURL(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (string, error) {
	link, err := s.sync(ctx, pool, invoiceUUID, true)
	if err != nil || link == nil {
		return "", err
	}
	return link.URL, nil
}

// sync is SyncInvoice; sending also allows a new link on an approved invoice.
func (s *Service) sync(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string, sending bool) (*Link, error) {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil || !ok || !conn.ready() {
		return nil, err
	}
	key, err := s.decrypt(conn.KeyEnc)
	if err != nil {
		return nil, err
	}
	release, err := lockInvoiceLink(ctx, pool, invoiceUUID)
	if err != nil {
		return nil, err
	}
	defer release()

	allowed, err := payonline.Allowed(ctx, pool, payonline.ProviderStripe)
	if err != nil {
		return nil, err
	}
	o, err := loadOwed(ctx, pool, invoiceUUID)
	if err != nil {
		return nil, err
	}
	current, err := activeLink(ctx, pool, invoiceUUID)
	if err != nil {
		return nil, err
	}
	if current != nil {
		if allowed && o.chargeable() && current.Mode == conn.Mode && current.Currency == o.Currency &&
			ToMinor(current.Amount, o.Currency) == ToMinor(o.Balance, o.Currency) {
			return current, nil
		}
		if err := s.retire(ctx, pool, key, conn, *current); err != nil {
			return nil, err
		}
	}
	if !allowed || !o.chargeable() || (o.StatusCode == statusApproved && !sending) {
		return nil, nil
	}
	made, err := s.client.createLink(ctx, key, linkRequest{
		InvoiceID: invoiceUUID, CustomerID: o.CustomerID, Number: o.Number, Currency: o.Currency,
		AmountMinor: ToMinor(o.Balance, o.Currency),
		ReturnURL:   s.returnURL(invoiceUUID, conn.Mode),
	})
	if err != nil {
		return nil, s.noteFailure(ctx, pool, err)
	}
	link := &Link{LinkID: made.ID, InvoiceID: invoiceUUID, URL: withEmail(made.URL, o.CustomerEmail),
		Amount: o.Balance, Currency: o.Currency, Mode: conn.Mode}
	if err := saveLink(ctx, pool, link); err != nil {
		// Unrecorded, it could never be retired.
		if derr := s.client.deactivateLink(ctx, key, made.ID); derr != nil {
			slog.WarnContext(ctx, "stripe: unsaved link left active", "link", made.ID, "err", derr)
		}
		return nil, err
	}
	return link, nil
}

// retire switches a link off at Stripe and here. A link made in the other mode cannot
// be reached with this key, so it is only forgotten.
func (s *Service) retire(ctx context.Context, pool *pgxpool.Pool, key string, conn connection, l Link) error {
	if l.Mode == conn.Mode {
		if err := s.client.deactivateLink(ctx, key, l.LinkID); err != nil {
			return s.noteFailure(ctx, pool, err)
		}
	}
	return markLinkInactive(ctx, pool, l.LinkID)
}

// staleInvoicesSQL finds invoices whose link no longer matches, and unpaid invoices
// with none that were issued or changed since Stripe was connected, or have had a pay
// link from either provider before (so switching providers on Sync options moves them
// across). Other older invoices get a link when somebody asks for one on the invoice.
const staleInvoicesSQL = `
	SELECT id FROM (
		SELECT l.invoice_uuid::text AS id, l.created_at AS at
		FROM stripe_payment_link l
		LEFT JOIN invoice i ON i.invoice_uuid = l.invoice_uuid
		LEFT JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		WHERE l.active AND (i.invoice_id IS NULL OR i.invoice_deleted_at IS NOT NULL
		      OR NOT (rs.record_status_code = ANY($1)) OR i.invoice_balance_due <> l.amount OR l.mode <> $2)
		UNION ALL
		SELECT i.invoice_uuid::text, i.invoice_updated_at::timestamptz
		FROM invoice i
		JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		WHERE i.invoice_deleted_at IS NULL AND rs.record_status_code = ANY($4) AND i.invoice_balance_due > 0
		  AND (i.invoice_updated_at >= (SELECT connected_at::timestamp FROM stripe_connection WHERE id = 1)
		       OR EXISTS (SELECT 1 FROM stripe_payment_link p WHERE p.invoice_uuid = i.invoice_uuid)
		       OR EXISTS (SELECT 1 FROM square_payment_link p WHERE p.invoice_uuid = i.invoice_uuid))
		  AND NOT EXISTS (SELECT 1 FROM stripe_payment_link l WHERE l.invoice_uuid = i.invoice_uuid AND l.active)
	) stale
	ORDER BY at DESC
	LIMIT $3`

// SyncPending brings every out-of-step invoice up to date. It is what runs after any
// invoice, payment or credit memo change, so no single path has to remember Stripe.
func (s *Service) SyncPending(ctx context.Context, pool *pgxpool.Pool) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil || !ok || !conn.ready() {
		return err
	}
	allowed, err := payonline.Allowed(ctx, pool, payonline.ProviderStripe)
	if err != nil {
		return err
	}
	var ids []string
	if allowed {
		rows, err := pool.Query(ctx, staleInvoicesSQL, linkCodes(), conn.Mode, maxLinksPerRun, payableCodes())
		if err != nil {
			return fmt.Errorf("stripe: find invoices to update: %w", err)
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("stripe: read invoices to update: %w", err)
		}
	} else {
		// Left out on Sync options: take down every link still standing, all at once.
		links, err := activeLinks(ctx, pool)
		if err != nil {
			return err
		}
		for _, l := range links {
			ids = append(ids, l.InvoiceID)
		}
	}
	var errs []error
	for _, id := range ids {
		_, err := s.SyncInvoice(ctx, pool, id)
		switch {
		case errors.Is(err, ErrAuth):
			return err // every other call would be refused too
		case errors.Is(err, ErrInvoiceNotFound):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("invoice %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}
