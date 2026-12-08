package ramp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// connection is the saved facts a sync run needs.
type connection struct {
	EntityID, Currency string
	Actor              int // the connector's employee id, 0 when unknown
	Since              time.Time
	Cursor             *time.Time
}

func loadConnection(ctx context.Context, pool *pgxpool.Pool) (connection, error) {
	var c connection
	err := pool.QueryRow(ctx, `
		SELECT c.entity_id, c.currency, COALESCE(e.employee_id, 0), COALESCE(b.first_connected_at, c.connected_at), c.bill_cursor
		FROM ramp_connection c
		LEFT JOIN ramp_business b ON b.id = 1
		LEFT JOIN employee e ON e.employee_user_id = c.connected_by AND e.employee_deleted_at IS NULL
		WHERE c.id = 1
		LIMIT 1`).Scan(&c.EntityID, &c.Currency, &c.Actor, &c.Since, &c.Cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotConnected
	}
	if err != nil {
		return c, fmt.Errorf("ramp: load connection: %w", err)
	}
	return c, nil
}

// usCountryCode is the country whose states Ramp reads.
const usCountryCode = "US"

// vendorState is the two-letter code of a vendor's US state, "" when it has none.
func vendorState(ctx context.Context, pool *pgxpool.Pool, uuid string) (string, error) {
	var code string
	err := pool.QueryRow(ctx, `
		SELECT st.state_code FROM vendor v
		JOIN lkp_state st ON st.state_id = v.vendor_addr_state
		JOIN lkp_country co ON co.country_id = st.state_country_id
		WHERE v.vendor_uuid = $1::uuid AND co.country_code2 = $2`, uuid, usCountryCode).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ramp: load vendor state: %w", err)
	}
	return code, nil
}

// stateID resolves a US state code from Ramp, nil when StoneSuite does not list it.
func stateID(ctx context.Context, pool *pgxpool.Pool, code string) (*int, error) {
	var id int
	err := pool.QueryRow(ctx, `
		SELECT st.state_id FROM lkp_state st
		JOIN lkp_country co ON co.country_id = st.state_country_id
		WHERE st.state_code = upper($1) AND co.country_code2 = $2 AND st.state_deleted_at IS NULL`,
		code, usCountryCode).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ramp: resolve state: %w", err)
	}
	return &id, nil
}

// loadLocalBill reads what StoneSuite sends of one live vendor bill.
func loadLocalBill(ctx context.Context, pool *pgxpool.Pool, uuid string) (localBill, error) {
	b := localBill{UUID: uuid}
	var internalID int
	err := pool.QueryRow(ctx, `
		SELECT vb.vendor_bill_id, COALESCE(vb.vendor_bill_number, ''), v.vendor_uuid::text,
			vb.vendor_bill_vendor_invoice_number, to_char(vb.vendor_bill_date, 'YYYY-MM-DD'),
			to_char(COALESCE(vb.vendor_bill_due_date, vb.vendor_bill_date), 'YYYY-MM-DD'),
			vb.vendor_bill_memo, COALESCE(cur.currency_code, ''),
			vb.vendor_bill_tax_total, vb.vendor_bill_adjustment, vb.vendor_bill_grand_total
		FROM vendor_bill vb
		JOIN vendor v ON v.vendor_id = vb.vendor_bill_vendor_id
		LEFT JOIN lkp_currency cur ON cur.currency_id = vb.vendor_bill_currency
		WHERE vb.vendor_bill_uuid = $1::uuid AND vb.vendor_bill_deleted_at IS NULL`, uuid,
	).Scan(&internalID, &b.Number, &b.VendorUUID, &b.InvoiceNumber, &b.BillDate, &b.DueDate, &b.Memo, &b.Currency,
		&b.Tax, &b.Adjustment, &b.Total)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrRecordNotFound
	}
	if err != nil {
		return b, fmt.Errorf("ramp: load vendor bill: %w", err)
	}
	rows, err := pool.Query(ctx, `
		SELECT item_name, quantity, unit_price, line_subtotal - line_discount
		FROM vendor_bill_item WHERE vendor_bill_id = $1 AND item_deleted_at IS NULL ORDER BY line_number`, internalID)
	if err != nil {
		return b, fmt.Errorf("ramp: load vendor bill lines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var l localLine
		if err := rows.Scan(&l.Name, &l.Quantity, &l.Rate, &l.Net); err != nil {
			return b, fmt.Errorf("ramp: scan vendor bill line: %w", err)
		}
		b.Lines = append(b.Lines, l)
	}
	return b, rows.Err()
}

// sendable is the SQL condition for a bill that may go to Ramp: approved, nothing paid
// against it yet, and not an employee's reimbursement (Ramp has its own).
const sendable = `rs.record_status_code IN ('APPV', 'ODUE') AND vb.vendor_bill_deleted_at IS NULL
	AND vb.vendor_bill_amount_paid = 0 AND vb.vendor_bill_credit_total = 0 AND vb.vendor_bill_grand_total > 0
	AND v.vendor_employee_id IS NULL`

const sendableFrom = ` FROM vendor_bill vb
	JOIN lkp_record_status rs ON rs.record_status_id = vb.vendor_bill_status
	JOIN vendor v ON v.vendor_id = vb.vendor_bill_vendor_id
	LEFT JOIN ramp_bill_link k ON k.local_id = vb.vendor_bill_uuid::text
	WHERE `

func queryIDs(ctx context.Context, pool *pgxpool.Pool, query string, args ...any) ([]string, error) {
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ramp: list vendor bills: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("ramp: scan vendor bill id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// billsToSend lists the StoneSuite bills a sync looks at: approved ones made since the
// first connection that Ramp does not have, and drafts it has that changed here since.
func billsToSend(ctx context.Context, pool *pgxpool.Pool, since time.Time) ([]string, error) {
	return queryIDs(ctx, pool, `SELECT vb.vendor_bill_uuid::text`+sendableFrom+sendable+`
		AND ((k.local_id IS NULL AND vb.vendor_bill_created_at >= $1::timestamptz::timestamp)
		  OR (k.origin = 'stonesuite' AND k.ramp_bill_id = '' AND NOT k.done
			AND vb.vendor_bill_updated_at > k.last_synced_at::timestamp))
		ORDER BY vb.vendor_bill_id`, since)
}

// maySend reports whether one bill is in a state that may go to Ramp.
func maySend(ctx context.Context, pool *pgxpool.Pool, uuid string) (bool, error) {
	ids, err := queryIDs(ctx, pool, `SELECT vb.vendor_bill_uuid::text`+sendableFrom+sendable+
		` AND vb.vendor_bill_uuid = $1::uuid`, uuid)
	return len(ids) == 1, err
}

// currencyID resolves an ISO currency code, nil when StoneSuite does not list it.
func currencyID(ctx context.Context, pool *pgxpool.Pool, code string) (*int, error) {
	var id int
	err := pool.QueryRow(ctx, `SELECT currency_id FROM lkp_currency WHERE currency_code = $1 AND currency_deleted_at IS NULL`, code).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ramp: resolve currency: %w", err)
	}
	return &id, nil
}

func methodID(ctx context.Context, pool *pgxpool.Pool, code string) (int, error) {
	var id int
	if err := pool.QueryRow(ctx, `SELECT payment_method_id FROM lkp_payment_method WHERE payment_method_code = $1`, code).Scan(&id); err != nil {
		return 0, fmt.Errorf("ramp: resolve payment method %s: %w", code, err)
	}
	return id, nil
}
