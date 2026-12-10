package square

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

// connection is the square_connection row.
type connection struct {
	TenantID, TokenEnc, TokenHint, Environment, State, StateMessage string
	LocationID, LocationName, LocationCurrency                      string
	WebhookID, WebhookKeyEnc, WebhookError                          string
	ConnectedAt                                                     time.Time
	WebhookEventAt                                                  *time.Time
}

// ready reports whether links may be made: a working token, a location to take the
// money into, and a signature key so a payment made through a link is heard about.
func (c connection) ready() bool {
	return c.State == StateActive && c.LocationID != "" && c.WebhookKeyEnc != ""
}

// loadConnection returns the tenant's connection; ok is false when there is none.
func loadConnection(ctx context.Context, pool *pgxpool.Pool) (c connection, ok bool, err error) {
	err = pool.QueryRow(ctx, `SELECT tenant_id, access_token_enc, token_hint, environment, state, state_message,
		location_id, location_name, location_currency, webhook_id, webhook_key_enc, webhook_error,
		connected_at, webhook_event_at
		FROM square_connection WHERE id = 1`).Scan(&c.TenantID, &c.TokenEnc, &c.TokenHint, &c.Environment,
		&c.State, &c.StateMessage, &c.LocationID, &c.LocationName, &c.LocationCurrency, &c.WebhookID,
		&c.WebhookKeyEnc, &c.WebhookError, &c.ConnectedAt, &c.WebhookEventAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return connection{}, false, nil
	}
	if err != nil {
		return connection{}, false, fmt.Errorf("square: load connection: %w", err)
	}
	return c, true, nil
}

// Link is one payment link made for an invoice.
type Link struct {
	LinkID      string    `json:"-"`
	OrderID     string    `json:"-"`
	InvoiceID   string    `json:"-"`
	URL         string    `json:"url"`
	Amount      float64   `json:"amount"`
	Currency    string    `json:"currency"`
	Environment string    `json:"environment"`
	CreatedAt   time.Time `json:"createdAt"`
}

const linkColumns = `link_id, order_id, invoice_uuid::text, url, amount, currency, environment, created_at`

func scanLink(row pgx.Row) (*Link, error) {
	var l Link
	err := row.Scan(&l.LinkID, &l.OrderID, &l.InvoiceID, &l.URL, &l.Amount, &l.Currency, &l.Environment, &l.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("square: read payment link: %w", err)
	}
	return &l, nil
}

// activeLink returns the invoice's active link, or nil.
func activeLink(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (*Link, error) {
	return scanLink(pool.QueryRow(ctx,
		`SELECT `+linkColumns+` FROM square_payment_link WHERE invoice_uuid = $1 AND active`, invoiceUUID))
}

func saveLink(ctx context.Context, pool *pgxpool.Pool, l *Link) error {
	err := pool.QueryRow(ctx, `INSERT INTO square_payment_link (link_id, order_id, invoice_uuid, url, amount, currency, environment)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING created_at`,
		l.LinkID, l.OrderID, l.InvoiceID, l.URL, l.Amount, l.Currency, l.Environment).Scan(&l.CreatedAt)
	if err != nil {
		return fmt.Errorf("square: save payment link: %w", err)
	}
	return nil
}

func markLinkInactive(ctx context.Context, pool *pgxpool.Pool, linkID string) error {
	if _, err := pool.Exec(ctx, `UPDATE square_payment_link SET active = FALSE, deactivated_at = NOW()
		WHERE link_id = $1 AND active`, linkID); err != nil {
		return fmt.Errorf("square: retire payment link: %w", err)
	}
	return nil
}

func markAllLinksInactive(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `UPDATE square_payment_link SET active = FALSE, deactivated_at = NOW()
		WHERE active`); err != nil {
		return fmt.Errorf("square: retire payment links: %w", err)
	}
	return nil
}

func activeLinks(ctx context.Context, pool *pgxpool.Pool) ([]Link, error) {
	rows, err := pool.Query(ctx, `SELECT `+linkColumns+` FROM square_payment_link WHERE active ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("square: list payment links: %w", err)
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
		return nil, fmt.Errorf("square: list payment links: %w", err)
	}
	return out, nil
}

// PayURL is the invoice's Square pay address, or "" when there is none to offer: no
// link, a link for an amount no longer owed, or an invoice that takes no money. It is
// safe to show wherever the invoice is shown.
func PayURL(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) (string, error) {
	var out string
	err := pool.QueryRow(ctx, `
		SELECT l.url FROM square_payment_link l
		JOIN invoice i ON i.invoice_uuid = l.invoice_uuid
		JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		JOIN square_connection c ON c.id = 1 AND c.environment = l.environment AND c.state = $2
		WHERE l.invoice_uuid = $1 AND l.active AND i.invoice_deleted_at IS NULL
		  AND rs.record_status_code = ANY($3) AND i.invoice_balance_due = l.amount
		  AND NOT EXISTS (SELECT 1 FROM pay_link_setting s WHERE s.choice NOT IN ($4, $5))`,
		invoiceUUID, StateActive, payonline.LinkCodes(), payonline.ChoiceBoth, payonline.ProviderSquare).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("square: read pay address: %w", err)
	}
	return out, nil
}
