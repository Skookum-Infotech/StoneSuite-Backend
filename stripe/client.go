package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultBaseURL  = "https://api.stripe.com"
	requestTimeout  = 20 * time.Second
	maxResponseByte = 4 << 20
)

// ErrAuth means Stripe refused the key: revoked, rotated or mistyped.
var ErrAuth = errors.New("stripe: the API key was refused")

// Config is the server-wide part of the integration. Keys are per tenant.
type Config struct {
	// BaseURL is Stripe's API address; tests point it at a fake.
	BaseURL string
	// WebhookBaseURL is this backend's public HTTPS address, which Stripe posts to.
	WebhookBaseURL string
	// AppBaseURL is the web app's address, where a payer is sent after paying.
	AppBaseURL string
}

// Client calls the Stripe API with whichever tenant's key it is given.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient builds a Client.
func NewClient(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: requestTimeout}}
}

// APIError is Stripe's answer to a request it did not carry out.
type APIError struct {
	Status  int
	Code    string
	Message string
}

// Error implements error. Stripe's messages never contain the whole key.
func (e *APIError) Error() string {
	return fmt.Sprintf("stripe: %d %s: %s", e.Status, e.Code, e.Message)
}

// Is makes errors.Is(err, ErrAuth) true for a refused key.
func (e *APIError) Is(target error) bool {
	return target == ErrAuth && e.Status == http.StatusUnauthorized
}

func isNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// call sends one request. form is the query string of a GET and the body otherwise.
func (c *Client) call(ctx context.Context, key, method, path string, form url.Values, out any) error {
	target := strings.TrimRight(c.cfg.BaseURL, "/") + path
	var body io.Reader
	if len(form) > 0 {
		if method == http.MethodGet {
			target += "?" + form.Encode()
		} else {
			body = strings.NewReader(form.Encode())
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("stripe: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("stripe: %s %s: %w", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseByte))
	if err != nil {
		return fmt.Errorf("stripe: read %s %s: %w", method, path, err)
	}
	if res.StatusCode >= http.StatusMultipleChoices {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e) // a non-JSON body still reports its status
		return &APIError{Status: res.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("stripe: decode %s %s: %w", method, path, err)
	}
	return nil
}
