package controllers

import (
	"context"
	"log/slog"
	"net/http"

	"stonesuite-backend/middleware"
	"stonesuite-backend/tenancy"
	"stonesuite-backend/workflow"
)

// sessionIDHeader carries the client session id stamped on audit rows.
const sessionIDHeader = "X-Session-Id"

// auditCtx returns the request context carrying the provenance (actor, IP,
// session, app version) a store needs to write its audit row inside its own
// transaction via workflow.LogAuditTx. An empty actorUserID is resolved from
// the signed-in identity, so no audited write is left without its user.
func auditCtx(r *http.Request, actorUserID string) context.Context {
	req := workflow.AuditRequest{
		ActorUserID: actorUserID,
		IPAddress:   clientIP(r),
		SessionID:   r.Header.Get(sessionIDHeader),
		AppVersion:  appVersion,
	}
	if pool, err := tenancy.PoolFromContext(r.Context()); err == nil {
		req.Reader = pool
		if req.ActorUserID == "" {
			req.ActorUserID = requestActorUserID(r, pool)
		}
	}
	return workflow.WithAuditRequest(r.Context(), req)
}

// requestActorUserID is the tenant users.id of the signed-in caller, or "" for
// a request with no user (webhooks) or an identity with no tenant user.
func requestActorUserID(r *http.Request, q workflow.Querier) string {
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		return ""
	}
	id, err := workflow.UserIDByIdentity(r.Context(), q, payload.ID)
	if err != nil {
		slog.WarnContext(r.Context(), "audit: actor not resolved", "identity", payload.ID, "error", err)
		return ""
	}
	return id
}
