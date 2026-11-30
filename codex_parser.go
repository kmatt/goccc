package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Codex CLI rollouts live at <codex-home>/sessions/YYYY/MM/DD/rollout-*.jsonl.
// Each line is an envelope {timestamp, type, payload}; only the line types
// below carry anything goccc prices

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// codexTokenUsage follows OpenAI's convention: cached and cache-write tokens are
// subsets of input_tokens, and reasoning tokens a subset of output_tokens
type codexTokenUsage struct {
	InputTokens           int `json:"input_tokens"`
	CachedInputTokens     int `json:"cached_input_tokens"`
	CacheWriteInputTokens int `json:"cache_write_input_tokens"`
	OutputTokens          int `json:"output_tokens"`
	ReasoningOutputTokens int `json:"reasoning_output_tokens"`
}

type codexPayload struct {
	Type string `json:"type"`

	// session_meta
	Cwd string `json:"cwd"`
	Git *struct {
		Branch string `json:"branch"`
	} `json:"git"`

	// turn_context
	Model string `json:"model"`

	// event_msg thread_settings_applied
	ThreadSettings *struct {
		Model       string `json:"model"`
		ServiceTier string `json:"service_tier"`
	} `json:"thread_settings"`

	// token_usage_record: one per API response
	ResponseID string           `json:"response_id"`
	Usage      *codexTokenUsage `json:"usage"`

	// event_msg token_count: older logs' only usage source
	Info *struct {
		Total             *codexTokenUsage `json:"total_token_usage"`
		Last              *codexTokenUsage `json:"last_token_usage"`
		IncludesReasoning *bool            `json:"last_usage_includes_reasoning"`
	} `json:"info"`
}

// codexSession is the running state of one rollout file
type codexSession struct {
	path        string
	slug        string
	branch      string
	model       string
	serviceTier string
	cutoff      time.Time
	hasCutoff   bool

	records   map[string]*dedupRecord // keyed by response_id
	fallback  []*dedupRecord          // from token_count, used only if records stays empty
	lastTotal codexTokenUsage
	parseErrs int
	cwd       string
}

// codexHome honors CODEX_HOME the way the Codex CLI does
func codexHome(homeDir string) string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	return filepath.Join(homeDir, ".codex")
}

// codexSlug encodes a cwd the way Claude Code names project dirs, so a repo used
// from both tools lands in one project row
func codexSlug(cwd string) string {
	b := []byte(cwd)
	for i, c := range b {
		if !isSlugByte(c) {
			b[i] = '-'
		}
	}
	return string(b)
}

func isSlugByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

func codexFast(tier string) bool {
	// OpenAI renamed Priority processing to Fast mode on 2026-07-30
	return tier == "fast" || tier == "priority"
}

// toUsage maps OpenAI's inclusive counters onto goccc's disjoint ones. Cache
// writes land in the 5m slot, which Codex pricing entries fill with the 30m rate
func (u codexTokenUsage) toUsage(fast, includesReasoning bool) Usage {
	out := Usage{
		InputTokens:              max(0, u.InputTokens-u.CachedInputTokens-u.CacheWriteInputTokens),
		OutputTokens:             u.OutputTokens,
		CacheReadInputTokens:     u.CachedInputTokens,
		CacheCreationInputTokens: u.CacheWriteInputTokens,
	}
	if !includesReasoning {
		out.OutputTokens += u.ReasoningOutputTokens
	}
	if u.CacheWriteInputTokens > 0 {
		out.CacheCreation = &CacheCreation{Ephemeral5mInputTokens: u.CacheWriteInputTokens}
	}
	if fast {
		out.Speed = "fast"
	}
	return out
}

func (s *codexSession) record(u codexTokenUsage, timestamp string, includesReasoning bool) *dedupRecord {
	dateStr, ts, skip, pErr := parseDateStr(timestamp, s.cutoff, s.hasCutoff)
	if pErr {
		s.parseErrs++
	}
	if skip || s.model == "" {
		return nil
	}
	usage := u.toUsage(codexFast(s.serviceTier), includesReasoning)
	return &dedupRecord{
		Model:     s.model + fastSuffix(usage.Speed),
		Project:   s.slug,
		Date:      dateStr,
		Branch:    s.branch,
		Usage:     usage,
		Timestamp: ts,
	}
}

func (s *codexSession) apply(line codexLine, p *codexPayload) {
	switch line.Type {
	case "session_meta":
		s.cwd = p.Cwd
		s.slug = codexSlug(p.Cwd)
		if p.Git != nil && p.Git.Branch != "" {
			s.branch = p.Git.Branch
		}
	case "turn_context":
		if p.Model != "" {
			s.model = p.Model
		}
	case "token_usage_record":
		if p.Usage == nil || p.ResponseID == "" {
			return
		}
		if r := s.record(*p.Usage, line.Timestamp, true); r != nil {
			s.records[p.ResponseID] = r
		}
	case "event_msg":
		s.applyEvent(line, p)
	}
}

func (s *codexSession) applyEvent(line codexLine, p *codexPayload) {
	switch p.Type {
	case "thread_settings_applied":
		if ts := p.ThreadSettings; ts != nil {
			if ts.Model != "" {
				s.model = ts.Model
			}
			s.serviceTier = ts.ServiceTier
		}
	case "token_count":
		// Codex re-emits token_count without a new response; an unchanged
		// cumulative total means no new usage
		info := p.Info
		if info == nil || info.Last == nil || info.Total == nil || *info.Total == s.lastTotal {
			return
		}
		s.lastTotal = *info.Total
		includes := info.IncludesReasoning == nil || *info.IncludesReasoning
		if r := s.record(*info.Last, line.Timestamp, includes); r != nil {
			s.fallback = append(s.fallback, r)
		}
	}
}

var codexLineTypes = []string{"session_meta", "turn_context", "token_usage_record", "event_msg"}

func wantCodexLine(line []byte) bool {
	for _, t := range codexLineTypes {
		if hasJSONType(line, t) {
			return true
		}
	}
	return false
}

// parseCodexFile adds one rollout's usage to deduped. Files without
// token_usage_record lines (older Codex) fall back to token_count events
func parseCodexFile(path string, cutoff time.Time, hasCutoff bool, deduped map[string]*dedupRecord, projectPaths map[string]string) (parseErrs int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	s := &codexSession{
		path: path, branch: "(no branch)", cutoff: cutoff, hasCutoff: hasCutoff,
		records: make(map[string]*dedupRecord),
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 100*1024*1024)
	for scanner.Scan() {
		raw := scanner.Bytes()
		if len(raw) == 0 || !wantCodexLine(raw) {
			continue
		}
		var line codexLine
		var p codexPayload
		if json.Unmarshal(raw, &line) != nil || json.Unmarshal(line.Payload, &p) != nil {
			s.parseErrs++
			continue
		}
		s.apply(line, &p)
	}
	if err := scanner.Err(); err != nil {
		return s.parseErrs, err
	}

	s.merge(deduped, projectPaths)
	return s.parseErrs, nil
}

func (s *codexSession) merge(deduped map[string]*dedupRecord, projectPaths map[string]string) {
	if len(s.records) == 0 && len(s.fallback) == 0 {
		return
	}
	// Branch and project come from session_meta, which may follow early records
	set := func(key string, r *dedupRecord) {
		r.Project, r.Branch = s.slug, s.branch
		deduped[key] = r
	}
	for id, r := range s.records {
		set("codex:"+id, r)
	}
	if len(s.records) == 0 {
		for i, r := range s.fallback {
			set(fmt.Sprintf("codex:%s:%d", s.path, i), r)
		}
	}
	captureCwd(projectPaths, s.slug, s.cwd)
}

// parseCodexLogs reads every rollout under <codexDir>/sessions. projectFilter
// picks the closest-matching project the same way the Claude side does
func parseCodexLogs(codexDir string, days int, projectFilter string) (*ParseResult, error) {
	cutoff, hasCutoff := localMidnightCutoff(days)
	sessionsDir := filepath.Join(codexDir, "sessions")
	if info, err := os.Stat(sessionsDir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("no Codex sessions directory found at %s", sessionsDir)
	}

	deduped := make(map[string]*dedupRecord)
	result := newParseResult()
	walkErr := filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: %v\n", err)
			return nil
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		if hasCutoff {
			if info, err := d.Info(); err == nil && info.ModTime().Before(cutoff) {
				return nil
			}
		}
		result.TotalFiles++
		pErr, fErr := parseCodexFile(path, cutoff, hasCutoff, deduped, result.ProjectPaths)
		if fErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not read %s: %v\n", path, fErr)
		}
		result.ParseErrors += pErr
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	filterProject(deduped, projectFilter)
	result.addRecords(deduped)
	return result, nil
}

// filterProject keeps only records from the best slug match for filter
func filterProject(deduped map[string]*dedupRecord, filter string) {
	if filter == "" {
		return
	}
	seen := make(map[string]bool)
	var slugs []string
	for _, r := range deduped {
		if !seen[r.Project] {
			seen[r.Project] = true
			slugs = append(slugs, r.Project)
		}
	}
	best := bestSlugMatch(slugs, filter)
	for k, r := range deduped {
		if r.Project != best {
			delete(deduped, k)
		}
	}
}
