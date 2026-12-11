//go:build dbtest

package auditstore

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestList_RecordNumberSearchAndActions(t *testing.T) {
	pool := newTenantTestPool(t)
	ctx := context.Background()
	resource := fmt.Sprintf("auditstore_test_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE resource = $1`, resource)
	})

	_, err := pool.Exec(ctx, `
		INSERT INTO audit_logs (action, resource, resource_id, details, new_value) VALUES
		('create', $1, 'rec-1', '{}'::jsonb, '{"number":"INV_7"}'::jsonb),
		('document.sent', $1, 'rec-1', '{}'::jsonb, NULL),
		('delete', $1, 'rec-2', '{}'::jsonb, '{"number":"INVX7"}'::jsonb)`, resource)
	require.NoError(t, err)

	cases := []struct {
		name   string
		filter Filter
		want   int
	}{
		{"all", Filter{}, 3},
		{"several actions", Filter{Actions: []string{"create", "delete"}}, 2},
		{"search is literal and covers rows without a snapshot", Filter{Search: "inv_7"}, 2},
		{"no match", Filter{Search: "nothing"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filter
			f.Resource, f.Scope = resource, ScopeAll
			entries, _, err := List(ctx, pool, f)
			require.NoError(t, err)
			assert.Len(t, entries, tc.want)
		})
	}

	entries, _, err := List(ctx, pool, Filter{Resource: resource, Actions: []string{"document.sent"}, Scope: ScopeAll})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "INV_7", entries[0].RecordNumber)
}

func TestList_DocumentSendCarriesTheDocumentNumber(t *testing.T) {
	pool := newTenantTestPool(t)
	ctx := context.Background()
	doc := fmt.Sprintf("auditstore_test_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE resource = $1 OR details->>'workflowKey' = $1`, doc)
	})
	_, err := pool.Exec(ctx, `INSERT INTO audit_logs (action, resource, resource_id, new_value) VALUES
		('create', $1, 'doc-1', '{"number":"DOC-9"}'::jsonb)`, doc)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO audit_logs (action, resource, resource_id, details) VALUES
		('document.sent', 'document_send', 'send-1',
		 jsonb_build_object('recordId', 'doc-1', 'workflowKey', $1::text, 'to', jsonb_build_array($1 || '@example.com')))`, doc)
	require.NoError(t, err)

	entries, _, err := List(ctx, pool, Filter{Search: doc + "@example", Scope: ScopeAll})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "DOC-9", entries[0].RecordNumber)
}

func TestCount_IgnoresPaging(t *testing.T) {
	pool := newTenantTestPool(t)
	ctx := context.Background()
	resource := fmt.Sprintf("auditstore_test_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE resource = $1`, resource)
	})
	_, err := pool.Exec(ctx, `INSERT INTO audit_logs (action, resource, resource_id) VALUES
		('create', $1, 'a'), ('update', $1, 'a')`, resource)
	require.NoError(t, err)

	f := Filter{Resource: resource, Scope: ScopeAll, Limit: 1}
	total, err := Count(ctx, pool, f)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
}

func TestList_SearchMatchesWhatIsShownAndHidesDeleteValues(t *testing.T) {
	pool := newTenantTestPool(t)
	ctx := context.Background()
	resource := fmt.Sprintf("auditstore_test_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE resource = $1`, resource)
	})

	_, err := pool.Exec(ctx, `
		INSERT INTO audit_logs (action, resource, resource_id, old_value, new_value, created_at) VALUES
		('update', $1, 'live',
		 '{"number":"A1","coreFields":{"city":"Pune","name":"Unchanged"}}'::jsonb,
		 '{"number":"A1","coreFields":{"city":"Mumbai","name":"Unchanged"}}'::jsonb, '2026-03-04T10:00:00Z'),
		('create', $1, 'gone', NULL, '{"number":"B2","city":"Nagpur"}'::jsonb, '2026-03-05T10:00:00Z'),
		('delete', $1, 'gone', '{"number":"B2","city":"Nagpur"}'::jsonb, NULL, '2026-03-06T10:00:00Z')`, resource)
	require.NoError(t, err)

	cases := []struct {
		search string
		want   int
	}{
		{"mumbai", 1},
		{"pune", 1},
		{"unchanged", 0},
		{"nagpur", 1},
		{"b2", 2},
		{"auditstore test", 3},
		{"updated", 1},
		{"deleted", 1},
		{"system", 3},
		{"04-03-2026, 03:30 PM", 1},
	}
	for _, tc := range cases {
		t.Run(tc.search, func(t *testing.T) {
			f := Filter{Resource: resource, Scope: ScopeAll, Search: tc.search, TimeZone: "Asia/Kolkata"}
			entries, _, err := List(ctx, pool, f)
			require.NoError(t, err)
			assert.Len(t, entries, tc.want)
		})
	}

	entries, _, err := List(ctx, pool, Filter{Resource: resource, Scope: ScopeAll})
	require.NoError(t, err)
	require.Len(t, entries, 3)
	for _, e := range entries {
		assert.Equal(t, e.ResourceID == "gone", e.RecordDeleted)
		assert.Equal(t, e.Action == "delete", e.Details == nil, e.Action)
	}
}
