package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/config"
	"stonesuite-backend/services"
)

// A reset email must not hold up the response, must survive the request ending,
// must still be retried, and a shutdown must wait for it.
func TestBackgroundEmails(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-release
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)
	prev := config.AppConfig
	t.Cleanup(func() { config.AppConfig = prev })
	config.AppConfig = config.Config{NotifyURL: server.URL, NotifyAPIKey: "nk_test"}

	var emails BackgroundEmails
	var sendErr error
	requestCtx, endRequest := context.WithCancel(context.Background())
	emails.send(requestCtx, "identity-1", "test email failed", func(ctx context.Context) error {
		sendErr = services.SendPasswordResetEmail(ctx, "t", "identity-1", "a@x.com", "A", "https://x/reset")
		return sendErr
	})
	endRequest() // send has already returned while notify is still not answering

	stopped := make(chan struct{})
	go func() {
		emails.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("Stop returned while an email was still being sent")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("Stop did not return")
	}
	assert.NoError(t, sendErr)
	assert.Equal(t, int32(2), calls.Load(), "the failed attempt is retried")
}
