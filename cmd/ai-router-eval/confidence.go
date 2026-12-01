package main

import "fmt"

// confidenceThreshold splits cases into confident (>=) and unsure (<); a missing confidence counts as unsure.
const confidenceThreshold = 0.7

// ConfidenceBucket is the accuracy of cases on one side of the threshold.
type ConfidenceBucket struct {
	N        int     `json:"n"`
	OK       int     `json:"ok"`
	Accuracy float64 `json:"accuracy"`
}

// ConfidenceSplit compares accuracy (template_ok and slots_ok) above and below confidenceThreshold.
type ConfidenceSplit struct {
	Threshold float64          `json:"threshold"`
	High      ConfidenceBucket `json:"high"`
	Low       ConfidenceBucket `json:"low"`
}

// add folds one case score into the matching bucket.
func (c *ConfidenceSplit) add(s CaseScore) {
	b := &c.Low
	if s.Confidence != nil && *s.Confidence >= confidenceThreshold {
		b = &c.High
	}
	b.N++
	if s.TemplateOK && s.SlotsOK {
		b.OK++
	}
}

// finish sets the threshold and the bucket accuracies.
func (c *ConfidenceSplit) finish() {
	c.Threshold = confidenceThreshold
	c.High.Accuracy = rate(c.High.OK, c.High.N)
	c.Low.Accuracy = rate(c.Low.OK, c.Low.N)
}

// confidenceText renders the split on one line.
func confidenceText(c ConfidenceSplit) string {
	return fmt.Sprintf("Confidence (template+slots ok): >=%.1f %d/%d (%.1f%%)  <%.1f or missing %d/%d (%.1f%%)",
		c.Threshold, c.High.OK, c.High.N, c.High.Accuracy*percentScale,
		c.Threshold, c.Low.OK, c.Low.N, c.Low.Accuracy*percentScale)
}
