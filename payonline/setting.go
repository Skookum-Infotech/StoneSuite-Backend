package payonline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Providers an invoice's pay link can come from.
const (
	ProviderStripe = "stripe"
	ProviderSquare = "square"
)

// What the admin can choose on Sync options: which providers invoices get pay links
// from. A choice only narrows what is connected; it never falls back to a provider
// that was not chosen. ChoiceBoth is the default and is stored as "no row".
const (
	ChoiceBoth   = "both"
	ChoiceStripe = ProviderStripe
	ChoiceSquare = ProviderSquare
	ChoiceNone   = "none"
)

// ErrUnknownChoice rejects a setting nobody can apply.
var ErrUnknownChoice = errors.New("payonline: unknown pay link choice")

// Setting is the stored choice and who made it.
type Setting struct {
	Choice    string     `json:"choice"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	UpdatedBy string     `json:"updatedBy,omitempty"`
}

// ValidChoice reports whether c is a choice the admin can make.
func ValidChoice(c string) bool {
	switch c {
	case ChoiceBoth, ChoiceStripe, ChoiceSquare, ChoiceNone:
		return true
	}
	return false
}

// Allows reports whether invoices may carry provider's pay link under choice.
func Allows(choice, provider string) bool {
	return choice == ChoiceBoth || choice == provider
}

// LoadSetting reads the tenant's choice; ChoiceBoth when none is stored.
func LoadSetting(ctx context.Context, pool *pgxpool.Pool) (Setting, error) {
	s := Setting{Choice: ChoiceBoth}
	var (
		at time.Time
		by *string
	)
	err := pool.QueryRow(ctx, `
		SELECT s.choice, s.updated_at, u.email
		FROM pay_link_setting s LEFT JOIN users u ON u.id = s.updated_by
		WHERE s.id = 1`).Scan(&s.Choice, &at, &by)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("payonline: load pay link setting: %w", err)
	}
	s.UpdatedAt = &at
	if by != nil {
		s.UpdatedBy = *by
	}
	return s, nil
}

// Allowed reports whether the tenant's choice lets invoices carry provider's link.
func Allowed(ctx context.Context, pool *pgxpool.Pool, provider string) (bool, error) {
	s, err := LoadSetting(ctx, pool)
	if err != nil {
		return false, err
	}
	return Allows(s.Choice, provider), nil
}

// SaveSetting stores the admin's choice. userID may be "". The row is kept even for
// ChoiceBoth so the page can say who last changed it.
func SaveSetting(ctx context.Context, pool *pgxpool.Pool, choice, userID string) error {
	if !ValidChoice(choice) {
		return ErrUnknownChoice
	}
	var by *string
	if userID != "" {
		by = &userID
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO pay_link_setting (id, choice, updated_by) VALUES (1, $1, $2::uuid)
		ON CONFLICT (id) DO UPDATE
		SET choice = EXCLUDED.choice, updated_by = EXCLUDED.updated_by, updated_at = NOW()`,
		choice, by); err != nil {
		return fmt.Errorf("payonline: save pay link setting: %w", err)
	}
	return nil
}
