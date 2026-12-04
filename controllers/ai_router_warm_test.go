package controllers

import (
	"context"
	"fmt"
	"testing"
	"time"

	ragcore "github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const refusedRaw = `{"template":"unsupported","slots":{}}`

func TestRunRouterWarm_WaitsForARunningWarmUp(t *testing.T) {
	h := &AIOps{waker: &fakeWaker{}, warmer: newAssistantWarmer(nil)}
	require.True(t, h.warmer.start())
	f := &routerFake{raw: refusedRaw}
	done := make(chan routerOutcome, 1)
	go func() { done <- h.runRouterWarm(context.Background(), f.deps(), routerInputFor("q"), func() {}) }()

	select {
	case <-done:
		t.Fatal("the question must wait for the warm-up")
	case <-time.After(50 * time.Millisecond):
	}
	h.warmer.finish(true)
	assert.Equal(t, routerOutcomeRefused, (<-done).kind)
	assert.Equal(t, 1, f.llmCalls)
}

func TestRunRouterWarm_StartsAStoppedBoxAndRetries(t *testing.T) {
	h := &AIOps{waker: &fakeWaker{}, warmer: newAssistantWarmer(nil)}
	require.True(t, h.warmer.start())
	h.warmer.finish(true) // a recent success must not block the new warm-up
	f := &routerFake{raw: refusedRaw, llmErr: fmt.Errorf("do request: %w", ragcore.ErrUnavailable)}
	warm := func() {
		require.True(t, h.warmer.start())
		f.llmErr = nil
		h.warmer.finish(true)
	}
	out := h.runRouterWarm(context.Background(), f.deps(), routerInputFor("q"), warm)
	assert.Equal(t, routerOutcomeRefused, out.kind)
	assert.Equal(t, 2, f.llmCalls)
}

func TestRunRouterWarm_OtherFailuresAreNotRetried(t *testing.T) {
	h := &AIOps{waker: &fakeWaker{}, warmer: newAssistantWarmer(nil)}
	f := &routerFake{llmErr: context.DeadlineExceeded}
	out := h.runRouterWarm(context.Background(), f.deps(), routerInputFor("q"), func() { t.Fatal("must not warm") })
	assert.Equal(t, reasonLLM, out.reason)
	assert.Equal(t, 1, f.llmCalls)
}

func TestAssistantWarmer_WaitIsBounded(t *testing.T) {
	w := newAssistantWarmer(nil)
	w.wait(context.Background(), time.Hour) // nothing running
	require.True(t, w.start())
	w.wait(context.Background(), time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.wait(ctx, time.Hour)
}
