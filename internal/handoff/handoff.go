// Package handoff generates concise, secret-redacted Amp-style Markdown
// session handoff and bug-triage briefs from an analyzed ir.TraceSession.
package handoff

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"agent-xray/internal/hotspot"
	"agent-xray/internal/ir"
	"agent-xray/internal/redact"
)

// Options configures Handoff / Bug Triage Markdown brief generation.
type Options struct {
	Redact redact.Options
	Lang   string // "zh" (default) or "en"
}

const (
	maxGoalRunes     = 180
	maxFindingRunes  = 110
	maxHintRunes     = 100
	maxTopFilesShown = 4
	maxHotspotRows   = 3
	maxFindingsShown = 4
	maxRecentActions = 3
)

// Generate produces a concise (~15-25 lines), secret-redacted Markdown brief
// ready to paste into a fresh coding-agent session (Handoff) or GitHub issue
// (Bug Triage). Supports "zh" (default) and "en".
func Generate(session *ir.TraceSession, opts Options) string {
	if session == nil {
		return ""
	}

	isZH := normalizeLang(opts.Lang) == "zh"
	doRedact := opts.Redact.RedactSecrets || opts.Redact.MaskHomeDir

	maskText := func(s string) string {
		if s == "" || !doRedact {
			return s
		}
		out, _ := redact.Text(s, opts.Redact)
		return out
	}
	cleanBounded := func(s string, maxRunes int) string {
		// Redact BEFORE truncating so secrets straddling maxRunes are never partially exposed.
		s = maskText(s)
		s = collapseSingleLine(s)
		return truncateRunes(s, maxRunes)
	}

	timeProf := hotspot.Build(session, hotspot.MetricTime)
	bytesProf := hotspot.Build(session, hotspot.MetricBytes)

	modelsStr := "—"
	if len(session.Models) > 0 {
		modelsStr = strings.Join(session.Models, ", ")
	}
	activeStr := fmtDurationPtr(hotspot.ActiveDurationMs(session))
	wallStr := fmtDurationPtr(session.WallDurationMs)

	rounds := len(session.Rounds)
	if rounds == 0 && session.RoundCount != nil {
		rounds = *session.RoundCount
	}
	cacheHitStr := fmtPercentPtr(session.Totals.OverallCacheHitRate)
	peakStr := fmtPeakContext(session.Totals.PeakContextTokens, session.Totals.PeakContextBasis)
	healthStr := formatHealth(session.HeadlineHealth, isZH)
	cwdStr := cleanBounded(session.CWD, 120)

	var b strings.Builder

	// 1. Session Header
	if isZH {
		fmt.Fprintf(&b, "## 会话交接摘要 · %s (%s)\n", session.Agent.DisplayName(), mdCodeSpan(modelsStr))
		fmt.Fprintf(&b, "- **会话概览**: 活跃 %s / 跨度 %s · 轮次 %s · 缓存命中 %s · 峰值上下文 %s · 压缩 %s · 健康 %s\n",
			mdCodeSpan(activeStr), mdCodeSpan(wallStr), mdCodeSpan(fmt.Sprintf("%d", rounds)),
			mdCodeSpan(cacheHitStr), mdCodeSpan(peakStr), mdCodeSpan(fmt.Sprintf("%d", len(session.Compactions))),
			mdCodeSpan(healthStr))
		if cwdStr != "" {
			fmt.Fprintf(&b, "- **工作目录**: %s\n", mdCodeSpan(cwdStr))
		}
	} else {
		fmt.Fprintf(&b, "## Session Handoff Brief · %s (%s)\n", session.Agent.DisplayName(), mdCodeSpan(modelsStr))
		fmt.Fprintf(&b, "- **Summary**: Active %s / Wall %s · Rounds %s · Cache Hit %s · Peak Context %s · Compactions %s · Health %s\n",
			mdCodeSpan(activeStr), mdCodeSpan(wallStr), mdCodeSpan(fmt.Sprintf("%d", rounds)),
			mdCodeSpan(cacheHitStr), mdCodeSpan(peakStr), mdCodeSpan(fmt.Sprintf("%d", len(session.Compactions))),
			mdCodeSpan(healthStr))
		if cwdStr != "" {
			fmt.Fprintf(&b, "- **Working Dir**: %s\n", mdCodeSpan(cwdStr))
		}
	}

	// 2. Task Goal
	goal := resolveTaskGoal(session, cleanBounded)
	b.WriteByte('\n')
	if isZH {
		b.WriteString("### 任务目标\n")
	} else {
		b.WriteString("### Task Goal\n")
	}
	b.WriteString(goal)
	b.WriteByte('\n')

	// 3. Key Files Touched (Edited vs Read from hotspot.Build)
	edited, read := splitTouchedFiles(timeProf.TopFiles, maskText)
	b.WriteByte('\n')
	if isZH {
		b.WriteString("### 关键文件\n")
		if len(edited) == 0 && len(read) == 0 {
			b.WriteString("- 无文件读写记录\n")
		} else {
			if len(edited) > 0 {
				fmt.Fprintf(&b, "- **已修改**: %s\n", strings.Join(edited, ", "))
			}
			if len(read) > 0 {
				fmt.Fprintf(&b, "- **已读取**: %s\n", strings.Join(read, ", "))
			}
		}
	} else {
		b.WriteString("### Key Files Touched\n")
		if len(edited) == 0 && len(read) == 0 {
			b.WriteString("- No file reads or edits recorded\n")
		} else {
			if len(edited) > 0 {
				fmt.Fprintf(&b, "- **Edited**: %s\n", strings.Join(edited, ", "))
			}
			if len(read) > 0 {
				fmt.Fprintf(&b, "- **Read**: %s\n", strings.Join(read, ", "))
			}
		}
	}

	// 4. Top Hotspots (Top 3 Time + Top 3 Output Bloat)
	spanByID := make(map[string]ir.TraceSpan, len(session.Spans))
	for _, sp := range session.Spans {
		if sp.SpanID != "" {
			spanByID[sp.SpanID] = sp
		}
	}
	timeItems := formatHotspotTop(timeProf, maxHotspotRows, spanByID, maskText)
	bytesItems := formatHotspotTop(bytesProf, maxHotspotRows, spanByID, maskText)
	b.WriteByte('\n')
	if isZH {
		b.WriteString("### 性能与体积热点\n")
		if len(timeItems) > 0 {
			fmt.Fprintf(&b, "- **耗时 Top 3**: %s\n", strings.Join(timeItems, ", "))
		} else {
			b.WriteString("- **耗时 Top 3**: — (未采集耗时)\n")
		}
		if len(bytesItems) > 0 {
			fmt.Fprintf(&b, "- **输出体积 Top 3**: %s\n", strings.Join(bytesItems, ", "))
		} else {
			b.WriteString("- **输出体积 Top 3**: — (无工具输出记录)\n")
		}
	} else {
		b.WriteString("### Top Hotspots\n")
		if len(timeItems) > 0 {
			fmt.Fprintf(&b, "- **Time Top 3**: %s\n", strings.Join(timeItems, ", "))
		} else {
			b.WriteString("- **Time Top 3**: — (unmeasured)\n")
		}
		if len(bytesItems) > 0 {
			fmt.Fprintf(&b, "- **Output Bloat Top 3**: %s\n", strings.Join(bytesItems, ", "))
		} else {
			b.WriteString("- **Output Bloat Top 3**: — (none)\n")
		}
	}

	// 5. Detected Issues / Blockers
	b.WriteByte('\n')
	if isZH {
		b.WriteString("### 发现的问题与阻塞\n")
	} else {
		b.WriteString("### Detected Issues & Blockers\n")
	}
	writeFindings(&b, session.Findings, isZH, cleanBounded)

	// 6. Last 3 Actions
	b.WriteByte('\n')
	if isZH {
		b.WriteString("### 最近 3 步操作\n")
	} else {
		b.WriteString("### Last 3 Actions\n")
	}
	writeRecentActions(&b, session.Spans, isZH, maskText, cleanBounded)

	out := strings.TrimRight(b.String(), "\n") + "\n"
	if doRedact {
		out, _ = redact.Text(out, opts.Redact)
	}
	return out
}

func resolveTaskGoal(session *ir.TraceSession, clean func(string, int) string) string {
	if g := clean(session.Title, maxGoalRunes); g != "" {
		return g
	}
	for _, sp := range session.Spans {
		if sp.Kind == ir.SpanTurn && strings.TrimSpace(sp.TextPreview) != "" {
			if g := clean(sp.TextPreview, maxGoalRunes); g != "" {
				return g
			}
		}
	}
	if g := clean(session.NativeSessionID, maxGoalRunes); g != "" {
		return g
	}
	if g := clean(session.ID, maxGoalRunes); g != "" {
		return g
	}
	return "—"
}

func splitTouchedFiles(files []hotspot.TouchedFile, mask func(string) string) (edited, read []string) {
	for _, f := range files {
		// Redact the full path first so home prefixes become "~/" before extracting ShortPath.
		safeShort := hotspot.ShortPath(mask(f.Path))
		if safeShort == "" {
			safeShort = mask(f.ShortPath)
		}
		if f.Edits > 0 && len(edited) < maxTopFilesShown {
			edited = append(edited, fmt.Sprintf("%s (×%d)", mdCodeSpan(safeShort), f.Edits))
		}
		if f.Reads > 0 && len(read) < maxTopFilesShown {
			if f.OutputBytes > 0 {
				read = append(read, fmt.Sprintf("%s (×%d, %s)", mdCodeSpan(safeShort), f.Reads, fmtBytes(f.OutputBytes)))
			} else {
				read = append(read, fmt.Sprintf("%s (×%d)", mdCodeSpan(safeShort), f.Reads))
			}
		}
	}
	return edited, read
}

func formatHotspotTop(p hotspot.Profile, limit int, spanByID map[string]ir.TraceSpan, mask func(string) string) []string {
	if !p.Measured || len(p.Rows) == 0 {
		return nil
	}
	out := make([]string, 0, min(limit, len(p.Rows)))
	for _, r := range p.Rows {
		if len(out) >= limit {
			break
		}
		if r.Flat <= 0 {
			continue
		}
		valStr := fmtDuration(r.Flat)
		if p.Metric == hotspot.MetricBytes {
			valStr = fmtBytes(r.Flat)
		}
		key := redactFrameKey(r, spanByID, mask)
		out = append(out, fmt.Sprintf("%s %s (%.1f%%, ×%d)", mdCodeSpan(key), valStr, safePct(r.FlatPct), r.Count))
	}
	return out
}

func redactFrameKey(r hotspot.FrameRow, spanByID map[string]ir.TraceSpan, mask func(string) string) string {
	if r.SampleSpanID != "" && (r.Category == "read" || r.Category == "write") {
		if sp, ok := spanByID[r.SampleSpanID]; ok && sp.Tool != nil && strings.TrimSpace(sp.Tool.TargetPath) != "" {
			safeShort := hotspot.ShortPath(mask(sp.Tool.TargetPath))
			if safeShort != "" {
				prefix := "rd:"
				if r.Category == "write" {
					prefix = "wr:"
				}
				return collapseSingleLine(prefix + safeShort)
			}
		}
	}
	return collapseSingleLine(mask(r.Key))
}

func writeFindings(b *strings.Builder, findings []ir.DiagnosticFinding, isZH bool, clean func(string, int) string) {
	if len(findings) == 0 {
		if isZH {
			b.WriteString("- 无触发告警\n")
		} else {
			b.WriteString("- No diagnostic findings triggered\n")
		}
		return
	}

	sorted := make([]ir.DiagnosticFinding, len(findings))
	copy(sorted, findings)
	sort.SliceStable(sorted, func(i, j int) bool {
		return severityRank(sorted[i].Severity) < severityRank(sorted[j].Severity)
	})

	shown := min(len(sorted), maxFindingsShown)
	for i := 0; i < shown; i++ {
		f := sorted[i]
		sev := formatSeverity(f.Severity, isZH)
		rounds := formatRoundList(f.EvidenceRoundIndices)
		desc := clean(f.Title, maxFindingRunes)
		if desc == "" {
			desc = clean(f.Summary, maxFindingRunes)
		}
		hint := clean(f.RemediationHint, maxHintRunes)

		fmt.Fprintf(b, "- **[%s] %s**", sev, mdCodeSpan(string(f.RuleID)))
		if rounds != "" {
			fmt.Fprintf(b, " (%s)", rounds)
		}
		if desc != "" {
			fmt.Fprintf(b, ": %s", desc)
		}
		if hint != "" {
			if isZH {
				fmt.Fprintf(b, " — 建议: %s", hint)
			} else {
				fmt.Fprintf(b, " — Hint: %s", hint)
			}
		}
		b.WriteByte('\n')
	}
	if len(sorted) > shown {
		if isZH {
			fmt.Fprintf(b, "- 另有 %d 条较低级别发现\n", len(sorted)-shown)
		} else {
			fmt.Fprintf(b, "- +%d additional lower-severity finding(s)\n", len(sorted)-shown)
		}
	}
}

func writeRecentActions(b *strings.Builder, spans []ir.TraceSpan, isZH bool, mask func(string) string, clean func(string, int) string) {
	var picked []ir.TraceSpan
	for i := len(spans) - 1; i >= 0 && len(picked) < maxRecentActions; i-- {
		if spans[i].Kind == ir.SpanToolCall {
			picked = append(picked, spans[i])
		}
	}
	// Fallback to recent non-container spans if no tool calls exist.
	if len(picked) == 0 {
		for i := len(spans) - 1; i >= 0 && len(picked) < maxRecentActions; i-- {
			k := spans[i].Kind
			if k == ir.SpanSession || k == ir.SpanTurn || k == ir.SpanToolBatch {
				continue
			}
			picked = append(picked, spans[i])
		}
	}
	if len(picked) == 0 {
		if isZH {
			b.WriteString("- 无近期操作记录\n")
		} else {
			b.WriteString("- No recent actions recorded\n")
		}
		return
	}

	// Reverse so recent actions appear in chronological order (oldest -> newest).
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}

	for idx, sp := range picked {
		desc := describeAction(sp, mask, clean)
		outcome := formatOutcome(sp.Outcome, isZH)
		var meta []string
		if sp.DurationMs != nil && *sp.DurationMs >= 0 {
			meta = append(meta, fmtDuration(*sp.DurationMs))
		}
		if sp.Tool != nil && sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes > 0 {
			meta = append(meta, fmtBytes(*sp.Tool.OutputBytes))
		}
		if len(meta) > 0 {
			fmt.Fprintf(b, "%d. %s — %s (%s)\n", idx+1, mdCodeSpan(desc), outcome, strings.Join(meta, ", "))
		} else {
			fmt.Fprintf(b, "%d. %s — %s\n", idx+1, mdCodeSpan(desc), outcome)
		}
	}
}

func describeAction(sp ir.TraceSpan, mask func(string) string, clean func(string, int) string) string {
	if sp.Tool != nil {
		td := sp.Tool
		switch td.ToolCategory {
		case ir.ToolRead:
			if p := hotspot.ShortPath(mask(td.TargetPath)); p != "" {
				return "rd:" + p
			}
		case ir.ToolWriteEdit:
			if p := hotspot.ShortPath(mask(td.TargetPath)); p != "" {
				return "wr:" + p
			}
		case ir.ToolShell:
			if cmd := clean(td.CommandSignature, 64); cmd != "" {
				return formatShellAction(cmd)
			}
		case ir.ToolSearch:
			if sig := clean(td.CommandSignature, 48); sig != "" {
				return "sr:" + sig
			}
		}
		if td.ToolName != "" {
			if p := hotspot.ShortPath(mask(td.TargetPath)); p != "" {
				return fmt.Sprintf("%s %s", td.ToolName, p)
			}
			return clean(td.ToolName, 48)
		}
	}
	if lbl := clean(sp.Label, 64); lbl != "" {
		return lbl
	}
	return string(sp.Kind)
}

func formatShellAction(cmd string) string {
	lower := strings.ToLower(cmd)
	if strings.HasPrefix(lower, "// @exec") || strings.HasPrefix(lower, "//@exec") {
		if idx := strings.IndexByte(cmd, '}'); idx >= 0 && idx+1 < len(cmd) {
			rest := strings.TrimSpace(cmd[idx+1:])
			if rest != "" {
				return "js_exec: " + rest
			}
		}
		return "sh:js_exec"
	}
	if strings.HasPrefix(cmd, "//") {
		return "sh: " + cmd
	}
	return "sh:" + cmd
}

func formatRoundList(rounds []int) string {
	if len(rounds) == 0 {
		return ""
	}
	limit := min(len(rounds), 6)
	parts := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		parts = append(parts, fmt.Sprintf("R%d", rounds[i]))
	}
	if len(rounds) > limit {
		parts = append(parts, fmt.Sprintf("+%d", len(rounds)-limit))
	}
	return strings.Join(parts, ", ")
}

func severityRank(s ir.Severity) int {
	switch s {
	case ir.SeverityCritical:
		return 0
	case ir.SeverityWarning:
		return 1
	case ir.SeverityInfo:
		return 2
	default:
		return 3
	}
}

func formatSeverity(s ir.Severity, isZH bool) string {
	if !isZH {
		return strings.ToUpper(string(s))
	}
	switch s {
	case ir.SeverityCritical:
		return "严重"
	case ir.SeverityWarning:
		return "警告"
	case ir.SeverityInfo:
		return "提示"
	default:
		return strings.ToUpper(string(s))
	}
}

func formatHealth(h ir.HeadlineHealth, isZH bool) string {
	if !isZH {
		if h == "" {
			return "UNKNOWN"
		}
		return strings.ToUpper(string(h))
	}
	switch h {
	case ir.HealthCritical:
		return "严重"
	case ir.HealthWarning:
		return "警告"
	case ir.HealthHealthy:
		return "健康"
	default:
		return "未知"
	}
}

func formatOutcome(o ir.SpanOutcome, isZH bool) string {
	if !isZH {
		if o == "" {
			return "unknown"
		}
		return string(o)
	}
	switch o {
	case ir.OutcomeSucceeded:
		return "成功"
	case ir.OutcomeFailed:
		return "失败"
	case ir.OutcomeCancelled:
		return "已取消"
	case ir.OutcomeInterrupted:
		return "已中断"
	case ir.OutcomeWaiting:
		return "等待中"
	case ir.OutcomeBlocked:
		return "阻塞"
	case ir.OutcomeRetried:
		return "重试"
	default:
		return "未知"
	}
}

func normalizeLang(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "en" || strings.HasPrefix(l, "en-") || strings.HasPrefix(l, "en_") {
		return "en"
	}
	return "zh"
}

func collapseSingleLine(s string) string {
	s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// mdCodeSpan wraps s in an inline Markdown code span, neutralizing embedded
// backticks so shell/JS snippets containing template literals or command
// substitutions never break inline Markdown fences.
func mdCodeSpan(s string) string {
	safe := strings.ReplaceAll(collapseSingleLine(s), "`", "'")
	return "`" + safe + "`"
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func safePct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func fmtPercentPtr(r *float64) string {
	if r == nil || math.IsNaN(*r) || math.IsInf(*r, 0) {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *r*100.0)
}

func fmtPeakContext(tok *int64, basis ir.ContextOccupancyBasis) string {
	if tok == nil {
		return "—"
	}
	prefix := ""
	if basis == ir.OccupancyRuntimeEstimated {
		prefix = "~"
	}
	return prefix + fmtTokens(*tok)
}

func fmtTokens(v int64) string {
	abs := v
	if abs < 0 {
		abs = -abs
	}
	switch {
	case abs >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(v)/1_000_000.0)
	case abs >= 1_000:
		return fmt.Sprintf("%.1fK", float64(v)/1_000.0)
	default:
		return fmt.Sprintf("%d", v)
	}
}

func fmtDurationPtr(p *int64) string {
	if p == nil {
		return "—"
	}
	return fmtDuration(*p)
}

func fmtDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	switch {
	case ms < 1_000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1fs", float64(ms)/1_000.0)
	case ms < 3_600_000:
		mins := ms / 60_000
		secs := (ms % 60_000) / 1_000
		return fmt.Sprintf("%dm%02ds", mins, secs)
	default:
		hrs := ms / 3_600_000
		mins := (ms % 3_600_000) / 60_000
		return fmt.Sprintf("%dh%02dm", hrs, mins)
	}
}

func fmtBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.2f MiB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
