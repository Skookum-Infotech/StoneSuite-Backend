package quickbooks

import "testing"

// TestPaymentVoidParams pins how a QuickBooks payment is voided. Unlike an
// invoice (operation=void), a Payment is voided as a sparse update with
// include=void; sending operation=void is refused by QuickBooks with a misleading
// "can't void this credit card amount" business error.
func TestPaymentVoidParams(t *testing.T) {
	got := paymentVoidParams().Encode()
	want := "include=void&operation=update"
	if got != want {
		t.Fatalf("paymentVoidParams().Encode() = %q, want %q", got, want)
	}
}
