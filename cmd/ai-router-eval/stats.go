package main

import (
	"math"
	"sort"
)

// Percentiles reported for latency.
const (
	percentileP50 = 50
	percentileP95 = 95
	percentScale  = 100.0
)

// CaseRecord is everything recorded for one case.
type CaseRecord struct {
	Case             Case      `json:"case"`
	Raw              string    `json:"raw"`
	Parsed           *Output   `json:"parsed,omitempty"`
	Sanitized        *Output   `json:"sanitized,omitempty"`
	LatencyMS        int64     `json:"latency_ms"`
	PromptTokens     int       `json:"prompt_tokens"`
	CompletionTokens int       `json:"completion_tokens"`
	Error            string    `json:"error,omitempty"`
	Score            CaseScore `json:"score"`
}

// Group is the aggregate for a set of cases.
type Group struct {
	N             int     `json:"n"`
	JSONValid     int     `json:"json_valid"`
	TemplateOK    int     `json:"template_ok"`
	SlotsOK       int     `json:"slots_ok"`
	JSONValidRate float64 `json:"json_valid_rate"`
	TemplateAcc   float64 `json:"template_accuracy"`
	SlotsAcc      float64 `json:"slots_accuracy"`
}

// SlotStat is the per-slot aggregate across cases.
type SlotStat struct {
	Expected int     `json:"expected"`
	Correct  int     `json:"correct"`
	Spurious int     `json:"spurious"`
	Accuracy float64 `json:"accuracy"`
}

// Summary is the whole-run aggregate.
type Summary struct {
	Overall              Group                `json:"overall"`
	ByCategory           map[string]Group     `json:"by_category"`
	BySlot               map[string]*SlotStat `json:"by_slot"`
	Confidence           ConfidenceSplit      `json:"confidence"`
	Errors               int                  `json:"errors"`
	P50MS                int64                `json:"p50_ms"`
	P95MS                int64                `json:"p95_ms"`
	MeanPromptTokens     float64              `json:"mean_prompt_tokens"`
	MeanCompletionTokens float64              `json:"mean_completion_tokens"`
}

// rate returns n/total, or 0 when total is 0.
func rate(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total)
}

// add folds one case score into the group counters.
func (g *Group) add(s CaseScore) {
	g.N++
	if s.JSONValid {
		g.JSONValid++
	}
	if s.TemplateOK {
		g.TemplateOK++
	}
	if s.SlotsOK {
		g.SlotsOK++
	}
}

// finish computes the rates from the counters.
func (g *Group) finish() {
	g.JSONValidRate = rate(g.JSONValid, g.N)
	g.TemplateAcc = rate(g.TemplateOK, g.N)
	g.SlotsAcc = rate(g.SlotsOK, g.N)
}

// summarize aggregates the records. Errored cases count as failures but add no latency or tokens.
func summarize(recs []CaseRecord) Summary {
	sum := Summary{ByCategory: map[string]Group{}, BySlot: map[string]*SlotStat{}}
	var lat []int64
	var prompt, completion, sampled int
	for _, r := range recs {
		sum.Overall.add(r.Score)
		cat := sum.ByCategory[r.Case.Category]
		cat.add(r.Score)
		sum.ByCategory[r.Case.Category] = cat
		addSlotStats(sum.BySlot, r.Score)
		sum.Confidence.add(r.Score)
		if r.Error != "" {
			sum.Errors++
			continue
		}
		lat = append(lat, r.LatencyMS)
		prompt += r.PromptTokens
		completion += r.CompletionTokens
		sampled++
	}
	sum.Overall.finish()
	sum.Confidence.finish()
	for k, g := range sum.ByCategory {
		g.finish()
		sum.ByCategory[k] = g
	}
	for _, st := range sum.BySlot {
		st.Accuracy = rate(st.Correct, st.Expected)
	}
	sum.P50MS = percentileMS(lat, percentileP50)
	sum.P95MS = percentileMS(lat, percentileP95)
	if sampled > 0 {
		sum.MeanPromptTokens = float64(prompt) / float64(sampled)
		sum.MeanCompletionTokens = float64(completion) / float64(sampled)
	}
	return sum
}

// addSlotStats folds one case's per-slot outcomes into the per-slot totals.
func addSlotStats(by map[string]*SlotStat, s CaseScore) {
	for slot, outcome := range s.SlotResult {
		st := by[slot]
		if st == nil {
			st = &SlotStat{}
			by[slot] = st
		}
		switch outcome {
		case outcomeOK:
			st.Expected++
			st.Correct++
		case outcomeWrong, outcomeMissing:
			st.Expected++
		case outcomeExtra:
			st.Spurious++
		}
	}
}

// percentileMS returns the p-th percentile (nearest rank) of values; 0 for none.
func percentileMS(values []int64, p float64) int64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := int(math.Ceil(p / percentScale * float64(len(sorted))))
	rank = max(1, min(rank, len(sorted)))
	return sorted[rank-1]
}
