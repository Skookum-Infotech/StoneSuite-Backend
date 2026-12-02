// Command ai-router-eval measures how well an Ollama model picks a task template and fills its slots.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/Skookum-Infotech/go-rag/provider/ollama"

	"stonesuite-backend/airouter"
)

// Defaults for the flags.
const (
	defaultBase      = "http://localhost:11434"
	defaultModel     = "llama3.2:3b"
	defaultCasesPath = "cmd/ai-router-eval/cases.json"
	defaultToday     = "2026-11-29"
	envOllamaBase    = "OLLAMA_BASE_URL"
	modelKeepAlive   = "30m"
	charsPerToken    = 4
)

// options are the parsed command-line flags.
type options struct {
	base, model, casesPath, outPath, today, only, replayPath string
	minTemplate                                              float64
	noThink                                                  bool
}

func main() {
	if err := run(); err != nil {
		slog.Error("ai-router-eval failed", "err", err)
		os.Exit(1)
	}
}

// parseFlags parses and validates the command line.
func parseFlags() (options, error) {
	var o options
	base := os.Getenv(envOllamaBase)
	if base == "" {
		base = defaultBase
	}
	flag.StringVar(&o.base, "base", base, "Ollama base URL (default $OLLAMA_BASE_URL)")
	flag.StringVar(&o.model, "model", defaultModel, "Ollama model tag")
	flag.StringVar(&o.casesPath, "cases", defaultCasesPath, "path to the cases JSON file")
	flag.StringVar(&o.outPath, "out", "", "path to write the JSON results (required)")
	flag.StringVar(&o.today, "today", defaultToday, "date the questions are interpreted against (YYYY-MM-DD)")
	flag.StringVar(&o.only, "only", "", "comma-separated case ids to run (default: all)")
	flag.StringVar(&o.replayPath, "replay", "", "re-score an earlier -out file without calling the model")
	flag.Float64Var(&o.minTemplate, "min-template", 0, "fail below this template accuracy, 0..1 (0 = report only)")
	flag.BoolVar(&o.noThink, "no-think", false, `send "think": false (for thinking models such as gemma4 and qwen3)`)
	flag.Parse()
	if o.outPath == "" {
		return o, fmt.Errorf("-out is required")
	}
	if o.minTemplate < 0 || o.minTemplate > 1 {
		return o, fmt.Errorf("-min-template must be within 0..1, got %v", o.minTemplate)
	}
	return o, nil
}

// splitIDs splits a comma-separated id list; empty input gives nil.
func splitIDs(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func run() error {
	o, err := parseFlags()
	if err != nil {
		return err
	}
	var res Results
	if o.replayPath != "" {
		loaded, err := loadResults(o.replayPath)
		if err != nil {
			return err
		}
		res = replay(loaded, splitIDs(o.only))
	} else if res, err = runLive(o); err != nil {
		return err
	}
	if len(res.Records) == 0 {
		return fmt.Errorf("no cases to score (check -cases, -only and -replay)")
	}
	printTable(res.Records)
	printSummary(res.Model, res.Summary)
	if err := writeResults(o.outPath, res); err != nil {
		return err
	}
	slog.Info("wrote results", "path", o.outPath)
	if o.minTemplate > 0 && res.Summary.Overall.TemplateAcc < o.minTemplate {
		return fmt.Errorf("template accuracy %.3f is below -min-template %.3f", res.Summary.Overall.TemplateAcc, o.minTemplate)
	}
	return nil
}

// runLive loads the cases and calls the model for each one.
func runLive(o options) (Results, error) {
	today, err := time.Parse(dateLayout, o.today)
	if err != nil {
		return Results{}, fmt.Errorf("parse -today %q: %w", o.today, err)
	}
	cases, err := loadCases(o.casesPath)
	if err != nil {
		return Results{}, err
	}
	if ids := splitIDs(o.only); ids != nil {
		cases = filterCases(cases, ids)
	}
	system, err := airouter.SystemPrompt(today)
	if err != nil {
		return Results{}, fmt.Errorf("build system prompt: %w", err)
	}
	schema, err := airouter.Schema(airouter.RecordTypes)
	if err != nil {
		return Results{}, fmt.Errorf("build schema: %w", err)
	}
	slog.Info("system prompt built", "chars", len(system), "approx_tokens", len(system)/charsPerToken, "cases", len(cases), "model", o.model)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	client := ollama.NewLLMClient(o.base, o.model).WithKeepAlive(modelKeepAlive)
	if o.noThink {
		client = client.WithThink(false)
	}
	recs := runCases(ctx, client, system, schema, cases)
	return Results{Model: o.model, Today: o.today, Records: recs, Summary: summarize(recs)}, nil
}
