package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// resultsFileMode is the permission for the results file.
const resultsFileMode = 0o644

// printTable writes one line per case: id, template ok, slots ok, latency.
func printTable(recs []CaseRecord) {
	fmt.Printf("%-24s %-9s %-9s %8s  %s\n", "ID", "TEMPLATE", "SLOTS", "MS", "NOTE")
	for _, r := range recs {
		note := r.Error
		if note == "" && !r.Score.JSONValid {
			note = "invalid json"
		}
		fmt.Printf("%-24s %-9s %-9s %8d  %s\n", r.Case.ID, okText(r.Score.TemplateOK), okText(r.Score.SlotsOK), r.LatencyMS, note)
	}
}

// okText renders a bool as ok/FAIL.
func okText(ok bool) string {
	if ok {
		return "ok"
	}
	return "FAIL"
}

// groupText renders a group's three rates on one line.
func groupText(g Group) string {
	return fmt.Sprintf("n=%-3d template %5.1f%%  slots %5.1f%%  json %5.1f%%",
		g.N, g.TemplateAcc*percentScale, g.SlotsAcc*percentScale, g.JSONValidRate*percentScale)
}

// printSummary writes overall, per-category and per-slot results plus latency and tokens.
func printSummary(model string, s Summary) {
	fmt.Printf("\n=== Summary (%s) ===\n", model)
	fmt.Printf("Overall: %s  errors=%d\n", groupText(s.Overall), s.Errors)
	fmt.Printf("Latency: p50=%dms p95=%dms  tokens: prompt mean=%.0f completion mean=%.0f\n",
		s.P50MS, s.P95MS, s.MeanPromptTokens, s.MeanCompletionTokens)
	fmt.Println(confidenceText(s.Confidence))
	fmt.Println("By category:")
	for _, k := range sortedKeys(s.ByCategory) {
		fmt.Printf("  %-26s %s\n", k, groupText(s.ByCategory[k]))
	}
	fmt.Println("By slot:")
	for _, k := range sortedKeys(s.BySlot) {
		st := s.BySlot[k]
		fmt.Printf("  %-26s %d/%d correct (%5.1f%%)  spurious=%d\n", k, st.Correct, st.Expected, st.Accuracy*percentScale, st.Spurious)
	}
}

// sortedKeys returns the map keys in sorted order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// writeResults writes the full results file as indented JSON.
func writeResults(path string, res Results) error {
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal results: %w", err)
	}
	if err := os.WriteFile(path, append(b, '\n'), resultsFileMode); err != nil {
		return fmt.Errorf("write results file %s: %w", path, err)
	}
	return nil
}
