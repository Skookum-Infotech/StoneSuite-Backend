package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNoThinkClientSendsThinkFalse checks the request body and usage reporting.
func TestNoThinkClientSendsThinkFalse(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"{\"template\":\"help\",\"slots\":{}}"},"prompt_eval_count":12,"eval_count":7,"done_reason":"stop"}`))
	}))
	defer srv.Close()

	ctx, usage := rag.WithUsage(context.Background())
	out, err := newNoThinkClient(srv.URL, "m", "").ChatJSON(ctx, "sys", []rag.Message{{Role: "user", Content: "q"}}, []byte(`{"type":"object"}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"template":"help","slots":{}}`, out)
	assert.Equal(t, false, got["think"])
	assert.Equal(t, false, got["stream"])
	assert.Equal(t, 12, usage.PromptTokens)
	assert.Equal(t, 7, usage.CompletionTokens)
}
