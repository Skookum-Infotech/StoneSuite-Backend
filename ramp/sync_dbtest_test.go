//go:build dbtest

package ramp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/secret"
	"stonesuite-backend/vendorbill"
	"stonesuite-backend/vendorpayment"
	"stonesuite-backend/vendors"
)

// fakeRamp is a Ramp business held in memory.
type fakeRamp struct {
	mu      sync.Mutex
	next    int
	vendors map[string]*rampVendor
	bills   map[string]*rampBill
	drafts  map[string]draftBill
	broken  bool // reading one bill fails

	users   []rampUser
	noUsers bool              // listing users is forbidden
	owners  map[string]string // vendor id -> the owner it was made with

	hooks fakeHooks // webhook subscriptions (webhook_dbtest_test.go)
}

func (f *fakeRamp) id(kind string) string {
	f.next++
	return fmt.Sprintf("%s-%d-%d", kind, f.next, time.Now().UnixNano())
}

func (f *fakeRamp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, apiPrefix)
	q := r.URL.Query()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	list := func(data any) { reply(map[string]any{"data": data, "page": map[string]any{}}) }
	switch {
	case strings.HasPrefix(path, "/webhooks"):
		f.serveWebhooks(w, r, path)
	case path == "/vendors" && r.Method == http.MethodGet:
		out := []*rampVendor{}
		for _, v := range f.vendors {
			if (q.Get("external_vendor_id") != "" && v.ExternalID == q.Get("external_vendor_id")) || (q.Get("name") != "" && v.Name == q.Get("name")) {
				out = append(out, v)
			}
		}
		list(out)
	case path == "/vendors":
		var in struct {
			Name       string          `json:"name"`
			ExternalID string          `json:"external_vendor_id"`
			Contact    json.RawMessage `json:"business_vendor_contacts"`
			State      string          `json:"state"`
			OwnerID    string          `json:"vendor_owner_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		// Like Ramp, take the contact as one object only.
		var contact struct {
			Email string `json:"email"`
		}
		if json.Unmarshal(in.Contact, &contact) != nil || contact.Email == "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			reply(map[string]any{"error": "business_vendor_contacts: Invalid input type."})
			return
		}
		v := &rampVendor{ID: f.id("v"), Name: in.Name, ExternalID: in.ExternalID, IsActive: true, State: in.State}
		f.vendors[v.ID] = v
		f.owners[v.ID] = in.OwnerID
		reply(v)
	case strings.HasPrefix(path, "/vendors/"):
		v := f.vendors[strings.TrimPrefix(path, "/vendors/")]
		if v == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPatch {
			var in vendorPatch
			_ = json.NewDecoder(r.Body).Decode(&in)
			v.State = in.State
		}
		reply(v)
	case path == "/users":
		if f.noUsers {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		list(f.users)
	case path == "/bills/drafts" && r.Method == http.MethodGet:
		list([]any{})
	case path == "/bills/drafts":
		var in draftBill
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := f.id("d")
		f.drafts[id] = in
		reply(map[string]any{"id": id})
	case path == "/bills":
		out := []*rampBill{}
		for _, b := range f.bills {
			switch {
			case q.Get("draft_bill_id") != "":
				if b.DraftBillID == q.Get("draft_bill_id") {
					out = append(out, b)
				}
			case q.Get("vendor_id") != "":
				if b.Vendor.ID == q.Get("vendor_id") && b.InvoiceNumber == q.Get("invoice_number") {
					out = append(out, b)
				}
			default:
				out = append(out, b)
			}
		}
		list(out)
	case strings.HasPrefix(path, "/bills/") && f.broken:
		w.WriteHeader(http.StatusInternalServerError)
	case strings.HasPrefix(path, "/bills/"):
		if b := f.bills[strings.TrimPrefix(path, "/bills/")]; b != nil {
			reply(b)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type env struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	ramp *fakeRamp
	svc  *Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cipher, err := secret.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	token, err := cipher.Encrypt("tok")
	require.NoError(t, err)
	fake := &fakeRamp{vendors: map[string]*rampVendor{}, bills: map[string]*rampBill{}, drafts: map[string]draftBill{},
		owners: map[string]string{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client := NewClient(Config{ClientID: "id", ClientSecret: "secret", RedirectURI: "http://localhost/cb"})
	client.base = server.URL
	e := &env{t: t, ctx: ctx, pool: pool, ramp: fake, svc: NewService(client, cipher)}
	for _, table := range []string{"ramp_connection", "ramp_business", "ramp_vendor_link", "ramp_bill_link", "ramp_sync_log",
		"ramp_webhook_event"} {
		e.exec(`DELETE FROM ` + table)
	}
	// Every test makes its own vendors and bills (approvedBill, rampBillOf); none is
	// meant to outlive its test. Without this, a bill a test leaves deliberately
	// unsynced (a missing email or vendor state) stays "approved" forever, and the
	// next test's own sync sweeps it in too, inflating that test's Failed/Created
	// counts depending on table scan order. CASCADE also clears whatever
	// vendor_bill_item, vendor_bill_approval and similar rows point at them.
	e.exec(`TRUNCATE vendor, vendor_bill CASCADE`)
	e.exec(`INSERT INTO ramp_business (id, business_id, first_connected_at) VALUES (1, 'biz', NOW())`)
	e.exec(`INSERT INTO ramp_connection (id, business_id, entity_id, currency, access_token_enc, refresh_token_enc, access_expires_at)
		VALUES (1, 'biz', 'ent', 'USD', $1, $1, NOW() + INTERVAL '1 hour')`, token)
	return e
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, sql, args...)
	require.NoError(e.t, err)
}

func (e *env) sync() SyncResult {
	e.t.Helper()
	res, err := e.svc.SyncAll(e.ctx, e.pool)
	require.NoError(e.t, err)
	if res.Failed > 0 {
		entries, err := RecentLog(e.ctx, e.pool, 10)
		require.NoError(e.t, err)
		for _, entry := range entries {
			e.t.Logf("sync log: %s %s %s", entry.ObjectType, entry.Status, entry.Message)
		}
	}
	return res
}

func unique(prefix string) string { return prefix + strconv.FormatInt(time.Now().UnixNano(), 36) }

// approvedBill is a StoneSuite bill of 100.00, approved (no approver is configured).
func (e *env) approvedBill(email string) (billUUID string) {
	e.t.Helper()
	var in vendors.CreateVendorInput
	in.VendorType, in.LegalName, in.Email = "Organization", unique("RampTest Vendor "), email
	tx, err := e.pool.Begin(e.ctx)
	require.NoError(e.t, err)
	vendorUUID, err := vendors.CreateTx(e.ctx, tx, in, 1)
	require.NoError(e.t, err)
	require.NoError(e.t, tx.Commit(e.ctx))
	var bill vendorbill.CreateVendorBillInput
	bill.VendorUUID, bill.VendorInvoiceNumber = vendorUUID, unique("INV-")
	bill.Items = []vendorbill.LineInput{{LineNumber: 1, Description: "Slab", Quantity: 2, UnitPrice: 50}}
	created, err := vendorbill.Create(e.ctx, e.pool, bill, 1)
	require.NoError(e.t, err)
	moved, err := vendorbill.Transition(e.ctx, e.pool, created.ID, "PAPV", 1)
	require.NoError(e.t, err)
	require.Equal(e.t, "APPV", moved.StatusCode)
	return created.ID
}

func (e *env) bill(uuid string) *vendorbill.VendorBill {
	e.t.Helper()
	b, err := vendorbill.Get(e.ctx, e.pool, uuid)
	require.NoError(e.t, err)
	return b
}

func (e *env) link(uuid string) billLink {
	e.t.Helper()
	l, ok, err := findBillLink(e.ctx, e.pool, "local_id", uuid)
	require.NoError(e.t, err)
	require.True(e.t, ok)
	return l
}

func (e *env) paymentStatus(id string) string {
	e.t.Helper()
	p, err := vendorpayment.Get(e.ctx, e.pool, id)
	require.NoError(e.t, err)
	return p.StatusCode
}

// rampBillOf adds a bill to Ramp for 100.00.
func (e *env) rampBillOf(vendorName, draftID, approval string) *rampBill {
	e.ramp.mu.Lock()
	defer e.ramp.mu.Unlock()
	var vendorID string
	for _, v := range e.ramp.vendors {
		if v.Name == vendorName {
			vendorID = v.ID
		}
	}
	if vendorID == "" {
		vendorID = e.ramp.id("v")
		e.ramp.vendors[vendorID] = &rampVendor{ID: vendorID, Name: vendorName, IsActive: true}
	}
	b := &rampBill{ID: e.ramp.id("b"), DraftBillID: draftID, Status: "OPEN", ApprovalStatus: approval,
		CreatedAt: time.Now().UTC().Format(time.RFC3339), IssuedAt: "2026-12-01", DueAt: "2026-12-31",
		InvoiceNumber: unique("R-"), Amount: money{Amount: 10000, Currency: "USD"},
		LineItems: []rampLine{{Amount: money{Amount: 10000, Currency: "USD"}, Memo: "Freight"}}}
	b.Vendor.ID, b.Vendor.Name = vendorID, vendorName
	e.ramp.bills[b.ID] = b
	return b
}

func (e *env) change(b *rampBill, status, summary string, paying bool) {
	e.ramp.mu.Lock()
	defer e.ramp.mu.Unlock()
	b.Status, b.StatusSummary, b.Payment = status, summary, nil
	if paying {
		b.Payment = &rampPayment{ID: "pay", Method: "ACH", PaymentDate: "2026-12-04"}
	}
}

func TestStoneSuiteBillGoesAsDraftAndRampPaysIt(t *testing.T) {
	e := newEnv(t)
	uuid := e.approvedBill("ap@ramptest.test")
	res := e.sync()
	assert.Equal(t, 1, res.Created)
	assert.Zero(t, res.Failed)
	assert.Len(t, e.ramp.drafts, 1)
	again := e.sync()
	assert.Zero(t, again.Created)
	assert.Len(t, e.ramp.drafts, 1, "a second run sends nothing")

	link := e.link(uuid)
	rb := e.rampBillOf(e.bill(uuid).Vendor.Name, link.DraftID, "APPROVED")
	e.change(rb, "OPEN", "PAYMENT_PROCESSING", true)
	assert.Zero(t, e.sync().Failed)
	assert.Equal(t, "PINI", e.bill(uuid).StatusCode)
	first := e.link(uuid)
	require.NotEmpty(t, first.PaymentID)

	e.change(rb, "OPEN", "PAYMENT_ERROR", true)
	e.sync()
	assert.Equal(t, "APPV", e.bill(uuid).StatusCode)
	assert.Equal(t, "VOID", e.paymentStatus(first.PaymentID))
	e.assertProblem(uuid, "could not pay")
	e.sync()
	e.assertProblem(uuid, "could not pay")

	e.change(rb, "PAID", "PAYMENT_COMPLETED", true)
	assert.Zero(t, e.sync().Failed)
	paid := e.bill(uuid)
	assert.Equal(t, "PAID", paid.StatusCode)
	assert.InDelta(t, 0, paid.BalanceDue, tolerance)
	done := e.link(uuid)
	assert.True(t, done.Done)
	assert.Equal(t, "PAID", e.paymentStatus(done.PaymentID))

	status, err := RecordStatuses(e.ctx, e.pool, ObjectBill, []string{uuid})
	require.NoError(t, err)
	assert.Equal(t, RecordSynced, status[0].State)
	assert.Equal(t, statePaid, status[0].RampState)
	vendorState, err := RecordStatuses(e.ctx, e.pool, ObjectVendor, []string{paid.Vendor.ID})
	require.NoError(t, err)
	assert.Equal(t, RecordSynced, vendorState[0].State)
}

func TestVendorWithoutEmailIsReportedOnTheBill(t *testing.T) {
	e := newEnv(t)
	uuid := e.approvedBill("")
	assert.Equal(t, 1, e.sync().Failed)
	status, err := RecordStatuses(e.ctx, e.pool, ObjectBill, []string{uuid})
	require.NoError(t, err)
	assert.Equal(t, RecordFailed, status[0].State)
	assert.Contains(t, status[0].Message, "add an email")
	_, err = e.svc.SyncRecord(e.ctx, e.pool, uuid)
	assert.ErrorIs(t, err, ErrNoVendorEmail)
}

func TestRampBillsArriveWithTheirStatus(t *testing.T) {
	e := newEnv(t)
	vendor := unique("RampTest Remote ")
	approved := e.rampBillOf(vendor, "", "APPROVED")
	pending := e.rampBillOf(vendor, "", "PENDING")
	res := e.sync()
	assert.Equal(t, 2, res.Imported)
	assert.Zero(t, res.Failed)
	linkOf := func(b *rampBill) billLink {
		l, ok, err := findBillLink(e.ctx, e.pool, "ramp_bill_id", b.ID)
		require.NoError(t, err)
		require.True(t, ok)
		return l
	}
	a, p := linkOf(approved), linkOf(pending)
	assert.Equal(t, "APPV", e.bill(a.LocalID).StatusCode)
	assert.Equal(t, "PAPV", e.bill(p.LocalID).StatusCode)
	assert.Equal(t, e.bill(a.LocalID).Vendor.ID, e.bill(p.LocalID).Vendor.ID, "one vendor for both")
	assert.Zero(t, e.sync().Imported)
	assert.Empty(t, e.ramp.drafts, "a Ramp bill is never sent back")

	// An edit in Ramp while it waits for approval is copied, then it is approved there.
	e.ramp.mu.Lock()
	pending.Amount.Amount, pending.LineItems[0].Amount.Amount, pending.ApprovalStatus = 12500, 12500, "APPROVED"
	e.ramp.mu.Unlock()
	assert.Zero(t, e.sync().Failed)
	assert.Equal(t, "APPV", e.bill(p.LocalID).StatusCode)
	assert.InDelta(t, 125, e.bill(p.LocalID).GrandTotal, tolerance)

	e.change(approved, "PAID", "PAYMENT_COMPLETED", false)
	e.ramp.mu.Lock()
	pending.ArchivedAt = "2026-12-04T00:00:00Z"
	e.ramp.mu.Unlock()
	assert.Zero(t, e.sync().Failed)
	assert.Equal(t, "PAID", e.bill(a.LocalID).StatusCode)
	assert.Equal(t, "VOID", e.bill(p.LocalID).StatusCode)
}

func TestPullIfDueLooksOnce(t *testing.T) {
	e := newEnv(t)
	e.rampBillOf(unique("RampTest Look "), "", "APPROVED")
	changed, err := e.svc.PullIfDue(e.ctx, e.pool)
	require.NoError(t, err)
	assert.True(t, changed)
	changed, err = e.svc.PullIfDue(e.ctx, e.pool)
	require.NoError(t, err)
	assert.False(t, changed)
}

// state is where one bill's badge stands.
func (e *env) state(uuid string) RecordStatus {
	e.t.Helper()
	out, err := RecordStatuses(e.ctx, e.pool, ObjectBill, []string{uuid})
	require.NoError(e.t, err)
	return out[0]
}

func (e *env) assertProblem(uuid, message string) {
	e.t.Helper()
	got := e.state(uuid)
	assert.Equal(e.t, RecordFailed, got.State)
	assert.Contains(e.t, got.Message, message)
}

func TestABillRemovedInRampStaysFlagged(t *testing.T) {
	e := newEnv(t)
	uuid := e.usBill("ap@ramptest.test")
	e.sync()
	rb := e.rampBillOf(e.bill(uuid).Vendor.Name, e.link(uuid).DraftID, "APPROVED")
	e.sync()
	assert.Equal(t, RecordSynced, e.state(uuid).State)
	e.ramp.mu.Lock()
	rb.ArchivedAt = "2026-12-04T00:00:00Z"
	e.ramp.mu.Unlock()
	e.sync()
	assert.Equal(t, "APPV", e.bill(uuid).StatusCode)
	e.assertProblem(uuid, "rejected or removed")
}

func TestAFailedCheckShowsEveryTimeAndClears(t *testing.T) {
	e := newEnv(t)
	uuid := e.usBill("ap@ramptest.test")
	e.sync()
	e.rampBillOf(e.bill(uuid).Vendor.Name, e.link(uuid).DraftID, "APPROVED")
	e.sync()
	broken := func(b bool) {
		e.ramp.mu.Lock()
		e.ramp.broken = b
		e.ramp.mu.Unlock()
		e.sync()
	}
	for range 2 {
		broken(true)
		assert.Equal(t, RecordFailed, e.state(uuid).State)
		broken(false)
		assert.Equal(t, RecordSynced, e.state(uuid).State)
	}
}

// vendorOf is the StoneSuite vendor of a bill and the vendor Ramp holds for it.
func (e *env) vendorOf(billUUID string) (uuid string, theirs *rampVendor) {
	e.t.Helper()
	require.NoError(e.t, e.pool.QueryRow(e.ctx, `SELECT v.vendor_uuid::text FROM vendor v
		JOIN vendor_bill vb ON vb.vendor_bill_vendor_id = v.vendor_id WHERE vb.vendor_bill_uuid = $1::uuid`, billUUID).Scan(&uuid))
	id, err := vendorLink(e.ctx, e.pool, "local_id", "ramp_id", uuid)
	require.NoError(e.t, err)
	e.ramp.mu.Lock()
	defer e.ramp.mu.Unlock()
	return uuid, e.ramp.vendors[id]
}

// usBill is approvedBill for a vendor with a US state, so Ramp can pay it and the
// bill is not flagged for a missing state.
func (e *env) usBill(email string) (billUUID string) {
	e.t.Helper()
	billUUID = e.approvedBill(email)
	e.setState(e.bill(billUUID).Vendor.ID, "TX")
	return billUUID
}

func TestABillWhoseVendorHasNoStateIsFlaggedUntilItHasOne(t *testing.T) {
	e := newEnv(t)
	uuid := e.approvedBill("ap@ramptest.test")
	e.sync()
	e.assertProblem(uuid, "US state")

	e.setState(e.bill(uuid).Vendor.ID, "TX")
	e.rampBillOf(e.bill(uuid).Vendor.Name, e.link(uuid).DraftID, "APPROVED")
	e.sync()
	assert.Equal(t, RecordSynced, e.state(uuid).State)
}

func TestADraftWhoseVendorHasNoStateStaysFlaggedWhileItWaitsInRamp(t *testing.T) {
	e := newEnv(t)
	uuid := e.approvedBill("ap@ramptest.test")
	e.sync()
	e.assertProblem(uuid, "US state")

	// Later syncs leave the draft as it is in Ramp, and must not wipe the flag.
	e.sync()
	e.sync()
	e.assertProblem(uuid, "US state")

	// A draft sent before the check existed has no flag yet: the next sync adds it.
	require.NoError(t, setProblem(e.ctx, e.pool, uuid, ""))
	e.sync()
	e.assertProblem(uuid, "US state")

	// Once the vendor has a state, the flag goes while the bill is still a draft.
	e.setState(e.bill(uuid).Vendor.ID, "TX")
	e.sync()
	assert.NotEqual(t, RecordFailed, e.state(uuid).State)
	assert.Empty(t, e.state(uuid).Message)
}

func (e *env) setState(vendorUUID, code string) {
	e.t.Helper()
	id, err := stateID(e.ctx, e.pool, code)
	require.NoError(e.t, err)
	require.NotNil(e.t, id)
	e.exec(`UPDATE vendor SET vendor_addr_state = $2 WHERE vendor_uuid = $1::uuid`, vendorUUID, *id)
}

func TestNewVendorGoesWithTheChosenOwner(t *testing.T) {
	e := newEnv(t)
	e.ramp.users = []rampUser{
		{ID: "u-2", FirstName: "Zed", Email: "z@ramptest.test", Status: userActive},
		{ID: "u-1", FirstName: "Ann", LastName: "Lee", Email: "a@ramptest.test", Status: userActive},
		{ID: "u-3", FirstName: "Gone", Status: "USER_INACTIVE"},
	}
	people, err := e.svc.VendorOwners(e.ctx, e.pool)
	require.NoError(t, err)
	require.Len(t, people, 2)
	assert.Equal(t, "Ann Lee", people[0].Name)

	assert.ErrorIs(t, e.svc.SetVendorOwner(e.ctx, e.pool, "u-3"), ErrUnknownOwner)
	require.NoError(t, e.svc.SetVendorOwner(e.ctx, e.pool, "u-1"))
	st, err := e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Equal(t, "u-1", st.VendorOwnerID)
	assert.Equal(t, "Ann Lee", st.VendorOwnerName)

	uuid := e.approvedBill("ap@ramptest.test")
	require.Zero(t, e.sync().Failed)
	_, theirs := e.vendorOf(uuid)
	require.NotNil(t, theirs)
	assert.Equal(t, "u-1", e.ramp.owners[theirs.ID])

	require.NoError(t, e.svc.SetVendorOwner(e.ctx, e.pool, ""))
	st, err = e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Empty(t, st.VendorOwnerID)
}

func TestOwnersNeedTheUsersScope(t *testing.T) {
	e := newEnv(t)
	e.ramp.noUsers = true
	_, err := e.svc.VendorOwners(e.ctx, e.pool)
	assert.ErrorIs(t, err, ErrUsersNotAllowed)
}

func TestVendorStateGoesToRamp(t *testing.T) {
	e := newEnv(t)
	uuid := e.approvedBill("ap@ramptest.test")
	require.Zero(t, e.sync().Failed)
	vendorUUID, theirs := e.vendorOf(uuid)
	require.NotNil(t, theirs)
	assert.Empty(t, theirs.State)

	// A state added later fills the gap in Ramp.
	e.setState(vendorUUID, "TX")
	res, err := e.svc.SyncVendor(e.ctx, e.pool, vendorUUID)
	require.NoError(t, err)
	assert.Equal(t, ActionUpdated, res.Action)
	assert.Equal(t, "TX", theirs.State)

	// A state Ramp has is left alone.
	e.setState(vendorUUID, "VA")
	res, err = e.svc.SyncVendor(e.ctx, e.pool, vendorUUID)
	require.NoError(t, err)
	assert.Equal(t, ActionLinked, res.Action)
	assert.Equal(t, "TX", theirs.State)
}
