package controllers

import (
	"context"
	"fmt"
	"time"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"

	"stonesuite-backend/airouter"
	"stonesuite-backend/config"
)

// routerWarmQuestion is the throwaway question that loads the router's prompt.
const routerWarmQuestion = "hello"

// WithRouterLLM gives the template router its own model and returns the
// receiver for chaining at construction in main.go. Unset, it shares llm.
func (h *AIOps) WithRouterLLM(llm ragcore.LLMClient) *AIOps {
	h.routerLLM = llm
	return h
}

// routerClient is the template router's model client.
func (h *AIOps) routerClient() ragcore.LLMClient {
	if h.routerLLM != nil {
		return h.routerLLM
	}
	return h.llm
}

// routerChatJSON makes one token-bounded structured call on the router's model.
func (h *AIOps) routerChatJSON(ctx context.Context, system string, msgs []ragcore.Message, schema []byte) (string, error) {
	client := h.routerClient()
	if bounded, ok := client.(tokenBounded); ok {
		client = bounded.WithMaxTokens(routerMaxTokens)
	}
	structured, ok := client.(ragcore.StructuredLLMClient)
	if !ok {
		return "", ragcore.ErrUnavailable
	}
	return structured.ChatJSON(ctx, system, msgs, schema)
}

// warmRouter sends the router's real system prompt once so Ollama loads the
// model and caches the prompt. Uncached, the first question takes longer than
// routerCallTimeout on a CPU box and falls through. No-op when the router is off.
func (h *AIOps) warmRouter(ctx context.Context, today func(context.Context) (time.Time, error)) error {
	if !config.AppConfig.AIRouterEnabled {
		return nil
	}
	if _, ok := h.routerClient().(ragcore.StructuredLLMClient); !ok {
		return nil
	}
	date, err := today(ctx)
	if err != nil {
		return fmt.Errorf("resolve tenant date: %w", err)
	}
	system, err := airouter.SystemPrompt(date)
	if err != nil {
		return fmt.Errorf("build router prompt: %w", err)
	}
	schema, err := airouter.Schema(airouter.RecordTypes)
	if err != nil {
		return fmt.Errorf("build router schema: %w", err)
	}
	if _, err := h.routerChatJSON(ctx, system, airouter.Messages(routerWarmQuestion, nil), schema); err != nil {
		return fmt.Errorf("warm router model: %w", err)
	}
	return nil
}
