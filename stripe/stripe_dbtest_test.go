//go:build dbtest

package stripe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/invoice"
	"stonesuite-backend/secret"
	"stonesuite-backend/services"
)

const (
	testKey    = "sk_test_unit123"
	testTenant = "tenant-under-test"
	testSigner = "whsec_pasted_by_hand"
)

// fakeStripe stands in for api.stripe.com, keeping what it was asked to do.
type fakeStripe struct {
	mu          sync.Mutex
	srv         *httptest.Server
	refuse      bool
	nextID      int
	created     []url.Values
	deactivated []string
	webhooks    []url.Values
}

func newFakeStripe(t *testing.T) *fakeStripe {
	f := &fakeStripe{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeStripe) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Invalid API Key provided"}}`))
		return
	}
	_ = r.ParseForm()
	f.nextID++
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.Method == http.MethodPost && r.URL.Path == pathPaymentLinks:
		f.created = append(f.created, r.PostForm)
		id := fmt.Sprintf("plink_%d_%d", time.Now().UnixNano(), f.nextID)
		answer(map[string]any{"id": id, "url": "https://buy.stripe.test/" + id, "active": true})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, pathPaymentLinks+"/"):
		f.deactivated = append(f.deactivated, strings.TrimPrefix(r.URL.Path, pathPaymentLinks+"/"))
		answer(map[string]any{})
	case r.Method == http.MethodPost && r.URL.Path == pathWebhooks:
		f.webhooks = append(f.webhooks, r.PostForm)
		answer(map[string]any{"id": "we_1", "secret": "whsec_registered", "url": r.PostForm.Get("url")})
	default:
		answer(map[string]any{"data": []any{}})
	}
}

type fixture struct {
	pool   *pgxpool.Pool
	stripe *fakeStripe
	svc    *Service
	alerts *[]services.NotificationRequest
}

// newFixture gives a service pointed at a fake Stripe, with no connection yet.
func newFixture(t *testing.T, webhookBase string) fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `DELETE FROM stripe_payment_link`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM stripe_connection`)
	require.NoError(t, err)
	seedAdmin(t, pool)

	cipher, err := secret.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	fake := newFakeStripe(t)
	svc := NewService(NewClient(Config{BaseURL: fake.srv.URL, WebhookBaseURL: webhookBase}), cipher)
	alerts := &[]services.NotificationRequest{}
	svc.notify = func(_ context.Context, req services.NotificationRequest) error {
		*alerts = append(*alerts, req)
		return nil
	}
	return fixture{pool: pool, stripe: fake, svc: svc, alerts: alerts}
}

func seedAdmin(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO roles (key, name, is_system) VALUES ('super_admin', 'Super Admin', TRUE)
		ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users (identity_id, email, full_name, status)
		VALUES (gen_random_uuid(), 'stripe-admin@example.test', 'Admin', 'active') ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO user_roles (user_id, role_id)
		SELECT u.id, r.id FROM users u, roles r
		WHERE u.email = 'stripe-admin@example.test' AND r.key = 'super_admin' ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
}

// connect is a working connection with a hand-pasted signing secret.
func (f fixture) connect(t *testing.T) {
	t.Helper()
	require.NoError(t, f.svc.Connect(context.Background(), f.pool, testTenant, "",
		ConnectInput{SecretKey: testKey, WebhookSecret: testSigner}))
}

func sentInvoice(t *testing.T, pool *pgxpool.Pool, amount float64) string {
	t.Helper()
	id := approvedInvoice(t, pool, amount)
	_, err := invoice.Transition(context.Background(), pool, id, "SENT", 1)
	require.NoError(t, err)
	return id
}

// approvedInvoice is an invoice ready to be sent but not sent yet.
func approvedInvoice(t *testing.T, pool *pgxpool.Pool, amount float64) string {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var itemUUID, custUUID string
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO inventory_item (inventory_item_sku, inventory_item_name, inventory_item_unit_id, inventory_item_unit_price, inventory_item_created_by)
		VALUES ($1, 'Stripe Item', 1, $2, 1) RETURNING inventory_item_uuid`, "STRP-"+suffix, amount).Scan(&itemUUID))
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO customer (record_type, customer_name, customer_contact_email, customer_created_by)
		SELECT record_type_id, $1, 'buyer@example.test', 1 FROM lkp_record_type WHERE record_type_code = 'CUST'
		RETURNING customer_uuid`, "Stripe Customer "+suffix).Scan(&custUUID))
	inv, err := invoice.Create(ctx, pool, invoice.CreateInvoiceInput{
		CustomerUUID: custUUID,
		Items:        []invoice.InvoiceLineInput{{LineNumber: 1, InventoryItemUUID: itemUUID, Quantity: 1, UnitPrice: amount}},
	}, 1)
	require.NoError(t, err)
	inv, err = invoice.Transition(ctx, pool, inv.ID, "PAPV", 1)
	require.NoError(t, err)
	require.Equal(t, "APPV", inv.StatusCode)
	return inv.ID
}

func paidEvent(link *Link, intent string, minor int64) Event {
	return Event{ID: "evt_" + intent, Type: EventSessionCompleted, Session: Session{
		ID: "cs_" + intent, PaymentStatus: paymentStatusPaid, PaymentIntent: intent,
		AmountTotal: minor, Currency: "usd", PaymentLink: link.LinkID,
	}}
}

func invoiceState(t *testing.T, pool *pgxpool.Pool, id string) (status string, balance float64) {
	t.Helper()
	inv, err := invoice.Get(context.Background(), pool, id)
	require.NoError(t, err)
	return inv.StatusCode, inv.BalanceDue
}

func paymentCount(t *testing.T, pool *pgxpool.Pool, intent string) (n int, amount, unapplied float64) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT COUNT(*), COALESCE(SUM(payment_amount), 0), COALESCE(SUM(payment_unapplied_amount), 0)
		FROM payment WHERE payment_reference_number = $1`, intent).Scan(&n, &amount, &unapplied))
	return n, amount, unapplied
}

// paymentBooks is where a recorded payment stands: its status and what it posted.
func paymentBooks(t *testing.T, pool *pgxpool.Pool, intent string) (status string, receipts, deposits int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT rs.record_status_code,
		       (SELECT COUNT(*) FROM journal_entry j WHERE j.source_id = p.payment_uuid AND j.source_type = 'payment'),
		       (SELECT COUNT(*) FROM journal_entry j WHERE j.source_id = p.payment_uuid AND j.source_type = 'payment_deposit')
		FROM payment p JOIN lkp_record_status rs ON rs.record_status_id = p.payment_status
		WHERE p.payment_reference_number = $1`, intent).Scan(&status, &receipts, &deposits))
	return status, receipts, deposits
}

func intentID() string { return fmt.Sprintf("pi_%d", time.Now().UnixNano()) }

func TestConnect(t *testing.T) {
	ctx := context.Background()

	t.Run("a refused key saves nothing", func(t *testing.T) {
		f := newFixture(t, "https://api.example.test")
		f.stripe.refuse = true
		err := f.svc.Connect(ctx, f.pool, testTenant, "", ConnectInput{SecretKey: testKey})
		require.ErrorIs(t, err, ErrAuth)
		st, err := f.svc.Status(ctx, f.pool, testTenant)
		require.NoError(t, err)
		assert.False(t, st.Connected)
	})

	t.Run("a public server registers the webhook itself", func(t *testing.T) {
		f := newFixture(t, "https://api.example.test")
		require.NoError(t, f.svc.Connect(ctx, f.pool, testTenant, "", ConnectInput{SecretKey: testKey}))
		st, err := f.svc.Status(ctx, f.pool, testTenant)
		require.NoError(t, err)
		assert.True(t, st.Ready)
		assert.Equal(t, ModeTest, st.Mode)
		assert.Equal(t, "t123", st.KeyHint)
		require.Len(t, f.stripe.webhooks, 1)
		assert.Equal(t, "https://api.example.test/api/webhooks/stripe/"+testTenant, f.stripe.webhooks[0].Get("url"))
		assert.ElementsMatch(t, webhookEvents, f.stripe.webhooks[0]["enabled_events[]"])
		var stored string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT secret_key_enc || webhook_secret_enc FROM stripe_connection`).Scan(&stored))
		assert.NotContains(t, stored, testKey)
		assert.NotContains(t, stored, "whsec_")
	})

	t.Run("a local server waits for the signing secret before making links", func(t *testing.T) {
		f := newFixture(t, "http://localhost:8080")
		require.NoError(t, f.svc.Connect(ctx, f.pool, testTenant, "", ConnectInput{SecretKey: testKey}))
		inv := sentInvoice(t, f.pool, 100)
		link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		assert.Nil(t, link, "a payment nobody would hear about must not be offered")
		// Adding the secret alone keeps the stored key.
		require.NoError(t, f.svc.Connect(ctx, f.pool, testTenant, "", ConnectInput{WebhookSecret: testSigner}))
		link, err = f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		require.NotNil(t, link)
		assert.Empty(t, f.stripe.webhooks)
	})
}

func TestSyncInvoiceFollowsTheBalance(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "http://localhost:8080")
	f.connect(t)
	inv := sentInvoice(t, f.pool, 100)

	link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
	require.NoError(t, err)
	require.NotNil(t, link)
	require.Len(t, f.stripe.created, 1)
	form := f.stripe.created[0]
	assert.Equal(t, "10000", form.Get("line_items[0][price_data][unit_amount]"))
	assert.Equal(t, "1", form.Get("restrictions[completed_sessions][limit]"))
	assert.Equal(t, inv, form.Get("metadata["+metaInvoiceID+"]"))
	assert.Contains(t, link.URL, "prefilled_email=buyer%40example.test")

	again, err := f.svc.SyncInvoice(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.Equal(t, link.LinkID, again.LinkID)
	assert.Len(t, f.stripe.created, 1, "an unchanged balance keeps its link")

	// A part payment made some other way replaces the link.
	_, err = f.pool.Exec(ctx, `UPDATE invoice SET invoice_balance_due = 60 WHERE invoice_uuid = $1`, inv)
	require.NoError(t, err)
	shown, err := PayURL(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.Empty(t, shown, "a link for the wrong amount is never shown")
	require.NoError(t, f.svc.SyncPending(ctx, f.pool))
	assert.Contains(t, f.stripe.deactivated, link.LinkID)
	shown, err = PayURL(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.NotEmpty(t, shown)
	assert.NotEqual(t, link.URL, shown)

	_, err = invoice.Transition(ctx, f.pool, inv, "VOID", 1)
	require.NoError(t, err)
	gone, err := f.svc.SyncInvoice(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.Nil(t, gone)
	shown, err = PayURL(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.Empty(t, shown)
	assert.Len(t, f.stripe.deactivated, 2)
}

// "Send to Customer" emails an approved invoice and only then marks it Sent, so the
// link has to exist, and survive, before that.
func TestAnApprovedInvoiceBeingSent(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "http://localhost:8080")
	f.connect(t)
	inv := approvedInvoice(t, f.pool, 100)

	require.NoError(t, f.svc.SyncPending(ctx, f.pool))
	shown, err := PayURL(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.Empty(t, shown, "nothing is made for an invoice nobody has sent")

	sent, err := f.svc.SendURL(ctx, f.pool, inv)
	require.NoError(t, err)
	require.NotEmpty(t, sent)

	require.NoError(t, f.svc.SyncPending(ctx, f.pool))
	link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
	require.NoError(t, err)
	require.NotNil(t, link, "an emailed link is not retired")
	assert.Equal(t, sent, link.URL)
	assert.Empty(t, f.stripe.deactivated)
	shown, err = PayURL(ctx, f.pool, inv)
	require.NoError(t, err)
	assert.Equal(t, sent, shown)

	// The customer pays while the invoice is still only Approved (the status move failed).
	intent := intentID()
	_, err = f.svc.HandleEvent(ctx, f.pool, paidEvent(link, intent, 10000))
	require.NoError(t, err)
	status, balance := invoiceState(t, f.pool, inv)
	assert.Equal(t, "PAID", status)
	assert.Zero(t, balance)
	_, _, unapplied := paymentCount(t, f.pool, intent)
	assert.Zero(t, unapplied)
}

func TestHandleEvent(t *testing.T) {
	ctx := context.Background()

	t.Run("a payment settles the invoice once", func(t *testing.T) {
		f := newFixture(t, "http://localhost:8080")
		f.connect(t)
		inv := sentInvoice(t, f.pool, 100)
		link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		intent := intentID()

		first, err := f.svc.HandleEvent(ctx, f.pool, paidEvent(link, intent, 10000))
		require.NoError(t, err)
		assert.True(t, first.Recorded)
		status, balance := invoiceState(t, f.pool, inv)
		assert.Equal(t, "PAID", status)
		assert.Zero(t, balance)

		replay, err := f.svc.HandleEvent(ctx, f.pool, paidEvent(link, intent, 10000))
		require.NoError(t, err)
		assert.False(t, replay.Recorded)
		n, amount, unapplied := paymentCount(t, f.pool, intent)
		assert.Equal(t, 1, n)
		assert.Equal(t, 100.0, amount)
		assert.Zero(t, unapplied)
		assert.Empty(t, *f.alerts)
		// Collected money needs no banking step by hand.
		code, receipts, deposits := paymentBooks(t, f.pool, intent)
		assert.Equal(t, "DEPO", code)
		assert.Equal(t, 1, receipts, "receipt posted once")
		assert.Equal(t, 1, deposits, "deposit posted once")
	})

	t.Run("money beyond the balance is kept unapplied and flagged", func(t *testing.T) {
		f := newFixture(t, "http://localhost:8080")
		f.connect(t)
		inv := sentInvoice(t, f.pool, 100)
		link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		intent := intentID()

		_, err = f.svc.HandleEvent(ctx, f.pool, paidEvent(link, intent, 15000))
		require.NoError(t, err)
		status, _ := invoiceState(t, f.pool, inv)
		assert.Equal(t, "PAID", status)
		_, amount, unapplied := paymentCount(t, f.pool, intent)
		assert.Equal(t, 150.0, amount)
		assert.Equal(t, 50.0, unapplied)
		require.Len(t, *f.alerts, 1)
		assert.Equal(t, eventPayment, (*f.alerts)[0].EventType)
	})

	t.Run("a payment on a voided invoice is still recorded", func(t *testing.T) {
		f := newFixture(t, "http://localhost:8080")
		f.connect(t)
		inv := sentInvoice(t, f.pool, 100)
		link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		_, err = invoice.Transition(ctx, f.pool, inv, "VOID", 1)
		require.NoError(t, err)
		intent := intentID()

		got, err := f.svc.HandleEvent(ctx, f.pool, paidEvent(link, intent, 10000))
		require.NoError(t, err)
		assert.True(t, got.Recorded)
		status, _ := invoiceState(t, f.pool, inv)
		assert.Equal(t, "VOID", status)
		_, _, unapplied := paymentCount(t, f.pool, intent)
		assert.Equal(t, 100.0, unapplied)
		assert.Len(t, *f.alerts, 1)
	})

	t.Run("other sales and the other mode are ignored", func(t *testing.T) {
		f := newFixture(t, "http://localhost:8080")
		f.connect(t)
		inv := sentInvoice(t, f.pool, 100)
		link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)

		other := paidEvent(&Link{LinkID: "plink_not_ours"}, intentID(), 10000)
		got, err := f.svc.HandleEvent(ctx, f.pool, other)
		require.NoError(t, err)
		assert.Equal(t, Receipt{}, got)

		live := paidEvent(link, intentID(), 10000)
		live.Livemode = true
		got, err = f.svc.HandleEvent(ctx, f.pool, live)
		require.NoError(t, err)
		assert.Equal(t, Receipt{}, got)
		status, _ := invoiceState(t, f.pool, inv)
		assert.Equal(t, "SENT", status)
	})

	t.Run("a failed bank debit frees the invoice for a new link", func(t *testing.T) {
		f := newFixture(t, "http://localhost:8080")
		f.connect(t)
		inv := sentInvoice(t, f.pool, 100)
		link, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		ev := paidEvent(link, intentID(), 10000)
		ev.Type, ev.Session.PaymentStatus = EventAsyncFailed, "unpaid"

		got, err := f.svc.HandleEvent(ctx, f.pool, ev)
		require.NoError(t, err)
		assert.False(t, got.Recorded)
		fresh, err := f.svc.SyncInvoice(ctx, f.pool, inv)
		require.NoError(t, err)
		assert.NotEqual(t, link.LinkID, fresh.LinkID)
	})
}

func TestRefusedKeyIsRecordedAndAlertedOnce(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "http://localhost:8080")
	f.connect(t)
	inv := sentInvoice(t, f.pool, 100)
	f.stripe.refuse = true

	_, err := f.svc.SyncInvoice(ctx, f.pool, inv)
	require.ErrorIs(t, err, ErrAuth)
	_, err = f.svc.SyncInvoice(ctx, f.pool, inv)
	require.NoError(t, err, "no further calls once the key is known bad")

	st, err := f.svc.Status(ctx, f.pool, testTenant)
	require.NoError(t, err)
	assert.Equal(t, StateAuthError, st.State)
	assert.False(t, st.Ready)
	require.Len(t, *f.alerts, 1)
	assert.Equal(t, eventAuthError, (*f.alerts)[0].EventType)
	assert.NotEmpty(t, (*f.alerts)[0].Recipients)
}

func TestVerifyWebhookUsesTheTenantSecret(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, "http://localhost:8080")
	body := []byte(`{"id":"evt_1","type":"checkout.session.completed"}`)
	now := time.Now()
	header := fmt.Sprintf("t=%d,v1=%s", now.Unix(), sign(testSigner, now, body))

	require.ErrorIs(t, f.svc.VerifyWebhook(ctx, f.pool, body, header), ErrNotConnected)
	f.connect(t)
	require.NoError(t, f.svc.VerifyWebhook(ctx, f.pool, body, header))
	bad := fmt.Sprintf("t=%d,v1=%s", now.Unix(), sign("whsec_someone_else", now, body))
	require.ErrorIs(t, f.svc.VerifyWebhook(ctx, f.pool, body, bad), ErrBadSignature)
}
