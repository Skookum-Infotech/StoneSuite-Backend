package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"stonesuite-backend/airouter"
	"stonesuite-backend/authz"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/replenishment"
)

const (
	proposeReorderNoAccess = "You need Replenishment access to reorder stock."
	proposeReorderEmpty    = "Nothing is below its reorder point."
	proposePONoun          = "draft purchase order"
	proposeNoVendorPrefix  = "No vendor on record (not proposed): "
	proposeMaxListedItems  = 10
)

// poLineProposal and poProposal mirror agentaction's purchase_order create payload.
type poLineProposal struct {
	ItemID    string  `json:"itemId"`
	Qty       float64 `json:"qty"`
	UnitPrice float64 `json:"unitPrice"`
}

type poProposal struct {
	SourceRef  string           `json:"sourceRef"`
	VendorID   string           `json:"vendorId"`
	VendorName string           `json:"vendorName,omitempty"`
	Lines      []poLineProposal `json:"lines"`
}

// vendorGroup is the items one vendor will be asked for.
type vendorGroup struct {
	id, name string
	lines    []poLineProposal
	skus     []string
}

// routeReorder proposes one draft purchase order per vendor for items below their reorder point.
func routeReorder(ctx context.Context, deps routerDeps, in routerInput, route airouter.Route, _ time.Time) routerOutcome {
	tmpl := route.Template
	ok, err := deps.canReorder(ctx)
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	if !ok {
		slog.WarnContext(ctx, "security event", "security_event", "permission_denied",
			"source", "ai_router", "resource", authz.ResourceReplenishment, "action", authz.ActionRead, "identity_id", in.identityID)
		return refusedOutcome(tmpl, reasonNoAccess, proposeReorderNoAccess)
	}
	vendorID, vendorName := "", ""
	if name := route.Slots.VendorName; name != "" {
		results, err := deps.searchEntity(ctx, kindVendor, name)
		if err != nil {
			return fallThrough(tmpl, reasonEntity)
		}
		pick := pickEntity(kindVendor, name, results)
		if !pick.resolved() {
			return clarifyOutcome(tmpl, pick.clarify)
		}
		vendorID, vendorName = pick.id, pick.name
	}
	if out, ok := guardCreate(ctx, deps, in, tmpl, authz.ResourcePurchaseOrder, proposeNounPOs); !ok {
		return out
	}
	res, err := deps.loadReplenishment(ctx, time.Now())
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	var needed []replenishment.Item
	ids := []string{}
	for _, it := range res.Items {
		if it.Needed > 0 {
			needed = append(needed, it)
			ids = append(ids, it.InventoryItemID)
		}
	}
	plan := proposalPlan{template: tmpl, resource: authz.ResourcePurchaseOrder, noun: proposePONoun, empty: proposeReorderEmpty}
	if len(needed) == 0 {
		return submitPlan(ctx, deps, in, plan)
	}
	// Unscoped read, safe only because replenishment scope-all was verified above.
	last, err := deps.lastVendors(ctx, ids)
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	groups, noVendor := groupByVendor(needed, last, vendorID, vendorName)
	if len(noVendor) > 0 {
		plan.notes = append(plan.notes, proposeNoVendorPrefix+listSKUs(noVendor))
	}
	for _, g := range groups {
		for i := 0; i < len(g.lines); i += proposeMaxPOLines {
			chunk := g.lines[i:min(i+proposeMaxPOLines, len(g.lines))]
			ref := proposeSourceRefReorder + g.id
			if i > 0 {
				ref += ":" + strconv.Itoa(i/proposeMaxPOLines+1)
			}
			raw, err := json.Marshal(poProposal{SourceRef: ref, VendorID: g.id, VendorName: cleanEntityName(g.name), Lines: chunk})
			if err != nil {
				return fallThrough(tmpl, reasonFilter)
			}
			plan.items = append(plan.items, proposalItem{payload: raw,
				line: fmt.Sprintf("%s — %d %s", cleanEntityName(g.name), len(chunk), pluralize("item", len(chunk)))})
		}
	}
	return submitPlan(ctx, deps, in, plan)
}

// groupByVendor splits items into per-vendor groups (largest first) and the SKUs with no vendor.
// A named vendor takes every item, priced from the item's last PO line when one exists, else 0.
func groupByVendor(items []replenishment.Item, last map[string]purchaseorder.LastVendor, vendorID, vendorName string) ([]*vendorGroup, []string) {
	byVendor := map[string]*vendorGroup{}
	var noVendor []string
	for _, it := range items {
		lv, has := last[it.InventoryItemID]
		id, name := vendorID, vendorName
		if vendorID == "" {
			if !has {
				noVendor = append(noVendor, it.SKU)
				continue
			}
			id, name = lv.VendorUUID, lv.VendorName
		}
		g := byVendor[id]
		if g == nil {
			g = &vendorGroup{id: id, name: name}
			byVendor[id] = g
		}
		price := 0.0
		if has {
			price = lv.UnitPrice
		}
		g.lines = append(g.lines, poLineProposal{ItemID: it.InventoryItemID, Qty: it.Needed, UnitPrice: price})
		g.skus = append(g.skus, it.SKU)
	}
	groups := make([]*vendorGroup, 0, len(byVendor))
	for _, g := range byVendor {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		if len(groups[i].lines) != len(groups[j].lines) {
			return len(groups[i].lines) > len(groups[j].lines)
		}
		if groups[i].name != groups[j].name {
			return groups[i].name < groups[j].name
		}
		return groups[i].id < groups[j].id
	})
	return groups, noVendor
}

// listSKUs joins up to proposeMaxListedItems SKUs, noting how many more there are.
func listSKUs(skus []string) string {
	shown := skus[:min(len(skus), proposeMaxListedItems)]
	out := strings.Join(shown, ", ")
	if rest := len(skus) - len(shown); rest > 0 {
		out += fmt.Sprintf(" and %d more", rest)
	}
	return out + "."
}
