// Package stripe connects a tenant's own Stripe account (bring your own key): it puts a
// Payment Link on each unpaid invoice and records what is paid through it. StoneSuite
// has no Stripe account of its own here, and no Stripe key comes from the environment.
package stripe

import (
	"math"
	"regexp"
	"strings"
)

// Modes a Stripe key can be in.
const (
	ModeTest = "test"
	ModeLive = "live"
)

// secretKeyPattern matches a secret (sk_) or restricted (rk_) key.
var secretKeyPattern = regexp.MustCompile(`^(sk|rk)_(test|live)_[A-Za-z0-9]+$`)

// KeyMode is the mode of a secret or restricted key, or "" when key is neither.
func KeyMode(key string) string {
	m := secretKeyPattern.FindStringSubmatch(key)
	if m == nil {
		return ""
	}
	return m[2]
}

// zeroDecimal lists the currencies Stripe takes in whole units, not hundredths.
var zeroDecimal = map[string]bool{
	"bif": true, "clp": true, "djf": true, "gnf": true, "jpy": true, "kmf": true, "krw": true, "mga": true,
	"pyg": true, "rwf": true, "ugx": true, "vnd": true, "vuv": true, "xaf": true, "xof": true, "xpf": true,
}

func minorPerUnit(currency string) float64 {
	if zeroDecimal[strings.ToLower(currency)] {
		return 1
	}
	return 100
}

// ToMinor converts an amount to the integer Stripe expects for currency.
func ToMinor(amount float64, currency string) int64 {
	return int64(math.Round(amount * minorPerUnit(currency)))
}

// FromMinor converts Stripe's integer amount back to currency units.
func FromMinor(minor int64, currency string) float64 {
	return float64(minor) / minorPerUnit(currency)
}
