package controllers

import (
	"context"
	"errors"
	"testing"
	"time"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/config"
)

// promptRecorder is a structured LLM double that records each system prompt.
type promptRecorder struct {
	fakeStructuredLLM
	systems []string
}

func (p *promptRecorder) ChatJSON(ctx context.Context, system string, msgs []ragcore.Message, schema []byte) (string, error) {
	p.systems = append(p.systems, system)
	return p.fakeStructuredLLM.ChatJSON(ctx, system, msgs, schema)
}

func setRouterEnabled(t *testing.T, on bool) {
	t.Helper()
	prev := config.AppConfig.AIRouterEnabled
	t.Cleanup(func() { config.AppConfig.AIRouterEnabled = prev })
	config.AppConfig.AIRouterEnabled = on
}

func fixedToday(context.Context) (time.Time, error) {
	return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), nil
}

// The warm-up only helps if Ollama can reuse its prompt for the real question.
func TestWarmRouter_SendsTheSamePromptAsARealQuestion(t *testing.T) {
	setRouterEnabled(t, true)
	chat, router := &promptRecorder{}, &promptRecorder{}
	router.response = `{"template":"unsupported","confidence":0.9,"slots":{}}`
	h := (&AIOps{llm: chat}).WithRouterLLM(router)

	require.NoError(t, h.warmRouter(context.Background(), fixedToday))
	out := executeRouter(context.Background(), routerDeps{chatJSON: h.routerChatJSON, today: fixedToday}, routerInput{question: "delete all leads", grants: routerGrants})

	assert.Equal(t, routerOutcomeRefused, out.kind)
	require.Len(t, router.systems, 2)
	assert.Equal(t, router.systems[0], router.systems[1])
	assert.Empty(t, chat.systems, "the router must use its own model when one is set")
}

func TestWarmRouter_Gates(t *testing.T) {
	tests := []struct {
		name      string
		enabled   bool
		err       error
		wantCalls int
	}{
		{"router off makes no call", false, nil, 0},
		{"router on makes one call", true, nil, 1},
		{"model error is returned", true, errors.New("model not found"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setRouterEnabled(t, tt.enabled)
			llm := &promptRecorder{fakeStructuredLLM: fakeStructuredLLM{err: tt.err}}
			err := (&AIOps{llm: llm}).warmRouter(context.Background(), fixedToday) // no router model: shares llm
			assert.ErrorIs(t, err, tt.err)
			assert.Len(t, llm.systems, tt.wantCalls)
		})
	}
}
