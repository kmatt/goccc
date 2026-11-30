package main

import (
	"fmt"
	"os"
)

const (
	sourceClaude = "claude"
	sourceCodex  = "codex"
	sourceAll    = "all"
)

// codexDir is where Codex rollouts are read from; main sets it from -codex-dir
var codexDir string

func validateSource(source string, tools bool) error {
	switch source {
	case sourceClaude:
		return nil
	case sourceCodex, sourceAll:
		if tools {
			return fmt.Errorf("-tools reads Claude Code logs only; drop -source %s", source)
		}
		return nil
	}
	return fmt.Errorf("-source must be %s, %s or %s, got %q", sourceClaude, sourceCodex, sourceAll, source)
}

func mustValidSource(source string, tools bool) {
	if err := validateSource(source, tools); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func reportTitle(source string) string {
	switch source {
	case sourceCodex:
		return "Codex Usage Report"
	case sourceAll:
		return "Claude Code + Codex Usage Report"
	}
	return "Claude Code Usage Report"
}

// loadUsage parses the selected sources. With "all", a missing directory for one
// tool is a warning, so a user of only one tool still gets a report
func loadUsage(source, baseDir string, days int, project string) (*ParseResult, error) {
	switch source {
	case sourceClaude:
		return parseLogs(baseDir, days, project)
	case sourceCodex:
		return parseCodexLogs(codexDir, days, project)
	}
	claude, cErr := parseLogs(baseDir, days, project)
	codex, xErr := parseCodexLogs(codexDir, days, project)
	switch {
	case cErr != nil && xErr != nil:
		return nil, fmt.Errorf("%v; %v", cErr, xErr)
	case cErr != nil:
		fmt.Fprintf(os.Stderr, "Warning: %v\n", cErr)
		return codex, nil
	case xErr != nil:
		fmt.Fprintf(os.Stderr, "Warning: %v\n", xErr)
		return claude, nil
	}
	claude.merge(codex)
	return claude, nil
}

func (b *Bucket) add(o *Bucket) {
	b.InputTokens += o.InputTokens
	b.OutputTokens += o.OutputTokens
	b.CacheRead += o.CacheRead
	b.CacheWrite5m += o.CacheWrite5m
	b.CacheWrite1h += o.CacheWrite1h
	b.Cost += o.Cost
	b.Requests += o.Requests
	b.WebSearches += o.WebSearches
	b.LongCtxRequests += o.LongCtxRequests
}

// merge folds o into r. Model keys never collide across vendors; project slugs
// do on purpose, so one repo used from both tools shares a row
func (r *ParseResult) merge(o *ParseResult) {
	for m, b := range o.ModelUsage {
		getOrCreateBucket(r.ModelUsage, m).add(b)
	}
	for d, models := range o.DailyUsage {
		for m, b := range models {
			getOrCreateNestedBucket(r.DailyUsage, d, m).add(b)
		}
	}
	for p, models := range o.ProjectUsage {
		for m, b := range models {
			getOrCreateNestedBucket(r.ProjectUsage, p, m).add(b)
		}
	}
	for p, branches := range o.BranchUsage {
		for br, models := range branches {
			for m, b := range models {
				getOrCreate3LevelBucket(r.BranchUsage, p, br, m).add(b)
			}
		}
	}
	for slug, path := range o.ProjectPaths {
		if _, ok := r.ProjectPaths[slug]; !ok {
			r.ProjectPaths[slug] = path
		}
	}
	r.TotalFiles += o.TotalFiles
	r.TotalRecords += o.TotalRecords
	r.ParseErrors += o.ParseErrors
}
