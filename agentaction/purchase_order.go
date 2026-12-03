package agentaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"stonesuite-backend/authz"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/purchaseorder"
)

// Purchase-order payload limits.
const (
	minPOLines = 1
	maxPOLines = 50
	// maxLineAmount caps a quantity or unit price at one billion.
	maxLineAmount = 1_000_000_000.0
	moneyDecimals = 2
)

// poLinePayload is one proposed purchase-order line.
type poLinePayload struct {
	ItemID    string  `json:"itemId"`
	Qty       float64 `json:"qty"`
	UnitPrice float64 `json:"unitPrice"`
}

// poPayload is the proposal payload for a draft purchase order.
// VendorName is display-only (Preview has no DB handle); Execute ignores it.
type poPayload struct {
	SourceRef  string          `json:"sourceRef"`
	VendorID   string          `json:"vendorId"`
	VendorName string          `json:"vendorName,omitempty"`
	Lines      []poLinePayload `json:"lines"`
}

// poBody mirrors the purchase-order create JSON (its header struct is unexported).
type poBody struct {
	VendorUUID string       `json:"vendorUuid"`
	Items      []poLineBody `json:"items"`
}

// poLineBody mirrors purchaseorder.LineInput's JSON for the fields we set.
type poLineBody struct {
	LineNumber        int     `json:"lineNumber"`
	InventoryItemUUID string  `json:"inventoryItemUuid"`
	Quantity          float64 `json:"quantity"`
	UnitPrice         float64 `json:"unitPrice"`
}

// purchaseOrderExecutor creates a draft PO through purchaseorder.CreateDraftTx.
type purchaseOrderExecutor struct{}

// Resource returns the purchase_order RBAC resource.
func (purchaseOrderExecutor) Resource() authz.Resource { return authz.ResourcePurchaseOrder }

func parsePO(raw json.RawMessage) (poPayload, error) {
	var p poPayload
	if err := strictDecode(raw, &p); err != nil {
		return p, err
	}
	for _, err := range []error{
		checkText("sourceRef", p.SourceRef, maxSourceRef, true, false),
		checkUUID("vendorId", p.VendorID),
		checkText("vendorName", p.VendorName, maxName, false, false),
	} {
		if err != nil {
			return p, err
		}
	}
	if len(p.Lines) < minPOLines || len(p.Lines) > maxPOLines {
		return p, invalid("lines must contain between %d and %d entries", minPOLines, maxPOLines)
	}
	for _, l := range p.Lines {
		if err := checkUUID("itemId", l.ItemID); err != nil {
			return p, err
		}
		if !(l.Qty > 0) || l.Qty > maxLineAmount {
			return p, invalid("qty must be greater than zero")
		}
		if !(l.UnitPrice >= 0) || l.UnitPrice > maxLineAmount {
			return p, invalid("unitPrice must not be negative")
		}
	}
	return p, nil
}

// Validate strictly decodes and checks the payload.
func (purchaseOrderExecutor) Validate(_ context.Context, payload json.RawMessage) error {
	_, err := parsePO(payload)
	return err
}

// Preview renders vendor, line count and total.
func (purchaseOrderExecutor) Preview(_ context.Context, payload json.RawMessage) (proposedaction.Preview, error) {
	p, err := parsePO(payload)
	if err != nil {
		return proposedaction.Preview{}, err
	}
	var total float64
	for _, l := range p.Lines {
		total += l.Qty * l.UnitPrice
	}
	vendor := p.VendorName
	if vendor == "" {
		vendor = "selected vendor"
	}
	fields := []proposedaction.PreviewField{
		{Label: "Vendor", Value: vendor},
		{Label: "Lines", Value: strconv.Itoa(len(p.Lines))},
		{Label: "Total", Value: "$" + strconv.FormatFloat(total, 'f', moneyDecimals, 64)},
	}
	return proposedaction.Preview{Title: "Create draft purchase order for " + vendor, Summary: "New draft purchase order", Fields: fields}, nil
}

// InScope always allows: a new PO has no parent owner, and the store has
// already run authz.Check(purchase_order, create) for the confirming caller.
func (purchaseOrderExecutor) InScope(context.Context, proposedaction.Querier, authz.Scope, proposedaction.Caller, proposedaction.Kind, json.RawMessage) (bool, error) {
	return true, nil
}

// Execute creates the draft PO and its audit row inside the confirm tx.
func (purchaseOrderExecutor) Execute(ctx context.Context, tx pgx.Tx, caller proposedaction.Caller, payload json.RawMessage) (proposedaction.ResultRef, error) {
	p, err := parsePO(payload)
	if err != nil {
		return proposedaction.ResultRef{}, err
	}
	body := poBody{VendorUUID: p.VendorID, Items: make([]poLineBody, len(p.Lines))}
	for i, l := range p.Lines {
		body.Items[i] = poLineBody{LineNumber: i + 1, InventoryItemUUID: l.ItemID, Quantity: l.Qty, UnitPrice: l.UnitPrice}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return proposedaction.ResultRef{}, fmt.Errorf("marshal purchase order input: %w", err)
	}
	var in purchaseorder.CreatePurchaseOrderInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return proposedaction.ResultRef{}, fmt.Errorf("build purchase order input: %w", err)
	}
	emp, err := actorEmployeeID(ctx, tx, caller.UserID)
	if err != nil {
		return proposedaction.ResultRef{}, err
	}
	ref, err := purchaseorder.CreateDraftTx(ctx, tx, in, emp)
	if err != nil {
		return proposedaction.ResultRef{}, fmt.Errorf("create proposed purchase order: %w", err)
	}
	snap := map[string]any{"id": ref.ID, "vendorId": p.VendorID, "lineCount": len(p.Lines)}
	if err := auditCreate(ctx, tx, caller, authz.ResourcePurchaseOrder, auditTablePurchase, ref.ID, p.SourceRef, snap); err != nil {
		return proposedaction.ResultRef{}, err
	}
	return proposedaction.ResultRef{Resource: string(authz.ResourcePurchaseOrder), RecordID: ref.ID, Label: vendorLabel(p)}, nil
}

// vendorLabel is the result label: the vendor name when known.
func vendorLabel(p poPayload) string {
	if p.VendorName != "" {
		return p.VendorName
	}
	return "Purchase order"
}
