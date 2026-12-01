package quickbooks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noWait(_ context.Context, _ time.Duration) error { return nil }

func TestBackoffFor(t *testing.T) {
	tests := []struct {
		name       string
		attempt    int
		retryAfter string
		want       time.Duration
	}{
		{"first retry", 0, "", baseBackoff},
		{"doubles", 2, "", 4 * baseBackoff},
		{"capped", 20, "", maxBackoff},
		{"retry-after wins", 0, "3", 3 * time.Second},
		{"retry-after capped", 0, "9999", maxBackoff},
		{"junk retry-after ignored", 1, "soon", 2 * baseBackoff},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, backoffFor(tt.attempt, tt.retryAfter))
		})
	}
}

func TestParseAPIError(t *testing.T) {
	body := []byte(`{"Fault":{"Error":[{"Message":"Duplicate Name Exists Error","Detail":"The name is already used","code":"6240"}],"type":"ValidationFault"}}`)
	e := parseAPIError(http.StatusBadRequest, body)
	assert.Equal(t, "6240", e.Code)
	assert.Equal(t, "Duplicate Name Exists Error", e.Message)
	assert.True(t, e.IsValidation())
	assert.Contains(t, e.Error(), "6240")

	plain := parseAPIError(http.StatusInternalServerError, []byte("not json"))
	assert.Equal(t, http.StatusInternalServerError, plain.Status)
	assert.False(t, plain.IsValidation())
}

func TestRequestRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v3/company/9/customer", r.URL.Path)
		assert.Equal(t, minorVersion, r.URL.Query().Get("minorversion"))
		assert.Equal(t, "abc", r.URL.Query().Get("requestid"))
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"Customer":{"Id":"55"}}`))
	})
	c.wait = noWait
	var out struct {
		Customer struct {
			ID string `json:"Id"`
		} `json:"Customer"`
	}
	q := map[string][]string{"requestid": {"abc"}}
	require.NoError(t, c.Request(context.Background(), "tok", "9", http.MethodPost, "customer", q, map[string]string{"DisplayName": "X"}, &out))
	assert.Equal(t, "55", out.Customer.ID)
	assert.EqualValues(t, 3, calls.Load())
}

func TestRequestGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	})
	c.wait = noWait
	err := c.Request(context.Background(), "tok", "9", http.MethodGet, "query", nil, nil, nil)
	require.Error(t, err)
	var ae *APIError
	assert.True(t, errors.As(err, &ae))
	assert.Equal(t, http.StatusTooManyRequests, ae.Status)
	assert.EqualValues(t, maxAttempts, calls.Load())
}

func TestRequestDoesNotRetryValidationOrAuthErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound} {
		var calls atomic.Int32
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(status)
		})
		c.wait = noWait
		err := c.Request(context.Background(), "tok", "9", http.MethodGet, "customer/1", nil, nil, nil)
		var ae *APIError
		require.True(t, errors.As(err, &ae), "status %d", status)
		assert.Equal(t, status, ae.Status)
		assert.EqualValues(t, 1, calls.Load(), "status %d must not retry", status)
		assert.Equal(t, status == http.StatusUnauthorized, IsUnauthorized(err))
	}
}

func TestRequestStopsWhenContextCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(Config{ClientID: "a", ClientSecret: "b", RedirectURI: "c"})
	c.apiBase = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	c.wait = func(context.Context, time.Duration) error { cancel(); return ctx.Err() }
	err := c.Request(ctx, "tok", "9", http.MethodGet, "query", nil, nil, nil)
	assert.ErrorIs(t, err, context.Canceled)
}
