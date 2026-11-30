package usage

import (
	"context"
	"time"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"
)

// MeteredEmbedder wraps an embedder so the input tokens of every call made for
// a tenant (see TenantFrom / WithSource) reach the daily usage rollup. Calls
// with no tenant, such as the platform help corpus, and warm-ups are not
// recorded. It is the embedding counterpart of MeteredLLM.
type MeteredEmbedder struct {
	inner ragcore.Embedder
	model string
	rec   entryRecorder
	now   func() time.Time
}

// NewMeteredEmbedder wraps inner; model names the rollup row (the configured
// embedding model).
func NewMeteredEmbedder(inner ragcore.Embedder, model string, rec entryRecorder) *MeteredEmbedder {
	return &MeteredEmbedder{inner: inner, model: model, rec: rec, now: time.Now}
}

// Embed meters one call. Tokens are recorded even when it failed after the
// model had already done some of the work. They are not passed on to a usage
// slot of the caller's, which counts chat tokens.
func (m *MeteredEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	inner, slot := ragcore.WithUsage(ctx)
	out, err := m.inner.Embed(inner, texts)
	recordUsage(ctx, m.rec, m.model, m.now, *slot)
	return out, err
}

// Fingerprint keeps the wrapped embedder's identity ("" when it has none):
// stored vectors are compared against it, so wrapping must not change it.
func (m *MeteredEmbedder) Fingerprint() string {
	if f, ok := m.inner.(ragcore.Fingerprinter); ok {
		return f.Fingerprint()
	}
	return ""
}
