package hubspot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testAPI builds an api over a test server. Tokens are "t0", then "t1" after a
// forced refresh; waits are recorded instead of slept.
func testAPI(t *testing.T, h http.HandlerFunc) (*api, *[]time.Duration) {
	t.Helper()
	refreshes := 0
	var waits []time.Duration
	a := &api{
		client: testClient(t, h),
		token: func(_ context.Context, force bool) (string, error) {
			if force {
				refreshes++
			}
			return []string{"t0", "t1"}[min(refreshes, 1)], nil
		},
		wait: func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		},
	}
	return a, &waits
}

func TestCallDecodesAndSendsJSON(t *testing.T) {
	a, _ := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/crm/v3/objects/contacts", r.URL.Path)
		assert.Equal(t, "Bearer t0", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, _ := io.ReadAll(r.Body)
		assert.JSONEq(t, `{"properties":{"email":"a@b.co"}}`, string(body))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"501","properties":{"email":"a@b.co"}}`))
	})
	id, err := a.create(context.Background(), ObjectContact, map[string]string{"email": "a@b.co"})
	require.NoError(t, err)
	assert.Equal(t, "501", id)
}

func TestCallRefreshesOnceOn401(t *testing.T) {
	calls := 0
	a, _ := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") == "Bearer t0" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	require.NoError(t, a.update(context.Background(), ObjectContact, "7", map[string]string{"phone": "1"}))
	assert.Equal(t, 2, calls)
}

func TestCallGivesUpAfterSecond401(t *testing.T) {
	a, _ := testAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	err := a.update(context.Background(), ObjectContact, "7", map[string]string{"phone": "1"})
	assert.True(t, statusIs(err, http.StatusUnauthorized))
}

func TestCallRetriesRateLimit(t *testing.T) {
	calls := 0
	a, waits := testAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	require.NoError(t, a.associate(context.Background(), "1", "2"))
	assert.Equal(t, 3, calls)
	assert.Equal(t, []time.Duration{rateBackoff, rateBackoff}, *waits)
}

func TestCallRateLimitExhausted(t *testing.T) {
	a, waits := testAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	err := a.associate(context.Background(), "1", "2")
	assert.True(t, statusIs(err, http.StatusTooManyRequests))
	assert.Len(t, *waits, maxRateRetries)
}

func TestGetMissingObject(t *testing.T) {
	a, _ := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/crm/v3/objects/companies/9", r.URL.Path)
		assert.Equal(t, []string{"lifecyclestage"}, r.URL.Query()["properties"])
		w.WriteHeader(http.StatusNotFound)
	})
	_, found, err := a.get(context.Background(), ObjectCompany, "9", propLifecycle)
	require.NoError(t, err)
	assert.False(t, found)
}

func TestFindBy(t *testing.T) {
	a, _ := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/crm/v3/objects/contacts/search", r.URL.Path)
		var req struct {
			FilterGroups []struct {
				Filters []map[string]string `json:"filters"`
			} `json:"filterGroups"`
			Properties []string `json:"properties"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, map[string]string{"propertyName": "email", "operator": "EQ", "value": "a@b.co"}, req.FilterGroups[0].Filters[0])
		assert.Equal(t, []string{"lifecyclestage"}, req.Properties)
		_, _ = w.Write([]byte(`{"total":1,"results":[{"id":"44","properties":{"lifecyclestage":"lead"}}]}`))
	})
	obj, found, err := a.findBy(context.Background(), ObjectContact, propEmail, "a@b.co", propLifecycle)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "44", obj.ID)
	assert.Equal(t, "lead", obj.Properties[propLifecycle])
}

func TestFindByNoMatch(t *testing.T) {
	a, _ := testAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"total":0,"results":[]}`))
	})
	_, found, err := a.findBy(context.Background(), ObjectCompany, propName, "Acme", propLifecycle)
	require.NoError(t, err)
	assert.False(t, found)
}

func TestCreateIfMissing(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantOK  bool
		wantErr bool
	}{
		{"created", http.StatusCreated, true, false},
		{"already there", http.StatusConflict, true, false},
		{"no schema permission", http.StatusForbidden, false, false},
		{"server error", http.StatusInternalServerError, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, _ := testAPI(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) })
			ok, err := createIfMissing(context.Background(), a, "/crm/v3/properties/contacts", map[string]any{"name": "x"})
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}

func TestEnsureCustomCachesPerHub(t *testing.T) {
	calls := 0
	a, _ := testAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusConflict)
	})
	s := &Service{}
	ok, err := s.ensureCustom(context.Background(), a, 42)
	require.NoError(t, err)
	assert.True(t, ok)
	// one group + every field, on contacts and on companies
	assert.Equal(t, 2*(1+len(customProperties)), calls)
	ok, err = s.ensureCustom(context.Background(), a, 42)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, 2*(1+len(customProperties)), calls, "second run uses the cache")
}
