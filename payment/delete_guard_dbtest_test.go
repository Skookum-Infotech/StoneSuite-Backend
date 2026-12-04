//go:build dbtest

package payment

import (
	"context"
	"errors"
	"testing"

	"stonesuite-backend/dbtestutil"
	"stonesuite-backend/glpost"
)

func TestSoftDelete_PostedPaymentMustBeVoidedFirst(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	for name, deposit := range map[string]bool{"received": false, "deposited": true} {
		t.Run(name, func(t *testing.T) {
			bank := dbtestutil.SlotBalance(t, pool, glpost.SlotBank)
			ar := dbtestutil.SlotBalance(t, pool, glpost.SlotAR)
			p := newLedgerPayment(t, 500)
			if deposit {
				if _, err := Transition(ctx, pool, p.ID, "DEPO", 1); err != nil {
					t.Fatalf("deposit: %v", err)
				}
			}
			var ce ClientError
			if err := SoftDelete(ctx, pool, p.ID, 1); !errors.As(err, &ce) {
				t.Fatalf("delete before void: want ClientError, got %v", err)
			}
			if _, err := Transition(ctx, pool, p.ID, "VOID", 1); err != nil {
				t.Fatalf("void: %v", err)
			}
			if err := SoftDelete(ctx, pool, p.ID, 1); err != nil {
				t.Fatalf("delete once voided: %v", err)
			}
			if got := dbtestutil.SlotBalance(t, pool, glpost.SlotBank) - bank; !near(got, 0) {
				t.Errorf("Bank moved by %v, want 0", got)
			}
			if got := dbtestutil.SlotBalance(t, pool, glpost.SlotAR) - ar; !near(got, 0) {
				t.Errorf("AR moved by %v, want 0", got)
			}
		})
	}
}

// Voiding a payment whose money has been refunded would leave the refund backed
// by nothing.
func TestTransition_VoidRefusedWhileRefunded(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	p := newLedgerPayment(t, 90)
	if _, err := Transition(ctx, pool, p.ID, "DEPO", 1); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment SET payment_refunded_total = 30 WHERE payment_uuid = $1`, p.ID); err != nil {
		t.Fatalf("seed refunded total: %v", err)
	}
	var ce ClientError
	if _, err := Transition(ctx, pool, p.ID, "VOID", 1); !errors.As(err, &ce) {
		t.Fatalf("void: want ClientError, got %v", err)
	}
}
