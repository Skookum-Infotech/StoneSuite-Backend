package services

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/config"
)

// notifyStub answers each create call with the next status (repeating the last)
// and records the idempotency key every call carried.
type notifyStub struct {
	mu       sync.Mutex
	statuses []int
	keys     []string
}

func (s *notifyStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var body NotificationRequest
	_ = json.NewDecoder(r.Body).Decode(&body)
	status := s.statuses[min(len(s.keys), len(s.statuses)-1)]
	s.keys = append(s.keys, body.IdempotencyKey)
	if status == 0 { // drop the connection without answering
		panic(http.ErrAbortHandler)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"data":{"notifications":[{"id":"n-1"}]}}`))
}

func startNotifyStub(t *testing.T, statuses ...int) *notifyStub {
	t.Helper()
	stub := &notifyStub{statuses: statuses}
	server := httptest.NewServer(stub)
	t.Cleanup(server.Close)
	prev := config.AppConfig
	t.Cleanup(func() { config.AppConfig = prev })
	config.AppConfig = config.Config{NotifyURL: server.URL, NotifyAPIKey: "nk_test"}
	return stub
}

func fastRetryPolicy() retryPolicy {
	return retryPolicy{waits: []time.Duration{time.Millisecond, time.Millisecond}, total: 10 * time.Second}
}

func TestSendWithRetry(t *testing.T) {
	const ok = http.StatusCreated
	tests := []struct {
		name         string
		statuses     []int
		wantAttempts int
		wantErr      bool
	}{
		{"succeeds first time", []int{ok}, 1, false},
		{"succeeds after a 503", []int{503, ok}, 2, false},
		{"succeeds after a 429", []int{429, ok}, 2, false},
		{"succeeds after a dropped connection", []int{0, ok}, 2, false},
		{"gives up after the last retry", []int{503}, 3, true},
		{"does not retry a 400", []int{400, ok}, 1, true},
		{"does not retry a 401", []int{401, ok}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := startNotifyStub(t, tt.statuses...)
			res, err := sendWithRetry(context.Background(), NotificationRequest{Title: "T", EventType: "e"}, fastRetryPolicy())
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, []string{"n-1"}, res.NotificationIDs)
			}
			require.Len(t, stub.keys, tt.wantAttempts)
			assert.NotEmpty(t, stub.keys[0])
			for _, k := range stub.keys {
				assert.Equal(t, stub.keys[0], k, "every attempt carries the same key")
			}
		})
	}
}

func TestSendWithRetry_IdempotencyKey(t *testing.T) {
	t.Run("keeps the caller's key", func(t *testing.T) {
		stub := startNotifyStub(t, 503, http.StatusCreated)
		_, err := sendWithRetry(context.Background(), NotificationRequest{Title: "T", IdempotencyKey: "mine"}, fastRetryPolicy())
		require.NoError(t, err)
		assert.Equal(t, []string{"mine", "mine"}, stub.keys)
	})
	t.Run("a new email gets a new key", func(t *testing.T) {
		stub := startNotifyStub(t, http.StatusCreated)
		for range 2 {
			_, err := sendWithRetry(context.Background(), NotificationRequest{Title: "T"}, fastRetryPolicy())
			require.NoError(t, err)
		}
		assert.NotEqual(t, stub.keys[0], stub.keys[1])
	})
}

func TestSendWithRetry_StaysInsideItsTimeLimits(t *testing.T) {
	t.Run("stops when the total runs out", func(t *testing.T) {
		stub := startNotifyStub(t, 503)
		p := retryPolicy{waits: []time.Duration{time.Hour}, total: 5 * time.Second}
		start := time.Now()
		_, err := sendWithRetry(context.Background(), NotificationRequest{Title: "T"}, p)
		require.Error(t, err)
		assert.Len(t, stub.keys, 1)
		assert.Less(t, time.Since(start), 5*time.Second, "must not wait for a retry it has no time to make")
	})
	t.Run("one attempt when the request is nearly out of time", func(t *testing.T) {
		stub := startNotifyStub(t, 503, http.StatusCreated)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		p := fastRetryPolicy()
		p.minTimeLeft = time.Minute
		_, err := sendWithRetry(ctx, NotificationRequest{Title: "T"}, p)
		require.Error(t, err)
		assert.Len(t, stub.keys, 1)
	})
	t.Run("the production policy fits under a minute", func(t *testing.T) {
		assert.Less(t, emailRetryPolicy().total, time.Minute)
	})
}

// The automation engine sends through SendNotificationWithResult and does its
// own retrying, so that function must never repeat a call.
func TestSendNotificationWithResult_MakesOneAttempt(t *testing.T) {
	stub := startNotifyStub(t, 503, http.StatusCreated)
	_, err := SendNotificationWithResult(context.Background(), NotificationRequest{Title: "T", IdempotencyKey: "k"})
	require.Error(t, err)
	assert.Equal(t, []string{"k"}, stub.keys)
}

func TestSendNotification_RetriesAtProductionSettings(t *testing.T) {
	stub := startNotifyStub(t, 503, http.StatusCreated)
	require.NoError(t, SendNotification(context.Background(), NotificationRequest{Title: "T"}))
	assert.Len(t, stub.keys, 2)
}

// Only the retrying path gives an email a key its caller didn't set, so the key
// shows which path each email takes without waiting for real retries.
func TestEmails_UseTheRetryingPath(t *testing.T) {
	ctx := context.Background()
	tests := map[string]func() error{
		"password reset": func() error { return SendPasswordResetEmail(ctx, "t", "i", "a@x.com", "A", "https://x/reset") },
		"sign-in code":   func() error { return SendSignInCodeEmail(ctx, "t", "i", "a@x.com", "A", "123456", 10) },
		"onboarding invite": func() error {
			return SendOnboardingInviteEmail(ctx, "t", "i", "a@x.com", "A", "https://x/invite")
		},
		"user invite": func() error {
			return SendUserInviteEmail(ctx, "t", "i", "actor", "a@x.com", "A", "W", "https://x/invite")
		},
		"portal invite": func() error {
			return SendPortalInviteEmail(ctx, "t", "i", "actor", "/x", "a@x.com", "A", "W", "https://x/invite", 24)
		},
		"customer portal invite": func() error {
			return SendCustomerPortalInviteEmail(ctx, "t", "1", "actor", "/x", "a@x.com", "A", "W", "https://x/invite")
		},
	}
	for name, send := range tests {
		t.Run(name, func(t *testing.T) {
			stub := startNotifyStub(t, http.StatusCreated)
			require.NoError(t, send())
			require.Len(t, stub.keys, 1)
			assert.NotEmpty(t, stub.keys[0])
		})
	}
}

func TestNotifyLogAttrs_NoRecipientLinkOrCode(t *testing.T) {
	startNotifyStub(t, 400)
	req := buildSignInCodeNotification("tenant", "identity", "secret@x.com", "Sam", "987654", false, 10)
	req.Link = "https://x/secret-link"
	_, err := SendNotificationWithResult(context.Background(), req)
	require.Error(t, err)
	logged, jsonErr := json.Marshal(notifyLogAttrs(req, 1, err))
	require.NoError(t, jsonErr)
	for _, secret := range []string{"secret@x.com", "987654", "secret-link"} {
		assert.NotContains(t, string(logged), secret)
	}
	assert.Contains(t, string(logged), "400")
}
