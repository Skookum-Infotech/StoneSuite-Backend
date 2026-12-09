package square

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

const (
	pathLocations    = "/v2/locations"
	pathPaymentLinks = "/v2/online-checkout/payment-links"
	pathWebhooks     = "/v2/webhooks/subscriptions"

	locationActive = "ACTIVE"
	webhookName    = "StoneSuite invoice payments"
)

// Location is one place of business in the seller's Square account.
type Location struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Currency string `json:"currency"`
}

type remoteLink struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	OrderID string `json:"order_id"`
}

type remoteWebhook struct {
	ID           string `json:"id"`
	URL          string `json:"notification_url"`
	SignatureKey string `json:"signature_key"` // only in the answer to a create
}

// linkRequest is what a payment link is made from.
type linkRequest struct {
	InvoiceID, Number, Currency, LocationID, BuyerEmail string
	AmountMinor                                         int64
	// ReturnURL is where the payer goes after paying; "" shows Square's own receipt.
	ReturnURL string
}

// listLocations returns the account's active locations: the call that proves the
// token works and tells which location to take money into.
func (c *Client) listLocations(ctx context.Context, env, token string) ([]Location, error) {
	var out struct {
		Locations []Location `json:"locations"`
	}
	if err := c.call(ctx, env, token, http.MethodGet, pathLocations, nil, &out); err != nil {
		return nil, err
	}
	active := make([]Location, 0, len(out.Locations))
	for _, l := range out.Locations {
		if l.Status == "" || l.Status == locationActive {
			l.Currency = strings.ToUpper(l.Currency)
			active = append(active, l)
		}
	}
	return active, nil
}

// createLink makes a hosted checkout (and the order behind it) for exactly the amount owed.
func (c *Client) createLink(ctx context.Context, env, token string, in linkRequest) (remoteLink, error) {
	key, err := newIdempotencyKey()
	if err != nil {
		return remoteLink{}, err
	}
	body := map[string]any{
		"idempotency_key": key,
		"order": map[string]any{
			"location_id":  in.LocationID,
			"reference_id": in.InvoiceID,
			"line_items": []map[string]any{{
				"name":     "Invoice " + in.Number,
				"quantity": "1",
				"base_price_money": map[string]any{
					"amount": in.AmountMinor, "currency": strings.ToUpper(in.Currency),
				},
			}},
		},
	}
	if strings.Contains(in.BuyerEmail, "@") {
		body["pre_populated_data"] = map[string]any{"buyer_email": in.BuyerEmail}
	}
	if in.ReturnURL != "" {
		body["checkout_options"] = map[string]any{"redirect_url": in.ReturnURL}
		out, err := c.postLink(ctx, env, token, body)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			return out, err
		}
		// Taking the money matters more than where the payer lands afterwards.
		slog.WarnContext(ctx, "square: link made without a return address", "err", err)
		delete(body, "checkout_options")
	}
	return c.postLink(ctx, env, token, body)
}

func (c *Client) postLink(ctx context.Context, env, token string, body map[string]any) (remoteLink, error) {
	var out struct {
		PaymentLink remoteLink `json:"payment_link"`
	}
	err := c.call(ctx, env, token, http.MethodPost, pathPaymentLinks, body, &out)
	if err == nil && (out.PaymentLink.ID == "" || out.PaymentLink.URL == "" || out.PaymentLink.OrderID == "") {
		err = errors.New("square: payment link created without an id, address or order")
	}
	return out.PaymentLink, err
}

func (c *Client) getLink(ctx context.Context, env, token, id string) error {
	return c.call(ctx, env, token, http.MethodGet, pathPaymentLinks+"/"+url.PathEscape(id), nil, nil)
}

// deleteLink takes a link down so it cannot be paid again; Square cancels its unpaid
// order. A link Square no longer knows is done.
func (c *Client) deleteLink(ctx context.Context, env, token, id string) error {
	err := c.call(ctx, env, token, http.MethodDelete, pathPaymentLinks+"/"+url.PathEscape(id), nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) listWebhooks(ctx context.Context, env, token string) ([]remoteWebhook, error) {
	var out struct {
		Subscriptions []remoteWebhook `json:"subscriptions"`
	}
	err := c.call(ctx, env, token, http.MethodGet, pathWebhooks, nil, &out)
	return out.Subscriptions, err
}

func (c *Client) createWebhook(ctx context.Context, env, token, endpoint string) (remoteWebhook, error) {
	key, err := newIdempotencyKey()
	if err != nil {
		return remoteWebhook{}, err
	}
	body := map[string]any{
		"idempotency_key": key,
		"subscription": map[string]any{
			"name": webhookName, "event_types": webhookEvents,
			"notification_url": endpoint, "api_version": apiVersion,
		},
	}
	var out struct {
		Subscription remoteWebhook `json:"subscription"`
	}
	err = c.call(ctx, env, token, http.MethodPost, pathWebhooks, body, &out)
	if err == nil && (out.Subscription.ID == "" || out.Subscription.SignatureKey == "") {
		err = errors.New("square: webhook subscription created without an id or signature key")
	}
	return out.Subscription, err
}

func (c *Client) deleteWebhook(ctx context.Context, env, token, id string) error {
	err := c.call(ctx, env, token, http.MethodDelete, pathWebhooks+"/"+url.PathEscape(id), nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}
