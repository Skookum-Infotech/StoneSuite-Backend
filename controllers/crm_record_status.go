package controllers

import (
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/tenancy"
)

// crmRecordResources maps a record type to the permission needed to see it. A sync
// badge is part of viewing the record, so it follows that grant rather than
// integration:read, which most people who work with leads do not hold.
var crmRecordResources = map[string]authz.Resource{
	"lead":     authz.ResourceLead,
	"prospect": authz.ResourceProspect,
	"customer": authz.ResourceCustomer,
}

// crmRecordIDs reads comma-separated record ids: blanks and repeats are dropped and the
// list is cut at limit. ok is false when one is not a record id.
func crmRecordIDs(raw string, limit int) (ids []string, ok bool) {
	seen := map[string]bool{}
	for _, id := range strings.Split(raw, ",") {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			continue
		}
		if !validUUID(id) {
			return nil, false
		}
		seen[id] = true
		if ids = append(ids, id); len(ids) == limit {
			break
		}
	}
	return ids, true
}

// crmRecordStatusRequest reads ?entityType=&ids= for a HubSpot or Salesforce sync badge
// and checks that the caller may view that kind of record. It has already answered the
// request when ok is false.
//
// As for QuickBooks (QuickBooksOps.RecordStatus), the ids come from a scoped response
// the caller already holds, so no per-record scope check is added here.
func crmRecordStatusRequest(w http.ResponseWriter, r *http.Request, limit int) (pool *pgxpool.Pool, ids []string, ok bool) {
	ids, valid := crmRecordIDs(r.URL.Query().Get("ids"), limit)
	if !valid {
		fail(w, http.StatusBadRequest, "ids must be record ids.")
		return nil, nil, false
	}
	pool, ok = crmViewer(w, r)
	return pool, ids, ok
}

// crmViewer checks that the caller may view the kind of record named by ?entityType=
// (lead, prospect or customer) and returns the tenant database. It has already answered
// the request when ok is false.
func crmViewer(w http.ResponseWriter, r *http.Request) (pool *pgxpool.Pool, ok bool) {
	resource, known := crmRecordResources[strings.TrimSpace(r.URL.Query().Get("entityType"))]
	if !known {
		fail(w, http.StatusBadRequest, "entityType must be one of lead, prospect or customer.")
		return nil, false
	}
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, false
	}
	pool, err = tenancy.PoolFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, false
	}
	decision, err := authz.Check(r.Context(), pool, payload.ID, resource, authz.ActionRead)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied", "resource", string(resource), "action", string(authz.ActionRead))
		fail(w, http.StatusForbidden, "You do not have permission to view these records.")
		return nil, false
	}
	return pool, true
}
