// Package square connects a tenant's own Square account (bring your own token): it puts
// a payment link on each unpaid invoice and records what is paid through it. StoneSuite
// has no Square application of its own here, and no Square token comes from the
// environment. Everything Square does is scoped to one Location of the seller's account.
package square

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Environments a token can belong to.
const (
	EnvSandbox    = "sandbox"
	EnvProduction = "production"
)

const (
	productionBaseURL = "https://connect.squareup.com"
	sandboxBaseURL    = "https://connect.squareupsandbox.com"
	// apiVersion pins the Square API behaviour this package was written against.
	apiVersion      = "2025-09-24"
	requestTimeout  = 20 * time.Second
	maxResponseByte = 4 << 20
	idempotencyLen  = 16
)

// ErrAuth means Square refused the token: revoked, rotated or mistyped.
var ErrAuth = errors.New("square: the access token was refused")

// Config is the server-wide part of the integration. Tokens are per tenant.
type Config struct {
	// BaseURL overrides both Square API addresses; tests point it at a fake.
	BaseURL string
	// WebhookBaseURL is this backend's public HTTPS address, which Square posts to.
	WebhookBaseURL string
	// AppBaseURL is the web app's address, where a payer is sent after paying.
	AppBaseURL string
}

// Client calls the Square API with whichever tenant's token it is given.
type Client struct {
	cfg  Config
	http *http.Client
}

// NewClient builds a Client.
func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: requestTimeout}}
}

func (c *Client) base(env string) string {
	switch {
	case c.cfg.BaseURL != "":
		return strings.TrimRight(c.cfg.BaseURL, "/")
	case env == EnvSandbox:
		return sandboxBaseURL
	default:
		return productionBaseURL
	}
}

// APIError is Square's answer to a request it did not carry out.
type APIError struct {
	Status  int
	Code    string
	Message string
}

// Error implements error. Square's messages never contain the token.
func (e *APIError) Error() string {
	return fmt.Sprintf("square: %d %s: %s", e.Status, e.Code, e.Message)
}

// Is makes errors.Is(err, ErrAuth) true for a refused token.
func (e *APIError) Is(target error) bool {
	return target == ErrAuth && e.Status == http.StatusUnauthorized
}

func isNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// newIdempotencyKey is a fresh key for one create request.
func newIdempotencyKey() (string, error) {
	b := make([]byte, idempotencyLen)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("square: idempotency key: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// call sends one request. in is the JSON body (nil for none); out receives the answer.
func (c *Client) call(ctx context.Context, env, token, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("square: encode %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base(env)+path, body)
	if err != nil {
		return fmt.Errorf("square: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Square-Version", apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("square: %s %s: %w", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseByte))
	if err != nil {
		return fmt.Errorf("square: read %s %s: %w", method, path, err)
	}
	if res.StatusCode >= http.StatusMultipleChoices {
		var e struct {
			Errors []struct {
				Code   string `json:"code"`
				Detail string `json:"detail"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(raw, &e) // a non-JSON body still reports its status
		apiErr := &APIError{Status: res.StatusCode}
		if len(e.Errors) > 0 {
			apiErr.Code, apiErr.Message = e.Errors[0].Code, e.Errors[0].Detail
		}
		return apiErr
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("square: decode %s %s: %w", method, path, err)
	}
	return nil
}
