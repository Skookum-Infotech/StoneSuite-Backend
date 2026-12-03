package hubspot

import (
	"context"
	"net/http"
)

// customProperty is one StoneSuite field created in the connected HubSpot account.
type customProperty struct {
	Name  string
	Label string
}

// customProperties are written on both contacts and companies, in the "StoneSuite"
// property group, so HubSpot users can see where a record stands in StoneSuite.
var customProperties = []customProperty{
	{propID, "StoneSuite ID"},
	{propNumber, "StoneSuite number"},
	{propStage, "StoneSuite stage"},
	{propStatus, "StoneSuite status"},
}

// errSchemaScope explains a missing schema permission in the sync log.
const errSchemaScope = "StoneSuite fields could not be added in HubSpot because the connection lacks the schema write " +
	"permission. Disconnect and connect HubSpot again to grant it; records still sync without those fields."

// ensureCustom makes sure the StoneSuite group and fields exist on contacts and
// companies. It answers false (and no error) when the connection is not allowed to
// create them, so the push can go on without them. Success is remembered per hub.
func (s *Service) ensureCustom(ctx context.Context, a *api, hubID int64) (bool, error) {
	if _, done := s.customReady.Load(hubID); done {
		return true, nil
	}
	for _, objectType := range []string{ObjectContact, ObjectCompany} {
		base := propertyPaths[objectType]
		group := map[string]any{"name": propGroup, "label": "StoneSuite"}
		if ok, err := createIfMissing(ctx, a, base+"/groups", group); !ok || err != nil {
			return false, err
		}
		for _, p := range customProperties {
			prop := map[string]any{
				"name": p.Name, "label": p.Label, "groupName": propGroup,
				"type": "string", "fieldType": "text",
			}
			if ok, err := createIfMissing(ctx, a, base, prop); !ok || err != nil {
				return false, err
			}
		}
	}
	s.customReady.Store(hubID, true)
	return true, nil
}

// createIfMissing posts a definition; "already exists" (409) is success, and
// "not allowed" (403) is ok=false without an error.
func createIfMissing(ctx context.Context, a *api, path string, def map[string]any) (bool, error) {
	err := a.call(ctx, http.MethodPost, path, def, nil)
	switch {
	case err == nil, statusIs(err, http.StatusConflict):
		return true, nil
	case statusIs(err, http.StatusForbidden):
		return false, nil
	}
	return false, err
}
