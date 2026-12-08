package stripe

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
)

const (
	pathPaymentLinks = "/v1/payment_links"
	pathWebhooks     = "/v1/webhook_endpoints"
	// maxListed is Stripe's largest page; a tenant has a handful of endpoints.
	maxListed = "100"
)

// remoteLink is a Stripe payment link.
type remoteLink struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

type remoteWebhook struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Secret string `json:"secret"` // only in the answer to a create
}

// linkRequest is what a payment link is made from.
type linkRequest struct {
	InvoiceID, CustomerID, Number, Currency string
	AmountMinor                             int64
	// ReturnURL is where the payer goes after paying; "" shows Stripe's own thank-you.
	ReturnURL string
}

// checkKey reads one payment link: the cheapest call that proves the key works and
// may see what StoneSuite manages.
func (c *Client) checkKey(ctx context.Context, key string) error {
	return c.call(ctx, key, http.MethodGet, pathPaymentLinks, url.Values{"limit": {"1"}}, nil)
}

// createLink makes a link for exactly one payment of the amount owed.
func (c *Client) createLink(ctx context.Context, key string, in linkRequest) (remoteLink, error) {
	name := "Invoice " + in.Number
	form := url.Values{
		"line_items[0][quantity]":                              {"1"},
		"line_items[0][price_data][currency]":                  {in.Currency},
		"line_items[0][price_data][unit_amount]":               {strconv.FormatInt(in.AmountMinor, 10)},
		"line_items[0][price_data][product_data][name]":        {name},
		"metadata[" + metaInvoiceID + "]":                      {in.InvoiceID},
		"metadata[" + metaCustomerID + "]":                     {in.CustomerID},
		"payment_intent_data[description]":                     {name},
		"payment_intent_data[metadata][" + metaInvoiceID + "]": {in.InvoiceID},
		"restrictions[completed_sessions][limit]":              {"1"},
	}
	if in.ReturnURL != "" {
		form.Set("after_completion[type]", "redirect")
		form.Set("after_completion[redirect][url]", in.ReturnURL)
		out, err := c.postLink(ctx, key, form)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			return out, err
		}
		// Taking the money matters more than where the payer lands afterwards.
		slog.WarnContext(ctx, "stripe: link made without a return address", "err", err)
		form.Del("after_completion[redirect][url]")
	}
	form.Set("after_completion[type]", "hosted_confirmation")
	form.Set("after_completion[hosted_confirmation][custom_message]", "Thank you. Your payment for "+name+" has been received.")
	return c.postLink(ctx, key, form)
}

func (c *Client) postLink(ctx context.Context, key string, form url.Values) (remoteLink, error) {
	var out remoteLink
	err := c.call(ctx, key, http.MethodPost, pathPaymentLinks, form, &out)
	if err == nil && (out.ID == "" || out.URL == "") {
		err = errors.New("stripe: payment link created without an id or address")
	}
	return out, err
}

func (c *Client) getLink(ctx context.Context, key, id string) error {
	return c.call(ctx, key, http.MethodGet, pathPaymentLinks+"/"+url.PathEscape(id), nil, nil)
}

// deactivateLink stops a link taking payments. A link Stripe no longer knows is done.
func (c *Client) deactivateLink(ctx context.Context, key, id string) error {
	err := c.call(ctx, key, http.MethodPost, pathPaymentLinks+"/"+url.PathEscape(id), url.Values{"active": {"false"}}, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) listWebhooks(ctx context.Context, key string) ([]remoteWebhook, error) {
	var out struct {
		Data []remoteWebhook `json:"data"`
	}
	err := c.call(ctx, key, http.MethodGet, pathWebhooks, url.Values{"limit": {maxListed}}, &out)
	return out.Data, err
}

func (c *Client) createWebhook(ctx context.Context, key, endpoint string) (remoteWebhook, error) {
	form := url.Values{"url": {endpoint}, "description": {"StoneSuite invoice payments"}}
	for _, e := range webhookEvents {
		form.Add("enabled_events[]", e)
	}
	var out remoteWebhook
	err := c.call(ctx, key, http.MethodPost, pathWebhooks, form, &out)
	if err == nil && (out.ID == "" || out.Secret == "") {
		err = errors.New("stripe: webhook endpoint created without an id or secret")
	}
	return out, err
}

func (c *Client) deleteWebhook(ctx context.Context, key, id string) error {
	err := c.call(ctx, key, http.MethodDelete, pathWebhooks+"/"+url.PathEscape(id), nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}
