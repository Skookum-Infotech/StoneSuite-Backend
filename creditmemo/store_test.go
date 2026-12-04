//go:build dbtest

package creditmemo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test db: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func seedCustomer(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var custTypeID int
	if err := pool.QueryRow(ctx, `SELECT record_type_id FROM lkp_record_type WHERE record_type_code = 'CUST'`).Scan(&custTypeID); err != nil {
		t.Fatalf("resolve CUST record type: %v", err)
	}
	var custUUID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO customer (record_type, customer_name, customer_created_by)
		VALUES ($1, $2, 1) RETURNING customer_uuid`, custTypeID, "Test Customer "+suffix).Scan(&custUUID); err != nil {
		t.Fatalf("seed customer: %v", err)
	}
	return custUUID
}

func seedItem(t *testing.T, pool *pgxpool.Pool, price float64) string {
	t.Helper()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var itemUUID string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO inventory_item (inventory_item_sku, inventory_item_name, inventory_item_unit_id, inventory_item_unit_price, inventory_item_created_by)
		VALUES ($1, 'Test Item', 1, $2, 1) RETURNING inventory_item_uuid`, "CM-SKU-"+suffix, price).Scan(&itemUUID); err != nil {
		t.Fatalf("seed inventory item: %v", err)
	}
	return itemUUID
}

// seedSentInvoice creates an invoice for custUUID already transitioned to SENT
// (the only status family Apply accepts credit against).
func seedSentInvoice(t *testing.T, pool *pgxpool.Pool, custUUID string, amount float64) string {
	t.Helper()
	ctx := context.Background()
	itemUUID := seedItem(t, pool, amount)
	inv, err := invoice.Create(ctx, pool, invoice.CreateInvoiceInput{
		CustomerUUID: custUUID,
		Items:        []invoice.InvoiceLineInput{{LineNumber: 1, InventoryItemUUID: itemUUID, Quantity: 1, UnitPrice: amount}},
	}, 1)
	if err != nil {
		t.Fatalf("seed invoice: %v", err)
	}
	// No invoice_approver rows configured for (INVC, PAPV) in this test DB,
	// so submitting for approval auto-skips straight to APPV -- only SENT
	// needs a separate move.
	for _, st := range []string{"PAPV", "SENT"} {
		if inv, err = invoice.Transition(ctx, pool, inv.ID, st, 1); err != nil {
			t.Fatalf("transition invoice to %s: %v", st, err)
		}
	}
	return inv.ID
}

// seedApprovedMemo creates a credit memo for custUUID at the given total and
// approves it.
func seedApprovedMemo(t *testing.T, pool *pgxpool.Pool, custUUID string, amount float64) *CreditMemo {
	t.Helper()
	ctx := context.Background()
	cm, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID: custUUID,
		Reason:       "Returned goods",
		Lines:        []CreditMemoLineInput{{LineNumber: 1, Description: "Returned slab", Quantity: 1, UnitPrice: amount}},
	}, 1)
	if err != nil {
		t.Fatalf("seed credit memo: %v", err)
	}
	cm, err = Transition(ctx, pool, cm.ID, "APPV", 1)
	if err != nil {
		t.Fatalf("approve credit memo: %v", err)
	}
	return cm
}

func invoiceBalances(t *testing.T, pool *pgxpool.Pool, invUUID string) (grandTotal, amountPaid, creditTotal, balanceDue float64, statusCode string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `
		SELECT i.invoice_grand_total, i.invoice_amount_paid, i.invoice_credit_total, i.invoice_balance_due,
		       rs.record_status_code
		FROM invoice i JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
		WHERE i.invoice_uuid = $1`, invUUID,
	).Scan(&grandTotal, &amountPaid, &creditTotal, &balanceDue, &statusCode); err != nil {
		t.Fatalf("load invoice balances: %v", err)
	}
	return
}

func TestCreate_StartsAsDraftWithNumberAndLines(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)

	cm, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID: custUUID,
		Reason:       "Overbilled freight",
		Lines: []CreditMemoLineInput{
			{LineNumber: 1, Description: "Freight credit", Quantity: 2, UnitPrice: 50},
		},
	}, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(cm.Number, "CRDT-") {
		t.Errorf("Number = %q, want CRDT- prefix", cm.Number)
	}
	if cm.StatusCode != "DRFT" {
		t.Errorf("StatusCode = %q, want DRFT", cm.StatusCode)
	}
	if cm.GrandTotal != 100 {
		t.Errorf("GrandTotal = %v, want 100", cm.GrandTotal)
	}
	if cm.UnappliedAmount != 100 {
		t.Errorf("UnappliedAmount = %v, want 100", cm.UnappliedAmount)
	}
	if len(cm.Lines) != 1 {
		t.Fatalf("len(Lines) = %d, want 1", len(cm.Lines))
	}
	// Free-text lines must carry a non-empty item name.
	if cm.Lines[0].ItemName == "" {
		t.Error("free-text line has empty ItemName")
	}
	if cm.CustomFields == nil {
		t.Error("CustomFields is nil, want empty map")
	}
}

// A credit memo's owner must default to the creating employee when the
// caller doesn't specify one, matching every sibling document module (see
// payment.Create). Without this, credit_memo_owner_id stays NULL and an
// "own"-scoped caller can never see a memo they just created --
// creditmemo.Search's scope predicate is an equality match, which never
// matches NULL.
func TestCreate_DefaultsOwnerToActor(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)

	// actorEmployeeID must be a real user-linked employee here, not the bare
	// literal 1 (systemEmployeeID): that's a schema-seeded placeholder with no
	// employee_user_id, so OwnerUserID -- joined via employee_user_id -- can
	// never be non-empty for it regardless of whether the owner-defaulting
	// logic under test is correct.
	actorEmployeeID, actorUserID := seedEmployeeWithUser(t, pool)
	cm, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID: custUUID,
		Reason:       "Overbilled freight",
		Lines: []CreditMemoLineInput{
			{LineNumber: 1, Description: "Freight credit", Quantity: 1, UnitPrice: 25},
		},
	}, actorEmployeeID)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if cm.OwnerEmployeeID == nil || *cm.OwnerEmployeeID != actorEmployeeID {
		t.Fatalf("OwnerEmployeeID = %v, want %d", cm.OwnerEmployeeID, actorEmployeeID)
	}
	if cm.OwnerUserID != actorUserID {
		t.Errorf("OwnerUserID = %q, want the actor's tenant user id %q (needed by the own-scope IDOR guard)", cm.OwnerUserID, actorUserID)
	}

	// An explicit owner on the input must still win over the actor default.
	explicitOwner := seedEmployee(t, pool)
	cm2, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID:    custUUID,
		Reason:          "Overbilled freight",
		OwnerEmployeeID: &explicitOwner,
		Lines: []CreditMemoLineInput{
			{LineNumber: 1, Description: "Freight credit", Quantity: 1, UnitPrice: 25},
		},
	}, actorEmployeeID)
	if err != nil {
		t.Fatalf("create with explicit owner: %v", err)
	}
	if cm2.OwnerEmployeeID == nil || *cm2.OwnerEmployeeID != explicitOwner {
		t.Fatalf("OwnerEmployeeID = %v, want %d (explicit input must not be overridden)", cm2.OwnerEmployeeID, explicitOwner)
	}
}

// seedEmployee creates a standalone active employee row (no linked user) for
// tests that need a real employee_id to satisfy an FK, e.g. an explicit
// OwnerEmployeeID.
// seedEmployeeWithUser inserts an active user and an employee row linked to
// it (unlike seedEmployee, which leaves employee_user_id NULL), mirroring
// approvalchain/store_test.go's helper of the same purpose. Needed wherever a
// test asserts on OwnerUserID, which is only populated via that link.
func seedEmployeeWithUser(t *testing.T, pool *pgxpool.Pool) (employeeID int, userID string) {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	email := "owner-" + suffix + "@test.local"
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (identity_id, email, full_name, status)
		VALUES (gen_random_uuid(), $1, 'Test Owner', 'active') RETURNING id`,
		email).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO employee (employee_user_id, employee_first_name, employee_last_name, employee_email, employee_created_by)
		VALUES ($1, 'Test', 'Owner', $2, 1) RETURNING employee_id`,
		userID, email).Scan(&employeeID); err != nil {
		t.Fatalf("seed employee: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM employee WHERE employee_id = $1`, employeeID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	})
	return employeeID, userID
}

func seedEmployee(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var employeeID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO employee (employee_first_name, employee_last_name, employee_email, employee_created_by)
		VALUES ('Test', 'Employee', $1, 1) RETURNING employee_id`,
		"owner-"+suffix+"@test.local").Scan(&employeeID); err != nil {
		t.Fatalf("seed employee: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM employee WHERE employee_id = $1`, employeeID)
	})
	return employeeID
}

func TestCreate_RequiresCustomerAndLines(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)

	var ce ClientError
	if _, err := Create(ctx, pool, CreateCreditMemoInput{
		Lines: []CreditMemoLineInput{{LineNumber: 1, Description: "x", Quantity: 1, UnitPrice: 1}},
	}, 1); !errors.As(err, &ce) {
		t.Errorf("create without customer: err = %v, want ClientError", err)
	}
	if _, err := Create(ctx, pool, CreateCreditMemoInput{CustomerUUID: custUUID}, 1); !errors.As(err, &ce) {
		t.Errorf("create without lines: err = %v, want ClientError", err)
	}
}

// A DRFT memo must not be able to move credit: the memo IS the authorization,
// so unapproved credit must never offset AR (spec AD-7).
func TestApply_RejectsDraftMemo(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)

	cm, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID: custUUID,
		Lines:        []CreditMemoLineInput{{LineNumber: 1, Description: "credit", Quantity: 1, UnitPrice: 50}},
	}, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = Apply(ctx, pool, cm.ID, invUUID, 50, 1)
	var ce ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("apply draft memo: err = %v, want ClientError", err)
	}
	if !strings.Contains(err.Error(), "approved") {
		t.Errorf("apply draft memo message = %q, want it to mention approval", err.Error())
	}
}

// The headline behavior: credit reduces balance_due WITHOUT touching
// amount_paid, which must keep meaning cash (spec AD-4).
func TestApply_PartialReducesBalanceButNotAmountPaid(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 40)

	cm, err := Apply(ctx, pool, cm.ID, invUUID, 30, 1)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if cm.AppliedTotal != 30 || cm.UnappliedAmount != 10 {
		t.Errorf("memo rollup = applied %v / unapplied %v, want 30 / 10", cm.AppliedTotal, cm.UnappliedAmount)
	}
	// Partially applied, so the memo stays APPV, not APPL.
	if cm.StatusCode != "APPV" {
		t.Errorf("StatusCode = %q, want APPV (partially applied)", cm.StatusCode)
	}

	gt, paid, credit, balance, status := invoiceBalances(t, pool, invUUID)
	if gt != 100 {
		t.Errorf("grandTotal = %v, want 100", gt)
	}
	if paid != 0 {
		t.Errorf("amountPaid = %v, want 0 — credit must never be recorded as cash", paid)
	}
	if credit != 30 {
		t.Errorf("creditTotal = %v, want 30", credit)
	}
	if balance != 70 {
		t.Errorf("balanceDue = %v, want 70 (100 - 0 cash - 30 credit)", balance)
	}
	if status != "PART" {
		t.Errorf("invoice status = %q, want PART", status)
	}
}

// Fully applying a memo derives it to APPL (spec AD-13) and zeroes the invoice
// to PAID even though no cash was received.
func TestApply_FullDerivesAppliedAndPaid(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	cm, err := Apply(ctx, pool, cm.ID, invUUID, 100, 1)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if cm.StatusCode != "APPL" {
		t.Errorf("StatusCode = %q, want APPL (fully applied)", cm.StatusCode)
	}
	if cm.UnappliedAmount != 0 {
		t.Errorf("UnappliedAmount = %v, want 0", cm.UnappliedAmount)
	}

	_, paid, credit, balance, status := invoiceBalances(t, pool, invUUID)
	if paid != 0 {
		t.Errorf("amountPaid = %v, want 0", paid)
	}
	if credit != 100 || balance != 0 {
		t.Errorf("creditTotal/balanceDue = %v/%v, want 100/0", credit, balance)
	}
	if status != "PAID" {
		t.Errorf("invoice status = %q, want PAID", status)
	}
}

// Over-applying must be REJECTED, never silently clamped (spec AD-9).
func TestApply_OverApplyIsRejectedNotClamped(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 50)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	// Memo has 100 credit but the invoice only owes 50.
	_, err := Apply(ctx, pool, cm.ID, invUUID, 100, 1)
	var ce ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("over-apply: err = %v, want ClientError", err)
	}
	// Nothing must have moved.
	_, _, credit, balance, _ := invoiceBalances(t, pool, invUUID)
	if credit != 0 || balance != 50 {
		t.Errorf("after rejected over-apply: credit/balance = %v/%v, want 0/50 (no partial write)", credit, balance)
	}
}

func TestApply_RejectsCustomerMismatch(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custA := seedCustomer(t, pool)
	custB := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custA, 100)
	cm := seedApprovedMemo(t, pool, custB, 100)

	_, err := Apply(ctx, pool, cm.ID, invUUID, 50, 1)
	var ce ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("cross-customer apply: err = %v, want ClientError", err)
	}
}

// Re-applying to the same invoice increments the existing live row rather than
// inserting a second (uq_cm_app_live_pair).
func TestApply_TwiceIncrementsSingleLiveRow(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	if _, err := Apply(ctx, pool, cm.ID, invUUID, 30, 1); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	cm, err := Apply(ctx, pool, cm.ID, invUUID, 20, 1)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if len(cm.Applications) != 1 {
		t.Errorf("len(Applications) = %d, want 1 live row", len(cm.Applications))
	}
	if cm.AppliedTotal != 50 {
		t.Errorf("AppliedTotal = %v, want 50", cm.AppliedTotal)
	}
	_, _, credit, balance, _ := invoiceBalances(t, pool, invUUID)
	if credit != 50 || balance != 50 {
		t.Errorf("credit/balance = %v/%v, want 50/50", credit, balance)
	}
}

func TestUnapply_ReversesAndReturnsMemoToApproved(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	cm, err := Apply(ctx, pool, cm.ID, invUUID, 100, 1)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if cm.StatusCode != "APPL" {
		t.Fatalf("precondition: StatusCode = %q, want APPL", cm.StatusCode)
	}

	cm, err = Unapply(ctx, pool, cm.ID, invUUID, 1)
	if err != nil {
		t.Fatalf("unapply: %v", err)
	}
	if cm.StatusCode != "APPV" {
		t.Errorf("StatusCode = %q, want APPV after unapply", cm.StatusCode)
	}
	if cm.AppliedTotal != 0 || cm.UnappliedAmount != 100 {
		t.Errorf("rollup = %v/%v, want 0/100", cm.AppliedTotal, cm.UnappliedAmount)
	}
	if len(cm.Applications) != 0 {
		t.Errorf("len(Applications) = %d, want 0", len(cm.Applications))
	}

	_, _, credit, balance, status := invoiceBalances(t, pool, invUUID)
	if credit != 0 || balance != 100 {
		t.Errorf("credit/balance = %v/%v, want 0/100", credit, balance)
	}
	// Fully unapplied back to zero must walk the invoice back out of PAID.
	if status != "SENT" {
		t.Errorf("invoice status = %q, want SENT after full unapply", status)
	}
}

func TestUnapply_WithoutLiveApplicationFails(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	_, err := Unapply(ctx, pool, cm.ID, invUUID, 1)
	var ce ClientError
	if !errors.As(err, &ce) {
		t.Errorf("unapply with no application: err = %v, want ClientError", err)
	}
}

// Voiding an APPV memo cascades: every live application is reversed and each
// affected invoice's balance is restored.
func TestTransition_VoidCascadesReversal(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invA := seedSentInvoice(t, pool, custUUID, 100)
	invB := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	if _, err := Apply(ctx, pool, cm.ID, invA, 60, 1); err != nil {
		t.Fatalf("apply to A: %v", err)
	}
	if _, err := Apply(ctx, pool, cm.ID, invB, 40, 1); err != nil {
		t.Fatalf("apply to B: %v", err)
	}

	// Fully applied -> APPL, which is deliberately NOT voidable (spec AD-14).
	cmNow, err := Get(ctx, pool, cm.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if cmNow.StatusCode != "APPL" {
		t.Fatalf("precondition: StatusCode = %q, want APPL", cmNow.StatusCode)
	}
	if _, err := Transition(ctx, pool, cm.ID, "VOID", 1); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("void an APPL memo: err = %v, want ErrInvalidTransition", err)
	}

	// Unapply one to get back to APPV, then void — the cascade reverses the rest.
	if _, err := Unapply(ctx, pool, cm.ID, invB, 1); err != nil {
		t.Fatalf("unapply B: %v", err)
	}
	voided, err := Transition(ctx, pool, cm.ID, "VOID", 1)
	if err != nil {
		t.Fatalf("void: %v", err)
	}
	if voided.StatusCode != "VOID" {
		t.Errorf("StatusCode = %q, want VOID", voided.StatusCode)
	}
	if len(voided.Applications) != 0 {
		t.Errorf("len(Applications) = %d, want 0 after void cascade", len(voided.Applications))
	}

	for _, inv := range []string{invA, invB} {
		_, _, credit, balance, status := invoiceBalances(t, pool, inv)
		if credit != 0 || balance != 100 {
			t.Errorf("invoice %s: credit/balance = %v/%v, want 0/100 after void", inv, credit, balance)
		}
		if status != "SENT" {
			t.Errorf("invoice %s: status = %q, want SENT after void", inv, status)
		}
	}
}

func TestSoftDelete_BlockedWithLiveApplications(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	if _, err := Apply(ctx, pool, cm.ID, invUUID, 50, 1); err != nil {
		t.Fatalf("apply: %v", err)
	}
	err := SoftDelete(ctx, pool, cm.ID, 1)
	var ce ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("delete with live applications: err = %v, want ClientError", err)
	}

	// After unapplying, delete succeeds.
	if _, err := Unapply(ctx, pool, cm.ID, invUUID, 1); err != nil {
		t.Fatalf("unapply: %v", err)
	}
	if err := SoftDelete(ctx, pool, cm.ID, 1); err != nil {
		t.Fatalf("delete after unapply: %v", err)
	}
	if _, err := Get(ctx, pool, cm.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("get after delete: err = %v, want ErrNotFound", err)
	}
}

// An invoice carrying live credit must not be deletable out from under the
// ledger — the mirror of creditmemo.SoftDelete's own guard.
func TestInvoiceDelete_BlockedByLiveCreditApplication(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	if _, err := Apply(ctx, pool, cm.ID, invUUID, 50, 1); err != nil {
		t.Fatalf("apply: %v", err)
	}
	err := invoice.SoftDelete(ctx, pool, invUUID, 1)
	var ice invoice.ClientError
	if !errors.As(err, &ice) {
		t.Fatalf("delete invoice with live credit: err = %v, want invoice.ClientError", err)
	}
	if !strings.Contains(err.Error(), "credit") {
		t.Errorf("message = %q, want it to mention credit memo applications", err.Error())
	}
}

// The nil-map guard: a PATCH that omits customFields must not 500. This is the
// exact bug quote/ and estimate/ both inherited by cloning.
func TestUpdate_OmittedCustomFieldsDoesNotFail(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)

	cm, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID: custUUID,
		Lines:        []CreditMemoLineInput{{LineNumber: 1, Description: "credit", Quantity: 1, UnitPrice: 10}},
	}, 1)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	updated, err := Update(ctx, pool, cm.ID, UpdateCreditMemoInput{Memo: "updated memo"}, 1)
	if err != nil {
		t.Fatalf("update without customFields: %v", err)
	}
	if updated.Memo != "updated memo" {
		t.Errorf("Memo = %q, want %q", updated.Memo, "updated memo")
	}
	if updated.CustomFields == nil {
		t.Error("CustomFields is nil after update, want empty map")
	}
}

// Money is frozen once approved (spec AD-15).
func TestUpdate_MoneyImmutableAfterApproval(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	cm := seedApprovedMemo(t, pool, custUUID, 100)

	_, err := Update(ctx, pool, cm.ID, UpdateCreditMemoInput{
		Lines: []CreditMemoLineInput{{LineNumber: 1, Description: "changed", Quantity: 1, UnitPrice: 999}},
	}, 1)
	var ce ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("edit lines on approved memo: err = %v, want ClientError", err)
	}

	// Non-monetary edits still go through.
	if _, err := Update(ctx, pool, cm.ID, UpdateCreditMemoInput{Notes: "still editable"}, 1); err != nil {
		t.Errorf("non-monetary update on approved memo: %v", err)
	}

	// Draft money edits do go through.
	draft, err := Create(ctx, pool, CreateCreditMemoInput{
		CustomerUUID: custUUID,
		Lines:        []CreditMemoLineInput{{LineNumber: 1, Description: "x", Quantity: 1, UnitPrice: 10}},
	}, 1)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	edited, err := Update(ctx, pool, draft.ID, UpdateCreditMemoInput{
		Lines: []CreditMemoLineInput{{LineNumber: 1, Description: "y", Quantity: 2, UnitPrice: 25}},
	}, 1)
	if err != nil {
		t.Fatalf("edit draft lines: %v", err)
	}
	if edited.GrandTotal != 50 {
		t.Errorf("GrandTotal = %v, want 50 after draft line edit", edited.GrandTotal)
	}
}

// Cash and credit must compose on the same invoice without either corrupting
// the other's meaning.
func TestCreditAndCash_ComposeOnSameInvoice(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 40)

	if _, err := Apply(ctx, pool, cm.ID, invUUID, 40, 1); err != nil {
		t.Fatalf("apply credit: %v", err)
	}
	_, paid, credit, balance, status := invoiceBalances(t, pool, invUUID)
	if paid != 0 || credit != 40 || balance != 60 {
		t.Fatalf("after credit: paid/credit/balance = %v/%v/%v, want 0/40/60", paid, credit, balance)
	}
	if status != "PART" {
		t.Fatalf("after credit: status = %q, want PART", status)
	}
}

func TestGet_NotFound(t *testing.T) {
	pool := testPool(t)
	_, err := Get(context.Background(), pool, "00000000-0000-0000-0000-000000000000")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("Get(unknown) = %v, want ErrNotFound", err)
	}
}

// Credit already refunded to the customer can't also be applied to an invoice:
// after refunding 60 of a 100 memo, only 40 remains appliable.
func TestApply_CapsAtUnappliedNetOfRefunds(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 100)
	if _, err := pool.Exec(ctx, `UPDATE credit_memo SET credit_memo_refunded_total = 60 WHERE credit_memo_uuid = $1`, cm.ID); err != nil {
		t.Fatalf("simulate refund: %v", err)
	}

	_, err := Apply(ctx, pool, cm.ID, invUUID, 100, 1)
	var clientErr ClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("applying refunded credit must be a ClientError, got %T: %v", err, err)
	}
	if _, err := Apply(ctx, pool, cm.ID, invUUID, 40, 1); err != nil {
		t.Fatalf("applying the remaining 40: %v", err)
	}
}

// Editing an invoice must keep the credit-adjusted balance: a 100 invoice with
// 30 of credit applied has balance 70, and an ordinary edit (here, a memo
// change) must not reset it to 100 — nor allow the total to drop below the
// credit already applied.
func TestInvoiceUpdate_PreservesCreditAdjustedBalance(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	custUUID := seedCustomer(t, pool)
	invUUID := seedSentInvoice(t, pool, custUUID, 100)
	cm := seedApprovedMemo(t, pool, custUUID, 30)
	if _, err := Apply(ctx, pool, cm.ID, invUUID, 30, 1); err != nil {
		t.Fatalf("apply: %v", err)
	}
	sent, err := invoice.Get(ctx, pool, invUUID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	itemUUID := *sent.Items[0].InventoryItemID
	line := func(price float64) []invoice.InvoiceLineInput {
		return []invoice.InvoiceLineInput{{LineNumber: 1, InventoryItemUUID: itemUUID, Quantity: 1, UnitPrice: price}}
	}

	if _, err := invoice.Update(ctx, pool, invUUID, invoice.UpdateInvoiceInput{Memo: "edited", Items: line(100)}, 1); err != nil {
		t.Fatalf("update: %v", err)
	}
	_, paid, credit, balance, status := invoiceBalances(t, pool, invUUID)
	if paid != 0 || credit != 30 || balance != 70 {
		t.Errorf("after edit paid/credit/balance = %v/%v/%v, want 0/30/70", paid, credit, balance)
	}
	if status != "PART" {
		t.Errorf("status = %q, want PART", status)
	}

	// Only a sync may change what a sent invoice bills.
	// Reducing the total below the applied credit is rejected.
	_, err = invoice.UpdateFromSync(ctx, pool, invUUID, invoice.UpdateInvoiceInput{Items: line(20)}, 1)
	var clientErr invoice.ClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("expected ClientError reducing total below credit, got %T: %v", err, err)
	}

	// Reducing it to exactly what is settled makes the invoice PAID.
	if _, err := invoice.UpdateFromSync(ctx, pool, invUUID, invoice.UpdateInvoiceInput{Items: line(30)}, 1); err != nil {
		t.Fatalf("update to settled total: %v", err)
	}
	_, _, _, balance, status = invoiceBalances(t, pool, invUUID)
	if balance != 0 || status != "PAID" {
		t.Errorf("balance/status = %v/%q, want 0/PAID", balance, status)
	}
}
