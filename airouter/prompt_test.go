package airouter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxPromptTokens is the budget for the system prompt (approximate, len/4).
const maxPromptTokens = 1400

func TestSystemPrompt(t *testing.T) {
	p, err := SystemPrompt(refToday)
	require.NoError(t, err)
	assert.Contains(t, p, "2026-11-29 (Sunday)")
	assert.LessOrEqual(t, approxTokens(p), maxPromptTokens)
	assert.Contains(t, p, "confidence")
	for _, name := range templateNames() {
		assert.Contains(t, p, name)
	}
	for _, rt := range RecordTypes {
		assert.Contains(t, p, rt)
	}
	assert.Contains(t, p, renderDateTable(refToday))
}

func TestSystemPromptIsStatic(t *testing.T) {
	a, err := SystemPrompt(refToday)
	require.NoError(t, err)
	b, err := SystemPrompt(refToday)
	require.NoError(t, err)
	assert.Equal(t, a, b, "prompt must be deterministic so the model server can cache it")
}

// TestFewShotsParse checks every few-shot answer is itself a valid route.
func TestFewShotsParse(t *testing.T) {
	shots, err := fewShots(refToday)
	require.NoError(t, err)
	for _, s := range shots {
		t.Run(s.Question, func(t *testing.T) {
			_, ok := templateByName(s.Answer.Template)
			assert.True(t, ok)
		})
	}
}
