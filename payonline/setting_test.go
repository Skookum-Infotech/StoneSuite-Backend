package payonline

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAllows(t *testing.T) {
	tests := []struct {
		name     string
		choice   string
		provider string
		want     bool
	}{
		{"both allows Stripe", ChoiceBoth, ProviderStripe, true},
		{"both allows Square", ChoiceBoth, ProviderSquare, true},
		{"Stripe only allows Stripe", ChoiceStripe, ProviderStripe, true},
		{"Stripe only refuses Square", ChoiceStripe, ProviderSquare, false},
		{"Square only allows Square", ChoiceSquare, ProviderSquare, true},
		{"Square only refuses Stripe", ChoiceSquare, ProviderStripe, false},
		{"none refuses Stripe", ChoiceNone, ProviderStripe, false},
		{"none refuses Square", ChoiceNone, ProviderSquare, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Allows(tt.choice, tt.provider))
		})
	}
}

func TestValidChoice(t *testing.T) {
	for _, c := range []string{ChoiceBoth, ChoiceStripe, ChoiceSquare, ChoiceNone} {
		assert.True(t, ValidChoice(c), c)
	}
	for _, c := range []string{"", "auto", "paypal", "Stripe"} {
		assert.False(t, ValidChoice(c), c)
	}
}
