package agentaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"stonesuite-backend/authz"
	"stonesuite-backend/crmactivity"
	"stonesuite-backend/proposedaction"
)

// CRM record-type codes on lkp_record_type, mapped to the RBAC resource that
// governs each stage (the customer table backs lead, prospect and customer).
const (
	recordTypeLead     = "LEAD"
	recordTypeProspect = "PROS"
	recordTypeCustomer = "CUST"
)

// crmTaskPayload is the proposal payload for a task logged on a CRM record.
// CustomerName is display-only (Preview has no DB handle); Execute ignores it.
type crmTaskPayload struct {
	SourceRef    string `json:"sourceRef"`
	CustomerID   string `json:"customerId"`
	CustomerName string `json:"customerName,omitempty"`
	Subject      string `json:"subject"`
	Body         string `json:"body,omitempty"`
}

// activityBody mirrors the crmactivity create JSON (its fields struct is unexported).
type activityBody struct {
	ActivityType string `json:"activityType"`
	Subject      string `json:"subject"`
	Body         string `json:"body"`
}

// crmActivityExecutor logs a task through crmactivity.CreateTx.
type crmActivityExecutor struct{}

// Resource returns the crm_activity RBAC resource.
func (crmActivityExecutor) Resource() authz.Resource { return authz.ResourceCRMActivity }

func parseCRMTask(raw json.RawMessage) (crmTaskPayload, error) {
	var p crmTaskPayload
	if err := strictDecode(raw, &p); err != nil {
		return p, err
	}
	checks := []error{
		checkText("sourceRef", p.SourceRef, maxSourceRef, true, false),
		checkUUID("customerId", p.CustomerID),
		checkText("customerName", p.CustomerName, maxName, false, false),
		checkText("subject", p.Subject, maxSubject, true, false),
		checkText("body", p.Body, maxBody, false, true),
	}
	for _, err := range checks {
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

// Validate strictly decodes and checks the payload.
func (crmActivityExecutor) Validate(_ context.Context, payload json.RawMessage) error {
	_, err := parseCRMTask(payload)
	return err
}

// Preview renders the human-readable summary.
func (crmActivityExecutor) Preview(_ context.Context, payload json.RawMessage) (proposedaction.Preview, error) {
	p, err := parseCRMTask(payload)
	if err != nil {
		return proposedaction.Preview{}, err
	}
	fields := []proposedaction.PreviewField{{Label: "Subject", Value: p.Subject}}
	summary := "New task"
	if p.CustomerName != "" {
		fields = append(fields, proposedaction.PreviewField{Label: "Customer", Value: p.CustomerName})
		summary = "New task for " + p.CustomerName
	}
	if p.Body != "" {
		fields = append(fields, proposedaction.PreviewField{Label: "Details", Value: p.Body})
	}
	return proposedaction.Preview{Title: "Log task '" + p.Subject + "'", Summary: summary, Fields: fields}, nil
}

// InScope reports whether the parent CRM record is readable by the caller.
//
// The scope argument is for crm_activity, not for the parent, so it is not
// used. Instead the parent's own RBAC resource (lead, prospect or customer,
// by record type) is re-checked for read under the caller's CURRENT grants,
// then the same owner rule as the CRM handlers applies: scope all passes,
// anything else requires the record's owner to be the caller (fail-closed).
// A missing or soft-deleted record, or an unrecognised record type, is false.
func (crmActivityExecutor) InScope(ctx context.Context, q proposedaction.Querier, _ authz.Scope, caller proposedaction.Caller, _ proposedaction.Kind, payload json.RawMessage) (bool, error) {
	p, err := parseCRMTask(payload)
	if err != nil {
		return false, err
	}
	var typeCode, ownerUserID string
	err = q.QueryRow(ctx, `
		SELECT rt.record_type_code, COALESCE(ou.id::text, '')
		FROM customer c
		JOIN lkp_record_type rt ON rt.record_type_id = c.record_type
		LEFT JOIN employee oe ON oe.employee_id = c.customer_crm_owner_user_id
		LEFT JOIN users ou ON ou.id = oe.employee_user_id
		WHERE c.customer_uuid = $1 AND c.customer_deleted_at IS NULL`, p.CustomerID).Scan(&typeCode, &ownerUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load task parent record: %w", err)
	}
	res, ok := parentResource(typeCode)
	if !ok {
		return false, nil
	}
	dec, err := authz.Check(ctx, q, caller.IdentityID, res, authz.ActionRead)
	if err != nil {
		return false, fmt.Errorf("check parent read: %w", err)
	}
	if !dec.Allowed {
		return false, nil
	}
	if dec.Scope == authz.ScopeAll {
		return true, nil
	}
	return caller.UserID != "" && ownerUserID != "" && ownerUserID == caller.UserID, nil
}

// parentResource maps a CRM record-type code to its RBAC resource.
func parentResource(code string) (authz.Resource, bool) {
	switch code {
	case recordTypeLead:
		return authz.ResourceLead, true
	case recordTypeProspect:
		return authz.ResourceProspect, true
	case recordTypeCustomer:
		return authz.ResourceCustomer, true
	}
	return "", false
}

// Execute logs the task and its audit row inside the confirm tx.
func (crmActivityExecutor) Execute(ctx context.Context, tx pgx.Tx, caller proposedaction.Caller, payload json.RawMessage) (proposedaction.ResultRef, error) {
	p, err := parseCRMTask(payload)
	if err != nil {
		return proposedaction.ResultRef{}, err
	}
	raw, err := json.Marshal(activityBody{ActivityType: crmactivity.ActivityTypeTask, Subject: p.Subject, Body: p.Body})
	if err != nil {
		return proposedaction.ResultRef{}, fmt.Errorf("marshal activity input: %w", err)
	}
	var in crmactivity.CreateActivityInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return proposedaction.ResultRef{}, fmt.Errorf("build activity input: %w", err)
	}
	emp, err := actorEmployeeID(ctx, tx, caller.UserID)
	if err != nil {
		return proposedaction.ResultRef{}, err
	}
	act, err := crmactivity.CreateTx(ctx, tx, p.CustomerID, in, emp)
	if err != nil {
		return proposedaction.ResultRef{}, fmt.Errorf("create proposed task: %w", err)
	}
	snap := map[string]any{"id": act.ID, "customerId": p.CustomerID, "activityType": crmactivity.ActivityTypeTask, "subject": p.Subject}
	if err := auditCreate(ctx, tx, caller, authz.ResourceCRMActivity, auditTableCRMActivity, act.ID, p.SourceRef, snap); err != nil {
		return proposedaction.ResultRef{}, err
	}
	return proposedaction.ResultRef{Resource: string(authz.ResourceCRMActivity), RecordID: act.ID, Label: p.Subject}, nil
}
