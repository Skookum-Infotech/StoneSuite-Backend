package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/crmstore"
	"stonesuite-backend/workflow"
)

// Customer CRM status codes (lkp_crm_status) the sync keys on. A Draft customer
// is unreviewed, so it is left alone in both directions.
const (
	statusDraft    = "CDRF"
	statusInactive = "CINA"
	statusActive   = workflow.CustomerStatusActive
)

// Column limits of the customer table; QuickBooks values are cut to fit.
const (
	maxLocalName    = 100
	maxLocalLine    = 100
	maxLocalCity    = 100
	maxLocalZip     = 10
	maxLocalPhone   = 20
	maxLocalWebsite = 150
	maxLocalEmail   = 100
)

// localCustomer is one customer-stage row of the StoneSuite customer table.
type localCustomer struct {
	UUID          string
	ID            int
	Fields        CustomerFields // ParentQBOID is not filled here
	ParentUUID    string         // "" when not a child
	StatusCode    string
	BillAsPrimary bool
	ShipAsPrimary bool
	// UpdatedAt is when a person last edited the customer's content. A status
	// change (Make Active) is deliberately not an edit: it must not beat a newer
	// QuickBooks edit in the "newest wins" rule.
	UpdatedAt time.Time
}

// syncable reports whether the customer takes part in the sync at all.
func (l localCustomer) syncable() bool { return l.StatusCode != "" && l.StatusCode != statusDraft }

func addrSelect(p string) string {
	return fmt.Sprintf(`c.customer_%[1]s_line1, c.customer_%[1]s_line2, c.customer_%[1]s_suitenum, c.customer_%[1]s_city,
		COALESCE((SELECT state_code FROM lkp_state WHERE state_id = c.customer_%[1]s_state), ''), c.customer_%[1]s_zip,
		COALESCE((SELECT country_code3 FROM lkp_country WHERE country_id = c.customer_%[1]s_country), '')`, p)
}

var localSelect = `
	SELECT c.customer_uuid::text, c.customer_id, c.customer_name, c.customer_contact_email,
		c.customer_primary_phonenum, c.customer_cmpny_website, c.customer_is_bill_as_primary,
		c.customer_is_ship_as_primary, c.customer_is_tax_exempt, COALESCE(cs.crm_status_code, ''),
		COALESCE(p.customer_uuid::text, ''), COALESCE(c.customer_edited_at, c.customer_updated_at), ` +
	addrSelect("addr") + `, ` + addrSelect("bill_addr") + `, ` + addrSelect("ship_addr") + `
	FROM customer c
	JOIN lkp_record_type rt ON rt.record_type_id = c.record_type AND rt.record_type_code = 'CUST'
	LEFT JOIN lkp_crm_status cs ON cs.crm_status_id = c.customer_crm_status
	LEFT JOIN customer p ON p.customer_id = c.customer_parent_company AND c.customer_is_child
	WHERE c.customer_deleted_at IS NULL`

type rowScanner interface{ Scan(dest ...any) error }

func address(a [7]string) Address {
	line2 := strings.TrimSpace(a[1] + " " + a[2])
	return Address{Line1: a[0], Line2: line2, City: a[3], State: a[4], Zip: a[5], Country: a[6]}.trimmed()
}

func scanLocal(row rowScanner) (localCustomer, error) {
	var l localCustomer
	var primary, bill, ship [7]string
	dest := []any{&l.UUID, &l.ID, &l.Fields.Name, &l.Fields.Email, &l.Fields.Phone, &l.Fields.Website,
		&l.BillAsPrimary, &l.ShipAsPrimary, &l.Fields.TaxExempt, &l.StatusCode, &l.ParentUUID, &l.UpdatedAt}
	for _, set := range []*[7]string{&primary, &bill, &ship} {
		for i := range set {
			dest = append(dest, &set[i])
		}
	}
	if err := row.Scan(dest...); err != nil {
		return localCustomer{}, err
	}
	l.Fields.Bill, l.Fields.Ship = address(bill), address(ship)
	if l.BillAsPrimary {
		l.Fields.Bill = address(primary)
	}
	if l.ShipAsPrimary {
		l.Fields.Ship = address(primary)
	}
	l.Fields.Active = l.StatusCode != statusInactive
	l.Fields = l.Fields.normalized()
	return l, nil
}

// localCustomers lists every live customer-stage record.
func localCustomers(ctx context.Context, pool *pgxpool.Pool) ([]localCustomer, error) {
	rows, err := pool.Query(ctx, localSelect+` ORDER BY c.customer_id`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list customers: %w", err)
	}
	defer rows.Close()
	var out []localCustomer
	for rows.Next() {
		l, err := scanLocal(rows)
		if err != nil {
			return nil, fmt.Errorf("quickbooks: scan customer: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// localCustomerByUUID re-reads one customer, or returns ok=false when it is gone.
func localCustomerByUUID(ctx context.Context, pool *pgxpool.Pool, uuid string) (localCustomer, bool, error) {
	l, err := scanLocal(pool.QueryRow(ctx, localSelect+` AND c.customer_uuid = $1::uuid`, uuid))
	if errors.Is(err, pgx.ErrNoRows) {
		return localCustomer{}, false, nil
	}
	if err != nil {
		return localCustomer{}, false, fmt.Errorf("quickbooks: load customer: %w", err)
	}
	return l, true, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// setList builds an UPDATE's SET clause; $1 is reserved for the customer uuid.
type setList struct {
	sets []string
	args []any
}

func (s *setList) add(col string, v any) {
	s.args = append(s.args, v)
	s.sets = append(s.sets, fmt.Sprintf("%s = $%d", col, len(s.args)+1))
}

func (s *setList) addAddress(prefix string, a Address, g *geo) {
	s.add("customer_"+prefix+"_line1", clip(a.Line1, maxLocalLine))
	s.add("customer_"+prefix+"_line2", clip(a.Line2, maxLocalLine))
	s.add("customer_"+prefix+"_suitenum", "")
	s.add("customer_"+prefix+"_city", clip(a.City, maxLocalCity))
	s.add("customer_"+prefix+"_state", g.stateIDOf(a.Country, a.State))
	s.add("customer_"+prefix+"_zip", clip(a.Zip, maxLocalZip))
	s.add("customer_"+prefix+"_country", g.countryIDOf(a.Country))
}

// errNameTaken means a pulled rename would duplicate another customer's name.
var errNameTaken = errors.New("another StoneSuite customer already has that name")

// applyPulled writes the QuickBooks values that differ from cur onto the local
// customer: only the synced columns, never the approval state, so a pull does
// not send the customer back to Draft the way an edit in the UI does. An empty
// QuickBooks email is ignored because a customer must keep one for the portal.
// parentID is the local id of the wanted parent (0 for none).
func applyPulled(ctx context.Context, pool *pgxpool.Pool, g *geo, cur localCustomer, f CustomerFields, parentUUID string, parentID int) error {
	c := cur.Fields
	var s setList
	if f.Name != c.Name {
		var taken bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM customer x
				JOIN lkp_record_type rt ON rt.record_type_id = x.record_type AND rt.record_type_code = 'CUST'
				WHERE x.customer_deleted_at IS NULL AND x.customer_uuid <> $1::uuid
				  AND lower(btrim(x.customer_name)) = lower(btrim($2)))`, cur.UUID, f.Name).Scan(&taken); err != nil {
			return fmt.Errorf("quickbooks: check customer name: %w", err)
		}
		if taken {
			return errNameTaken
		}
		s.add("customer_name", clip(f.Name, maxLocalName))
	}
	if f.Email != "" && f.Email != c.Email {
		s.add("customer_contact_email", clip(f.Email, maxLocalEmail))
	}
	if phoneKey(f.Phone) != phoneKey(c.Phone) {
		s.add("customer_primary_phonenum", clip(f.Phone, maxLocalPhone))
	}
	if f.Website != c.Website {
		s.add("customer_cmpny_website", clip(f.Website, maxLocalWebsite))
	}
	if f.Bill != c.Bill {
		s.addAddress("bill_addr", f.Bill, g)
		s.add("customer_is_bill_as_primary", false)
	}
	if f.Ship != c.Ship {
		s.addAddress("ship_addr", f.Ship, g)
		s.add("customer_is_ship_as_primary", false)
	}
	if f.TaxExempt != c.TaxExempt {
		s.add("customer_is_tax_exempt", f.TaxExempt)
	}
	if parentUUID != cur.ParentUUID {
		s.add("customer_is_child", parentID > 0)
		s.add("customer_parent_company", nullableID(parentID))
	}
	var statusSQL string
	switch {
	case f.Active && cur.StatusCode == statusInactive:
		statusSQL = statusActive
	case !f.Active && c.Active:
		statusSQL = statusInactive
	}
	if statusSQL != "" {
		s.args = append(s.args, statusSQL)
		s.sets = append(s.sets, fmt.Sprintf(`customer_crm_status = COALESCE((SELECT crm_status_id FROM lkp_crm_status
			WHERE crm_status_record_type = customer.record_type AND crm_status_code = $%d
			AND crm_status_is_active AND crm_status_deleted_at IS NULL), customer_crm_status)`, len(s.args)+1))
	}
	if len(s.sets) == 0 {
		return nil
	}
	q := `UPDATE customer SET ` + strings.Join(s.sets, ", ") + `,
		customer_updated_at = NOW(), customer_record_version = customer_record_version + 1
		WHERE customer_uuid = $1::uuid AND customer_deleted_at IS NULL`
	if _, err := pool.Exec(ctx, q, append([]any{cur.UUID}, s.args...)...); err != nil {
		return fmt.Errorf("quickbooks: update customer: %w", err)
	}
	return nil
}

func nullableID(id int) any {
	if id <= 0 {
		return nil
	}
	return id
}

func idString(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// createImported creates a StoneSuite customer from a QuickBooks one, through
// the normal create path so numbering and the duplicate-name guard apply. It
// starts in Draft like any new customer, so nobody is invited to the portal
// until a person approves it. QuickBooks' billing address becomes the primary one.
func createImported(ctx context.Context, pool *pgxpool.Pool, g *geo, actorIdentityID string, f CustomerFields, parentID int) (string, error) {
	core := map[string]any{}
	core["customer_name"] = clip(f.Name, maxLocalName)
	core["customer_contact_email"] = clip(f.Email, maxLocalEmail)
	core["customer_primary_phonenum"] = clip(f.Phone, maxLocalPhone)
	core["customer_cmpny_website"] = clip(f.Website, maxLocalWebsite)
	core["customer_is_tax_exempt"] = f.TaxExempt
	core["customer_addr_line1"] = clip(f.Bill.Line1, maxLocalLine)
	core["customer_addr_line2"] = clip(f.Bill.Line2, maxLocalLine)
	core["customer_addr_city"] = clip(f.Bill.City, maxLocalCity)
	core["customer_addr_zip"] = clip(f.Bill.Zip, maxLocalZip)
	core["customer_addr_state"] = idString(g.stateIDOf(f.Bill.Country, f.Bill.State))
	core["customer_addr_country"] = idString(g.countryIDOf(f.Bill.Country))
	core["customer_is_bill_as_primary"] = true
	if !f.Ship.isZero() {
		core["customer_ship_addr_line1"] = clip(f.Ship.Line1, maxLocalLine)
		core["customer_ship_addr_line2"] = clip(f.Ship.Line2, maxLocalLine)
		core["customer_ship_addr_city"] = clip(f.Ship.City, maxLocalCity)
		core["customer_ship_addr_zip"] = clip(f.Ship.Zip, maxLocalZip)
		core["customer_ship_addr_state"] = idString(g.stateIDOf(f.Ship.Country, f.Ship.State))
		core["customer_ship_addr_country"] = idString(g.countryIDOf(f.Ship.Country))
	}
	if parentID > 0 {
		core["customer_is_child"] = true
		core["customer_parent_company"] = fmt.Sprint(parentID)
	}
	rec, err := crmstore.CreateCustomerTx(ctx, pool, crmstore.CreateInput{ActorIdentityID: actorIdentityID, CoreFields: core})
	if err != nil {
		return "", err
	}
	return rec.ID, nil
}

// draftNeedsApproval is why an imported customer stays Draft when the customer
// stage has approvers: they decide, the import does not get round them.
const draftNeedsApproval = "a customer approver must approve it before its invoices, payments and QuickBooks edits come in"

// activateImported makes a just-imported customer Active. When StoneSuite refuses
// (approvers configured, or another rule), the customer stays Draft and draftWhy
// says why; err is only for a failure to ask.
func activateImported(ctx context.Context, pool *pgxpool.Pool, uuid, actorIdentityID string) (draftWhy string, err error) {
	_, err = crmstore.ActivateCustomer(ctx, pool, uuid, actorIdentityID)
	var ce crmstore.ClientError
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, crmstore.ErrApprovalRequired):
		return draftNeedsApproval, nil
	case errors.As(err, &ce):
		return ce.Msg, nil
	default:
		return "", fmt.Errorf("make the imported customer Active: %w", err)
	}
}
