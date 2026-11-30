package usage

import (
	"context"
	"errors"
	"testing"
	"time"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenEmbedder reports tokens for each call and returns err.
type tokenEmbedder struct {
	tokens int
	err    error
}

func (e tokenEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if e.tokens > 0 {
		ragcore.ReportUsage(ctx, ragcore.Usage{PromptTokens: e.tokens})
	}
	return make([][]float32, len(texts)), e.err
}

func (tokenEmbedder) Fingerprint() string { return "model\x00prefix" }

type bareEmbedder struct{}

func (bareEmbedder) Embed(context.Context, []string) ([][]float32, error) { return nil, nil }

func TestMeteredEmbedder_Records(t *testing.T) {
	boom := errors.New("boom")
	tenant := WithTenant(context.Background(), "t-1")
	now := time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC)

	tests := []struct {
		name  string
		ctx   context.Context
		inner tokenEmbedder
		want  []TokenEntry
	}{
		{"tenant call", WithSource(tenant, SourceIndex), tokenEmbedder{tokens: 42},
			[]TokenEntry{{TenantID: "t-1", Day: midnightUTC(now), Source: SourceIndex, Model: "embed-model", PromptTokens: 42}}},
		{"failed call still records finished work", WithSource(tenant, SourceAsk), tokenEmbedder{tokens: 7, err: boom},
			[]TokenEntry{{TenantID: "t-1", Day: midnightUTC(now), Source: SourceAsk, Model: "embed-model", PromptTokens: 7}}},
		{"no tokens reported", tenant, tokenEmbedder{}, nil},
		{"no tenant", context.Background(), tokenEmbedder{tokens: 5}, nil},
		{"warmup", WithSource(tenant, SourceWarmup), tokenEmbedder{tokens: 5}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &fakeRecorder{}
			m := NewMeteredEmbedder(tt.inner, "embed-model", rec)
			m.now = func() time.Time { return now }

			out, err := m.Embed(tt.ctx, []string{"a", "b"})

			assert.ErrorIs(t, err, tt.inner.err)
			assert.Len(t, out, 2)
			assert.Equal(t, tt.want, rec.entries)
		})
	}
}

func TestMeteredEmbedder_LeavesCallersUsageSlotAlone(t *testing.T) {
	ctx, slot := ragcore.WithUsage(WithTenant(context.Background(), "t-1"))
	_, err := NewMeteredEmbedder(tokenEmbedder{tokens: 9}, "m", &fakeRecorder{}).Embed(ctx, []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, ragcore.Usage{}, *slot)
}

func TestMeteredEmbedder_Fingerprint(t *testing.T) {
	assert.Equal(t, "model\x00prefix", NewMeteredEmbedder(tokenEmbedder{}, "m", nil).Fingerprint())
	assert.Empty(t, NewMeteredEmbedder(bareEmbedder{}, "m", nil).Fingerprint())
}
