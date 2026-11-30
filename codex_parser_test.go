package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic OpenAI-shaped rates: cache read 0.05x, writes 1.25x/2.5x, a 272K
// long-context tier, and a fast tier at 2x
const codexPricingJSON = `{
	"models": {
		"claude-opus-4-6": { "input": 10.00, "output": 100.00 },
		"gpt-test-1": { "input": 2.00, "output": 10.00, "cache_read": 0.10, "cache_write_5m": 2.50, "cache_write_1h": 5.00,
			"long_context_threshold": 272000,
			"long_ctx_input": 4.00, "long_ctx_output": 15.00, "long_ctx_cache_read": 0.20, "long_ctx_cache_write_5m": 5.00, "long_ctx_cache_write_1h": 10.00 }
	},
	"fast_models": {
		"gpt-test-1": { "input": 4.00, "output": 20.00, "cache_read": 0.20, "cache_write_5m": 5.00, "cache_write_1h": 10.00,
			"long_context_threshold": 272000,
			"long_ctx_input": 8.00, "long_ctx_output": 30.00, "long_ctx_cache_read": 0.40, "long_ctx_cache_write_5m": 10.00, "long_ctx_cache_write_1h": 20.00 }
	},
	"families": [ { "prefix": "gpt-test-1", "model": "gpt-test-1" } ],
	"default_model": "claude-opus-4-6"
}`

func codexUsageJSON(in, cached, write, out, reasoning int) string {
	return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}`,
		in, cached, write, out, reasoning, in+out)
}

func codexMeta(cwd, branch string) string {
	git := "null"
	if branch != "" {
		git = fmt.Sprintf(`{"commit_hash":"abc","branch":%q}`, branch)
	}
	return fmt.Sprintf(`{"timestamp":"2026-11-30T20:00:00.000Z","type":"session_meta","payload":{"id":"s1","cwd":%q,"base_instructions":{"text":"x"},"git":%s}}`, cwd, git)
}

func codexSettings(model, tier string) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-30T20:00:01.000Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":%q,"service_tier":%q}}}`, model, tier)
}

func codexTurn(model string) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-30T20:00:02.000Z","type":"turn_context","payload":{"turn_id":"t1","model":%q}}`, model)
}

func codexUsageRecord(respID, usage string) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-30T20:01:00.000Z","type":"token_usage_record","payload":{"response_id":%q,"usage":%s}}`, respID, usage)
}

func codexTokenCount(total, last string, includesReasoning bool) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-30T20:01:01.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s,"last_usage_includes_reasoning":%t}}}`,
		total, last, includesReasoning)
}

func writeRollout(t *testing.T, codexDir, name string, lines []string) {
	t.Helper()
	dir := filepath.Join(codexDir, "sessions", "2026", "11", "30")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Current Codex: token_usage_record carries per-response usage; token_count
// events repeat it and must not double-count
func codexCurrentRollout() []string {
	u1 := codexUsageJSON(18000, 0, 0, 100, 0)
	u2 := codexUsageJSON(20000, 18000, 1000, 500, 50)
	return []string{
		codexMeta(`C:\Users\alice\git\webapp`, "main"),
		codexSettings("gpt-test-1", "default"),
		codexTurn("gpt-test-1"),
		`{"timestamp":"2026-11-30T20:00:03.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[]}}`,
		codexUsageRecord("resp_1", u1),
		codexTokenCount(u1, u1, true),
		codexUsageRecord("resp_2", u2),
		codexTokenCount(codexUsageJSON(38000, 18000, 1000, 600, 50), u2, true),
	}
}

// Older Codex: only token_count, with a repeated event and reasoning reported apart
func codexLegacyRollout() []string {
	first := codexUsageJSON(1000, 0, 0, 100, 20)
	long := codexUsageJSON(300000, 0, 0, 200, 0)
	return []string{
		codexMeta("/home/bob/svc", ""),
		codexSettings("gpt-test-1", "priority"),
		codexTurn("gpt-test-1"),
		codexTokenCount(first, first, false),
		codexTokenCount(first, first, false),
		codexTokenCount(codexUsageJSON(301000, 0, 0, 300, 20), long, true),
	}
}

func TestParseCodexLogs(t *testing.T) {
	applyTestPricing(t, codexPricingJSON)
	dir := t.TempDir()
	writeRollout(t, dir, "rollout-2026-11-30T20-00-00-a.jsonl", codexCurrentRollout())
	writeRollout(t, dir, "rollout-2026-11-30T21-00-00-b.jsonl", codexLegacyRollout())
	writeRollout(t, dir, "notes.jsonl", codexCurrentRollout()) // not a rollout: ignored

	data, err := parseCodexLogs(dir, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if data.TotalFiles != 2 || data.TotalRecords != 4 {
		t.Fatalf("files/records = %d/%d, want 2/4", data.TotalFiles, data.TotalRecords)
	}

	std := data.ModelUsage["gpt-test-1"]
	if std == nil || std.Requests != 2 {
		t.Fatalf("gpt-test-1 bucket = %+v, want 2 requests", std)
	}
	// Cached and cache-write tokens are carved out of input_tokens
	if std.InputTokens != 19000 || std.CacheRead != 18000 || std.CacheWrite5m != 1000 || std.OutputTokens != 600 {
		t.Errorf("standard tokens = in %d read %d write %d out %d, want 19000/18000/1000/600",
			std.InputTokens, std.CacheRead, std.CacheWrite5m, std.OutputTokens)
	}
	// (18000*2 + 100*10) + (1000*2 + 18000*0.1 + 1000*2.5 + 500*10), per 1M
	assertCost(t, "standard", std.Cost, 0.0483)

	fast := data.ModelUsage["gpt-test-1:fast"]
	if fast == nil || fast.Requests != 2 || fast.LongCtxRequests != 1 {
		t.Fatalf("fast bucket = %+v, want 2 requests, 1 long-context", fast)
	}
	// Reasoning added when the log says output excludes it: 1000*4 + 120*20,
	// then the >272K request at long-context fast rates: 300000*8 + 200*30
	assertCost(t, "fast", fast.Cost, 0.0064+2.406)
	checkCodexProjects(t, data)
}

func checkCodexProjects(t *testing.T, data *ParseResult) {
	t.Helper()
	if got := data.BranchUsage[`C--Users-alice-git-webapp`]["main"]; got == nil {
		t.Errorf("branch from session_meta missing: %v", data.BranchUsage)
	}
	if got := data.BranchUsage["-home-bob-svc"]["(no branch)"]; got == nil {
		t.Errorf("no-git session not bucketed as (no branch): %v", data.BranchUsage)
	}
	if got := displayProject("-home-bob-svc", data.ProjectPaths); got != "svc" {
		t.Errorf("displayProject = %q, want the session cwd", got)
	}
}

func TestParseCodexLogs_ProjectFilter(t *testing.T) {
	applyTestPricing(t, codexPricingJSON)
	dir := t.TempDir()
	writeRollout(t, dir, "rollout-a.jsonl", codexCurrentRollout())
	writeRollout(t, dir, "rollout-b.jsonl", codexLegacyRollout())

	data, err := parseCodexLogs(dir, 0, "webapp")
	if err != nil {
		t.Fatal(err)
	}
	if len(data.ProjectUsage) != 1 || data.ProjectUsage[`C--Users-alice-git-webapp`] == nil {
		t.Errorf("filter kept %v, want only the webapp project", data.ProjectUsage)
	}
}

func TestParseCodexLogs_MissingDir(t *testing.T) {
	if _, err := parseCodexLogs(t.TempDir(), 0, ""); err == nil {
		t.Error("want an error when <codex-dir>/sessions is absent")
	}
}

// A repo used from both tools shares one project row
func TestLoadUsage_All(t *testing.T) {
	applyTestPricing(t, codexPricingJSON)
	base := setupProject(t, `C--Users-alice-git-webapp`, []string{
		makeRecord("req_1", "claude-opus-4-6", "2026-11-30T19:00:00Z", 1000, 100, 0, 0, 0),
	})
	orig := codexDir
	codexDir = t.TempDir()
	t.Cleanup(func() { codexDir = orig })
	writeRollout(t, codexDir, "rollout-a.jsonl", codexCurrentRollout())

	data, err := loadUsage(sourceAll, base, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	row := data.ProjectUsage[`C--Users-alice-git-webapp`]
	if row["claude-opus-4-6"] == nil || row["gpt-test-1"] == nil {
		t.Errorf("project row = %v, want both tools' models", row)
	}
	if data.TotalRecords != 3 {
		t.Errorf("TotalRecords = %d, want 3", data.TotalRecords)
	}

	// One tool missing still reports the other
	codexDir = t.TempDir()
	if data, err = loadUsage(sourceAll, base, 0, ""); err != nil || data.TotalRecords != 1 {
		t.Errorf("all with no Codex dir = %v records, err %v; want Claude's 1", data, err)
	}
}

func TestValidateSource(t *testing.T) {
	if validateSource("bogus", false) == nil {
		t.Error("unknown source accepted")
	}
	if validateSource(sourceCodex, true) == nil {
		t.Error("-tools with codex accepted")
	}
	if validateSource(sourceAll, false) != nil {
		t.Error("all rejected")
	}
}
