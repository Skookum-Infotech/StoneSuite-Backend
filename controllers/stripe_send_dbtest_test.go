//go:build dbtest

package controllers

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/authz"
	"stonesuite-backend/config"
	"stonesuite-backend/docpdf"
	"stonesuite-backend/invoice"
	"stonesuite-backend/middleware"
	"stonesuite-backend/secret"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
	"stonesuite-backend/userstore"
)

// The first "Send to Customer" happens while the invoice is still Approved. The email
// it produces must already carry the pay link.
func TestDocumentOps_Send_ApprovedInvoiceCarriesPayLink_DB(t *testing.T) {
	cp := docSendTestControlPlane(t)
	tenantDSN := docSendTestTenantDSN(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	tenant, err := cp.CreateTenant(ctx, "stripesend-test-"+suffix, "Stripe Send Test", false)
	require.NoError(t, err)
	require.NoError(t, cp.SetTenantProvisioned(ctx, tenant.ID, "stripesend-test-db", tenantDSN, 1))
	tenant, err = cp.TenantByID(ctx, tenant.ID)
	require.NoError(t, err)
	router := tenancy.NewRouter(nil)
	t.Cleanup(router.Close)
	pool, err := router.PoolFor(ctx, tenant)
	require.NoError(t, err)

	custUUID, itemUUID := seedDocSendCustomerAndItem(t, pool)
	inv, err := invoice.Create(ctx, pool, invoice.CreateInvoiceInput{
		CustomerUUID: custUUID,
		Items:        []invoice.InvoiceLineInput{{LineNumber: 1, InventoryItemUUID: itemUUID, Quantity: 1, UnitPrice: 25}},
	}, 1)
	require.NoError(t, err)
	inv, err = invoice.Transition(ctx, pool, inv.ID, "PAPV", 1)
	require.NoError(t, err)
	require.Equal(t, "APPV", inv.StatusCode)

	identityID, err := newAttachUUID()
	require.NoError(t, err)
	usr, err := userstore.CreateUser(ctx, pool, identityID, "stripesend-"+suffix+"@example.com", "Sender", "active")
	require.NoError(t, err)
	require.NoError(t, authz.SeedTenantRBAC(ctx, pool, usr.ID))

	fakeStripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"id":"plink_%s","url":"https://buy.stripe.test/pay%s","active":true}`, suffix, suffix)
	}))
	t.Cleanup(fakeStripe.Close)
	cipher, err := secret.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	keyEnc, err := cipher.Encrypt("sk_test_send")
	require.NoError(t, err)
	signerEnc, err := cipher.Encrypt("whsec_send")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM stripe_connection`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO stripe_connection (id, tenant_id, secret_key_enc, mode, webhook_secret_enc)
		VALUES (1, $1, $2, 'test', $3)`, tenant.ID, keyEnc, signerEnc)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM stripe_connection`) })

	var (
		mu     sync.Mutex
		emails strings.Builder
	)
	notifyStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		emails.Write(body)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"success":true,"data":{"notifications":[{"id":"notif-pay"}]}}`))
	}))
	t.Cleanup(notifyStub.Close)
	prevConfig := config.AppConfig
	t.Cleanup(func() { config.AppConfig = prevConfig })
	config.AppConfig = config.Config{NotifyURL: notifyStub.URL, NotifyAPIKey: "nk_dbtest_stub_secret"}

	var printed docpdf.PrintableDoc
	docOps := NewDocumentOps(map[string]DocumentLoader{
		"invoice": func(ctx context.Context, pool *pgxpool.Pool, uuid string, seller docpdf.Seller) (docpdf.PrintableDoc, DocMeta, error) {
			got, err := invoice.Get(ctx, pool, uuid)
			if err != nil {
				return docpdf.PrintableDoc{}, DocMeta{}, err
			}
			return invoice.ToPrintable(*got, seller), DocMeta{WorkflowKey: "invoice", Number: got.Number, DefaultSubject: "Your Invoice"}, nil
		},
	}, nil, nil).WithPayLinker(stripe.NewService(stripe.NewClient(stripe.Config{BaseURL: fakeStripe.URL}), cipher))
	docOps.renderPDF = func(d docpdf.PrintableDoc) ([]byte, error) {
		printed = d
		return []byte("%PDF-1.4 x"), nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/tenant/records/"+inv.ID+"/document/send",
		strings.NewReader(`{"to":["bob@buyer.example"]}`))
	req.SetPathValue("id", inv.ID)
	req = req.WithContext(context.WithValue(req.Context(), middleware.UserContextKey,
		middleware.UserContextPayload{ID: identityID, TenantID: tenant.ID}))
	rr := httptest.NewRecorder()
	tenancy.NewResolver(cp, router).Middleware(http.HandlerFunc(docOps.Send)).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "body=%s", rr.Body.String())

	want := "https://buy.stripe.test/pay" + suffix
	assert.Contains(t, printed.PayURL, want, "the attached PDF")
	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, emails.String(), want, "the email body")
}
