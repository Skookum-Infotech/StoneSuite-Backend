//go:build dbtest

package ramp

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTenant = "tenant-1"

// fakeHooks is Ramp's webhook subscriptions, held in memory by fakeRamp.
type fakeHooks struct {
	subs       map[string]*subscription
	challenges map[string]string // subscription id -> the challenge Ramp sent
	// onCreate runs before the create is answered, as Ramp's challenge may arrive then.
	onCreate func(challenge string)
}

// serveWebhooks answers /webhooks calls. The caller holds f.mu.
func (f *fakeRamp) serveWebhooks(w http.ResponseWriter, r *http.Request, path string) {
	h := &f.hooks
	if h.subs == nil {
		h.subs, h.challenges = map[string]*subscription{}, map[string]string{}
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	rest := strings.Trim(strings.TrimPrefix(path, "/webhooks"), "/")
	switch {
	case rest == "" && r.Method == http.MethodGet:
		out := []subscription{}
		for _, s := range h.subs {
			out = append(out, subscription{ID: s.ID, EndpointURL: s.EndpointURL, Status: s.Status})
		}
		reply(out)
	case rest == "" && r.Method == http.MethodPost:
		var in subscriptionCreate
		_ = json.NewDecoder(r.Body).Decode(&in)
		sub := &subscription{ID: f.id("wh"), EndpointURL: in.EndpointURL, EventTypes: in.EventTypes,
			Status: "pending_verification", Secret: f.id("secret")}
		h.subs[sub.ID] = sub
		h.challenges[sub.ID] = f.id("ramp_challenge")
		if h.onCreate != nil {
			h.onCreate(h.challenges[sub.ID])
		}
		reply(sub)
	case strings.HasSuffix(rest, "/verify"):
		id := strings.TrimSuffix(rest, "/verify")
		var in struct {
			Challenge string `json:"challenge"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		sub := h.subs[id]
		if sub == nil || in.Challenge == "" || in.Challenge != h.challenges[id] {
			w.WriteHeader(http.StatusBadRequest)
			reply(map[string]any{"error": "invalid challenge"})
			return
		}
		sub.Status = "active"
		reply(map[string]any{"success": true})
	case r.Method == http.MethodDelete:
		if h.subs[rest] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(h.subs, rest)
		reply(map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// withWebhookBase points the service at a public address.
func (e *env) withWebhookBase(base string) {
	e.svc.client.cfg.WebhookBaseURL = base
}

func (e *env) onlySub() *subscription {
	e.t.Helper()
	e.ramp.mu.Lock()
	defer e.ramp.mu.Unlock()
	require.Len(e.t, e.ramp.hooks.subs, 1)
	for _, s := range e.ramp.hooks.subs {
		return s
	}
	return nil
}

func (e *env) challengeOf(id string) string {
	e.ramp.mu.Lock()
	defer e.ramp.mu.Unlock()
	return e.ramp.hooks.challenges[id]
}

func (e *env) subCount() int {
	e.ramp.mu.Lock()
	defer e.ramp.mu.Unlock()
	return len(e.ramp.hooks.subs)
}

func TestWebhookIsSetUpAndVerified(t *testing.T) {
	e := newEnv(t)
	e.withWebhookBase("https://ss.example.test")

	st, err := e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	assert.Equal(t, WebhookPending, st.State)
	sub := e.onlySub()
	assert.Equal(t, "https://ss.example.test/api/webhooks/ramp/"+testTenant, sub.EndpointURL)
	assert.ElementsMatch(t, webhookEvents, sub.EventTypes)

	// Ramp's challenge arrives afterwards and is handed back.
	require.NoError(t, e.svc.HandleVerification(e.ctx, e.pool, e.challengeOf(sub.ID)))
	assert.Equal(t, "active", e.onlySub().Status)
	status, err := e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Equal(t, WebhookActive, status.Webhook.State)

	// A stray challenge afterwards changes nothing.
	require.NoError(t, e.svc.HandleVerification(e.ctx, e.pool, "someone-elses-challenge"))
	status, err = e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Equal(t, WebhookActive, status.Webhook.State)

	// Setting it up again replaces the subscription instead of adding a second one.
	_, err = e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	assert.NotEqual(t, sub.ID, e.onlySub().ID)
}

func TestChallengeBeforeTheCreateIsAnswered(t *testing.T) {
	e := newEnv(t)
	e.withWebhookBase("https://ss.example.test")
	e.ramp.hooks.onCreate = func(challenge string) {
		// The fake holds its lock: this must not call Ramp, and does not, as the
		// subscription id is not known yet.
		require.NoError(t, e.svc.HandleVerification(e.ctx, e.pool, challenge))
	}
	st, err := e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	assert.Equal(t, WebhookActive, st.State, "the waiting challenge is sent once the id is known")
	assert.Equal(t, "active", e.onlySub().Status)
}

func TestAWrongChallengeLeavesTheWebhookFailed(t *testing.T) {
	e := newEnv(t)
	e.withWebhookBase("https://ss.example.test")
	_, err := e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	assert.Error(t, e.svc.HandleVerification(e.ctx, e.pool, "not-the-challenge"))
	st, err := e.svc.webhookStatus(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Equal(t, WebhookFailed, st.State)
	assert.Contains(t, st.Message, "verification")
}

func TestNoWebhookWithoutAPublicAddress(t *testing.T) {
	e := newEnv(t)
	e.withWebhookBase("http://localhost:8080")
	st, err := e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	assert.Equal(t, WebhookUnavailable, st.State)
	assert.Zero(t, e.subCount())
}

func TestDisconnectDeletesTheWebhook(t *testing.T) {
	e := newEnv(t)
	e.withWebhookBase("https://ss.example.test")
	_, err := e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	require.Equal(t, 1, e.subCount())
	_, err = e.svc.Disconnect(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Zero(t, e.subCount())
}

func TestASignedEventBringsTheRampBillIn(t *testing.T) {
	e := newEnv(t)
	e.withWebhookBase("https://ss.example.test")
	_, err := e.svc.SetUpWebhook(e.ctx, e.pool, testTenant)
	require.NoError(t, err)
	secret := e.onlySub().Secret

	rb := e.rampBillOf(unique("Webhook Vendor "), "", "PENDING")
	body := []byte(fmt.Sprintf(`{"id":%q,"type":"bills.created","business_id":"biz","object":{"id":%q}}`, unique("evt_"), rb.ID))
	signature := hex.EncodeToString(sign(secret, body))

	assert.ErrorIs(t, e.svc.VerifyWebhook(e.ctx, e.pool, body, hex.EncodeToString(sign("other", body))), ErrBadSignature)
	require.NoError(t, e.svc.VerifyWebhook(e.ctx, e.pool, body, signature))

	event, err := ParseWebhook(body)
	require.NoError(t, err)
	queued, err := e.svc.QueueWebhookEvent(e.ctx, e.pool, event)
	require.NoError(t, err)
	assert.True(t, queued)
	again, err := e.svc.QueueWebhookEvent(e.ctx, e.pool, event)
	require.NoError(t, err)
	assert.False(t, again, "Ramp's retry of the same event is not queued twice")
	other := event
	other.ID, other.BusinessID = unique("evt_"), "another-business"
	foreign, err := e.svc.QueueWebhookEvent(e.ctx, e.pool, other)
	require.NoError(t, err)
	assert.False(t, foreign, "an event for another Ramp business is ignored")

	res, err := e.svc.DrainWebhookEvents(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Imported)
	_, linked, err := findBillLink(e.ctx, e.pool, "ramp_bill_id", rb.ID)
	require.NoError(t, err)
	assert.True(t, linked)

	waiting, err := pendingEvents(e.ctx, e.pool)
	require.NoError(t, err)
	assert.False(t, waiting, "the event is handled")
	st, err := e.svc.webhookStatus(e.ctx, e.pool)
	require.NoError(t, err)
	assert.NotNil(t, st.LastEventAt)

	// Nothing waiting: a second drain does not call Ramp's bill list at all.
	res, err = e.svc.DrainWebhookEvents(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Zero(t, res.Imported+res.Checked)
}

func TestEventsWaitWhileAutomaticSyncIsOff(t *testing.T) {
	e := newEnv(t)
	e.exec(`UPDATE ramp_connection SET auto_sync = FALSE`)
	queued, err := e.svc.QueueWebhookEvent(e.ctx, e.pool, WebhookEvent{ID: unique("evt_"), Type: "bills.paid", BusinessID: "biz"})
	require.NoError(t, err)
	require.True(t, queued)
	_, err = e.svc.DrainWebhookEvents(e.ctx, e.pool)
	require.NoError(t, err)
	waiting, err := pendingEvents(e.ctx, e.pool)
	require.NoError(t, err)
	assert.True(t, waiting, "left for Sync now")
	e.sync()
	waiting, err = pendingEvents(e.ctx, e.pool)
	require.NoError(t, err)
	assert.False(t, waiting, "Sync now's pull covers it")
}

func TestABillAnEventNamesIsReadFirst(t *testing.T) {
	e := newEnv(t)
	e.exec(`INSERT INTO ramp_bill_link (local_id, origin, ramp_bill_id) VALUES ('a', 'ramp', 'ramp-a'), ('z', 'ramp', 'ramp-z')`)
	_, err := e.svc.QueueWebhookEvent(e.ctx, e.pool, WebhookEvent{ID: unique("evt_"), Type: "bills.paid",
		Object: struct {
			ID string `json:"id"`
		}{ID: "ramp-z"}})
	require.NoError(t, err)
	links, err := openBillLinks(e.ctx, e.pool, 1)
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "z", links[0].LocalID)
}
