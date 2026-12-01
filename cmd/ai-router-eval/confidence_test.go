package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConfidenceSplit(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	scores := []CaseScore{
		{TemplateOK: true, SlotsOK: true, Confidence: f(0.9)},
		{TemplateOK: true, SlotsOK: false, Confidence: f(0.7)},
		{TemplateOK: true, SlotsOK: true, Confidence: f(0.69)},
		{TemplateOK: false, SlotsOK: false, Confidence: f(0.2)},
		{TemplateOK: true, SlotsOK: true},
	}
	var c ConfidenceSplit
	for _, s := range scores {
		c.add(s)
	}
	c.finish()
	assert.Equal(t, ConfidenceBucket{N: 2, OK: 1, Accuracy: 0.5}, c.High)
	assert.Equal(t, 3, c.Low.N)
	assert.Equal(t, 2, c.Low.OK)
	assert.InDelta(t, 2.0/3.0, c.Low.Accuracy, 1e-9)
	assert.InDelta(t, confidenceThreshold, c.Threshold, 1e-9)
}

func TestConfidenceSplitEmpty(t *testing.T) {
	var c ConfidenceSplit
	c.finish()
	assert.Zero(t, c.High.Accuracy)
	assert.Zero(t, c.Low.Accuracy)
}
