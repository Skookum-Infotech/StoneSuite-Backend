package ramp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Object types recorded in the log.
const (
	ObjectVendor = "vendor"
	ObjectBill   = "bill"
)

// Sync directions recorded in the log.
const (
	DirectionPush = "push" // StoneSuite -> Ramp
	DirectionPull = "pull" // Ramp -> StoneSuite
)

// Sync outcomes recorded in the log.
const (
	StatusOK      = "ok"
	StatusError   = "error"
	StatusSkipped = "skipped"
)

// Where a linked bill was made.
const (
	originStoneSuite = "stonesuite"
	originRamp       = "ramp"
)

const (
	// DefaultLogLimit / MaxLogLimit bound the recent-activity list.
	DefaultLogLimit = 20
	MaxLogLimit     = 100
	maxLogMessage   = 500
)

// LogEntry is one sync attempt, shown in the UI's recent activity.
type LogEntry struct {
	ID         int64     `json:"id"`
	ObjectType string    `json:"objectType"`
	Direction  string    `json:"direction"`
	LocalID    string    `json:"localId,omitempty"`
	RampID     string    `json:"rampId,omitempty"`
	Status     string    `json:"status"`
	Message    string    `json:"message,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// billLink is one ramp_bill_link row.
type billLink struct {
	LocalID, Origin, DraftID, BillID, Hash, State, DeepLink, PaymentID string
	PaymentSeq                                                         int
	Done                                                               bool
	// Problem is what is wrong with the bill as of the last look, "" when nothing is.
	Problem string
}

// rampID is the id the link is known by in Ramp: the bill's, or its draft's.
func (l billLink) rampID() string {
	if l.BillID != "" {
		return l.BillID
	}
	return l.DraftID
}

const billLinkColumns = `local_id, origin, ramp_draft_id, ramp_bill_id, content_hash, ramp_state, deep_link,
	payment_local_id, payment_seq, done, problem`

func scanBillLink(row pgx.Row) (billLink, error) {
	var l billLink
	err := row.Scan(&l.LocalID, &l.Origin, &l.DraftID, &l.BillID, &l.Hash, &l.State, &l.DeepLink,
		&l.PaymentID, &l.PaymentSeq, &l.Done, &l.Problem)
	return l, err
}

// findBillLink loads one link by a column; ok is false when there is none.
func findBillLink(ctx context.Context, pool *pgxpool.Pool, column, value string) (billLink, bool, error) {
	if value == "" {
		return billLink{}, false, nil
	}
	l, err := scanBillLink(pool.QueryRow(ctx,
		`SELECT `+billLinkColumns+` FROM ramp_bill_link WHERE `+column+` = $1 LIMIT 1`, value))
	if errors.Is(err, pgx.ErrNoRows) {
		return billLink{}, false, nil
	}
	if err != nil {
		return billLink{}, false, fmt.Errorf("ramp: load bill link: %w", err)
	}
	return l, true, nil
}

// openBillLinks lists links that can still change, longest unlooked-at first.
func openBillLinks(ctx context.Context, pool *pgxpool.Pool, limit int) ([]billLink, error) {
	// Bills a webhook event is waiting about come first, so the limit never skips them.
	rows, err := pool.Query(ctx, `SELECT `+billLinkColumns+` FROM ramp_bill_link WHERE NOT done
		ORDER BY ramp_bill_id IN (SELECT object_id FROM ramp_webhook_event WHERE processed_at IS NULL) DESC,
			checked_at NULLS FIRST, local_id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("ramp: list open bills: %w", err)
	}
	defer rows.Close()
	var out []billLink
	for rows.Next() {
		l, err := scanBillLink(rows)
		if err != nil {
			return nil, fmt.Errorf("ramp: scan bill link: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func saveBillLink(ctx context.Context, pool *pgxpool.Pool, l billLink) error {
	if _, err := pool.Exec(ctx, `
		INSERT INTO ramp_bill_link (`+billLinkColumns+`, checked_at, last_synced_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW(), NOW())
		ON CONFLICT (local_id) DO UPDATE SET origin = EXCLUDED.origin, ramp_draft_id = EXCLUDED.ramp_draft_id,
			ramp_bill_id = EXCLUDED.ramp_bill_id, content_hash = EXCLUDED.content_hash,
			ramp_state = EXCLUDED.ramp_state, deep_link = EXCLUDED.deep_link,
			payment_local_id = EXCLUDED.payment_local_id, payment_seq = EXCLUDED.payment_seq,
			done = EXCLUDED.done, problem = EXCLUDED.problem, checked_at = NOW(), last_synced_at = NOW()`,
		l.LocalID, l.Origin, l.DraftID, l.BillID, l.Hash, l.State, l.DeepLink, l.PaymentID, l.PaymentSeq, l.Done,
		clip(l.Problem, maxLogMessage)); err != nil {
		return fmt.Errorf("ramp: save bill link: %w", err)
	}
	return nil
}

// touchBillLink records that a link was looked at, so a failing one waits its turn.
func touchBillLink(ctx context.Context, pool *pgxpool.Pool, localID string) error {
	if _, err := pool.Exec(ctx, `UPDATE ramp_bill_link SET checked_at = NOW() WHERE local_id = $1`, localID); err != nil {
		return fmt.Errorf("ramp: touch bill link: %w", err)
	}
	return nil
}

// setProblem writes a link's problem without counting as a sync.
func setProblem(ctx context.Context, pool *pgxpool.Pool, localID, problem string) error {
	if _, err := pool.Exec(ctx, `UPDATE ramp_bill_link SET problem = $2 WHERE local_id = $1`,
		localID, clip(problem, maxLogMessage)); err != nil {
		return fmt.Errorf("ramp: save bill problem: %w", err)
	}
	return nil
}

// vendorLink returns the other id of a vendor link, "" when there is none.
func vendorLink(ctx context.Context, pool *pgxpool.Pool, fromColumn, toColumn, value string) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `SELECT `+toColumn+` FROM ramp_vendor_link WHERE `+fromColumn+` = $1 LIMIT 1`, value).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ramp: load vendor link: %w", err)
	}
	return id, nil
}

func saveVendorLink(ctx context.Context, pool *pgxpool.Pool, localID, rampID string) error {
	if _, err := pool.Exec(ctx, `
		INSERT INTO ramp_vendor_link (local_id, ramp_id) VALUES ($1, $2)
		ON CONFLICT (local_id) DO UPDATE SET ramp_id = EXCLUDED.ramp_id, last_synced_at = NOW()`, localID, rampID); err != nil {
		return fmt.Errorf("ramp: save vendor link: %w", err)
	}
	return nil
}

// LogSync appends one row to the sync log. A row identical to the newest one about the
// same object is not written again, so a problem that persists is listed once.
func LogSync(ctx context.Context, pool *pgxpool.Pool, e LogEntry) error {
	msg := e.Message
	if r := []rune(msg); len(r) > maxLogMessage {
		msg = string(r[:maxLogMessage])
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO ramp_sync_log (object_type, direction, local_id, ramp_id, status, message)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE NOT EXISTS (
			SELECT 1 FROM (SELECT status, message FROM ramp_sync_log
				WHERE object_type = $1 AND local_id = $3 AND ramp_id = $4 ORDER BY id DESC LIMIT 1) last
			WHERE last.status = $5 AND last.message = $6)`,
		e.ObjectType, e.Direction, e.LocalID, e.RampID, e.Status, msg); err != nil {
		return fmt.Errorf("ramp: write sync log: %w", err)
	}
	return nil
}

func logQuiet(ctx context.Context, pool *pgxpool.Pool, e LogEntry) {
	if err := LogSync(ctx, pool, e); err != nil {
		slog.Warn("ramp sync log write failed", "err", err)
	}
}

// RecentLog returns the newest sync log rows, newest first.
func RecentLog(ctx context.Context, pool *pgxpool.Pool, limit int) ([]LogEntry, error) {
	if limit <= 0 {
		limit = DefaultLogLimit
	}
	limit = min(limit, MaxLogLimit)
	rows, err := pool.Query(ctx, `
		SELECT id, object_type, direction, local_id, ramp_id, status, message, created_at
		FROM ramp_sync_log ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("ramp: list sync log: %w", err)
	}
	defer rows.Close()
	out := []LogEntry{}
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.ID, &e.ObjectType, &e.Direction, &e.LocalID, &e.RampID, &e.Status, &e.Message, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("ramp: scan sync log: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ramp: read sync log: %w", err)
	}
	return out, nil
}
