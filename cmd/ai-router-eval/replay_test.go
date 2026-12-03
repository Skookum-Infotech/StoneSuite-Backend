package main

import (
	"context"
	"errors"
	"testing"

	"github.com/Skookum-Infotech/go-rag/rag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/airouter"
)

const sampleFile = "testdata/recorded_sample.json"

func TestReplayRecordedSample(t *testing.T) {
	loaded, err := loadResults(sampleFile)
	require.NoError(t, err)
	res := replay(loaded, nil)

	assert.Equal(t, "sample-model:1b", res.Model)
	s := res.Summary
	assert.Equal(t, 5, s.Overall.N)
	assert.Equal(t, 4, s.Overall.JSONValid)
	assert.Equal(t, 3, s.Overall.TemplateOK)
	assert.Equal(t, 2, s.Overall.SlotsOK)
	assert.InDelta(t, 0.6, s.Overall.TemplateAcc, 1e-9)
	assert.InDelta(t, 0.4, s.Overall.SlotsAcc, 1e-9)
	assert.InDelta(t, 0.8, s.Overall.JSONValidRate, 1e-9)
	assert.Equal(t, 0, s.Errors)
	assert.Equal(t, int64(300), s.P50MS)
	assert.Equal(t, int64(500), s.P95MS)
	assert.InDelta(t, 1000.0, s.MeanPromptTokens, 1e-9)
	assert.InDelta(t, 40.0, s.MeanCompletionTokens, 1e-9)

	assert.Equal(t, Group{N: 1, JSONValid: 1, TemplateOK: 1, SlotsOK: 1, JSONValidRate: 1, TemplateAcc: 1, SlotsAcc: 1}, s.ByCategory[airouter.TmplCountRecords])
	assert.Equal(t, 1, s.ByCategory[airouter.TmplSumAmount].TemplateOK)
	assert.Equal(t, 0, s.ByCategory[airouter.TmplSumAmount].SlotsOK)
	assert.Equal(t, 0, s.ByCategory[airouter.TmplLookupRecord].TemplateOK)
	assert.Equal(t, 0, s.ByCategory[airouter.TmplHelp].JSONValid)

	assert.Equal(t, &SlotStat{Expected: 4, Correct: 4, Accuracy: 1}, s.BySlot[slotRecordType])
	assert.Equal(t, &SlotStat{Expected: 1, Correct: 0, Accuracy: 0}, s.BySlot[slotNumber])
	assert.Equal(t, &SlotStat{Spurious: 1}, s.BySlot[slotOverdue])
	assert.Equal(t, &SlotStat{Expected: 1, Correct: 1, Accuracy: 1}, s.BySlot[slotAmountMin])
}

func TestReplayOnlyFilter(t *testing.T) {
	loaded, err := loadResults(sampleFile)
	require.NoError(t, err)
	res := replay(loaded, []string{"c1", " c3"})
	require.Len(t, res.Records, 2)
	assert.Equal(t, 2, res.Summary.Overall.N)
	assert.Equal(t, 1, res.Summary.Overall.SlotsOK)
}

// fakeChat is a jsonChatter that returns canned answers per question.
type fakeChat struct {
	answers map[string]string
	errs    map[string]error
}

func (f fakeChat) ChatJSON(_ context.Context, _ string, msgs []rag.Message, _ []byte) (string, error) {
	q := msgs[len(msgs)-1].Content
	if err := f.errs[q]; err != nil {
		return "", err
	}
	return f.answers[q], nil
}

func TestRunCasesRecordsErrorsWithoutCrashing(t *testing.T) {
	cases := []Case{
		{ID: "a", Category: airouter.TmplHelp, Question: "q-ok", Expect: Expect{Template: airouter.TmplHelp, Slots: Slots{}}},
		{ID: "b", Category: airouter.TmplHelp, Question: "q-err", Expect: Expect{Template: airouter.TmplHelp, Slots: Slots{}}},
	}
	chat := fakeChat{
		answers: map[string]string{"q-ok": `{"template":"help","slots":{}}`},
		errs:    map[string]error{"q-err": errors.New("connection refused")},
	}
	recs := runCases(context.Background(), chat, "sys", nil, cases)
	require.Len(t, recs, 2)
	assert.True(t, recs[0].Score.TemplateOK)
	assert.Empty(t, recs[0].Error)
	assert.False(t, recs[1].Score.JSONValid)
	assert.Contains(t, recs[1].Error, "connection refused")

	sum := summarize(recs)
	assert.Equal(t, 1, sum.Errors)
	assert.Equal(t, 2, sum.Overall.N)
	assert.InDelta(t, 0.5, sum.Overall.TemplateAcc, 1e-9)
}

func TestBuildMessagesUserTurnsOnly(t *testing.T) {
	c := Case{Question: "and for Acme?", History: []Message{{Role: roleUser, Content: "u1"}, {Role: roleAssistant, Content: "a1"}}}
	msgs := buildMessages(c)
	require.Len(t, msgs, 2)
	assert.Equal(t, rag.Message{Role: roleUser, Content: "u1"}, msgs[0])
	assert.Equal(t, rag.Message{Role: roleUser, Content: "and for Acme?"}, msgs[1])
}
