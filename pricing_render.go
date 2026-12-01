package main

import (
	"encoding/json"
	"strconv"
	"strings"
)

// render writes pricing.json back in its hand-aligned layout. models,
// fast_models and families are regenerated; every other top-level section is
// copied byte for byte

func (doc *pricingDoc) render() []byte {
	var b strings.Builder
	b.WriteString("{\n")
	for i, key := range doc.topKeys {
		b.WriteString("  " + strconv.Quote(key) + ": ")
		switch key {
		case "models":
			b.WriteString(renderModels(doc.models))
		case "fast_models":
			b.WriteString(renderModels(doc.fast))
		case "families":
			b.WriteString(renderFamilies(doc.families))
		default:
			b.Write(doc.raw[key])
		}
		if i < len(doc.topKeys)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

func (doc *pricingDoc) globalThreshold() int {
	var t int
	if raw, ok := doc.raw["long_context_threshold"]; ok && json.Unmarshal(raw, &t) == nil && t > 0 {
		return t
	}
	return longCtxThreshold
}

// fmtPrice prints at least two decimals and as many more as the value needs: 8.00, 0.3125
func fmtPrice(v float64) string {
	s := strconv.FormatFloat(roundPrice(v), 'f', -1, 64)
	dot := strings.IndexByte(s, '.')
	switch {
	case dot < 0:
		return s + ".00"
	case len(s)-dot == 2:
		return s + "0"
	}
	return s
}

type jsonField struct{ name, value string }

func primaryFields(p PriceFields) []jsonField {
	var fs []jsonField
	add := func(name string, v float64) {
		if v != 0 {
			fs = append(fs, jsonField{name, fmtPrice(v)})
		}
	}
	add("input", p.Input)
	add("output", p.Output)
	add("cache_read", p.CacheRead)
	add("cache_write_5m", p.CacheWrite5m)
	add("cache_write_1h", p.CacheWrite1h)
	return fs
}

func longFields(p PriceFields) []jsonField {
	var fs []jsonField
	add := func(name string, v float64) {
		if v != 0 {
			fs = append(fs, jsonField{name, fmtPrice(v)})
		}
	}
	add("long_ctx_input", p.LongCtxInput)
	add("long_ctx_output", p.LongCtxOutput)
	add("long_ctx_cache_read", p.LongCtxCacheRead)
	add("long_ctx_cache_write_5m", p.LongCtxCacheWrite5m)
	add("long_ctx_cache_write_1h", p.LongCtxCacheWrite1h)
	return fs
}

// alignedCells pads each "name": value cell to the widest one for that field
// across all rows, which is what keeps the file readable as columns
func alignedCells(rows [][]jsonField) [][]string {
	width := make(map[string]int)
	for _, row := range rows {
		for _, f := range row {
			width[f.name] = max(width[f.name], len(f.value))
		}
	}
	out := make([][]string, len(rows))
	for i, row := range rows {
		for j, f := range row {
			cell := strconv.Quote(f.name) + ": " + f.value
			if j < len(row)-1 {
				cell += "," + strings.Repeat(" ", width[f.name]-len(f.value))
			}
			out[i] = append(out[i], cell)
		}
	}
	return out
}

func renderModels(om orderedModels) string {
	if len(om.keys) == 0 {
		return "{}"
	}
	keyWidth := 0
	rows := make([][]jsonField, len(om.keys))
	for i, k := range om.keys {
		keyWidth = max(keyWidth, len(strconv.Quote(k))+1)
		rows[i] = primaryFields(om.models[k].PriceFields)
	}
	cells := alignedCells(rows)

	var b strings.Builder
	b.WriteString("{\n")
	for i, k := range om.keys {
		mp := om.models[k]
		head := strconv.Quote(k) + ":"
		b.WriteString("    " + head + strings.Repeat(" ", keyWidth-len(head)+1) + "{ " + strings.Join(cells[i], " "))
		b.WriteString(renderModelTail(mp))
		if i < len(om.keys)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("  }")
	return b.String()
}

// renderModelTail writes what follows the primary prices: the per-model
// threshold, long-context prices on their own line, then the schedule
func renderModelTail(mp ModelPricing) string {
	var b strings.Builder
	if mp.LongContextThreshold > 0 {
		b.WriteString(`, "long_context_threshold": ` + strconv.Itoa(mp.LongContextThreshold))
	}
	if lf := longFields(mp.PriceFields); len(lf) > 0 {
		b.WriteString(",\n      " + joinFields(lf))
	}
	if len(mp.Schedule) > 0 {
		b.WriteString(",\n      \"schedule\": [\n")
		for i, c := range mp.Schedule {
			fs := append([]jsonField{{"from", strconv.Quote(c.From)}}, primaryFields(c.PriceFields)...)
			fs = append(fs, longFields(c.PriceFields)...)
			b.WriteString("        { " + joinFields(fs) + " }")
			if i < len(mp.Schedule)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString("      ]")
	}
	b.WriteString(" }")
	return b.String()
}

func joinFields(fs []jsonField) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = strconv.Quote(f.name) + ": " + f.value
	}
	return strings.Join(parts, ", ")
}

func renderFamilies(fams []PricingFamily) string {
	if len(fams) == 0 {
		return "[]"
	}
	width := 0
	for _, f := range fams {
		width = max(width, len(strconv.Quote(f.Prefix))+1)
	}
	var b strings.Builder
	b.WriteString("[\n")
	for i, f := range fams {
		prefix := strconv.Quote(f.Prefix) + ","
		b.WriteString(`    { "prefix": ` + prefix + strings.Repeat(" ", width-len(prefix)+1) + `"model": ` + strconv.Quote(f.Model) + " }")
		if i < len(fams)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("  ]")
	return b.String()
}
