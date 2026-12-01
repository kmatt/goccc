package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// `goccc --update` rewrites the source tree's pricing.json from the vendors'
// pricing docs, which both serve as Markdown. It updates models already in the
// file, adds new Claude and GPT models, and records a changed price as a
// schedule entry from today so usage logged earlier keeps the price it had.
// Everything the pages don't carry (schedules, display names, multipliers) is
// left as it is

const (
	pricingSourceFile   = "pricing.json"
	anthropicPricingURL = "https://platform.claude.com/docs/en/about-claude/pricing.md"
	openAIPricingURL    = "https://developers.openai.com/api/docs/pricing.md"
	pricingPageTimeout  = 20 * time.Second
	maxPricingPageSize  = 10 << 20
	// OpenAI's pricing page: "Long context: >272K input tokens"
	openAILongContextThreshold = 272_000
)

func runPricingUpdate(path string) {
	if err := updatePricingFile(path, time.Now()); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func updatePricingFile(path string, now time.Time) error {
	current, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("--update rewrites the goccc source tree's %s; run it from the repo root: %w", path, err)
	}
	client := &http.Client{Timeout: pricingPageTimeout}
	anthropicMD, err := fetchPricingPage(client, anthropicPricingURL)
	if err != nil {
		return err
	}
	openAIMD, err := fetchPricingPage(client, openAIPricingURL)
	if err != nil {
		return err
	}
	out, report, err := updatePricingJSON(current, anthropicMD, openAIMD, now)
	if err != nil {
		return err
	}
	if bytes.Equal(out, current) {
		fmt.Println("pricing.json is up to date")
		return nil
	}
	if err := writeFileAtomic(path, out, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	for _, line := range report {
		fmt.Println(line)
	}
	fmt.Printf("\nWrote %s. Review the diff (a schedule entry's \"from\" is today; move it back if the price changed earlier), then rebuild.\n", path)
	return nil
}

func fetchPricingPage(client *http.Client, url string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "goccc-pricing-update")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetching %s: HTTP %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPricingPageSize))
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", url, err)
	}
	return string(data), nil
}

// vendorQuote is one model's prices for one tier as a page lists them. A field
// the page leaves blank ("-") stays unset, so the file's value survives
type vendorQuote struct {
	short, long   priceSet
	longThreshold int
	addable       bool // a new model this row may add, not only update
	anthropic     bool
}

type priceSet struct {
	input, output, cacheRead, write5m, write1h float64
	has                                        map[string]bool
}

func (p *priceSet) set(field string, v float64) {
	if p.has == nil {
		p.has = make(map[string]bool)
	}
	p.has[field] = true
	switch field {
	case "input":
		p.input = v
	case "output":
		p.output = v
	case "cache_read":
		p.cacheRead = v
	case "write5m":
		p.write5m = v
	case "write1h":
		p.write1h = v
	}
}

// quotes maps tier ("standard", "fast") -> model ID -> quote
type quotes map[string]map[string]*vendorQuote

func (q quotes) get(tier, id string) *vendorQuote {
	if q[tier] == nil {
		q[tier] = make(map[string]*vendorQuote)
	}
	if q[tier][id] == nil {
		q[tier][id] = &vendorQuote{}
	}
	return q[tier][id]
}

type mdTable struct {
	tier string
	// fromHeading is false when the tier came from a bare "Standard"/"Fast"
	// label, which OpenAI also puts above image and fine-tuning tables
	fromHeading bool
	header      []string
	rows        [][]string
}

var speedLabels = map[string]string{
	"Standard": "standard", "Fast": "fast", "Batch": "batch", "Flex": "flex", "Ultrafast": "ultrafast",
}

// headingTier names the pricing tier a heading introduces. OpenAI's grouped
// tables sit under a generic "... Table data" heading and take their tier from
// the bare "Standard"/"Fast" label above it
func headingTier(heading, bareTier string) (tier string, named bool) {
	h := strings.ToLower(strings.TrimLeft(heading, "# "))
	switch {
	case strings.HasSuffix(h, "table data"):
		return bareTier, false
	case strings.Contains(h, "ultrafast"):
		return "ultrafast", true
	case strings.Contains(h, "fast"):
		return "fast", true
	case strings.Contains(h, "batch"):
		return "batch", true
	case strings.Contains(h, "flex"):
		return "flex", true
	case h == "model pricing" || strings.HasPrefix(h, "standard pricing"):
		return "standard", true
	}
	return "", true
}

func parseMarkdownTables(md string) []mdTable {
	var tables []mdTable
	var cur *mdTable
	tier, bareTier, fromHeading := "", "", false
	for _, raw := range strings.Split(md, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "|") {
			cur = nil
			if strings.HasPrefix(line, "#") {
				tier, fromHeading = headingTier(line, bareTier)
			} else if t, ok := speedLabels[line]; ok {
				bareTier = t
			}
			continue
		}
		cells := splitRow(line)
		switch {
		case cur == nil:
			tables = append(tables, mdTable{tier: tier, fromHeading: fromHeading, header: cells})
			cur = &tables[len(tables)-1]
		case strings.Trim(strings.Join(cells, ""), ":- ") == "":
			// separator row
		default:
			cur.rows = append(cur.rows, cells)
		}
	}
	return tables
}

func splitRow(line string) []string {
	parts := strings.Split(strings.Trim(line, "|"), "|")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

var (
	mdLinkRe   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	htmlTagRe  = regexp.MustCompile(`<[^>]*>`)
	supRe      = regexp.MustCompile(`<sup>.*?</sup>`)
	parenRe    = regexp.MustCompile(`\s*\(.*\)\s*$`)
	priceRe    = regexp.MustCompile(`^\$([0-9]+(?:\.[0-9]+)?)`)
	overTokRe  = regexp.MustCompile(`over ([0-9,]+) tokens`)
	upToTokRe  = regexp.MustCompile(`up to ([0-9,]+) tokens`)
	anthIDJunk = regexp.MustCompile(`[^a-z0-9]+`)
)

func cleanCell(s string) string {
	s = supRe.ReplaceAllString(s, "")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	return strings.TrimSpace(htmlTagRe.ReplaceAllString(s, ""))
}

func parsePrice(cell string) (float64, bool) {
	m := priceRe.FindStringSubmatch(cleanCell(cell))
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

// anthropicModelID maps a page name to its API ID: "Claude Opus 5.5" -> "claude-opus-5-5"
func anthropicModelID(name string) string {
	name = strings.ToLower(parenRe.ReplaceAllString(name, ""))
	if !strings.HasPrefix(name, "claude ") {
		return ""
	}
	return strings.Trim(anthIDJunk.ReplaceAllString(name, "-"), "-")
}

// columnField maps a header to (long-context?, field); ok is false for non-price columns
func columnField(header string) (long bool, field string, ok bool) {
	h := strings.ToLower(header)
	if rest, cut := strings.CutPrefix(h, "long context "); cut {
		long, h = true, rest
	}
	h = strings.TrimPrefix(h, "short context ")
	switch h {
	case "input", "base input tokens":
		return long, "input", true
	case "output", "output tokens":
		return long, "output", true
	case "cached input", "cache hits and refreshes":
		return long, "cache_read", true
	case "5m cache writes", "30m write":
		return long, "write5m", true
	case "1h cache writes", "12h write":
		return long, "write1h", true
	}
	return false, "", false
}

func indexOf(cells []string, name string) int {
	for i, c := range cells {
		if strings.EqualFold(c, name) {
			return i
		}
	}
	return -1
}

// parseQuotes reads the standard and fast tables of both pages
func parseQuotes(anthropicMD, openAIMD string) (quotes, error) {
	q := make(quotes)
	nAnth := addTables(q, parseMarkdownTables(anthropicMD), true)
	nOAI := addTables(q, parseMarkdownTables(openAIMD), false)
	if nAnth == 0 || nOAI == 0 {
		return nil, fmt.Errorf("found %d Anthropic and %d OpenAI price rows; a page layout probably changed, so nothing was written", nAnth, nOAI)
	}
	deriveAnthropicFastCache(q)
	return q, nil
}

func addTables(q quotes, tables []mdTable, anthropic bool) int {
	n := 0
	for _, t := range tables {
		if t.tier != "standard" && t.tier != "fast" {
			continue
		}
		modelCol, catCol := indexOf(t.header, "Model"), indexOf(t.header, "Category")
		// A bare-label tier is trusted only for the Category tables, whose Codex rows are read
		if modelCol < 0 || (!t.fromHeading && catCol < 0) {
			continue
		}
		for _, row := range t.rows {
			if len(row) != len(t.header) {
				continue
			}
			category := ""
			if catCol >= 0 {
				category = cleanCell(row[catCol])
			}
			if addRow(q, t, row, modelCol, category, anthropic) {
				n++
			}
		}
	}
	return n
}

// addRow records one table row. Grouped OpenAI tables mix specialized SKUs in;
// only their Codex rows are read
func addRow(q quotes, t mdTable, row []string, modelCol int, category string, anthropic bool) bool {
	name := cleanCell(row[modelCol])
	id, rowLong, threshold := rowModel(name, anthropic)
	if id == "" || (category != "" && category != "Codex") {
		return false
	}
	vq := q.get(t.tier, id)
	vq.anthropic = anthropic
	vq.addable = anthropic || strings.HasPrefix(id, "gpt-")
	if threshold > 0 {
		vq.longThreshold = threshold
	}
	found := false
	for i, h := range t.header {
		long, field, ok := columnField(h)
		if !ok {
			continue
		}
		v, ok := parsePrice(row[i])
		if !ok {
			continue
		}
		found = true
		target := &vq.short
		if long || rowLong {
			target = &vq.long
			if !anthropic && vq.longThreshold == 0 {
				vq.longThreshold = openAILongContextThreshold
			}
		}
		target.set(field, v)
	}
	return found
}

// rowModel reads a model cell: its ID, whether the row holds long-context
// prices, and the threshold the row names ("for prompts over 100,000 tokens")
func rowModel(name string, anthropic bool) (id string, long bool, threshold int) {
	lower := strings.ToLower(name)
	if m := overTokRe.FindStringSubmatch(lower); m != nil {
		long, threshold = true, atoiCommas(m[1])
	} else if m := upToTokRe.FindStringSubmatch(lower); m != nil {
		threshold = atoiCommas(m[1])
	}
	if strings.Contains(lower, "(long context)") {
		long = true
	}
	if anthropic {
		return anthropicModelID(name), long, threshold
	}
	id = strings.Fields(parenRe.ReplaceAllString(lower, "") + " ")[0]
	return id, long, threshold
}

// roundPrice drops float noise from derived prices (12 * 0.1 = 1.2000000000000002)
// so the file holds the number a page would print
func roundPrice(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

func atoiCommas(s string) int {
	n, _ := strconv.Atoi(strings.ReplaceAll(s, ",", ""))
	return n
}

// Anthropic's fast-mode table lists input and output only; caching multipliers
// "apply on top", so cache prices scale from the model's standard ratios
func deriveAnthropicFastCache(q quotes) {
	for id, fq := range q["fast"] {
		std := q["standard"][id]
		if !fq.anthropic || std == nil || std.short.input == 0 {
			continue
		}
		scale := fq.short.input / std.short.input
		for _, f := range []string{"cache_read", "write5m", "write1h"} {
			if !fq.short.has[f] && std.short.has[f] {
				fq.short.set(f, roundPrice(std.short.value(f)*scale))
			}
		}
	}
}

func (p priceSet) value(field string) float64 {
	switch field {
	case "input":
		return p.input
	case "output":
		return p.output
	case "cache_read":
		return p.cacheRead
	case "write5m":
		return p.write5m
	case "write1h":
		return p.write1h
	}
	return 0
}

// apply overlays the quote onto existing fields; blanks keep the existing value
func (vq *vendorQuote) apply(base PriceFields) PriceFields {
	pf := base
	over := func(dst *float64, ps priceSet, f string) {
		if ps.has[f] {
			*dst = ps.value(f)
		}
	}
	over(&pf.Input, vq.short, "input")
	over(&pf.Output, vq.short, "output")
	over(&pf.CacheRead, vq.short, "cache_read")
	over(&pf.CacheWrite5m, vq.short, "write5m")
	over(&pf.CacheWrite1h, vq.short, "write1h")
	over(&pf.LongCtxInput, vq.long, "input")
	over(&pf.LongCtxOutput, vq.long, "output")
	over(&pf.LongCtxCacheRead, vq.long, "cache_read")
	over(&pf.LongCtxCacheWrite5m, vq.long, "write5m")
	over(&pf.LongCtxCacheWrite1h, vq.long, "write1h")
	return pf
}

// newModelFields fills cache writes a page leaves blank with the vendor's
// stated multipliers: OpenAI 1.25x (30m) and 2.5x (12h), Anthropic 1.25x and 2x
func (vq *vendorQuote) newModelFields() PriceFields {
	pf := vq.apply(PriceFields{})
	w1h := 2.5
	if vq.anthropic {
		w1h = 2.0
	}
	fill := func(dst *float64, input, mult float64) {
		if *dst == 0 && input > 0 {
			*dst = roundPrice(input * mult)
		}
	}
	fill(&pf.CacheWrite5m, pf.Input, 1.25)
	fill(&pf.CacheWrite1h, pf.Input, w1h)
	fill(&pf.LongCtxCacheWrite5m, pf.LongCtxInput, 1.25)
	fill(&pf.LongCtxCacheWrite1h, pf.LongCtxInput, w1h)
	return pf
}

type orderedModels struct {
	keys   []string
	models map[string]ModelPricing
}

type pricingDoc struct {
	topKeys  []string
	raw      map[string]json.RawMessage
	models   orderedModels
	fast     orderedModels
	families []PricingFamily
}

func decodeObjectOrdered(data []byte, each func(key string, dec *json.Decoder) error) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return fmt.Errorf("expected a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if err := each(tok.(string), dec); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

func decodeModels(raw json.RawMessage) (orderedModels, error) {
	om := orderedModels{models: make(map[string]ModelPricing)}
	if len(raw) == 0 {
		return om, nil
	}
	err := decodeObjectOrdered(raw, func(key string, dec *json.Decoder) error {
		var mp ModelPricing
		if err := dec.Decode(&mp); err != nil {
			return fmt.Errorf("model %s: %w", key, err)
		}
		om.keys = append(om.keys, key)
		om.models[key] = mp
		return nil
	})
	return om, err
}

func parsePricingDoc(data []byte) (*pricingDoc, error) {
	doc := &pricingDoc{raw: make(map[string]json.RawMessage)}
	err := decodeObjectOrdered(data, func(key string, dec *json.Decoder) error {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		doc.topKeys = append(doc.topKeys, key)
		doc.raw[key] = raw
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("parsing pricing.json: %w", err)
	}
	if doc.models, err = decodeModels(doc.raw["models"]); err != nil {
		return nil, err
	}
	if doc.fast, err = decodeModels(doc.raw["fast_models"]); err != nil {
		return nil, err
	}
	if raw := doc.raw["families"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc.families); err != nil {
			return nil, fmt.Errorf("parsing families: %w", err)
		}
	}
	return doc, nil
}

// updatePricingJSON is the pure core of --update: current file + both pages in,
// rewritten file and a change report out
func updatePricingJSON(current []byte, anthropicMD, openAIMD string, now time.Time) ([]byte, []string, error) {
	doc, err := parsePricingDoc(current)
	if err != nil {
		return nil, nil, err
	}
	q, err := parseQuotes(anthropicMD, openAIMD)
	if err != nil {
		return nil, nil, err
	}
	m := merger{today: now.UTC().Format("2006-01-02"), now: now, globalThreshold: doc.globalThreshold()}
	var report []string
	report = append(report, m.mergeTier(&doc.models, q["standard"], "", &doc.families, func(string) bool { return true })...)
	// A fast entry is only worth adding for a model the standard table prices
	knownStd := func(id string) bool { _, ok := doc.models.models[id]; return ok }
	report = append(report, m.mergeTier(&doc.fast, q["fast"], "fast ", nil, knownStd)...)
	report = append(report, unlisted(doc.models, q["standard"])...)

	out := doc.render()
	if _, err := loadPricingFrom(out); err != nil {
		return nil, nil, fmt.Errorf("refusing to write an invalid pricing.json: %w", err)
	}
	return out, report, nil
}

type merger struct {
	today           string
	now             time.Time
	globalThreshold int
}

// mergeTier applies a tier's quotes: existing models update, and new ones are
// added when the row allows it and allowNew agrees. families is nil for fast_models
func (m merger) mergeTier(om *orderedModels, tq map[string]*vendorQuote, label string, families *[]PricingFamily, allowNew func(string) bool) []string {
	var report []string
	for _, id := range sortedKeys(tq) {
		vq := tq[id]
		if mp, exists := om.models[id]; exists {
			if line := m.updateModel(&mp, vq); line != "" {
				om.models[id] = mp
				report = append(report, fmt.Sprintf("updated %s%s: %s", label, id, line))
			}
			continue
		}
		mp, ok := m.newModel(vq)
		if !ok || !allowNew(id) {
			continue
		}
		om.insert(id, mp)
		if families != nil && !hasFamily(*families, id) {
			*families = append(*families, PricingFamily{Prefix: id, Model: id})
		}
		report = append(report, fmt.Sprintf("added %s%s: %s", label, id, describe(mp.PriceFields)))
	}
	return report
}

// newModel builds an entry for a model the file lacks. OpenAI SKUs without a
// cached-input price (the -pro models) are skipped: a derived cache rate would be a guess
func (m merger) newModel(vq *vendorQuote) (ModelPricing, bool) {
	if !vq.addable || (!vq.anthropic && !vq.short.has["cache_read"]) {
		return ModelPricing{}, false
	}
	mp := ModelPricing{PriceFields: vq.newModelFields()}
	if mp.Input == 0 || mp.Output == 0 {
		return ModelPricing{}, false
	}
	if mp.LongCtxInput > 0 && vq.longThreshold > 0 && vq.longThreshold != m.globalThreshold {
		mp.LongContextThreshold = vq.longThreshold
	}
	return mp, true
}

// updateModel records a changed price as a schedule entry from today and
// reports the change; "" means the page matches the file. A long-context
// threshold isn't time-based, so a change to it applies to the whole model
func (m merger) updateModel(mp *ModelPricing, vq *vendorQuote) string {
	var changes []string
	if t := vq.longThreshold; t > 0 && vq.long.has != nil && t != m.effectiveThreshold(*mp) {
		changes = append(changes, fmt.Sprintf("long_context_threshold %d -> %d", m.effectiveThreshold(*mp), t))
		mp.LongContextThreshold = t
		if t == m.globalThreshold {
			mp.LongContextThreshold = 0
		}
	}
	// A field the file left unset was never priced, so filling it fixes history
	// too and goes on the base; only a changed price gets a dated entry
	effective := normalizePricing(cloneModel(*mp)).priceAt(m.now)
	if filled := fillUnset(&mp.PriceFields, effective, vq); filled != "" {
		changes = append(changes, filled+" (all dates)")
		effective = normalizePricing(cloneModel(*mp)).priceAt(m.now)
	}
	proposed := vq.apply(effective)
	check := proposed
	fillCacheDefaults(&check)
	if !pricesEqual(check, effective) {
		changes = append(changes, describeDiff(effective, check)+" (from "+m.today+")")
		kept := mp.Schedule[:0:0]
		for _, c := range mp.Schedule {
			if c.From != m.today {
				kept = append(kept, c)
			}
		}
		mp.Schedule = append(kept, PriceChange{From: m.today, PriceFields: proposed})
	}
	return strings.Join(changes, "; ")
}

// fillUnset copies the quote's prices into base fields the effective price
// leaves at zero, and describes what it filled
func fillUnset(base *PriceFields, effective PriceFields, vq *vendorQuote) string {
	quoted := priceValues(vq.apply(effective))
	eff := priceValues(effective)
	dst := []*float64{
		&base.Input, &base.Output, &base.CacheRead, &base.CacheWrite5m, &base.CacheWrite1h,
		&base.LongCtxInput, &base.LongCtxOutput, &base.LongCtxCacheRead, &base.LongCtxCacheWrite5m, &base.LongCtxCacheWrite1h,
	}
	var parts []string
	for i, name := range priceFieldNames {
		if eff[i] == 0 && quoted[i] != 0 {
			*dst[i] = quoted[i]
			parts = append(parts, fmt.Sprintf("%s set to %s", name, fmtPrice(quoted[i])))
		}
	}
	return strings.Join(parts, ", ")
}

func (m merger) effectiveThreshold(mp ModelPricing) int {
	if mp.LongContextThreshold > 0 {
		return mp.LongContextThreshold
	}
	return m.globalThreshold
}

func cloneModel(mp ModelPricing) ModelPricing {
	mp.Schedule = append([]PriceChange(nil), mp.Schedule...)
	return mp
}

func pricesEqual(a, b PriceFields) bool {
	av, bv := priceValues(a), priceValues(b)
	for i := range av {
		if math.Abs(av[i]-bv[i]) > 1e-9 {
			return false
		}
	}
	return true
}

var priceFieldNames = []string{
	"input", "output", "cache_read", "cache_write_5m", "cache_write_1h",
	"long_ctx_input", "long_ctx_output", "long_ctx_cache_read", "long_ctx_cache_write_5m", "long_ctx_cache_write_1h",
}

func priceValues(p PriceFields) []float64 {
	return []float64{
		p.Input, p.Output, p.CacheRead, p.CacheWrite5m, p.CacheWrite1h,
		p.LongCtxInput, p.LongCtxOutput, p.LongCtxCacheRead, p.LongCtxCacheWrite5m, p.LongCtxCacheWrite1h,
	}
}

func describeDiff(old, new PriceFields) string {
	ov, nv := priceValues(old), priceValues(new)
	var parts []string
	for i, name := range priceFieldNames {
		if math.Abs(ov[i]-nv[i]) > 1e-9 {
			parts = append(parts, fmt.Sprintf("%s %s -> %s", name, fmtPrice(ov[i]), fmtPrice(nv[i])))
		}
	}
	return strings.Join(parts, ", ")
}

func describe(p PriceFields) string {
	return fmt.Sprintf("input %s, output %s, cache_read %s", fmtPrice(p.Input), fmtPrice(p.Output), fmtPrice(p.CacheRead))
}

// unlisted names standard-tier models the pages no longer show; they are kept
func unlisted(om orderedModels, tq map[string]*vendorQuote) []string {
	var missing []string
	for _, id := range om.keys {
		if tq[id] == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return []string{"not on either page, left unchanged: " + strings.Join(missing, ", ")}
}

func hasFamily(fams []PricingFamily, prefix string) bool {
	for _, f := range fams {
		if f.Prefix == prefix {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]*vendorQuote) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// insert places a new model after the last one from the same vendor, keeping
// the file grouped
func (om *orderedModels) insert(id string, mp ModelPricing) {
	vendor := modelVendor(id)
	pos := len(om.keys)
	for i, k := range om.keys {
		if modelVendor(k) == vendor {
			pos = i + 1
		}
	}
	om.keys = append(om.keys[:pos], append([]string{id}, om.keys[pos:]...)...)
	om.models[id] = mp
}

func modelVendor(id string) string {
	v, _, _ := strings.Cut(id, "-")
	return v
}
