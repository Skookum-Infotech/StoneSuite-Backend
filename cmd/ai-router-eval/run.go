package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/Skookum-Infotech/go-rag/rag"

	"stonesuite-backend/airouter"
)

// Results is the JSON file written by -out and re-read by -replay.
type Results struct {
	Model   string       `json:"model"`
	Today   string       `json:"today"`
	Records []CaseRecord `json:"records"`
	Summary Summary      `json:"summary"`
}

// jsonChatter is the slice of the Ollama client this tool needs.
type jsonChatter interface {
	ChatJSON(ctx context.Context, system string, messages []rag.Message, schema []byte) (string, error)
}

// buildMessages is exactly what production sends: the user-role history turns, then the question.
// Assistant turns are dropped, matching production isolation.
func buildMessages(c Case) []rag.Message {
	var prior []string
	for _, m := range c.History {
		if m.Role == roleUser {
			prior = append(prior, m.Content)
		}
	}
	return airouter.Messages(c.Question, prior)
}

// runCases calls the model once per case, sequentially. A model error is recorded on the case, never fatal.
func runCases(ctx context.Context, chat jsonChatter, system string, schema []byte, cases []Case) []CaseRecord {
	recs := make([]CaseRecord, 0, len(cases))
	for _, c := range cases {
		if ctx.Err() != nil {
			slog.Warn("interrupted; skipping remaining cases", "next", c.ID)
			break
		}
		recs = append(recs, runCase(ctx, chat, system, schema, c))
	}
	return recs
}

// runCase runs and scores one case.
func runCase(ctx context.Context, chat jsonChatter, system string, schema []byte, c Case) CaseRecord {
	callCtx, usage := rag.WithUsage(ctx)
	start := time.Now()
	raw, err := chat.ChatJSON(callCtx, system, buildMessages(c), schema)
	rec := CaseRecord{Case: c, Raw: raw, LatencyMS: time.Since(start).Milliseconds()}
	if err != nil {
		rec.Error = fmt.Errorf("chat case %s: %w", c.ID, err).Error()
		slog.Warn("model call failed", "id", c.ID, "err", err)
	} else {
		rec.PromptTokens = usage.PromptTokens
		rec.CompletionTokens = usage.CompletionTokens
	}
	fillScore(&rec)
	return rec
}

// fillScore (re)computes Parsed, Sanitized and Score from the recorded raw output.
func fillScore(rec *CaseRecord) {
	rec.Score = scoreCase(rec.Raw, rec.Case.Expect)
	rec.Parsed, rec.Sanitized = nil, nil
	out, ok := parseOutput(rec.Raw)
	if !ok {
		return
	}
	rec.Parsed = &out
	if route, err := airouter.Parse(rec.Raw, airouter.RecordTypes); err == nil {
		clean := routeToOutput(route)
		rec.Sanitized = &clean
	}
}

// loadResults reads a results file written by an earlier run.
func loadResults(path string) (Results, error) {
	var res Results
	b, err := os.ReadFile(path)
	if err != nil {
		return res, fmt.Errorf("read results file %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return res, fmt.Errorf("decode results file %s: %w", path, err)
	}
	return res, nil
}

// replay re-scores recorded outputs against their embedded expectations; no network.
func replay(res Results, only []string) Results {
	recs := res.Records
	if len(only) > 0 {
		keep := filterCases(casesOf(recs), only)
		recs = filterRecords(recs, keep)
	}
	out := make([]CaseRecord, len(recs))
	copy(out, recs)
	for i := range out {
		fillScore(&out[i])
	}
	res.Records = out
	res.Summary = summarize(out)
	return res
}

// casesOf extracts the cases from records.
func casesOf(recs []CaseRecord) []Case {
	out := make([]Case, len(recs))
	for i, r := range recs {
		out[i] = r.Case
	}
	return out
}

// filterRecords keeps the records whose case id is in keep.
func filterRecords(recs []CaseRecord, keep []Case) []CaseRecord {
	ids := make(map[string]bool, len(keep))
	for _, c := range keep {
		ids[c.ID] = true
	}
	var out []CaseRecord
	for _, r := range recs {
		if ids[r.Case.ID] {
			out = append(out, r)
		}
	}
	return out
}
