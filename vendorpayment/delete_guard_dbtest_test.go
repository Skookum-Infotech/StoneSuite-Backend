//go:build dbtest

package vendorpayment

import (
	"context"
	"errors"
	"testing"

	"stonesuite-backend/dbtestutil"
	"stonesuite-backend/glpost"
)

func TestSoftDelete_PaidVendorPaymentMustBeVoidedFirst(t *testing.T) {
	pool, ctx := testPool(t), context.Background()
	bank := dbtestutil.SlotBalance(t, pool, glpost.SlotBank)
	vp := newPayment(t, pool, seedVendor(t, pool), 60)
	for _, st := range []string{"PAPV", "PAID"} {
		var err error
		if vp, err = Transition(ctx, pool, vp.ID, st, 1); err != nil {
			t.Fatalf("transition to %s: %v", st, err)
		}
	}
	var ce ClientError
	if err := SoftDelete(ctx, pool, vp.ID, 1); !errors.As(err, &ce) {
		t.Fatalf("delete before void: want ClientError, got %v", err)
	}
	if _, err := Transition(ctx, pool, vp.ID, "VOID", 1); err != nil {
		t.Fatalf("void: %v", err)
	}
	if err := SoftDelete(ctx, pool, vp.ID, 1); err != nil {
		t.Fatalf("delete once voided: %v", err)
	}
	if got := dbtestutil.SlotBalance(t, pool, glpost.SlotBank) - bank; !near(got, 0) {
		t.Errorf("Bank moved by %v, want 0", got)
	}
}
