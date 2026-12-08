package ramp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	pageSize = 100
	// maxPages bounds one listing.
	maxPages = 20
)

// money is Ramp's amount shape: an integer in the currency's smallest unit.
type money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency_code"`
	PerUnit  *int64 `json:"minor_unit_conversion_rate"`
}

type rampVendor struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ExternalID string `json:"external_vendor_id"`
	IsActive   bool   `json:"is_active"`
	State      string `json:"state"`
}

type rampUser struct {
	ID        string `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string `json:"email"`
	Status    string `json:"status"`
}

type rampLine struct {
	Amount money  `json:"amount"`
	Memo   string `json:"memo"`
}

type rampPayment struct {
	ID          string `json:"id"`
	Method      string `json:"payment_method"`
	PaymentDate string `json:"payment_date"`
}

type rampBill struct {
	ID             string       `json:"id"`
	DraftBillID    string       `json:"draft_bill_id"`
	Status         string       `json:"status"`          // OPEN | PAID
	ApprovalStatus string       `json:"approval_status"` // INITIALIZED | PENDING | APPROVED | REJECTED | TERMINATED
	StatusSummary  string       `json:"status_summary"`
	ArchivedAt     string       `json:"archived_at"`
	CreatedAt      string       `json:"created_at"`
	IssuedAt       string       `json:"issued_at"`
	DueAt          string       `json:"due_at"`
	PaidAt         string       `json:"paid_at"`
	InvoiceNumber  string       `json:"invoice_number"`
	Memo           string       `json:"memo"`
	DeepLink       string       `json:"deep_link_url"`
	Amount         money        `json:"amount"`
	LineItems      []rampLine   `json:"line_items"`
	InventoryLines []rampLine   `json:"inventory_line_items"`
	Payment        *rampPayment `json:"payment"`
	Vendor         struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"vendor"`
}

type vendorContact struct {
	Email string `json:"email"`
}

type vendorCreate struct {
	Name       string `json:"name"`
	ExternalID string `json:"external_vendor_id"`
	// Contact is one object despite the plural name: Ramp answers 422 to a list.
	Contact vendorContact `json:"business_vendor_contacts"`
	State   string        `json:"state,omitempty"` // two-letter US code
	// OwnerID is a Ramp user. Ramp takes it only when the vendor is made.
	OwnerID string `json:"vendor_owner_id,omitempty"`
}

type vendorPatch struct {
	State string `json:"state"`
}

type draftLine struct {
	Amount string `json:"amount"` // decimal, in whole currency units
	Memo   string `json:"memo,omitempty"`
}

type draftBill struct {
	VendorID      string      `json:"vendor_id,omitempty"`
	EntityID      string      `json:"entity_id,omitempty"`
	InvoiceNumber string      `json:"invoice_number,omitempty"`
	Currency      string      `json:"invoice_currency,omitempty"`
	IssuedAt      string      `json:"issued_at,omitempty"`
	DueAt         string      `json:"due_at,omitempty"`
	Memo          string      `json:"memo,omitempty"`
	LineItems     []draftLine `json:"line_items,omitempty"`
}

type entity struct {
	ID        string `json:"id"`
	Name      string `json:"entity_name"`
	Currency  string `json:"currency"`
	IsPrimary bool   `json:"is_primary"`
}

type business struct {
	ID   string `json:"id"`
	Name string `json:"business_name_legal"`
}

// api is the Ramp calls of one tenant's connection.
type api struct {
	s    *Service
	pool *pgxpool.Pool
}

// call makes one request with the tenant's token, refreshing once on a 401, and
// decodes the answer into out when out is not nil.
func (a *api) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	token, err := a.s.accessToken(ctx, a.pool, false)
	if err != nil {
		return err
	}
	body, err := a.s.client.Do(ctx, token, method, path, query, in)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		if token, err = a.s.accessToken(ctx, a.pool, true); err != nil {
			return err
		}
		body, err = a.s.client.Do(ctx, token, method, path, query, in)
	}
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("ramp: decode %s: %w", path, err)
	}
	return nil
}

// listPage is one page of a Ramp listing.
type listPage[T any] struct {
	Data []T `json:"data"`
	Page struct {
		Next *string `json:"next"`
	} `json:"page"`
}

// listAll walks a listing. lastID names the cursor Ramp expects in start.
func listAll[T any](ctx context.Context, a *api, path string, query url.Values, lastID func(T) string) ([]T, error) {
	if query == nil {
		query = url.Values{}
	}
	query.Set("page_size", fmt.Sprint(pageSize))
	var out []T
	for n := 0; n < maxPages; n++ {
		var p listPage[T]
		if err := a.call(ctx, http.MethodGet, path, query, nil, &p); err != nil {
			return nil, err
		}
		out = append(out, p.Data...)
		if p.Page.Next == nil || *p.Page.Next == "" || len(p.Data) == 0 {
			return out, nil
		}
		query.Set("start", lastID(p.Data[len(p.Data)-1]))
	}
	return out, nil
}

func (a *api) bills(ctx context.Context, query url.Values) ([]rampBill, error) {
	return listAll(ctx, a, "/bills", query, func(b rampBill) string { return b.ID })
}

func (a *api) draftBills(ctx context.Context, query url.Values) ([]rampBill, error) {
	return listAll(ctx, a, "/bills/drafts", query, func(b rampBill) string { return b.ID })
}

func (a *api) bill(ctx context.Context, id string) (rampBill, error) {
	var b rampBill
	err := a.call(ctx, http.MethodGet, "/bills/"+url.PathEscape(id), nil, nil, &b)
	return b, err
}

func (a *api) createDraft(ctx context.Context, d draftBill) (string, error) {
	var out rampBill
	if err := a.call(ctx, http.MethodPost, "/bills/drafts", nil, d, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("ramp: draft bill created without an id")
	}
	return out.ID, nil
}

func (a *api) updateDraft(ctx context.Context, id string, d draftBill) error {
	d.VendorID = "" // a draft keeps its vendor
	return a.call(ctx, http.MethodPatch, "/bills/drafts/"+url.PathEscape(id), nil, d, nil)
}

func (a *api) vendor(ctx context.Context, id string) (rampVendor, error) {
	var v rampVendor
	err := a.call(ctx, http.MethodGet, "/vendors/"+url.PathEscape(id), nil, nil, &v)
	return v, err
}

func (a *api) vendors(ctx context.Context, query url.Values) ([]rampVendor, error) {
	return listAll(ctx, a, "/vendors", query, func(v rampVendor) string { return v.ID })
}

func (a *api) updateVendor(ctx context.Context, id string, v vendorPatch) error {
	return a.call(ctx, http.MethodPatch, "/vendors/"+url.PathEscape(id), nil, v, nil)
}

func (a *api) users(ctx context.Context) ([]rampUser, error) {
	return listAll(ctx, a, "/users", nil, func(u rampUser) string { return u.ID })
}

func (a *api) createVendor(ctx context.Context, v vendorCreate) (string, error) {
	var out rampVendor
	if err := a.call(ctx, http.MethodPost, "/vendors", nil, v, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("ramp: vendor created without an id")
	}
	return out.ID, nil
}
