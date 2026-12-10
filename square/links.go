package square

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/payonline"
)

const (
	// maxLinksPerRun bounds how many invoices one background run brings up to date.
	maxLinksPerRun = 25
	// linkLockSpace separates this package's advisory locks from others'.
	linkLockSpace int32 = 0x53515552 // "SQUR"
)

// SyncInvoice makes the invoice's pay link match what is owed: makes one for an unpaid
// issued invoice, replaces one for a different amount, and takes down one for an invoice
// that no longer takes money. It returns the link now in force, or nil. Without a ready
// connection it does nothing. When the tenant's pay link setting leaves Square out, it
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
	token, err := s.decrypt(conn.TokenEnc)
	if err != nil {
		return nil, err
	}
	release, err := payonline.LockInvoice(ctx, pool, linkLockSpace, invoiceUUID)
	if err != nil {
		return nil, err
	}
	defer release()

	allowed, err := payonline.Allowed(ctx, pool, payonline.ProviderSquare)
	if err != nil {
		return nil, err
	}
	o, err := payonline.LoadOwed(ctx, pool, invoiceUUID)
	if err != nil {
		return nil, err
	}
	// A Square location takes one currency; an invoice in another gets no link.
	currencyOK := conn.LocationCurrency == "" || strings.EqualFold(conn.LocationCurrency, o.Currency)
	current, err := activeLink(ctx, pool, invoiceUUID)
	if err != nil {
		return nil, err
	}
	if current != nil {
		if allowed && currencyOK && o.Chargeable() && current.Environment == conn.Environment &&
			strings.EqualFold(current.Currency, o.Currency) &&
			payonline.ToMinor(current.Amount, o.Currency) == payonline.ToMinor(o.Balance, o.Currency) {
			return current, nil
		}
		if err := s.retire(ctx, pool, token, conn, *current); err != nil {
			return nil, err
		}
	}
	if !allowed || !o.Chargeable() || (o.StatusCode == payonline.StatusApproved && !sending) {
		return nil, nil
	}
	if !currencyOK {
		slog.WarnContext(ctx, "square: no link for an invoice in another currency",
			"invoice", invoiceUUID, "invoice_currency", o.Currency, "location_currency", conn.LocationCurrency)
		return nil, nil
	}
	req := linkRequest{
		InvoiceID: invoiceUUID, Number: o.Number, Currency: o.Currency, LocationID: conn.LocationID,
		BuyerEmail: o.CustomerEmail, AmountMinor: payonline.ToMinor(o.Balance, o.Currency),
		ReturnURL: s.returnURL(invoiceUUID, conn.Environment),
	}
	made, err := s.client.createLink(ctx, conn.Environment, token, req)
	if refusedRequest(err) && req.BuyerEmail != "" {
		// The email only pre-fills checkout. Square refuses the whole link over one it
		// will not take (e.g. an @example.com address), so the link is made without it.
		slog.WarnContext(ctx, "square: link made without the customer's email", "invoice", invoiceUUID, "err", err)
		req.BuyerEmail = ""
		made, err = s.client.createLink(ctx, conn.Environment, token, req)
	}
	if err != nil {
		return nil, s.noteFailure(ctx, pool, err)
	}
	link := &Link{LinkID: made.ID, OrderID: made.OrderID, InvoiceID: invoiceUUID, URL: made.URL,
		Amount: o.Balance, Currency: o.Currency, Environment: conn.Environment}
	if err := saveLink(ctx, pool, link); err != nil {
		// Unrecorded, it could never be taken down.
		if derr := s.client.deleteLink(ctx, conn.Environment, token, made.ID); derr != nil {
			slog.WarnContext(ctx, "square: unsaved link left active", "link", made.ID, "err", derr)
		}
		return nil, err
	}
	return link, nil
}

// retire deletes a link at Square (cancelling its unpaid order) and forgets it here. A
// link made in the other environment cannot be reached with this token, so it is only
// forgotten.
func (s *Service) retire(ctx context.Context, pool *pgxpool.Pool, token string, conn connection, l Link) error {
	if l.Environment == conn.Environment {
		if err := s.client.deleteLink(ctx, conn.Environment, token, l.LinkID); err != nil {
			return s.noteFailure(ctx, pool, err)
		}
	}
	return markLinkInactive(ctx, pool, l.LinkID)
}

// staleInvoicesSQL finds invoices whose link no longer matches, and unpaid invoices
// with none that were issued or changed since Square was connected, or have had a pay
// link from either provider before (so switching providers on Sync options moves them
// across). Other older invoices get a link when somebody asks for one on the invoice.
const staleInvoicesSQL = `
	SELECT id FROM (
		SELECT l.invoice_uuid::text AS id, l.created_at AS at
		FROM square_payment_link l
		LEFT JOIN invoice i ON i.invoice_uuid = l.invoice_uuid
		LEFT JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		WHERE l.active AND (i.invoice_id IS NULL OR i.invoice_deleted_at IS NOT NULL
		      OR NOT (rs.record_status_code = ANY($1)) OR i.invoice_balance_due <> l.amount OR l.environment <> $2)
		UNION ALL
		SELECT i.invoice_uuid::text, i.invoice_updated_at::timestamptz
		FROM invoice i
		JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		WHERE i.invoice_deleted_at IS NULL AND rs.record_status_code = ANY($4) AND i.invoice_balance_due > 0
		  AND (i.invoice_updated_at >= (SELECT connected_at::timestamp FROM square_connection WHERE id = 1)
		       OR EXISTS (SELECT 1 FROM square_payment_link p WHERE p.invoice_uuid = i.invoice_uuid)
		       OR EXISTS (SELECT 1 FROM stripe_payment_link p WHERE p.invoice_uuid = i.invoice_uuid))
		  AND NOT EXISTS (SELECT 1 FROM square_payment_link l WHERE l.invoice_uuid = i.invoice_uuid AND l.active)
	) stale
	ORDER BY at DESC
	LIMIT $3`

// SyncPending brings every out-of-step invoice up to date. It is what runs after any
// invoice, payment or credit memo change, so no single path has to remember Square.
func (s *Service) SyncPending(ctx context.Context, pool *pgxpool.Pool) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil || !ok || !conn.ready() {
		return err
	}
	allowed, err := payonline.Allowed(ctx, pool, payonline.ProviderSquare)
	if err != nil {
		return err
	}
	var ids []string
	if allowed {
		rows, err := pool.Query(ctx, staleInvoicesSQL, payonline.LinkCodes(), conn.Environment, maxLinksPerRun,
			payonline.PayableCodes())
		if err != nil {
			return fmt.Errorf("square: find invoices to update: %w", err)
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("square: read invoices to update: %w", err)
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
		case errors.Is(err, payonline.ErrInvoiceNotFound):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("invoice %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// refusedRequest reports whether Square turned the request down as invalid (a 400),
// as opposed to a refused token, a missing object or an outage.
func refusedRequest(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusBadRequest
}
