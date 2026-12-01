package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Synthetic pages in each vendor's Markdown layout, so a real price change
// upstream never breaks a test
const testAnthropicPage = `# Pricing

## Model pricing

| Model | Base input tokens | 5m cache writes | 1h cache writes | Cache hits and refreshes | Output tokens |
| :---- | :---- | :---- | :---- | :---- | :---- |
| Claude Zeta 9 | $6 / MTok | $7.50 / MTok | $12 / MTok | $0.60 / MTok<sup>1</sup> | $30 / MTok |
| Claude Zeta 8 ([retired](https://example.com)) | $5 / MTok | $6.25 / MTok | $10 / MTok | $0.50 / MTok | $25 / MTok |
| Claude Tiny 2 (for prompts up to 100,000 tokens) | $1 / MTok | $1.25 / MTok | $2 / MTok | $0.10 / MTok | $5 / MTok |
| Claude Tiny 2 (for prompts over 100,000 tokens) | $2 / MTok | $2.50 / MTok | $4 / MTok | $0.20 / MTok | $10 / MTok |

## Cloud platform pricing

| Model | Base input tokens | Output tokens |
| --- | --- | --- |
| Claude Zeta 9 | $99 / MTok | $99 / MTok |

### Fast mode pricing

| Model | Input | Output |
| ----- | ----- | ----- |
| Claude Zeta 9 | $12 USD / MTok | $60 USD / MTok |
`

const testOpenAIPage = `# Pricing

Standard

### Standard pricing data

| Model | Short context input | Short context output | Short context cached input | Short context 30m write | Short context 12h write | Long context input | Long context output | Long context cached input | Long context 30m write | Long context 12h write |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| gpt-9-sol | $2.00 | $10.00 | $0.10 | $2.50 | $5.00 | $4.00 | $15.00 | $0.20 | $5.00 | $10.00 |
| gpt-9-pro (<272K context length) | $30.00 | $180.00 | - | - | - | $60.00 | $270.00 | - | - | - |

### Batch pricing data

| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-9-sol | $1.00 | $5.00 | $0.05 |

Standard

### Grouped Pricing Table data

| Model | Modality | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| gpt-image-9 | Image | $8.00 | $30.00 | $2.00 |

Standard

### Grouped Pricing Table data

| Category | Model | Input | Output | Cached input | 30m write | 12h write |
| --- | --- | --- | --- | --- | --- | --- |
| Healthcare model configurations | gpt-9-sol-healthcare (short context) | $2.00 | $10.00 | $0.10 | - | - |
| Codex | gpt-9-codex | $1.75 | $14.00 | $0.175 | - | - |
`

const testPricingFile = `{
  "models": {
    "claude-zeta-9": { "input": 5.00, "output": 25.00, "cache_read": 0.50, "cache_write_5m": 6.25, "cache_write_1h": 10.00 },
    "claude-tiny-2": { "input": 1.00, "output": 5.00, "cache_read": 0.10, "cache_write_5m": 1.25, "cache_write_1h": 2.00 },
    "claude-old-1":  { "input": 3.00, "output": 15.00 },
    "gpt-9-codex":   { "input": 1.75, "output": 14.00, "cache_read": 0.175, "cache_write_5m": 2.1875, "cache_write_1h": 4.375 }
  },
  "fast_models": {
    "claude-zeta-9": { "input": 12.00, "output": 60.00 }
  },
  "families": [ { "prefix": "claude-zeta-9", "model": "claude-zeta-9" } ],
  "default_model": "claude-zeta-9",
  "display_names": [ { "prefix": "zeta-9", "name": "Zeta 9" } ],
  "long_context_threshold": 100000
}`

var testNow = time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

func runTestUpdate(t *testing.T, file string) (*PricingData, []string, []byte) {
	t.Helper()
	out, report, err := updatePricingJSON([]byte(file), testAnthropicPage, testOpenAIPage, testNow)
	if err != nil {
		t.Fatal(err)
	}
	pd, err := loadPricingFrom(out)
	if err != nil {
		t.Fatalf("output doesn't load: %v\n%s", err, out)
	}
	return pd, report, out
}

func TestUpdatePricing_ChangedPriceIsScheduled(t *testing.T) {
	pd, report, _ := runTestUpdate(t, testPricingFile)
	zeta := pd.Models["claude-zeta-9"]
	if zeta.Input != 5 {
		t.Errorf("base input = %g, want 5 kept so earlier usage keeps its price", zeta.Input)
	}
	if len(zeta.Schedule) != 1 || zeta.Schedule[0].From != "2026-12-01" || zeta.Schedule[0].Input != 6 || zeta.Schedule[0].CacheRead != 0.6 {
		t.Errorf("schedule = %+v, want one entry from 2026-12-01 at the page's prices", zeta.Schedule)
	}
	if !strings.Contains(strings.Join(report, "\n"), "updated claude-zeta-9: input 5.00 -> 6.00") {
		t.Errorf("report doesn't describe the change:\n%s", strings.Join(report, "\n"))
	}
}

func TestUpdatePricing_Idempotent(t *testing.T) {
	_, _, first := runTestUpdate(t, testPricingFile)
	_, report, second := runTestUpdate(t, string(first))
	if !bytes.Equal(first, second) {
		t.Errorf("second run changed the file:\n%s", second)
	}
	for _, line := range report {
		if strings.HasPrefix(line, "updated") || strings.HasPrefix(line, "added") {
			t.Errorf("second run reported %q", line)
		}
	}
}

// A field the file never priced is filled on the base, not scheduled from today
func TestUpdatePricing_FillsUnsetFieldsOnBase(t *testing.T) {
	pd, _, _ := runTestUpdate(t, testPricingFile)
	tiny := pd.Models["claude-tiny-2"]
	if tiny.LongCtxInput != 2 || tiny.LongCtxOutput != 10 || len(tiny.Schedule) != 0 {
		t.Errorf("claude-tiny-2 = %+v, want long-context prices on the base and no schedule", tiny)
	}
	if tiny.LongContextThreshold != 0 {
		t.Errorf("threshold = %d, want 0: the page's 100,000 matches the file's global", tiny.LongContextThreshold)
	}
}

func TestUpdatePricing_AddsNewModels(t *testing.T) {
	pd, _, _ := runTestUpdate(t, testPricingFile)
	sol, ok := pd.Models["gpt-9-sol"]
	if !ok {
		t.Fatal("gpt-9-sol not added")
	}
	// Batch rates must not leak in; 12h write comes from the page, long tier at 272K
	if sol.Input != 2 || sol.CacheWrite1h != 5 || sol.LongCtxInput != 4 || sol.LongContextThreshold != 272000 {
		t.Errorf("gpt-9-sol = %+v", sol)
	}
	if _, ok := pd.Models["claude-zeta-8"]; !ok {
		t.Error("retired-but-listed claude-zeta-8 not added")
	}
	for _, id := range []string{"gpt-9-pro", "gpt-image-9", "gpt-9-sol-healthcare"} {
		if _, ok := pd.Models[id]; ok {
			t.Errorf("%s added; pro SKUs without cache pricing, image and specialized tables are skipped", id)
		}
	}
	if !hasFamily(pd.Families, "gpt-9-sol") {
		t.Error("new model has no family entry, so its dated IDs won't resolve")
	}
}

// Anthropic's fast table has no cache columns; caching scales from the standard ratios
func TestUpdatePricing_AnthropicFastCacheDerived(t *testing.T) {
	noFast := strings.Replace(testPricingFile, `"claude-zeta-9": { "input": 12.00, "output": 60.00 }`, "", 1)
	pd, _, out := runTestUpdate(t, noFast)
	fast := pd.FastModels["claude-zeta-9"]
	// Written explicitly and rounded, from the page's standard ratios at 2x
	if fast.Input != 12 || fast.CacheRead != 1.2 || fast.CacheWrite5m != 15 || fast.CacheWrite1h != 24 {
		t.Errorf("fast zeta-9 = %+v, want 12 / cache_read 1.2 / write5m 15 / write1h 24", fast.PriceFields)
	}
	if bytes.Contains(out, []byte("0000000")) {
		t.Errorf("float noise written to the file:\n%s", out)
	}
}

// Codex rows come from a grouped Category table; a "-" write keeps the file's value
func TestUpdatePricing_CodexRowKeepsBlankFields(t *testing.T) {
	pd, report, _ := runTestUpdate(t, testPricingFile)
	if pd.Models["gpt-9-codex"].CacheWrite5m != 2.1875 {
		t.Errorf("gpt-9-codex write = %g, want the file's 2.1875 kept", pd.Models["gpt-9-codex"].CacheWrite5m)
	}
	for _, line := range report {
		if strings.Contains(line, "gpt-9-codex") {
			t.Errorf("unchanged codex model reported: %q", line)
		}
	}
}

func TestUpdatePricing_PreservesOtherSections(t *testing.T) {
	pd, report, out := runTestUpdate(t, testPricingFile)
	if !bytes.Contains(out, []byte(`"display_names": [ { "prefix": "zeta-9", "name": "Zeta 9" } ]`)) {
		t.Errorf("display_names not copied verbatim:\n%s", out)
	}
	if pd.Models["claude-old-1"].Input != 3 {
		t.Error("model missing from the pages was changed")
	}
	if !strings.Contains(strings.Join(report, "\n"), "left unchanged: claude-old-1") {
		t.Errorf("unlisted model not reported:\n%s", strings.Join(report, "\n"))
	}
}

// A page that stops parsing must not wipe prices
func TestUpdatePricing_RefusesUnparsedPage(t *testing.T) {
	if _, _, err := updatePricingJSON([]byte(testPricingFile), "# Pricing\n\nmoved", testOpenAIPage, testNow); err == nil {
		t.Error("want an error when a page yields no price rows")
	}
}

// The shipped file survives a parse/render round trip with its data intact
func TestRenderRoundTrip(t *testing.T) {
	doc, err := parsePricingDoc(embeddedPricingJSON)
	if err != nil {
		t.Fatal(err)
	}
	var before, after PricingData
	if err := json.Unmarshal(embeddedPricingJSON, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(doc.render(), &after); err != nil {
		t.Fatalf("rendered file is not JSON: %v", err)
	}
	b1, _ := json.Marshal(before)
	b2, _ := json.Marshal(after)
	if !bytes.Equal(b1, b2) {
		t.Error("round trip changed pricing data")
	}
}

func TestAnthropicModelID(t *testing.T) {
	tests := map[string]string{
		"Claude Opus 5.5": "claude-opus-5-5",
		"Claude Mythos 5.2 ([limited availability](https://x))": "claude-mythos-5-2",
		"Claude Haiku 5.5 (for prompts over 100,000 tokens)":    "claude-haiku-5-5",
		"Claude Opus 4": "claude-opus-4",
		"Model":         "",
	}
	for in, want := range tests {
		if got := anthropicModelID(cleanCell(in)); got != want {
			t.Errorf("anthropicModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFmtPrice(t *testing.T) {
	for in, want := range map[float64]string{8: "8.00", 0.5: "0.50", 0.3125: "0.3125", 12.5: "12.50"} {
		if got := fmtPrice(in); got != want {
			t.Errorf("fmtPrice(%g) = %q, want %q", in, got, want)
		}
	}
}

func TestFetchPricingPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("# Pricing"))
	}))
	defer srv.Close()
	if body, err := fetchPricingPage(srv.Client(), srv.URL+"/ok"); err != nil || body != "# Pricing" {
		t.Errorf("fetch = %q, %v", body, err)
	}
	if _, err := fetchPricingPage(srv.Client(), srv.URL+"/missing"); err == nil {
		t.Error("want an error on HTTP 404")
	}
}

func TestUpdatePricingFile_NeedsSourceTree(t *testing.T) {
	if err := updatePricingFile(t.TempDir()+"/pricing.json", testNow); err == nil {
		t.Error("want an error outside the source tree")
	}
}
