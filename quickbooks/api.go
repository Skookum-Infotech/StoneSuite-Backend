package quickbooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// maxAttempts is how many times one request is tried on a retryable failure.
	maxAttempts = 4
	// baseBackoff is the first retry delay; it doubles each attempt.
	baseBackoff = 500 * time.Millisecond
	// maxBackoff caps any single wait, including a server-sent Retry-After.
	maxBackoff = 30 * time.Second
	// QueryPageSize is the page size for Query; QBO allows at most 1000 per page.
	QueryPageSize = 500
	// maxQueryPages stops a runaway pagination loop.
	maxQueryPages = 200
)

// APIError is a non-2xx answer from the QBO accounting API.
type APIError struct {
	Status  int
	Code    string
	Message string
	Detail  string
}

// Error implements error.
func (e *APIError) Error() string {
	msg := fmt.Sprintf("quickbooks api: status %d", e.Status)
	if e.Code != "" {
		msg += " code " + e.Code
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if e.Detail != "" {
		msg += " (" + e.Detail + ")"
	}
	return msg
}

// IsValidation reports whether QBO rejected the payload (4xx other than auth,
// throttling and not-found), which retrying cannot fix.
func (e *APIError) IsValidation() bool {
	return e.Status == http.StatusBadRequest || e.Status == http.StatusUnprocessableEntity
}

type faultBody struct {
	Fault struct {
		Error []struct {
			Message string `json:"Message"`
			Detail  string `json:"Detail"`
			Code    string `json:"code"`
		} `json:"Error"`
	} `json:"Fault"`
}

func parseAPIError(status int, body []byte) *APIError {
	e := &APIError{Status: status}
	var fb faultBody
	if json.Unmarshal(body, &fb) == nil && len(fb.Fault.Error) > 0 {
		first := fb.Fault.Error[0]
		e.Code, e.Message, e.Detail = first.Code, first.Message, first.Detail
	}
	return e
}

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// backoffFor is the wait before retry number attempt (0-based), honouring a
// Retry-After header (seconds) when the server sent one.
func backoffFor(attempt int, retryAfter string) time.Duration {
	if secs, err := strconv.Atoi(retryAfter); err == nil && secs > 0 {
		return min(time.Duration(secs)*time.Second, maxBackoff)
	}
	return min(baseBackoff<<attempt, maxBackoff)
}

// Request calls the accounting API for realmID. path is relative to
// /v3/company/{realm}/ (for example "customer" or "query"). body, when not nil,
// is JSON-encoded; out, when not nil, receives the decoded response. It retries
// 429 and 5xx with backoff, and returns *APIError for any other non-2xx.
// Intuit's per-call throttle or an unreachable host surface as errors after
// maxAttempts.
func (c *Client) Request(ctx context.Context, accessToken, realmID, method, path string,
	query url.Values, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("quickbooks: marshal %s body: %w", path, err)
		}
	}
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("minorversion", minorVersion)
	u := fmt.Sprintf("%s/v3/company/%s/%s?%s", c.apiBase, url.PathEscape(realmID), path, q.Encode())

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("quickbooks: build %s request: %w", path, err)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("quickbooks: %s %s: %w", method, path, ctx.Err())
			}
			lastErr = fmt.Errorf("quickbooks: %s %s: %w", method, path, err)
		} else {
			respBody, rerr := readBody(resp)
			if rerr != nil {
				return rerr
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if out == nil {
					return nil
				}
				if err := json.Unmarshal(respBody, out); err != nil {
					return fmt.Errorf("quickbooks: decode %s response: %w", path, err)
				}
				return nil
			}
			apiErr := parseAPIError(resp.StatusCode, respBody)
			if !retryable(resp.StatusCode) {
				return apiErr
			}
			lastErr = apiErr
			if attempt < maxAttempts-1 {
				if err := c.sleep(ctx, backoffFor(attempt, resp.Header.Get("Retry-After"))); err != nil {
					return err
				}
			}
			continue
		}
		if attempt < maxAttempts-1 {
			if err := c.sleep(ctx, backoffFor(attempt, "")); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("giving up after %d attempts: %w", maxAttempts, lastErr)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.wait != nil {
		return c.wait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("quickbooks: wait for retry: %w", ctx.Err())
	case <-t.C:
		return nil
	}
}

// IsUnauthorized reports whether err is a 401 from the API (expired or revoked token).
func IsUnauthorized(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized
}

// Call runs one API request for the tenant: it fetches a valid access token,
// and if QBO answers 401 (token revoked or rotated elsewhere) it forces one
// refresh and retries once. A second 401 means the connection is dead and is
// reported as ErrReauthRequired.
func (s *Service) Call(ctx context.Context, pool *pgxpool.Pool, method, path string,
	query url.Values, body, out any) error {
	token, realm, err := s.accessToken(ctx, pool, false)
	if err != nil {
		return err
	}
	err = s.client.Request(ctx, token, realm, method, path, query, body, out)
	if !IsUnauthorized(err) {
		return err
	}
	token, realm, err = s.accessToken(ctx, pool, true)
	if err != nil {
		return err
	}
	err = s.client.Request(ctx, token, realm, method, path, query, body, out)
	if IsUnauthorized(err) {
		// A token QuickBooks has just issued is refused too: the connection is dead.
		s.markLost(ctx, pool)
		return ErrReauthRequired
	}
	return err
}

// Query runs a QBO query ("select * from Customer where ...") and returns every
// row of entity (for example "Customer"), following pagination. sql must not
// contain STARTPOSITION or MAXRESULTS; Query adds them.
func (s *Service) Query(ctx context.Context, pool *pgxpool.Pool, entity, sql string) ([]json.RawMessage, error) {
	var rows []json.RawMessage
	for page := 0; page < maxQueryPages; page++ {
		q := url.Values{}
		q.Set("query", fmt.Sprintf("%s STARTPOSITION %d MAXRESULTS %d", sql, len(rows)+1, QueryPageSize))
		var resp struct {
			QueryResponse map[string]json.RawMessage `json:"QueryResponse"`
		}
		if err := s.Call(ctx, pool, http.MethodGet, "query", q, nil, &resp); err != nil {
			return nil, err
		}
		raw, ok := resp.QueryResponse[entity]
		if !ok {
			return rows, nil
		}
		var batch []json.RawMessage
		if err := json.Unmarshal(raw, &batch); err != nil {
			return nil, fmt.Errorf("quickbooks: decode %s query rows: %w", entity, err)
		}
		rows = append(rows, batch...)
		if len(batch) < QueryPageSize {
			return rows, nil
		}
	}
	return nil, fmt.Errorf("quickbooks: query for %s exceeded %d pages", entity, maxQueryPages)
}
