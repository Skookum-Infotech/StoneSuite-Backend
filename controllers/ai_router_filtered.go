package controllers

import (
	"context"
	"errors"
	"time"

	"stonesuite-backend/ai"
	"stonesuite-backend/airouter"
	"stonesuite-backend/authz"
	"stonesuite-backend/globalsearch"
	"stonesuite-backend/salesorder"
)

// Record types the router can filter (each needs a registered AI Filter hook).
const (
	routerTypeInvoice       = "invoice"
	routerTypeQuote         = "quote"
	routerTypeSalesOrder    = "sales_order"
	routerTypePurchaseOrder = "purchase_order"
)

// routerFilterTypes are the record types count, list and sum may target in v1.
var routerFilterTypes = map[string]bool{
	routerTypeInvoice: true, routerTypeQuote: true, routerTypeSalesOrder: true, routerTypePurchaseOrder: true,
}

// routerStatusCodes maps the router's status enum to lkp_record_status codes;
// a status absent here (converted) falls through.
var routerStatusCodes = map[string]string{
	airouter.StatusDraft:           "DRFT",
	airouter.StatusPendingApproval: "PAPV",
	airouter.StatusApproved:        "APPV",
	airouter.StatusSent:            "SENT",
	airouter.StatusPartiallyPaid:   "PART",
	airouter.StatusPaid:            "PAID",
	airouter.StatusRejected:        "RJCT",
	airouter.StatusExpired:         "EXPR",
	airouter.StatusCancelled:       "CANC",
	airouter.StatusClosed:          "CLSD",
}

// routerOpenCodes is what "open" means per record type, matching the dashboards:
// a quote or purchase order out with the other party, a committed sales order.
// An open invoice is an unpaid one (see buildRouterFilter).
var routerOpenCodes = map[string][]string{
	routerTypeQuote:         {"SENT"},
	routerTypeSalesOrder:    salesorder.OpenStatusCodes,
	routerTypePurchaseOrder: {"SENT", "PART"},
}

// routeFiltered answers count, list and sum questions through the module's own
// scoped Filter hook. Anything the module cannot express falls through.
func routeFiltered(ctx context.Context, deps routerDeps, in routerInput, route airouter.Route, today time.Time) routerOutcome {
	s := route.Slots
	tmpl := route.Template
	if !routerFilterTypes[s.RecordType] || !deps.hasFilter(s.RecordType) {
		return fallThrough(tmpl, reasonRecordType)
	}
	scope := in.grants[s.RecordType]
	if scope != ai.ScopeAll && scope != ai.ScopeOwn {
		return fallThrough(tmpl, reasonRecordType)
	}
	isPO := s.RecordType == routerTypePurchaseOrder
	if (s.CustomerName != "" && isPO) || (s.VendorName != "" && !isPO) {
		return fallThrough(tmpl, reasonNameSide)
	}
	f, dateField, ok := buildRouterFilter(s, today)
	if !ok {
		return fallThrough(tmpl, routerFilterReason(s))
	}
	f.Unpaid = f.Unpaid || asksUnpaid(in.question, priorUserTurns(in.history), s)

	partyName := ""
	if s.CustomerName != "" || s.VendorName != "" {
		kind, name := kindCustomer, s.CustomerName
		if isPO {
			kind, name = kindVendor, s.VendorName
		}
		results, err := deps.searchEntity(ctx, kind, name)
		if err != nil {
			return fallThrough(tmpl, reasonEntity)
		}
		pick := pickEntity(kind, name, results)
		if !pick.resolved() {
			return clarifyOutcome(tmpl, pick.clarify)
		}
		partyName = pick.name
		if isPO {
			f.VendorUUID = pick.id
		} else {
			internalID, err := deps.customerID(ctx, pick.id)
			if err != nil {
				return fallThrough(tmpl, reasonEntity)
			}
			f.CustomerID = internalID
		}
	}

	rows, more, err := deps.filter(ctx, s.RecordType, authz.Scope(scope), f)
	if errors.Is(err, globalsearch.ErrFilterUnsupported) {
		return fallThrough(tmpl, reasonUnsupported)
	}
	if err != nil {
		return fallThrough(tmpl, reasonFilter)
	}
	desc := describeRouterFilter(s, f.Unpaid, dateField, partyName)
	res := renderRouterAnswer(tmpl, recordTypeLabel(s.RecordType), desc, f.Unpaid || f.Overdue, rows, more)
	return routerOutcome{res: res, route: routeRouter, kind: routerOutcomeAnswered, template: tmpl}
}

// buildRouterFilter maps validated slots to an AIFilter (names resolved later)
// and the effective date field; ok=false means the slots cannot be expressed.
func buildRouterFilter(s airouter.Slots, today time.Time) (f globalsearch.AIFilter, dateField string, ok bool) {
	f = globalsearch.AIFilter{AmountMin: s.AmountMin, AmountMax: s.AmountMax, Overdue: s.Overdue, Today: today}
	switch s.Status {
	case "":
	case airouter.StatusOpen:
		f.StatusCodes = routerOpenCodes[s.RecordType]
		f.Unpaid = s.RecordType == routerTypeInvoice
	default:
		code, mapped := routerStatusCodes[s.Status]
		if !mapped {
			return f, "", false
		}
		f.StatusCodes = []string{code}
	}
	if s.DateFrom != nil || s.DateTo != nil {
		switch s.DateField {
		case "", airouter.DateFieldCreated:
			dateField = globalsearch.AIFilterDateCreated
		case airouter.DateFieldDue:
			dateField = globalsearch.AIFilterDateDue
		default:
			return f, "", false
		}
		f.DateField, f.From, f.To = dateField, s.DateFrom, s.DateTo
	}
	return f, dateField, true
}

// routerFilterReason names why buildRouterFilter refused s.
func routerFilterReason(s airouter.Slots) string {
	if _, mapped := routerStatusCodes[s.Status]; s.Status != "" && s.Status != airouter.StatusOpen && !mapped {
		return reasonStatus
	}
	return reasonDateField
}
