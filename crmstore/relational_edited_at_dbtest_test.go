//go:build dbtest

package crmstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// editedAt reads customer_edited_at; nil means "never edited".
func editedAt(t *testing.T, pool *pgxpool.Pool, id string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT customer_edited_at FROM customer WHERE customer_uuid = $1`, id).Scan(&at); err != nil {
		t.Fatalf("read customer_edited_at: %v", err)
	}
	return at
}

func activeStatusID(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var sid string
	if err := pool.QueryRow(context.Background(), `
		SELECT s.crm_status_id::text FROM lkp_crm_status s
		JOIN customer c ON s.crm_status_record_type = c.record_type
		WHERE c.customer_uuid = $1 AND s.crm_status_code = 'CACT'
		  AND s.crm_status_is_active AND s.crm_status_deleted_at IS NULL`, id).Scan(&sid); err != nil {
		t.Fatalf("find the Active status: %v", err)
	}
	return sid
}

// The QuickBooks sync decides "newest edit wins" from customer_edited_at, so it
// must move on a real edit and stay put for an untouched save and for a status
// change (Make Active), which also bumps customer_updated_at.
func TestCustomerEditedAt_MovesOnlyOnARealEdit(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	name := uniqueName("Edited At Co")
	rec := createRecord(t, pool, "customer", name)

	if at := editedAt(t, pool, rec.ID); at != nil {
		t.Fatalf("a new customer has customer_edited_at = %v, want NULL", at)
	}

	if err := For("v2").UpdateRecord(ctx, pool, rec.ID, map[string]any{"customer_name": name}, nil); err != nil {
		t.Fatalf("untouched save: %v", err)
	}
	if at := editedAt(t, pool, rec.ID); at != nil {
		t.Errorf("an untouched save set customer_edited_at = %v, want NULL", at)
	}

	if err := For("v2").UpdateRecord(ctx, pool, rec.ID, map[string]any{"customer_primary_phonenum": "+1 5125550101"}, nil); err != nil {
		t.Fatalf("real edit: %v", err)
	}
	edited := editedAt(t, pool, rec.ID)
	if edited == nil {
		t.Fatal("a real edit left customer_edited_at NULL")
	}

	time.Sleep(20 * time.Millisecond)
	if _, err := For("v2").TransitionRecord(ctx, pool, rec.ID, activeStatusID(t, pool, rec.ID), ""); err != nil {
		t.Fatalf("Make Active: %v", err)
	}
	after := editedAt(t, pool, rec.ID)
	if after == nil || !after.Equal(*edited) {
		t.Errorf("Make Active moved customer_edited_at from %v to %v; a status change is not an edit", edited, after)
	}
	var updated time.Time
	if err := pool.QueryRow(ctx, `SELECT customer_updated_at FROM customer WHERE customer_uuid = $1`, rec.ID).Scan(&updated); err != nil {
		t.Fatalf("read customer_updated_at: %v", err)
	}
	if !updated.After(*edited) {
		t.Errorf("customer_updated_at %v should have moved past the edit %v; the test no longer proves the difference", updated, *edited)
	}
}
