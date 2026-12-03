package salesforce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// apiVersion is the REST API version every request targets; keep in step with
// the SOAP envelope's endpoint in convert.go.
const apiVersion = "v62.0"

// SObject REST paths, by object type.
var objectPaths = map[string]string{
	ObjectLead:    "/services/data/" + apiVersion + "/sobjects/Lead",
	ObjectAccount: "/services/data/" + apiVersion + "/sobjects/Account",
	ObjectContact: "/services/data/" + apiVersion + "/sobjects/Contact",
}

// soqlPath runs a SOQL query.
const soqlPath = "/services/data/" + apiVersion + "/query"

// api is one tenant's authenticated view of the Salesforce API for one sync run.
type api struct {
	client *Client

	// cred returns an access token and the org's instance URL; force refreshes first.
	cred func(ctx context.Context, force bool) (token, instanceURL string, err error)
}

func (s *Service) apiFor(pool *pgxpool.Pool) *api {
	return &api{
		client: s.client,
		cred: func(ctx context.Context, force bool) (string, string, error) {
			return s.accessToken(ctx, pool, force)
		},
	}
}

// call sends one JSON request and decodes a 2xx answer into out (which may be
// nil). A 401 refreshes the token once. Any other non-2xx is an *APIError.
func (a *api) call(ctx context.Context, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("salesforce: encode request: %w", err)
		}
		payload = b
	}
	token, instanceURL, err := a.cred(ctx, false)
	if err != nil {
		return err
	}
	refreshed := false
	for {
		body, status, err := a.client.send(ctx, instanceURL, token, method, path, payload)
		if err != nil {
			return err
		}
		switch {
		case status == http.StatusUnauthorized && !refreshed:
			refreshed = true
			if token, instanceURL, err = a.cred(ctx, true); err != nil {
				return err
			}
		case status >= http.StatusOK && status < http.StatusMultipleChoices:
			if out != nil && len(body) > 0 {
				if err := json.Unmarshal(body, out); err != nil {
					return fmt.Errorf("salesforce: decode %s %s: %w", method, path, err)
				}
			}
			return nil
		case status == http.StatusNoContent:
			return nil
		default:
			return &APIError{Status: status, Body: truncate(string(body))}
		}
	}
}

// statusIs reports whether err is a Salesforce answer with this status.
func statusIs(err error, status int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

// sobjectResult is what a create/update answers.
type sobjectResult struct {
	ID      string   `json:"id"`
	Success bool     `json:"success"`
	Errors  []string `json:"errors"`
}

// get reads one object's named fields. ok=false when Salesforce no longer has it
// (deleted).
func (a *api) get(ctx context.Context, objectType, id string, fields ...string) (map[string]any, bool, error) {
	q := url.Values{"fields": {strings.Join(fields, ",")}}
	var obj map[string]any
	err := a.call(ctx, http.MethodGet, objectPaths[objectType]+"/"+url.PathEscape(id)+"?"+q.Encode(), nil, &obj)
	if statusIs(err, http.StatusNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return obj, true, nil
}

// findBy returns the id of the first object whose field equals value (SOQL,
// single-quoted and escaped), or ok=false. extraWhere, if set, is ANDed in as-is
// (a trusted literal, e.g. "IsConverted = false").
func (a *api) findBy(ctx context.Context, objectType, field, value, extraWhere string) (id string, ok bool, err error) {
	where := fmt.Sprintf("%s = '%s'", field, soqlEscape(value))
	if extraWhere != "" {
		where += " AND " + extraWhere
	}
	soql := fmt.Sprintf("SELECT Id FROM %s WHERE %s LIMIT 1", sobjectName(objectType), where)
	var resp struct {
		Records []struct {
			ID string `json:"Id"`
		} `json:"records"`
	}
	if err := a.call(ctx, http.MethodGet, soqlPath+"?"+url.Values{"q": {soql}}.Encode(), nil, &resp); err != nil {
		return "", false, err
	}
	if len(resp.Records) == 0 {
		return "", false, nil
	}
	return resp.Records[0].ID, true, nil
}

// create makes a new object and returns its id.
func (a *api) create(ctx context.Context, objectType string, props map[string]any) (string, error) {
	var res sobjectResult
	if err := a.call(ctx, http.MethodPost, objectPaths[objectType], props, &res); err != nil {
		return "", err
	}
	if !res.Success || res.ID == "" {
		return "", fmt.Errorf("salesforce: create %s failed: %s", objectType, strings.Join(res.Errors, "; "))
	}
	return res.ID, nil
}

// update writes props onto an existing object. PATCH answers 204 with no body.
func (a *api) update(ctx context.Context, objectType, id string, props map[string]any) error {
	return a.call(ctx, http.MethodPatch, objectPaths[objectType]+"/"+url.PathEscape(id), props, nil)
}

func sobjectName(objectType string) string {
	switch objectType {
	case ObjectLead:
		return "Lead"
	case ObjectAccount:
		return "Account"
	case ObjectContact:
		return "Contact"
	}
	return ""
}

// soqlEscape escapes a value for a single-quoted SOQL literal.
func soqlEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `'`, `\'`)
}
