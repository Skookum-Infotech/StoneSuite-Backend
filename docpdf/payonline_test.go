package docpdf

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderPayOnlineLink(t *testing.T) {
	const link = "https://buy.stripe.com/test_abc123"
	doc := PrintableDoc{Kind: "INVOICE", Number: "INVC-000001", Seller: Seller{Name: "Acme Stone"}}

	plain, err := Render(doc)
	require.NoError(t, err)
	assert.NotContains(t, string(plain), "/URI ("+link, "no link without a pay address")

	doc.PayURL = link
	linked, err := Render(doc)
	require.NoError(t, err)
	assert.Contains(t, string(linked), "/URI ("+link, "the pay address must be clickable")
}

func TestRenderPayOnlineBothProviders(t *testing.T) {
	const stripeLink, squareLink = "https://buy.stripe.com/test_abc123", "https://square.link/u/xyz789"
	doc := PrintableDoc{Kind: "INVOICE", Number: "INVC-000002", Seller: Seller{Name: "Acme Stone"},
		PayURL: stripeLink, SquareURL: squareLink}

	out, err := Render(doc)
	require.NoError(t, err)
	assert.Contains(t, string(out), "/URI ("+stripeLink)
	assert.Contains(t, string(out), "/URI ("+squareLink)

	doc.PayURL = ""
	only, err := Render(doc)
	require.NoError(t, err)
	assert.NotContains(t, string(only), "/URI ("+stripeLink)
	assert.Contains(t, string(only), "/URI ("+squareLink, "Square alone still gets a band")
}
