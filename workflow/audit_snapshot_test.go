package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocumentSnapshot(t *testing.T) {
	doc := map[string]any{
		"memo": "net 30", "updatedAt": "2026-01-01", "statusCode": "DRFT",
		"customer": map[string]any{"id": "c1", "name": "Acme", "email": "a@acme.test"},
		"items":    []any{map[string]any{"quantity": 2}},
	}
	got := DocumentSnapshot(doc, map[string]any{"status": "Draft"})

	assert.Equal(t, "net 30", got["memo"])
	assert.Equal(t, "Draft", got["status"])
	assert.Equal(t, map[string]any{"id": "c1", "name": "Acme"}, got["customer"])
	assert.Len(t, got["items"], 1)
	assert.NotContains(t, got, "updatedAt")
	assert.NotContains(t, got, "statusCode")
}

func TestDocumentSnapshot_UnmarshallableFallsBackToSummary(t *testing.T) {
	summary := map[string]any{"id": "x"}
	assert.Equal(t, summary, DocumentSnapshot(make(chan int), summary))
}

func TestReadBeforeAudit(t *testing.T) {
	type rec struct{ n int }
	ok := func(context.Context, Querier, string) (*rec, error) { return &rec{n: 1}, nil }
	failing := func(context.Context, Querier, string) (*rec, error) { return nil, errors.New("boom") }
	withReader := WithAuditRequest(context.Background(), AuditRequest{Reader: &stubQuerier{}})

	cases := []struct {
		name string
		ctx  context.Context
		get  func(context.Context, Querier, string) (*rec, error)
		want bool
	}{
		{"no audit request", context.Background(), ok, false},
		{"no reader", WithAuditRequest(context.Background(), AuditRequest{}), ok, false},
		{"read fails", withReader, failing, false},
		{"read succeeds", withReader, ok, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, found := ReadBeforeAudit(tc.ctx, "id", tc.get)
			require.Equal(t, tc.want, found)
			assert.Equal(t, tc.want, got != nil)
		})
	}
}

// stubQuerier satisfies Querier for tests that never query it.
type stubQuerier struct{ Querier }
