package payonline

import "testing"

func TestMinorUnits(t *testing.T) {
	cases := []struct {
		amount   float64
		currency string
		minor    int64
	}{
		{150.00, "usd", 15000},
		{19.99, "USD", 1999},
		{0.1 + 0.2, "usd", 30},
		{5000, "jpy", 5000},
	}
	for _, c := range cases {
		if got := ToMinor(c.amount, c.currency); got != c.minor {
			t.Errorf("ToMinor(%v,%s)=%d want %d", c.amount, c.currency, got, c.minor)
		}
		if got := FromMinor(c.minor, c.currency); ToMinor(got, c.currency) != c.minor {
			t.Errorf("FromMinor(%d,%s)=%v does not round trip", c.minor, c.currency, got)
		}
	}
}

func TestChargeable(t *testing.T) {
	cases := []struct {
		name string
		o    Owed
		want bool
	}{
		{"approved with balance", Owed{StatusCode: StatusApproved, Balance: 10, Currency: "usd"}, true},
		{"zero balance", Owed{StatusCode: StatusApproved, Balance: 0, Currency: "usd"}, false},
		{"deleted", Owed{StatusCode: StatusApproved, Balance: 10, Currency: "usd", Deleted: true}, false},
		{"draft", Owed{StatusCode: "DRFT", Balance: 10, Currency: "usd"}, false},
	}
	for _, c := range cases {
		if got := c.o.Chargeable(); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
