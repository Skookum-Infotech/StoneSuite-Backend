package stripe

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKeyMode(t *testing.T) {
	cases := []struct {
		name, key, want string
	}{
		{"test secret key", "sk_test_abc123", ModeTest},
		{"test restricted key", "rk_test_abc123", ModeTest},
		{"live secret key", "sk_live_abc123", ModeLive},
		{"live restricted key", "rk_live_abc123", ModeLive},
		{"publishable key is refused", "pk_test_abc123", ""},
		{"prefix only is refused", "sk_test_", ""},
		{"spaces inside are refused", "sk_test_abc 123", ""},
		{"empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, KeyMode(c.key))
		})
	}
}

func TestMinorUnits(t *testing.T) {
	cases := []struct {
		name     string
		amount   float64
		currency string
		want     int64
	}{
		{"dollars to cents", 125.50, "usd", 12550},
		{"float noise rounds", 19.99, "USD", 1999},
		{"zero decimal currency", 500, "jpy", 500},
		{"nothing owed", 0, "usd", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ToMinor(c.amount, c.currency)
			assert.Equal(t, c.want, got)
			assert.InDelta(t, c.amount, FromMinor(got, c.currency), 0.001)
		})
	}
}
