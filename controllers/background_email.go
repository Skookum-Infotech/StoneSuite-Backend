package controllers

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"stonesuite-backend/safego"
)

// backgroundEmailTimeout bounds one background send. Keep it well above the
// email retry policy's minimum time left, or the send is never retried.
const backgroundEmailTimeout = 2 * time.Minute

// BackgroundEmails sends emails after the request has been answered. A page
// that must not reveal whether an address has an account uses it: waiting for
// the send makes a registered address answer more slowly than an unknown one,
// by many seconds when the send is being retried. The zero value is ready.
type BackgroundEmails struct {
	wg sync.WaitGroup
}

// send runs fn on its own goroutine, keeping ctx's values but not its
// cancellation, and logs a failure under failureMsg.
func (b *BackgroundEmails) send(ctx context.Context, identityID, failureMsg string, fn func(context.Context) error) {
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backgroundEmailTimeout)
	b.wg.Add(1)
	safego.Go(sendCtx, "email.background", func() {
		defer b.wg.Done()
		defer cancel()
		if err := fn(sendCtx); err != nil {
			slog.WarnContext(sendCtx, failureMsg, "identity", identityID, "error", err)
		}
	})
}

// Stop waits for the sends still in progress, so a shutdown doesn't drop them.
func (b *BackgroundEmails) Stop() {
	b.wg.Wait()
}
