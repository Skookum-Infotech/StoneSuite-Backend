package stripe

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/payonline"
)

// Connection states.
const (
	StateActive    = "active"
	StateAuthError = "auth_error"
)

// connection is the stripe_connection row.
type connection struct {
	TenantID, KeyEnc, KeyHint, Mode, State, StateMessage string
	WebhookID, WebhookSecretEnc, WebhookError            string
	ConnectedAt                                          time.Time
	WebhookEventAt                                       *time.Time
}

// ready reports whether links may be made: a working key, and a signing secret so a
// payment made through a link is actually heard about.
func (c connection) ready() bool { return c.State == StateActive && c.WebhookSecretEnc != "" }

// loadConnection returns the tenant's connection; ok is false when there is none.
func loadConnection(ctx context.Context, pool *pgxpool.Pool) (c connection, ok bool, err error) {
	err = pool.QueryRow(ctx, `SELECT tenant_id, secret_key_enc, key_hint, mode, state, state_message,
		webhook_id, webhook_secret_enc, webhook_error, connected_at, webhook_event_at
		FROM stripe_connection WHERE id = 1`).Scan(&c.TenantID, &c.KeyEnc, &c.KeyHint, &c.Mode, &c.State,
		&c.StateMessage, &c.WebhookID, &c.WebhookSecretEnc, &c.WebhookError, &c.ConnectedAt, &c.WebhookEventAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return connection{}, false, nil
	}
	if err != nil {
		return connection{}, false, fmt.Errorf("stripe: load connection: %w", err)
	}
	return c, true, nil
}

// Link is one payment link made for an invoice.
type Link struct {
	LinkID    string    `json:"-"`
	InvoiceID string    `json:"-"`
	URL       string    `json:"url"`
	Amount    float64   `json:"amount"`
	Currency  string    `json:"currency"`
	Mode      string    `json:"mode"`
	CreatedAt time.Time `json:"createdAt"`
}

const linkColumns = `link_id, invoice_uuid::text, url, amount, currency, mode, created_at`

func scanLink(row pgx.Row) (*Link, error) {
	var l Link
	err := row.Scan(&l.LinkID, &l.InvoiceID, &l.URL, &l.Amount, &l.Currency, &l.Mode, &l.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stripe: read payment link: %w", err)
	}
	return &l, nil
}

// activeLink returns the invoice's active link, or nil.
func activeLink(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (*Link, error) {
	return scanLink(pool.QueryRow(ctx,
		`SELECT `+linkColumns+` FROM stripe_payment_link WHERE invoice_uuid = $1 AND active`, invoiceUUID))
}

func saveLink(ctx context.Context, pool *pgxpool.Pool, l *Link) error {
	err := pool.QueryRow(ctx, `INSERT INTO stripe_payment_link (link_id, invoice_uuid, url, amount, currency, mode)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		l.LinkID, l.InvoiceID, l.URL, l.Amount, l.Currency, l.Mode).Scan(&l.CreatedAt)
	if err != nil {
		return fmt.Errorf("stripe: save payment link: %w", err)
	}
	return nil
}

func markLinkInactive(ctx context.Context, pool *pgxpool.Pool, linkID string) error {
	if _, err := pool.Exec(ctx, `UPDATE stripe_payment_link SET active = FALSE, deactivated_at = NOW()
		WHERE link_id = $1 AND active`, linkID); err != nil {
		return fmt.Errorf("stripe: retire payment link: %w", err)
	}
	return nil
}

func markAllLinksInactive(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `UPDATE stripe_payment_link SET active = FALSE, deactivated_at = NOW()
		WHERE active`); err != nil {
		return fmt.Errorf("stripe: retire payment links: %w", err)
	}
	return nil
}

func activeLinks(ctx context.Context, pool *pgxpool.Pool) ([]Link, error) {
	rows, err := pool.Query(ctx, `SELECT `+linkColumns+` FROM stripe_payment_link WHERE active ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("stripe: list payment links: %w", err)
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("stripe: list payment links: %w", err)
	}
	return out, nil
}

// PayURL is the invoice's pay-online address, or "" when there is none to offer: no
// link, a link for an amount no longer owed, an invoice that takes no money, or Stripe
// left out on Sync options. It is
// safe to show wherever the invoice is shown.
func PayURL(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (string, error) {
	var out string
	err := pool.QueryRow(ctx, `
		SELECT l.url FROM stripe_payment_link l
		JOIN invoice i ON i.invoice_uuid = l.invoice_uuid
		JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		JOIN stripe_connection c ON c.id = 1 AND c.mode = l.mode AND c.state = $2
		WHERE l.invoice_uuid = $1 AND l.active AND i.invoice_deleted_at IS NULL
		  AND rs.record_status_code = ANY($3) AND i.invoice_balance_due = l.amount
		  AND NOT EXISTS (SELECT 1 FROM pay_link_setting s WHERE s.choice NOT IN ($4, $5))`,
		invoiceUUID, StateActive, linkCodes(), payonline.ChoiceBoth, payonline.ProviderStripe).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stripe: read pay address: %w", err)
	}
	return out, nil
}
