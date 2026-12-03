package hubspot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// maxRateRetries is how often one call is retried after HubSpot answers 429.
	maxRateRetries = 3
	// rateBackoff is the wait before such a retry; HubSpot's limit window is 10s.
	rateBackoff = 2 * time.Second
)

// CRM object paths, by object type.
var objectPaths = map[string]string{
	ObjectContact: "/crm/v3/objects/contacts",
	ObjectCompany: "/crm/v3/objects/companies",
}

// Property paths, by object type.
var propertyPaths = map[string]string{
	ObjectContact: "/crm/v3/properties/contacts",
	ObjectCompany: "/crm/v3/properties/companies",
}

// api is one tenant's authenticated view of the HubSpot API for one sync run.
type api struct {
	client *Client

	// token returns an access token; force refreshes it first.
	token func(ctx context.Context, force bool) (string, error)

	// wait pauses before a rate-limit retry; tests replace it.
	wait func(ctx context.Context, d time.Duration) error
}

func (s *Service) apiFor(pool *pgxpool.Pool) *api {
	return &api{
		client: s.client,
		token: func(ctx context.Context, force bool) (string, error) {
			t, _, err := s.accessToken(ctx, pool, force)
			return t, err
		},
		wait: sleepCtx,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// call sends one JSON request and decodes a 2xx answer into out (which may be nil).
// A 401 refreshes the token once; a 429 waits and retries. Any other non-2xx is
// an *APIError.
func (a *api) call(ctx context.Context, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("hubspot: encode request: %w", err)
		}
		payload = b
	}
	token, err := a.token(ctx, false)
	if err != nil {
		return err
	}
	refreshed, rateRetries := false, 0
	for {
		body, status, err := a.client.send(ctx, token, method, path, payload)
		if err != nil {
			return err
		}
		switch {
		case status == http.StatusUnauthorized && !refreshed:
			refreshed = true
			if token, err = a.token(ctx, true); err != nil {
				return err
			}
		case status == http.StatusTooManyRequests && rateRetries < maxRateRetries:
			rateRetries++
			if err := a.wait(ctx, rateBackoff); err != nil {
				return err
			}
		case status >= http.StatusOK && status < http.StatusMultipleChoices:
			if out != nil && len(body) > 0 {
				if err := json.Unmarshal(body, out); err != nil {
					return fmt.Errorf("hubspot: decode %s %s: %w", method, path, err)
				}
			}
			return nil
		default:
			return &APIError{Status: status, Body: truncate(string(body))}
		}
	}
}

// statusIs reports whether err is a HubSpot answer with this status.
func statusIs(err error, status int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

// crmObject is a contact or company as HubSpot returns it.
type crmObject struct {
	ID         string            `json:"id"`
	Properties map[string]string `json:"properties"`
}

// get reads one object with the listed properties. ok=false when HubSpot no
// longer has it (deleted or merged away).
func (a *api) get(ctx context.Context, objectType, id string, props ...string) (crmObject, bool, error) {
	q := url.Values{}
	for _, p := range props {
		q.Add("properties", p)
	}
	var obj crmObject
	err := a.call(ctx, http.MethodGet, objectPaths[objectType]+"/"+url.PathEscape(id)+"?"+q.Encode(), nil, &obj)
	if statusIs(err, http.StatusNotFound) {
		return crmObject{}, false, nil
	}
	if err != nil {
		return crmObject{}, false, err
	}
	return obj, true, nil
}

// propertyVersion is one past or present value of a property.
type propertyVersion struct {
	Value     string    `json:"value"`
	Timestamp time.Time `json:"timestamp"`
}

// historyObject is an object with every version of the asked-for properties.
type historyObject struct {
	ID      string                       `json:"id"`
	History map[string][]propertyVersion `json:"propertiesWithHistory"`
}

// fields reduces the history to each property's current value and when it was set.
func (o historyObject) fields() map[string]remoteField {
	out := make(map[string]remoteField, len(o.History))
	for p, versions := range o.History {
		for i, v := range versions {
			if i == 0 || v.Timestamp.After(out[p].ChangedAt) {
				out[p] = remoteField{Value: v.Value, ChangedAt: v.Timestamp}
			}
		}
	}
	return out
}

// getHistory reads one object's listed properties with when each changed. ok=false
// when HubSpot no longer has it.
func (a *api) getHistory(ctx context.Context, objectType, id string, props ...string) (historyObject, bool, error) {
	q := url.Values{}
	for _, p := range props {
		q.Add("propertiesWithHistory", p)
	}
	var obj historyObject
	err := a.call(ctx, http.MethodGet, objectPaths[objectType]+"/"+url.PathEscape(id)+"?"+q.Encode(), nil, &obj)
	if statusIs(err, http.StatusNotFound) {
		return historyObject{}, false, nil
	}
	if err != nil {
		return historyObject{}, false, err
	}
	return obj, true, nil
}

// findBy returns the first object whose property equals value, or ok=false.
func (a *api) findBy(ctx context.Context, objectType, property, value string, props ...string) (crmObject, bool, error) {
	req := map[string]any{
		"filterGroups": []any{map[string]any{"filters": []any{
			map[string]string{"propertyName": property, "operator": "EQ", "value": value},
		}}},
		"properties": props,
		"limit":      1,
	}
	var resp struct {
		Results []crmObject `json:"results"`
	}
	if err := a.call(ctx, http.MethodPost, objectPaths[objectType]+"/search", req, &resp); err != nil {
		return crmObject{}, false, err
	}
	if len(resp.Results) == 0 {
		return crmObject{}, false, nil
	}
	return resp.Results[0], true, nil
}

// create makes a new object and returns its id.
func (a *api) create(ctx context.Context, objectType string, props map[string]string) (string, error) {
	var obj crmObject
	if err := a.call(ctx, http.MethodPost, objectPaths[objectType], map[string]any{"properties": props}, &obj); err != nil {
		return "", err
	}
	if obj.ID == "" {
		return "", fmt.Errorf("hubspot: create %s returned no id", objectType)
	}
	return obj.ID, nil
}

// update writes props onto an existing object.
func (a *api) update(ctx context.Context, objectType, id string, props map[string]string) error {
	return a.call(ctx, http.MethodPatch, objectPaths[objectType]+"/"+url.PathEscape(id), map[string]any{"properties": props}, nil)
}

// associate links a contact to a company with HubSpot's default association.
// Linking an already linked pair is a no-op at HubSpot.
func (a *api) associate(ctx context.Context, contactID, companyID string) error {
	path := "/crm/v4/objects/contact/" + url.PathEscape(contactID) + "/associations/default/company/" + url.PathEscape(companyID)
	return a.call(ctx, http.MethodPut, path, nil, nil)
}
