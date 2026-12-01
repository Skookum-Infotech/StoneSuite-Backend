package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Skookum-Infotech/go-rag/rag"
)

// Request settings for the no-think client, matching go-rag's ollama.LLMClient
// so the only difference between the two clients is "think": false.
const (
	noThinkTimeout     = 100 * time.Second
	noThinkNumCtx      = 4096
	noThinkNumPredict  = 300
	noThinkTemperature = 0.0
	maxErrBody         = 4 << 10
)

// noThinkClient calls Ollama's /api/chat directly with "think": false. go-rag's
// client has no think option, and thinking models (gemma4, qwen3) otherwise
// spend the token budget on hidden reasoning and return an empty or cut-off
// answer.
type noThinkClient struct {
	base, model, keepAlive string
	http                   *http.Client
}

// newNoThinkClient builds a no-think client for the given Ollama base URL and model.
func newNoThinkClient(base, model, keepAlive string) *noThinkClient {
	return &noThinkClient{base: base, model: model, keepAlive: keepAlive, http: &http.Client{Timeout: noThinkTimeout}}
}

type noThinkMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type noThinkOptions struct {
	NumCtx      int     `json:"num_ctx"`
	NumPredict  int     `json:"num_predict"`
	Temperature float64 `json:"temperature"`
}

type noThinkRequest struct {
	Model     string           `json:"model"`
	Messages  []noThinkMessage `json:"messages"`
	Stream    bool             `json:"stream"`
	Think     bool             `json:"think"`
	Format    json.RawMessage  `json:"format"`
	KeepAlive string           `json:"keep_alive,omitempty"`
	Options   noThinkOptions   `json:"options"`
}

type noThinkResponse struct {
	Message         noThinkMessage `json:"message"`
	PromptEvalCount int            `json:"prompt_eval_count"`
	EvalCount       int            `json:"eval_count"`
	DoneReason      string         `json:"done_reason"`
}

// ChatJSON sends one schema-constrained chat request with thinking disabled and
// reports token usage on ctx the same way go-rag's client does.
func (c *noThinkClient) ChatJSON(ctx context.Context, system string, messages []rag.Message, schema []byte) (string, error) {
	msgs := make([]noThinkMessage, 0, len(messages)+1)
	if system != "" {
		msgs = append(msgs, noThinkMessage{Role: "system", Content: system})
	}
	for _, m := range messages {
		msgs = append(msgs, noThinkMessage{Role: m.Role, Content: m.Content})
	}
	body, err := json.Marshal(noThinkRequest{
		Model: c.model, Messages: msgs, Format: schema, KeepAlive: c.keepAlive,
		Options: noThinkOptions{NumCtx: noThinkNumCtx, NumPredict: noThinkNumPredict, Temperature: noThinkTemperature},
	})
	if err != nil {
		return "", fmt.Errorf("marshal chat request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("ollama chat: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
		return "", fmt.Errorf("ollama chat: status %d: %s", resp.StatusCode, b)
	}
	var out noThinkResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode chat response: %w", err)
	}
	rag.ReportUsage(ctx, rag.Usage{
		PromptTokens: out.PromptEvalCount, CompletionTokens: out.EvalCount, Truncated: out.DoneReason == "length",
	})
	if out.Message.Content == "" {
		return "", fmt.Errorf("ollama chat: empty response")
	}
	return out.Message.Content, nil
}
