package ramp

import (
	"math"
	"testing"
)

func usd(cents int64) money { return money{Amount: cents, Currency: "USD"} }

func TestStateOf(t *testing.T) {
	pay := &rampPayment{ID: "p"}
	cases := []struct {
		name string
		bill rampBill
		want string
	}{
		{"archived wins", rampBill{ArchivedAt: "2026-01-01", Status: "PAID"}, stateVoid},
		{"rejected", rampBill{ApprovalStatus: "REJECTED"}, stateVoid},
		{"paid", rampBill{Status: "PAID", ApprovalStatus: "APPROVED"}, statePaid},
		{"failed payment", rampBill{StatusSummary: "PAYMENT_ERROR", ApprovalStatus: "APPROVED"}, statePayError},
		{"paying", rampBill{StatusSummary: "PAYMENT_PROCESSING", Payment: pay}, statePaying},
		{"awaiting with no payment", rampBill{StatusSummary: "AWAITING_PAYMENT", ApprovalStatus: "APPROVED"}, stateApproved},
		{"pending", rampBill{ApprovalStatus: "PENDING"}, statePending},
	}
	for _, c := range cases {
		if got := stateOf(c.bill); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestImportedLinesKeepRampTotal(t *testing.T) {
	cases := []struct {
		name  string
		bill  rampBill
		lines int
		adj   float64
	}{
		{"plain", rampBill{Amount: usd(3000), LineItems: []rampLine{{Amount: usd(1000)}, {Amount: usd(2000)}}}, 2, 0},
		{"credit line goes to adjustment", rampBill{Amount: usd(900), LineItems: []rampLine{{Amount: usd(1000)}, {Amount: usd(-100)}}}, 1, -1},
		{"no lines", rampBill{Amount: usd(500)}, 1, 0},
	}
	for _, c := range cases {
		lines, adj := importedLines(c.bill)
		total := adj
		for _, l := range lines {
			total += l.Quantity * l.UnitPrice
		}
		if len(lines) != c.lines || adj != c.adj || math.Abs(total-c.bill.Amount.value()) > tolerance {
			t.Errorf("%s: %d lines, adjustment %v, total %v", c.name, len(lines), adj, total)
		}
	}
}

func TestDraftLinesAddUpToTotal(t *testing.T) {
	line := localLine{Name: "Slab", Quantity: 2, Rate: 50, Net: 100}
	cases := []struct {
		name string
		bill localBill
		want []string
	}{
		{"tax is its own line", localBill{Lines: []localLine{line}, Tax: 8, Total: 108}, []string{"100.00", "8.00"}},
		{"negative adjustment collapses", localBill{Lines: []localLine{line}, Adjustment: -5, Total: 95}, []string{"95.00"}},
		{"mismatch collapses", localBill{Lines: []localLine{line}, Total: 101}, []string{"101.00"}},
	}
	for _, c := range cases {
		got := draftLines(c.bill)
		if len(got) != len(c.want) {
			t.Fatalf("%s: got %v", c.name, got)
		}
		for i, w := range c.want {
			if got[i].Amount != w {
				t.Errorf("%s: line %d is %s, want %s", c.name, i, got[i].Amount, w)
			}
		}
	}
}

func TestPaymentAmount(t *testing.T) {
	cases := []struct{ ramp, grand, settled, balance, want float64 }{
		{100, 100, 0, 100, 100},
		{120, 100, 0, 100, 100},
		{80, 100, 0, 100, 80},
		{80, 100, 90, 10, 0},
		{0, 100, 40, 60, 60},
	}
	for _, c := range cases {
		if got := paymentAmount(c.ramp, c.grand, c.settled, c.balance); got != c.want {
			t.Errorf("paymentAmount(%v,%v,%v,%v) = %v, want %v", c.ramp, c.grand, c.settled, c.balance, got, c.want)
		}
	}
}

func TestMethodCode(t *testing.T) {
	for in, want := range map[string]string{"ACH": "ACH_", "CHECK": "CHK_", "ONE_TIME_CARD": "CC__", "DOMESTIC_WIRE": "WIRE", "SWIFT": "WIRE", "PAID_MANUALLY": "OTHR"} {
		if got := methodCode(in); got != want {
			t.Errorf("methodCode(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestAuthURLUsesSandboxUnlessProduction(t *testing.T) {
	sandbox := NewClient(Config{ClientID: "id", RedirectURI: "http://localhost/cb"}).AuthURL("s")
	production := NewClient(Config{ClientID: "id", Environment: "production"}).AuthURL("s")
	if got := sandbox[:len(sandboxAuth)]; got != sandboxAuth {
		t.Errorf("sandbox consent is %s", sandbox)
	}
	if got := production[:len(productionAuth)]; got != productionAuth {
		t.Errorf("production consent is %s", production)
	}
}
