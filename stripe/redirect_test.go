package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const paidInvoice = "92aab354-3a2b-418b-85c4-afe60c36322d"

func TestReturnURL(t *testing.T) {
	const page = "/payment/complete?invoice=" + paidInvoice
	cases := []struct {
		name, base, mode, want string
	}{
		{"public app", "https://app.example.com", ModeLive, "https://app.example.com" + page},
		{"trailing slash", "https://app.example.com/", ModeTest, "https://app.example.com" + page},
		{"local app in test mode", "http://localhost:5173", ModeTest, "http://localhost:5173" + page},
		{"plain http is refused in live mode", "http://app.example.com", ModeLive, ""},
		{"no app address", "", ModeTest, ""},
		{"not an address", "app.example.com", ModeTest, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(NewClient(Config{AppBaseURL: tc.base}), nil)
			assert.Equal(t, tc.want, svc.returnURL(paidInvoice, tc.mode))
		})
	}
}

// linkServer records each payment link it is asked for; refuseRedirect makes it turn
// down one that redirects, as Stripe does with an address it will not accept.
func linkServer(t *testing.T, refuseRedirect bool) (*Client, *[]url.Values) {
	t.Helper()
	asked := &[]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		*asked = append(*asked, r.PostForm)
		if refuseRedirect && r.PostForm.Get("after_completion[type]") == "redirect" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Not a valid URL"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"plink_1","url":"https://buy.stripe.test/plink_1"}`))
	}))
	t.Cleanup(srv.Close)
	return NewClient(Config{BaseURL: srv.URL}), asked
}

func TestCreateLinkAfterPayment(t *testing.T) {
	in := linkRequest{InvoiceID: paidInvoice, Number: "INVC-1", Currency: "usd", AmountMinor: 100}

	t.Run("redirects to the app", func(t *testing.T) {
		client, asked := linkServer(t, false)
		req := in
		req.ReturnURL = "https://app.example.com/payment/complete"
		_, err := client.createLink(context.Background(), "sk_test_x", req)
		require.NoError(t, err)
		require.Len(t, *asked, 1)
		assert.Equal(t, "redirect", (*asked)[0].Get("after_completion[type]"))
		assert.Equal(t, req.ReturnURL, (*asked)[0].Get("after_completion[redirect][url]"))
		assert.Empty(t, (*asked)[0].Get("after_completion[hosted_confirmation][custom_message]"))
	})

	t.Run("shows Stripe's thank-you with no address to return to", func(t *testing.T) {
		client, asked := linkServer(t, false)
		_, err := client.createLink(context.Background(), "sk_test_x", in)
		require.NoError(t, err)
		assert.Equal(t, "hosted_confirmation", (*asked)[0].Get("after_completion[type]"))
	})

	t.Run("still makes the link when Stripe refuses the address", func(t *testing.T) {
		client, asked := linkServer(t, true)
		req := in
		req.ReturnURL = "http://localhost:5173/payment/complete"
		link, err := client.createLink(context.Background(), "sk_test_x", req)
		require.NoError(t, err)
		assert.Equal(t, "plink_1", link.ID)
		require.Len(t, *asked, 2)
		assert.Equal(t, "hosted_confirmation", (*asked)[1].Get("after_completion[type]"))
		assert.Empty(t, (*asked)[1].Get("after_completion[redirect][url]"))
	})
}
