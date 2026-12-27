// Package export renders standalone, monochrome-Zinc, zero-JavaScript HTML
// diagnostic reports with strict CSP, embedded pure-Go inline SVG Context ECG,
// epistemic KPI cards, Session Story & Top Touched Files strip, pprof-style
// Hotspot breakdown tables, findings, rule coverage matrix, and timeline tables.
package export

import (
	"bytes"
	"fmt"
	"html"
	"html/template"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"agent-xray/internal/hotspot"
	"agent-xray/internal/ir"
	"agent-xray/internal/redact"
)

const (
	maxExportSpanRows   = 500
	maxExportTopFiles   = 6
	maxExportHotspotRow = 8
)

// RenderOptions configures standalone offline HTML report rendering.
type RenderOptions struct {
	Redact redact.Options
	Lang   string // "zh" (default) or "en"
}

type htmlCopy struct {
	HTMLLang              string
	IntegrityPrefix       string
	AgentLabel            string
	SessionLabel          string
	ModelsLabel           string
	CWDLabel              string
	StartedLabel          string
	CoverageGapTitle      string
	CoverageGapNotePrefix string
	CoverageGapNoteSuffix string
	IntegrityIssuesTitle  string
	StoryHeading          string
	StoryActiveLabel      string
	StoryWallLabel        string
	TopFilesHeading       string
	TopFilesEmpty         string
	TopFilesEditedTag     string
	TopFilesReadTag       string
	ECGHeading            string
	ECGSubtitle           string
	HotspotsHeading       string
	HotspotsSubtitle      string
	HotspotTimeTitle      string
	HotspotBytesTitle     string
	HotspotTotalPrefix    string
	HotspotTimeEmpty      string
	HotspotBytesEmpty     string
	ColFrame              string
	ColTimes              string
	ColFlat               string
	ColFlatPct            string
	ColCum                string
	ColSharePct           string
	ColSumPct             string
	LedgerHeading         string
	CompactionsSubheading string
	CacheBreaksSubheading string
	ColRound              string
	ColSource             string
	ColConfidence         string
	ColBefore             string
	ColAfter              string
	ColDrop               string
	ColReason             string
	ColTransition         string
	ColPrevCache          string
	ColCurrCache          string
	ColReplacement        string
	ColCause              string
	ColIdleGap            string
	FindingsHeading       string
	ColSeverity           string
	ColRule               string
	ColFindingRem         string
	ColWaste              string
	ColRounds             string
	HintPrefix            string
	FindingsEmpty         string
	RuleMatrixHeading     string
	ColStatus             string
	ColMissingGaps        string
	ColFindingsCount      string
	RuleMatrixEmpty       string
	TimelineHeading       string
	TimelineShownPrefix   string
	TimelineShownSuffix   string
	ColSpan               string
	ColDomain             string
	ColKind               string
	ColLabelTarget        string
	ColDuration           string
	ColOutput             string
	ColOutcome            string
	ColPreview            string
	TimelineEmpty         string
	FooterText            string
}

type storySegment struct {
	Label    string
	PctText  string
	Tone     string
	WidthCSS template.CSS
}

type storySummary struct {
	Verdict         string
	VerdictClass    string
	ActiveTime      string
	WallTime        string
	Measured        bool
	UnmeasuredNote  string
	Segments        []storySegment
	TopFiles        []touchedFileRow
	TotalTouchedCnt int
}

type touchedFileRow struct {
	ShortPath   string
	FullPath    string
	Reads       int
	Edits       int
	OutputBytes string
}

type hotspotRow struct {
	Key        string
	Category   string
	CatClass   string
	Count      int
	Flat       string
	FlatPct    string
	SumPct     string
	Cum        string
	BarCSS     template.CSS
	SampleSpan string
}

type hotspotPanel struct {
	Measured bool
	Total    string
	Rows     []hotspotRow
}

type reportData struct {
	Copy               htmlCopy
	IsZH               bool
	Title              string
	AgentDisplay       string
	AgentShort         string
	NativeSessionID    string
	CWD                string
	SourcePath         string
	Models             string
	StartedAt          string
	Integrity          string
	Health             string
	HealthClass        string
	RedactionBadge     string
	CoverageGaps       []gapRow
	IntegrityIssues    []integrityRow
	KPIs               []kpiCard
	Story              storySummary
	ECGSVG             template.HTML
	TimeHotspots       hotspotPanel
	BytesHotspots      hotspotPanel
	Compactions        []compactionRow
	CacheBreaks        []cacheBreakRow
	Findings           []findingRow
	RuleStatuses       []ruleStatusRow
	Spans              []spanRow
	SpansTruncated     bool
	TotalSpanCount     int
	DisplayedSpanCount int
}

type gapRow struct {
	Code   string
	Scope  string
	Reason string
}

type integrityRow struct {
	Code   string
	SpanID string
	Detail string
}

type kpiCard struct {
	Label    string
	Value    string
	Sub      string
	Tone     string
	Monotext bool
}

type compactionRow struct {
	Round      string
	Source     string
	Confidence string
	Before     string
	After      string
	Drop       string
	Reason     string
}

type cacheBreakRow struct {
	Round       string
	PrevCache   string
	CurrCache   string
	Drop        string
	Replacement string
	Cause       string
	IdleGap     string
}

type findingRow struct {
	Severity        string
	SeverityClass   string
	RuleID          string
	RuleName        string
	Title           string
	Summary         string
	Waste           string
	WasteBasis      string
	Rounds          string
	RemediationHint string
}

type ruleStatusRow struct {
	RuleID       string
	RuleName     string
	Status       string
	StatusClass  string
	MissingGaps  string
	FindingCount string
}

type spanRow struct {
	SpanID      string
	Domain      string
	Round       string
	Kind        string
	Label       string
	Duration    string
	OutputBytes string
	Outcome     string
	OutcomeCls  string
	Preview     string
}

func normalizeLang(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "en" || strings.HasPrefix(l, "en-") || strings.HasPrefix(l, "en_") {
		return "en"
	}
	return "zh"
}

func copyForLang(lang string) htmlCopy {
	if lang == "en" {
		return htmlCopy{
			HTMLLang:              "en",
			IntegrityPrefix:       "Integrity: ",
			AgentLabel:            "Agent",
			SessionLabel:          "Session",
			ModelsLabel:           "Models",
			CWDLabel:              "CWD",
			StartedLabel:          "Started",
			CoverageGapTitle:      "Coverage Gaps Detected",
			CoverageGapNotePrefix: "Missing telemetry is explicitly shown as ",
			CoverageGapNoteSuffix: " (unmeasured), never coerced to zero.",
			IntegrityIssuesTitle:  "Structural Integrity Issues",
			StoryHeading:          "Session Story & Active Time",
			StoryActiveLabel:      "Active",
			StoryWallLabel:        "Wall",
			TopFilesHeading:       "Top Touched Files",
			TopFilesEmpty:         "No file reads or edits recorded.",
			TopFilesEditedTag:     "edit",
			TopFilesReadTag:       "read",
			ECGHeading:            "Context ECG (Stacked Disjoint Token Lanes)",
			ECGSubtitle:           "Disjoint billed token lanes per model round; missing telemetry is hatched rather than zero-filled.",
			HotspotsHeading:       "pprof Hotspot Breakdown",
			HotspotsSubtitle:      "Aggregated exclusive (flat) and inclusive (cum) time alongside tool-output context bloat frames.",
			HotspotTimeTitle:      "Time Hotspots (Time)",
			HotspotBytesTitle:     "Output Bloat Hotspots (Bytes)",
			HotspotTotalPrefix:    "Total ",
			HotspotTimeEmpty:      "No measured span durations recorded.",
			HotspotBytesEmpty:     "No tool output bytes recorded.",
			ColFrame:              "Frame",
			ColTimes:              "Times",
			ColFlat:               "Flat",
			ColFlatPct:            "Flat%",
			ColCum:                "Cum",
			ColSharePct:           "Share%",
			ColSumPct:             "Sum%",
			LedgerHeading:         "Compaction & Cache Break Ledger",
			CompactionsSubheading: "Context Compactions",
			CacheBreaksSubheading: "Prompt Cache Breaks",
			ColRound:              "Round",
			ColSource:             "Source",
			ColConfidence:         "Confidence",
			ColBefore:             "Before",
			ColAfter:              "After",
			ColDrop:               "Drop",
			ColReason:             "Reason",
			ColTransition:         "Transition",
			ColPrevCache:          "Prev Cache",
			ColCurrCache:          "Curr Cache",
			ColReplacement:        "Uncached Repl.",
			ColCause:              "Attributed Cause",
			ColIdleGap:            "Idle Gap",
			FindingsHeading:       "Diagnostic Findings",
			ColSeverity:           "Severity",
			ColRule:               "Rule",
			ColFindingRem:         "Finding & Remediation",
			ColWaste:              "Waste Estimate",
			ColRounds:             "Rounds",
			HintPrefix:            "Hint: ",
			FindingsEmpty:         "No diagnostic findings triggered on evaluated rules.",
			RuleMatrixHeading:     "Rule Coverage Matrix",
			ColStatus:             "Status",
			ColMissingGaps:        "Missing Coverage Gaps",
			ColFindingsCount:      "Findings",
			RuleMatrixEmpty:       "Rule evaluation has not been executed on this session.",
			TimelineHeading:       "Timeline & Tool Calls",
			TimelineShownPrefix:   " of ",
			TimelineShownSuffix:   " shown",
			ColSpan:               "Span",
			ColDomain:             "Domain",
			ColKind:               "Kind",
			ColLabelTarget:        "Label / Target",
			ColDuration:           "Duration",
			ColOutput:             "Output",
			ColOutcome:            "Outcome",
			ColPreview:            "Preview",
			TimelineEmpty:         "No execution spans recorded.",
			FooterText:            "Generated offline by Agent X-Ray · Zero JavaScript · CSP default-src 'none'",
		}
	}
	return htmlCopy{
		HTMLLang:              "zh-CN",
		IntegrityPrefix:       "完整性: ",
		AgentLabel:            "代理",
		SessionLabel:          "会话",
		ModelsLabel:           "模型",
		CWDLabel:              "工作目录",
		StartedLabel:          "开始时间",
		CoverageGapTitle:      "覆盖缺口",
		CoverageGapNotePrefix: "缺失的遥测指标均显式标记为 ",
		CoverageGapNoteSuffix: "（未采集），绝不伪造为 0。",
		IntegrityIssuesTitle:  "结构完整性问题",
		StoryHeading:          "会话故事与活跃耗时",
		StoryActiveLabel:      "活跃",
		StoryWallLabel:        "跨度",
		TopFilesHeading:       "高频触达文件",
		TopFilesEmpty:         "无文件读写记录。",
		TopFilesEditedTag:     "改",
		TopFilesReadTag:       "读",
		ECGHeading:            "上下文心电图 (Context ECG)",
		ECGSubtitle:           "按严格互斥计费 Token 车道堆叠展示每轮上下文占用；未采集轮次以斜线缺口标识。",
		HotspotsHeading:       "性能与体积热点 (pprof)",
		HotspotsSubtitle:      "聚合独占耗时 (flat) 与含子耗时 (cum)，并列定位工具输出上下文膨胀热点。",
		HotspotTimeTitle:      "耗时热点 (Time)",
		HotspotBytesTitle:     "输出体积热点 (Bytes)",
		HotspotTotalPrefix:    "总计 ",
		HotspotTimeEmpty:      "未采集执行耗时数据。",
		HotspotBytesEmpty:     "无工具输出体积记录。",
		ColFrame:              "调用帧",
		ColTimes:              "次数",
		ColFlat:               "独占",
		ColFlatPct:            "占比",
		ColCum:                "含子",
		ColSharePct:           "占比",
		ColSumPct:             "累计",
		LedgerHeading:         "压缩与缓存断裂台账",
		CompactionsSubheading: "上下文压缩事件",
		CacheBreaksSubheading: "缓存断裂事件",
		ColRound:              "轮次",
		ColSource:             "来源",
		ColConfidence:         "置信度",
		ColBefore:             "压缩前",
		ColAfter:              "压缩后",
		ColDrop:               "降幅",
		ColReason:             "触发原因",
		ColTransition:         "轮次跃迁",
		ColPrevCache:          "前轮缓存读",
		ColCurrCache:          "当轮缓存读",
		ColReplacement:        "未命中替代量",
		ColCause:              "归因原因",
		ColIdleGap:            "空闲间隔",
		FindingsHeading:       "诊断发现",
		ColSeverity:           "级别",
		ColRule:               "规则",
		ColFindingRem:         "问题描述与优化建议",
		ColWaste:              "浪费估算",
		ColRounds:             "涉及轮次",
		HintPrefix:            "优化建议：",
		FindingsEmpty:         "已评估规则未触发任何诊断告警。",
		RuleMatrixHeading:     "规则覆盖矩阵",
		ColStatus:             "评估状态",
		ColMissingGaps:        "缺失覆盖缺口",
		ColFindingsCount:      "发现数",
		RuleMatrixEmpty:       "该会话尚未执行诊断规则评估。",
		TimelineHeading:       "时间轴摘要",
		TimelineShownPrefix:   " / 共 ",
		TimelineShownSuffix:   " 条",
		ColSpan:               "Span",
		ColDomain:             "时钟域",
		ColKind:               "类型",
		ColLabelTarget:        "标签 / 目标",
		ColDuration:           "耗时",
		ColOutput:             "输出体积",
		ColOutcome:            "结果",
		ColPreview:            "内容预览",
		TimelineEmpty:         "未记录执行 Span。",
		FooterText:            "由 Agent X-Ray 离线生成 · 零 JavaScript · 严格 CSP default-src 'none'",
	}
}

// RenderHTML builds a standalone dark-themed zero-JavaScript HTML report for
// session using default Chinese ("zh") labels, applying redactOpts to all
// rendered strings and escaping all HTML.
func RenderHTML(session *ir.TraceSession, redactOpts redact.Options) ([]byte, error) {
	return RenderHTMLWithOptions(session, RenderOptions{
		Redact: redactOpts,
		Lang:   "zh",
	})
}

// RenderHTMLWithOptions builds a standalone dark-themed zero-JavaScript HTML
// report for session using opts.Lang ("zh" default, or "en") and opts.Redact.
func RenderHTMLWithOptions(session *ir.TraceSession, opts RenderOptions) ([]byte, error) {
	if session == nil {
		return nil, fmt.Errorf("export: session is nil")
	}

	lang := normalizeLang(opts.Lang)
	isZH := lang == "zh"
	redactOpts := opts.Redact

	totalRedactions := make(map[string]int)
	mask := func(s string) string {
		if s == "" {
			return ""
		}
		out, counts := redact.Text(s, redactOpts)
		for k, v := range counts {
			totalRedactions[k] += v
		}
		return out
	}
	// maskDerived redacts derived summary views (Story, Top Files, Hotspots)
	// without double-counting occurrences already counted on canonical session fields.
	maskDerived := func(s string) string {
		if s == "" {
			return ""
		}
		out, _ := redact.Text(s, redactOpts)
		return out
	}

	title := mask(session.Title)
	if title == "" {
		title = mask(session.NativeSessionID)
	}
	if title == "" {
		title = session.ID
	}

	modelsStr := "—"
	if len(session.Models) > 0 {
		modelsStr = strings.Join(session.Models, ", ")
	}

	gaps := make([]gapRow, 0, len(session.CoverageGaps))
	for _, g := range session.CoverageGaps {
		gaps = append(gaps, gapRow{
			Code:   string(g.Code),
			Scope:  formatGapScope(g.Scope, lang),
			Reason: mask(g.Reason),
		})
	}

	issues := make([]integrityRow, 0, len(session.IntegrityIssues))
	for _, iss := range session.IntegrityIssues {
		issues = append(issues, integrityRow{
			Code:   string(iss.Code),
			SpanID: iss.SpanID,
			Detail: mask(iss.Detail),
		})
	}

	compRows := make([]compactionRow, 0, len(session.Compactions))
	for _, c := range session.Compactions {
		dropStr := fmtInt64Ptr(c.DropTokens)
		if c.DropRatio != nil {
			dropStr = fmt.Sprintf("%s (%.0f%%)", dropStr, *c.DropRatio*100)
		}
		compRows = append(compRows, compactionRow{
			Round:      fmt.Sprintf("R%d", c.RoundIndex),
			Source:     formatCompactionSource(c.Source, lang),
			Confidence: formatConfidence(c.Confidence, lang),
			Before:     fmtInt64Ptr(c.BeforeTokens),
			After:      fmtInt64Ptr(c.AfterTokens),
			Drop:       dropStr,
			Reason:     mask(c.TriggerReason),
		})
	}

	cbRows := make([]cacheBreakRow, 0, len(session.CacheBreaks))
	for _, cb := range session.CacheBreaks {
		cbRows = append(cbRows, cacheBreakRow{
			Round:       fmt.Sprintf("R%d → R%d", cb.PrevRoundIndex, cb.RoundIndex),
			PrevCache:   fmtTokens(cb.PrevCacheReadTokens),
			CurrCache:   fmtTokens(cb.CurrCacheReadTokens),
			Drop:        fmt.Sprintf("-%s (%.0f%%)", fmtTokens(cb.DropTokens), cb.DropRatio*100),
			Replacement: fmtInt64Ptr(cb.UncachedReplacementTokens),
			Cause:       formatCacheBreakCause(cb.AttributedCause, lang),
			IdleGap:     fmtDurationPtr(cb.IdleGapMs),
		})
	}

	fRows := make([]findingRow, 0, len(session.Findings))
	for _, f := range session.Findings {
		wasteStr := "—"
		wasteBasis := ""
		if f.WasteEstimate != nil {
			var parts []string
			if f.WasteEstimate.WastedTokens != nil {
				parts = append(parts, fmtTokens(*f.WasteEstimate.WastedTokens)+" tok")
			}
			if f.WasteEstimate.WastedBytes != nil {
				parts = append(parts, fmtBytes(*f.WasteEstimate.WastedBytes))
			}
			if f.WasteEstimate.WastedMs != nil {
				parts = append(parts, fmtDuration(*f.WasteEstimate.WastedMs))
			}
			if len(parts) > 0 {
				wasteStr = strings.Join(parts, " / ")
			}
			wasteBasis = formatWasteBasis(f.WasteEstimate.Basis, lang)
		}
		roundParts := make([]string, 0, len(f.EvidenceRoundIndices))
		for i, r := range f.EvidenceRoundIndices {
			if i >= 8 {
				roundParts = append(roundParts, fmt.Sprintf("+%d", len(f.EvidenceRoundIndices)-i))
				break
			}
			roundParts = append(roundParts, fmt.Sprintf("R%d", r))
		}
		roundsStr := "—"
		if len(roundParts) > 0 {
			roundsStr = strings.Join(roundParts, ", ")
		}

		fRows = append(fRows, findingRow{
			Severity:        formatSeverity(f.Severity, lang),
			SeverityClass:   severityClass(f.Severity),
			RuleID:          string(f.RuleID),
			RuleName:        ruleDisplayName(f.RuleID, lang),
			Title:           mask(f.Title),
			Summary:         mask(f.Summary),
			Waste:           wasteStr,
			WasteBasis:      wasteBasis,
			Rounds:          roundsStr,
			RemediationHint: mask(f.RemediationHint),
		})
	}

	rsRows := make([]ruleStatusRow, 0, len(session.RuleStatuses))
	for _, st := range session.RuleStatuses {
		fCount := fmt.Sprintf("%d", st.FindingCount)
		if st.Status == ir.RuleStatusSkippedCoverageGap {
			fCount = "—"
		}
		missing := "—"
		if len(st.MissingGaps) > 0 {
			parts := make([]string, 0, len(st.MissingGaps))
			for _, g := range st.MissingGaps {
				parts = append(parts, string(g))
			}
			missing = strings.Join(parts, ", ")
		}
		rsRows = append(rsRows, ruleStatusRow{
			RuleID:       string(st.RuleID),
			RuleName:     ruleDisplayName(st.RuleID, lang),
			Status:       formatRuleStatus(st.Status, lang),
			StatusClass:  ruleStatusClass(st.Status),
			MissingGaps:  missing,
			FindingCount: fCount,
		})
	}

	spanLimit := min(len(session.Spans), maxExportSpanRows)
	spRows := make([]spanRow, 0, spanLimit)
	for i := 0; i < spanLimit; i++ {
		sp := session.Spans[i]
		rStr := "—"
		if sp.RoundIndex != nil {
			rStr = fmt.Sprintf("R%d", *sp.RoundIndex)
		}
		label := mask(sp.Label)
		if sp.Tool != nil && sp.Tool.ToolName != "" {
			if sp.Tool.TargetPath != "" {
				label = fmt.Sprintf("%s (%s)", sp.Tool.ToolName, mask(sp.Tool.TargetPath))
			} else if sp.Tool.CommandSignature != "" {
				label = fmt.Sprintf("%s: %s", sp.Tool.ToolName, mask(sp.Tool.CommandSignature))
			} else if label == "" {
				label = sp.Tool.ToolName
			}
		}
		outBytes := "—"
		if sp.Tool != nil && sp.Tool.OutputBytes != nil {
			outBytes = fmtBytes(*sp.Tool.OutputBytes)
		}
		preview := ""
		if sp.Tool != nil && sp.Tool.OutputPreview != "" {
			preview = mask(sp.Tool.OutputPreview)
		} else if sp.Tool != nil && sp.Tool.ArgsPreview != "" {
			preview = mask(sp.Tool.ArgsPreview)
		} else if sp.TextPreview != "" {
			preview = mask(sp.TextPreview)
		}
		if len(preview) > 180 {
			runes := []rune(preview)
			if len(runes) > 180 {
				preview = string(runes[:179]) + "…"
			}
		}

		spRows = append(spRows, spanRow{
			SpanID:      sp.SpanID,
			Domain:      mask(sp.ClockDomainID),
			Round:       rStr,
			Kind:        string(sp.Kind),
			Label:       label,
			Duration:    fmtDurationPtr(sp.DurationMs),
			OutputBytes: outBytes,
			Outcome:     formatOutcome(sp.Outcome, lang),
			OutcomeCls:  outcomeClass(sp.Outcome),
			Preview:     preview,
		})
	}

	nativeSessionID := mask(session.NativeSessionID)
	cwd := mask(session.CWD)
	sourcePath := mask(session.SourcePath)

	if (redactOpts.RedactSecrets || redactOpts.MaskHomeDir) && session.Redacted {
		for k, v := range session.RedactionCounts {
			if v > 0 {
				totalRedactions[k] += v
			}
		}
	}

	redactionTotal := 0
	for _, n := range totalRedactions {
		redactionTotal += n
	}
	redactionBadge := formatRedactionBadge(redactOpts.RedactSecrets || redactOpts.MaskHomeDir, redactionTotal, lang)

	timeProf := hotspot.Build(session, hotspot.MetricTime)
	bytesProf := hotspot.Build(session, hotspot.MetricBytes)
	spanByID := make(map[string]ir.TraceSpan, len(session.Spans))
	for _, sp := range session.Spans {
		if sp.SpanID != "" {
			spanByID[sp.SpanID] = sp
		}
	}

	data := reportData{
		Copy:               copyForLang(lang),
		IsZH:               isZH,
		Title:              title,
		AgentDisplay:       session.Agent.DisplayName(),
		AgentShort:         session.Agent.ShortCode(),
		NativeSessionID:    nativeSessionID,
		CWD:                cwd,
		SourcePath:         sourcePath,
		Models:             modelsStr,
		StartedAt:          session.StartedAtISO,
		Integrity:          formatIntegrity(session.Integrity, lang),
		Health:             formatHealth(session.HeadlineHealth, lang),
		HealthClass:        healthClass(session.HeadlineHealth),
		RedactionBadge:     redactionBadge,
		CoverageGaps:       gaps,
		IntegrityIssues:    issues,
		KPIs:               buildKPIs(session, lang),
		Story:              buildStorySummary(session, timeProf, lang, maskDerived),
		ECGSVG:             template.HTML(renderContextECGSVG(session, lang)),
		TimeHotspots:       buildHotspotPanel(timeProf, false, spanByID, maskDerived),
		BytesHotspots:      buildHotspotPanel(bytesProf, true, spanByID, maskDerived),
		Compactions:        compRows,
		CacheBreaks:        cbRows,
		Findings:           fRows,
		RuleStatuses:       rsRows,
		Spans:              spRows,
		SpansTruncated:     len(session.Spans) > maxExportSpanRows,
		TotalSpanCount:     len(session.Spans),
		DisplayedSpanCount: len(spRows),
	}

	var buf bytes.Buffer
	if err := reportTemplate.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("export: render html template: %w", err)
	}
	return buf.Bytes(), nil
}

// WriteHTMLFile renders the standalone zero-JS HTML report using default
// Chinese ("zh") labels and writes it to outPath.
func WriteHTMLFile(session *ir.TraceSession, outPath string, redactOpts redact.Options) error {
	return WriteHTMLFileWithOptions(session, outPath, RenderOptions{
		Redact: redactOpts,
		Lang:   "zh",
	})
}

// WriteHTMLFileWithOptions renders the standalone zero-JS HTML report with opts
// and writes it to outPath.
func WriteHTMLFileWithOptions(session *ir.TraceSession, outPath string, opts RenderOptions) error {
	if strings.TrimSpace(outPath) == "" {
		return fmt.Errorf("export: output path is empty")
	}
	content, err := RenderHTMLWithOptions(session, opts)
	if err != nil {
		return err
	}
	dir := filepath.Dir(outPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("export: create directory %q: %w", dir, err)
		}
	}
	if err := os.WriteFile(outPath, content, 0o644); err != nil {
		return fmt.Errorf("export: write %q: %w", outPath, err)
	}
	return nil
}

func buildStorySummary(session *ir.TraceSession, timeProf hotspot.Profile, lang string, maskDerived func(string) string) storySummary {
	isZH := lang == "zh"
	out := storySummary{
		VerdictClass:    healthClass(session.HeadlineHealth),
		ActiveTime:      fmtDurationPtr(hotspot.ActiveDurationMs(session)),
		WallTime:        fmtDurationPtr(session.WallDurationMs),
		Measured:        timeProf.Measured && timeProf.Total > 0,
		TotalTouchedCnt: len(timeProf.TopFiles),
	}

	if len(session.Findings) > 0 {
		top := session.Findings[0]
		for _, cand := range session.Findings[1:] {
			if findingSeverityRank(cand.Severity) < findingSeverityRank(top.Severity) {
				top = cand
			}
		}
		title := maskDerived(top.Title)
		out.Verdict = fmt.Sprintf("%s: %s (%s)", formatSeverity(top.Severity, lang), title, top.RuleID)
	} else if session.HeadlineHealth == ir.HealthHealthy {
		if isZH {
			out.Verdict = "健康 · 已评估规则未发现异常"
		} else {
			out.Verdict = "Healthy · No diagnostic issues detected"
		}
	} else {
		if isZH {
			out.Verdict = fmt.Sprintf("状态: %s · %d 轮模型调用", formatHealth(session.HeadlineHealth, lang), len(session.Rounds))
		} else {
			out.Verdict = fmt.Sprintf("Health: %s · %d model rounds", formatHealth(session.HeadlineHealth, lang), len(session.Rounds))
		}
	}

	if out.Measured {
		type bucket struct {
			id     string
			labelZ string
			labelE string
			tone   string
			ms     int64
		}
		buckets := []bucket{
			{id: "llm", labelZ: "模型", labelE: "LLM", tone: "cyan"},
			{id: "shell", labelZ: "Shell", labelE: "Shell", tone: "amber"},
			{id: "read_search", labelZ: "读搜", labelE: "Read/Search", tone: "emerald"},
			{id: "write", labelZ: "写改", labelE: "Write", tone: "indigo"},
			{id: "wait_cmp", labelZ: "等待/压缩", labelE: "Wait/Compact", tone: "magenta"},
			{id: "other", labelZ: "其他", labelE: "Other", tone: "muted"},
		}
		bucketIdx := map[string]int{
			"llm":        0,
			"shell":      1,
			"read":       2,
			"search":     2,
			"write":      3,
			"wait":       4,
			"compaction": 4,
		}
		for _, r := range timeProf.Rows {
			idx, ok := bucketIdx[r.Category]
			if !ok {
				idx = 5
			}
			buckets[idx].ms += r.Flat
		}
		for _, bk := range buckets {
			if bk.ms <= 0 {
				continue
			}
			pct := clampPct(float64(bk.ms) * 100.0 / float64(timeProf.Total))
			lbl := bk.labelE
			if isZH {
				lbl = bk.labelZ
			}
			pctText := fmt.Sprintf("%.0f%%", pct)
			if pct > 0 && pct < 1.0 {
				pctText = "<1%"
			}
			out.Segments = append(out.Segments, storySegment{
				Label:    lbl,
				PctText:  pctText,
				Tone:     bk.tone,
				WidthCSS: pctCSSWidth(pct),
			})
		}
	} else {
		tc := 0
		if session.ToolCallCount != nil {
			tc = *session.ToolCallCount
		} else {
			for _, sp := range session.Spans {
				if sp.Kind == ir.SpanToolCall {
					tc++
				}
			}
		}
		if isZH {
			out.UnmeasuredNote = fmt.Sprintf("未采集执行耗时 · 共 %d 轮 / %d 次工具调用", len(session.Rounds), tc)
		} else {
			out.UnmeasuredNote = fmt.Sprintf("Execution durations unmeasured · %d rounds / %d tool calls", len(session.Rounds), tc)
		}
	}

	limit := min(len(timeProf.TopFiles), maxExportTopFiles)
	for i := 0; i < limit; i++ {
		f := timeProf.TopFiles[i]
		safeFull := maskDerived(f.Path)
		safeShort := hotspot.ShortPath(safeFull)
		if safeShort == "" {
			safeShort = maskDerived(f.ShortPath)
		}
		outStr := ""
		if f.OutputBytes > 0 {
			outStr = fmtBytes(f.OutputBytes)
		}
		out.TopFiles = append(out.TopFiles, touchedFileRow{
			ShortPath:   safeShort,
			FullPath:    safeFull,
			Reads:       f.Reads,
			Edits:       f.Edits,
			OutputBytes: outStr,
		})
	}
	return out
}

func buildHotspotPanel(p hotspot.Profile, isBytes bool, spanByID map[string]ir.TraceSpan, maskDerived func(string) string) hotspotPanel {
	panel := hotspotPanel{Measured: p.Measured}
	if !p.Measured {
		return panel
	}
	if isBytes {
		panel.Total = fmtBytes(p.Total)
	} else {
		panel.Total = fmtDuration(p.Total)
	}

	maxFlat := int64(0)
	for _, r := range p.Rows {
		if r.Flat > maxFlat {
			maxFlat = r.Flat
		}
	}

	for _, r := range p.Rows {
		if len(panel.Rows) >= maxExportHotspotRow {
			break
		}
		if isBytes && r.Flat <= 0 {
			continue
		}
		flatStr := fmtDuration(r.Flat)
		cumStr := fmtDuration(r.Cum)
		if isBytes {
			flatStr = fmtBytes(r.Flat)
			cumStr = fmtBytes(r.Cum)
		}
		barPct := 0.0
		if maxFlat > 0 && r.Flat > 0 {
			barPct = clampPct(float64(r.Flat) * 100.0 / float64(maxFlat))
		}
		key := redactHotspotKey(r, spanByID, maskDerived)
		panel.Rows = append(panel.Rows, hotspotRow{
			Key:        key,
			Category:   r.Category,
			CatClass:   hotspotCatClass(r.Category),
			Count:      r.Count,
			Flat:       flatStr,
			FlatPct:    fmt.Sprintf("%.1f%%", clampPct(r.FlatPct)),
			SumPct:     fmt.Sprintf("%.1f%%", clampPct(r.SumPct)),
			Cum:        cumStr,
			BarCSS:     pctCSSWidth(barPct),
			SampleSpan: r.SampleSpanID,
		})
	}
	return panel
}

func redactHotspotKey(r hotspot.FrameRow, spanByID map[string]ir.TraceSpan, mask func(string) string) string {
	if r.SampleSpanID != "" && (r.Category == "read" || r.Category == "write") {
		if sp, ok := spanByID[r.SampleSpanID]; ok && sp.Tool != nil && strings.TrimSpace(sp.Tool.TargetPath) != "" {
			safeShort := hotspot.ShortPath(mask(sp.Tool.TargetPath))
			if safeShort != "" {
				prefix := "rd:"
				if r.Category == "write" {
					prefix = "wr:"
				}
				return prefix + safeShort
			}
		}
	}
	return mask(r.Key)
}

func hotspotCatClass(cat string) string {
	switch cat {
	case "llm":
		return "cat-cyan"
	case "shell":
		return "cat-amber"
	case "read", "search":
		return "cat-emerald"
	case "write":
		return "cat-indigo"
	case "compaction", "subagent":
		return "cat-magenta"
	case "wait":
		return "cat-amber"
	default:
		return "cat-muted"
	}
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func pctCSSWidth(pct float64) template.CSS {
	return template.CSS(fmt.Sprintf("%.1f%%", clampPct(pct)))
}

func buildKPIs(s *ir.TraceSession, lang string) []kpiCard {
	tot := s.Totals
	isZH := lang == "zh"

	cacheHit := "—"
	cacheSub := "unmeasured"
	if isZH {
		cacheSub = "未采集"
	}
	if tot.OverallCacheHitRate != nil && !math.IsNaN(*tot.OverallCacheHitRate) {
		cacheHit = fmt.Sprintf("%.1f%%", *tot.OverallCacheHitRate*100)
		if isZH {
			cacheSub = "计费缓存读取占比"
		} else {
			cacheSub = "billed read share"
		}
	}

	peakVal := "—"
	peakSub := "unavailable"
	if isZH {
		peakSub = "未采集"
	}
	if tot.PeakContextTokens != nil {
		prefix := ""
		if tot.PeakContextBasis == ir.OccupancyRuntimeEstimated {
			prefix = "~"
		}
		peakVal = prefix + fmtTokens(*tot.PeakContextTokens)
		peakSub = formatOccupancyBasis(tot.PeakContextBasis, lang)
	}

	inVal := fmtBilledInputLanes(tot.BilledUsage)
	outVal := fmtLane(tot.BilledUsage.Output)
	wallVal := fmtDurationPtr(s.WallDurationMs)
	evtVal := fmt.Sprintf("%d / %d", len(s.Compactions), len(s.CacheBreaks))

	if isZH {
		inSub := fmt.Sprintf("新输入 %s · 缓存读 %s · 缓存写 %s",
			fmtLane(tot.BilledUsage.FreshInput),
			fmtLane(tot.BilledUsage.CacheRead),
			fmtLane(tot.BilledUsage.CacheCreation),
		)
		outSub := fmt.Sprintf("思考推理 %s", fmtLane(tot.BilledUsage.Reasoning))
		wallSub := fmt.Sprintf("工作耗时 %s · %d 轮", fmtDurationPtr(tot.SummedWorkMs), len(s.Rounds))
		evtSub := fmt.Sprintf("压缩 / 断裂 · 工具输出 %s", fmtBytes(tot.TotalToolOutputBytes))

		return []kpiCard{
			{Label: "总耗时 / 工作耗时", Value: wallVal, Sub: wallSub, Tone: "neutral"},
			{Label: "计费输入车道", Value: inVal, Sub: inSub, Tone: "cyan"},
			{Label: "计费输出 / 思考", Value: outVal, Sub: outSub, Tone: "violet"},
			{Label: "缓存命中率", Value: cacheHit, Sub: cacheSub, Tone: "emerald"},
			{Label: "峰值上下文", Value: peakVal, Sub: peakSub, Tone: "amber"},
			{Label: "压缩 / 缓存断裂", Value: evtVal, Sub: evtSub, Tone: "magenta"},
		}
	}

	inSub := fmt.Sprintf("fresh %s · read %s · write %s",
		fmtLane(tot.BilledUsage.FreshInput),
		fmtLane(tot.BilledUsage.CacheRead),
		fmtLane(tot.BilledUsage.CacheCreation),
	)
	outSub := fmt.Sprintf("reasoning %s", fmtLane(tot.BilledUsage.Reasoning))
	wallSub := fmt.Sprintf("work %s · %d rounds", fmtDurationPtr(tot.SummedWorkMs), len(s.Rounds))
	evtSub := fmt.Sprintf("compactions / breaks · %s tool out", fmtBytes(tot.TotalToolOutputBytes))

	return []kpiCard{
		{Label: "Wall / Work Time", Value: wallVal, Sub: wallSub, Tone: "neutral"},
		{Label: "Billed Input Lanes", Value: inVal, Sub: inSub, Tone: "cyan"},
		{Label: "Billed Output / Reasoning", Value: outVal, Sub: outSub, Tone: "violet"},
		{Label: "Prompt Cache Hit", Value: cacheHit, Sub: cacheSub, Tone: "emerald"},
		{Label: "Peak Context Occupancy", Value: peakVal, Sub: peakSub, Tone: "amber"},
		{Label: "Compactions / Breaks", Value: evtVal, Sub: evtSub, Tone: "magenta"},
	}
}

// renderContextECGSVG generates a self-contained inline SVG Context ECG chart.
// All dynamic labels are strictly HTML-escaped; zero JavaScript is emitted.
func renderContextECGSVG(s *ir.TraceSession, lang string) string {
	isZH := lang == "zh"
	const (
		width  = 1100
		height = 340
		padL   = 72
		padR   = 32
		padT   = 50
		padB   = 64
	)
	const (
		monoFont = `ui-monospace,SFMono-Regular,Menlo,monospace`
		uiFont   = `-apple-system,BlinkMacSystemFont,'PingFang SC','Hiragino Sans GB','Microsoft YaHei',ui-monospace,SFMono-Regular,Menlo,monospace`
	)
	plotW := width - padL - padR
	plotH := height - padT - padB

	ariaLabel := "上下文心电图 (Context ECG)"
	if !isZH {
		ariaLabel = "Context ECG"
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="100%%" role="img" aria-label="%s">`, width, height, html.EscapeString(ariaLabel)))
	b.WriteString(`<defs><pattern id="unmeasured-hatch" width="8" height="8" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">`)
	b.WriteString(`<rect width="8" height="8" fill="#14171f"/>`)
	b.WriteString(`<line x1="0" y1="0" x2="0" y2="8" stroke="#52525b" stroke-width="2" stroke-opacity="0.55"/>`)
	b.WriteString(`</pattern></defs>`)
	b.WriteString(fmt.Sprintf(`<rect x="0" y="0" width="%d" height="%d" rx="8" fill="#0d0f14" stroke="#222630"/>`, width, height))

	if len(s.Rounds) == 0 {
		emptyMsg := "该会话未记录模型轮次"
		if !isZH {
			emptyMsg = "No model rounds recorded in session"
		}
		b.WriteString(fmt.Sprintf(`<text x="%d" y="%d" fill="#71717a" font-family="%s" font-size="14" text-anchor="middle">%s</text>`, width/2, height/2, uiFont, html.EscapeString(emptyMsg)))
		b.WriteString(`</svg>`)
		return b.String()
	}

	// Compute Y-axis ceiling from max occupancy and context window limit.
	var maxVal int64
	var windowLimit int64
	for _, r := range s.Rounds {
		if r.ContextOccupancyTokens != nil && *r.ContextOccupancyTokens > maxVal {
			maxVal = *r.ContextOccupancyTokens
		}
		if r.ContextWindowLimitTokens != nil && *r.ContextWindowLimitTokens > windowLimit {
			windowLimit = *r.ContextWindowLimitTokens
		}
	}
	yMax := maxVal
	if windowLimit > yMax {
		yMax = windowLimit
	}
	if yMax <= 0 {
		yMax = 100_000
	} else {
		// Give 10% headroom for pins.
		yMax = int64(math.Ceil(float64(yMax) * 1.10))
	}

	yFor := func(v int64) float64 {
		if v < 0 {
			v = 0
		}
		ratio := float64(v) / float64(yMax)
		if ratio > 1 {
			ratio = 1
		}
		return float64(padT+plotH) - ratio*float64(plotH)
	}

	// Horizontal grid lines and Y-axis ticks.
	for step := 0; step <= 4; step++ {
		val := (yMax * int64(step)) / 4
		y := yFor(val)
		b.WriteString(fmt.Sprintf(`<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" stroke="#1c202a" stroke-width="1"/>`, padL, y, width-padR, y))
		b.WriteString(fmt.Sprintf(`<text x="%d" y="%.1f" fill="#71717a" font-family="%s" font-size="11" text-anchor="end">%s</text>`, padL-10, y+4, monoFont, html.EscapeString(fmtTokens(val))))
	}

	// 75% and 100% context window reference lines when window limit is known.
	if windowLimit > 0 {
		y100 := yFor(windowLimit)
		y75 := yFor((windowLimit * 3) / 4)
		limitLabel := fmt.Sprintf("100%% limit (%s)", fmtTokens(windowLimit))
		warnLabel := fmt.Sprintf("75%% warn (%s)", fmtTokens((windowLimit*3)/4))
		if isZH {
			limitLabel = fmt.Sprintf("100%% 上限 (%s)", fmtTokens(windowLimit))
			warnLabel = fmt.Sprintf("75%% 警戒 (%s)", fmtTokens((windowLimit*3)/4))
		}
		b.WriteString(fmt.Sprintf(`<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" stroke="#f87171" stroke-width="1.2" stroke-dasharray="6,4"/>`, padL, y100, width-padR, y100))
		b.WriteString(fmt.Sprintf(`<text x="%d" y="%.1f" fill="#f87171" font-family="%s" font-size="10.5" text-anchor="end">%s</text>`, width-padR-4, y100-5, uiFont, html.EscapeString(limitLabel)))

		b.WriteString(fmt.Sprintf(`<line x1="%d" y1="%.1f" x2="%d" y2="%.1f" stroke="#eab308" stroke-width="1.2" stroke-dasharray="4,4"/>`, padL, y75, width-padR, y75))
		b.WriteString(fmt.Sprintf(`<text x="%d" y="%.1f" fill="#eab308" font-family="%s" font-size="10.5" text-anchor="end">%s</text>`, width-padR-4, y75-5, uiFont, html.EscapeString(warnLabel)))
	}

	// Map compaction & cache-break markers by round index.
	compByRound := make(map[int]ir.CompactionMarker)
	for _, c := range s.Compactions {
		compByRound[c.RoundIndex] = c
	}
	cbByRound := make(map[int]ir.CacheBreakMarker)
	for _, cb := range s.CacheBreaks {
		cbByRound[cb.RoundIndex] = cb
	}

	n := len(s.Rounds)
	slotW := float64(plotW) / float64(n)
	barW := math.Max(2.0, math.Min(28.0, slotW*0.68))

	var estPolyPoints []string
	flushEstPoly := func() {
		if len(estPolyPoints) >= 2 {
			b.WriteString(fmt.Sprintf(`<polyline fill="none" stroke="#71717a" stroke-width="2" stroke-dasharray="6,4" points="%s"/>`, strings.Join(estPolyPoints, " ")))
		}
		estPolyPoints = estPolyPoints[:0]
	}

	xTickEvery := max(1, n/12)
	baseY := float64(padT + plotH)

	for i, r := range s.Rounds {
		cx := float64(padL) + (float64(i)+0.5)*slotW
		bx := cx - barW/2

		if r.ContextOccupancyTokens == nil {
			flushEstPoly()
			tip := fmt.Sprintf("R%d: unmeasured context occupancy", r.RoundIndex)
			if isZH {
				tip = fmt.Sprintf("R%d: 未采集上下文占用", r.RoundIndex)
			}
			// Render hatched unmeasured gap column.
			b.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%d" width="%.1f" height="%d" fill="url(#unmeasured-hatch)" stroke="#2e3340" stroke-width="0.6"><title>%s</title></rect>`,
				bx, padT+8, barW, plotH-8, html.EscapeString(tip)))
		} else if r.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated {
			occ := *r.ContextOccupancyTokens
			yTop := yFor(occ)
			h := math.Max(1.0, baseY-yTop)
			tip := fmt.Sprintf("R%d: ~%s (runtime_estimated)", r.RoundIndex, fmtTokens(occ))
			if isZH {
				tip = fmt.Sprintf("R%d: ~%s（运行时估算 runtime_estimated）", r.RoundIndex, fmtTokens(occ))
			}
			b.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="#71717a" fill-opacity="0.26" stroke="#71717a" stroke-width="0.8" stroke-dasharray="3,2"><title>%s</title></rect>`,
				bx, yTop, barW, h, html.EscapeString(tip)))
			b.WriteString(fmt.Sprintf(`<circle cx="%.1f" cy="%.1f" r="2.5" fill="#a1a1aa"/>`, cx, yTop))
			estPolyPoints = append(estPolyPoints, fmt.Sprintf("%.1f,%.1f", cx, yTop))
		} else {
			flushEstPoly()
			occ := *r.ContextOccupancyTokens
			var cacheRead, cacheWrite, fresh int64
			if r.Usage.CacheReadTokens != nil && *r.Usage.CacheReadTokens > 0 {
				cacheRead = *r.Usage.CacheReadTokens
			}
			if r.Usage.CacheCreationTokens != nil && *r.Usage.CacheCreationTokens > 0 {
				cacheWrite = *r.Usage.CacheCreationTokens
			}
			if r.Usage.FreshInputTokens != nil && *r.Usage.FreshInputTokens > 0 {
				fresh = *r.Usage.FreshInputTokens
			}
			knownSum := cacheRead + cacheWrite + fresh
			remainder := occ - knownSum
			if remainder < 0 {
				remainder = 0
			}

			tipText := fmt.Sprintf("R%d: %s tok (read %s, write %s, fresh %s)",
				r.RoundIndex, fmtTokens(occ), fmtTokens(cacheRead), fmtTokens(cacheWrite), fmtTokens(fresh))
			if isZH {
				tipText = fmt.Sprintf("R%d: %s tok（缓存读 %s，缓存写 %s，新输入 %s）",
					r.RoundIndex, fmtTokens(occ), fmtTokens(cacheRead), fmtTokens(cacheWrite), fmtTokens(fresh))
			}
			tip := html.EscapeString(tipText)

			curVal := int64(0)
			drawSeg := func(segVal int64, fill string) {
				if segVal <= 0 {
					return
				}
				yBot := yFor(curVal)
				curVal += segVal
				yTop := yFor(curVal)
				h := math.Max(1.0, yBot-yTop)
				b.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"><title>%s</title></rect>`, bx, yTop, barW, h, fill, tip))
			}
			drawSeg(cacheRead, "#34d399")
			drawSeg(cacheWrite, "#818cf8")
			drawSeg(fresh, "#7dd3fc")
			drawSeg(remainder, "#52525b")
		}

		// Compaction pin.
		if c, ok := compByRound[r.RoundIndex]; ok {
			pinTip := fmt.Sprintf("Compaction R%d (%s/%s)", r.RoundIndex, c.Source, c.Confidence)
			if isZH {
				pinTip = fmt.Sprintf("上下文压缩 R%d (%s/%s)", r.RoundIndex, c.Source, c.Confidence)
			}
			b.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%d" x2="%.1f" y2="%.1f" stroke="#f472b6" stroke-width="1.2" stroke-dasharray="3,3"/>`, cx, padT-4, cx, baseY))
			b.WriteString(fmt.Sprintf(`<polygon points="%.1f,%d %.1f,%d %.1f,%d %.1f,%d" fill="#f472b6"><title>%s</title></polygon>`,
				cx, padT-18, cx+6, padT-11, cx, padT-4, cx-6, padT-11,
				html.EscapeString(pinTip)))
		}

		// Cache break pin.
		if cb, ok := cbByRound[r.RoundIndex]; ok {
			pinY := padT - 4
			if _, alsoComp := compByRound[r.RoundIndex]; alsoComp {
				pinY = padT - 20
			}
			cbTip := fmt.Sprintf("Cache Break R%d (-%s, %s)", r.RoundIndex, fmtTokens(cb.DropTokens), cb.AttributedCause)
			if isZH {
				cbTip = fmt.Sprintf("缓存断裂 R%d (-%s, %s)", r.RoundIndex, fmtTokens(cb.DropTokens), cb.AttributedCause)
			}
			b.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%d" x2="%.1f" y2="%.1f" stroke="#eab308" stroke-width="1" stroke-dasharray="2,3"/>`, cx, pinY, cx, baseY))
			b.WriteString(fmt.Sprintf(`<polygon points="%.1f,%d %.1f,%d %.1f,%d" fill="#eab308"><title>%s</title></polygon>`,
				cx, pinY-12, cx+6, pinY, cx-6, pinY,
				html.EscapeString(cbTip)))
		}

		// X-axis tick label.
		if i%xTickEvery == 0 || i == n-1 {
			b.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" fill="#71717a" font-family="%s" font-size="10.5" text-anchor="middle">R%d</text>`, cx, baseY+18, monoFont, r.RoundIndex))
		}
	}
	flushEstPoly()

	// Legend along the bottom.
	type legItem struct {
		label string
		fill  string
		kind  string
	}
	var legend []legItem
	if isZH {
		legend = []legItem{
			{label: "缓存读取", fill: "#34d399", kind: "rect"},
			{label: "缓存写入", fill: "#818cf8", kind: "rect"},
			{label: "新输入", fill: "#7dd3fc", kind: "rect"},
			{label: "~估算占用", fill: "#71717a", kind: "dash"},
			{label: "未采集缺口", fill: "url(#unmeasured-hatch)", kind: "rect"},
			{label: "上下文压缩", fill: "#f472b6", kind: "diamond"},
			{label: "缓存断裂", fill: "#eab308", kind: "tri"},
		}
	} else {
		legend = []legItem{
			{label: "Cache Read", fill: "#34d399", kind: "rect"},
			{label: "Cache Write", fill: "#818cf8", kind: "rect"},
			{label: "Fresh Input", fill: "#7dd3fc", kind: "rect"},
			{label: "~Estimated", fill: "#71717a", kind: "dash"},
			{label: "Unmeasured Gap", fill: "url(#unmeasured-hatch)", kind: "rect"},
			{label: "Compaction", fill: "#f472b6", kind: "diamond"},
			{label: "Cache Break", fill: "#eab308", kind: "tri"},
		}
	}
	lx := float64(padL)
	ly := float64(height - 18)
	for _, it := range legend {
		switch it.kind {
		case "rect":
			b.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="10" height="10" rx="2" fill="%s" stroke="#2e3340" stroke-width="0.6"/>`, lx, ly-9, it.fill))
		case "dash":
			b.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="2" stroke-dasharray="4,2"/>`, lx, ly-4, lx+12, ly-4, it.fill))
		case "diamond":
			b.WriteString(fmt.Sprintf(`<polygon points="%.1f,%.1f %.1f,%.1f %.1f,%.1f %.1f,%.1f" fill="%s"/>`, lx+5, ly-10, lx+10, ly-5, lx+5, ly, lx, ly-5, it.fill))
		case "tri":
			b.WriteString(fmt.Sprintf(`<polygon points="%.1f,%.1f %.1f,%.1f %.1f,%.1f" fill="%s"/>`, lx+5, ly-10, lx+10, ly, lx, ly, it.fill))
		}
		b.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" fill="#d4d4d8" font-family="%s" font-size="11.5">%s</text>`, lx+16, ly, uiFont, html.EscapeString(it.label)))
		lx += svgApproxTextWidth(it.label, 11.5) + 40
	}

	b.WriteString(`</svg>`)
	return b.String()
}

func svgApproxTextWidth(s string, fontSize float64) float64 {
	var w float64
	for _, r := range s {
		if isWideRune(r) {
			w += fontSize * 1.05
		} else {
			w += fontSize * 0.62
		}
	}
	return w
}

func isWideRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		(r >= 0xFF00 && r <= 0xFF60) || (r >= 0x3000 && r <= 0x303F)
}

// -----------------------------------------------------------------------------
// Localized label helpers (preserving canonical technical codes)
// -----------------------------------------------------------------------------

func formatRedactionBadge(enabled bool, count int, lang string) string {
	if lang == "en" {
		if !enabled {
			return "Redaction: OFF"
		}
		return fmt.Sprintf("Redacted: %d item(s)", count)
	}
	if !enabled {
		return "脱敏: 关闭"
	}
	return fmt.Sprintf("已脱敏: %d 项", count)
}

func formatHealth(h ir.HeadlineHealth, lang string) string {
	if lang == "en" {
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

func formatIntegrity(i ir.IntegrityLevel, lang string) string {
	if lang == "en" {
		return string(i)
	}
	switch i {
	case ir.IntegrityConsistent:
		return "一致 (consistent)"
	case ir.IntegrityDegraded:
		return "降级 (degraded)"
	case ir.IntegrityUnknown:
		return "未知 (unknown)"
	default:
		return string(i)
	}
}

func formatSeverity(s ir.Severity, lang string) string {
	if lang == "en" {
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

func formatRuleStatus(s ir.RuleStatus, lang string) string {
	if lang == "en" {
		return string(s)
	}
	switch s {
	case ir.RuleStatusRan:
		return "已执行 · ran"
	case ir.RuleStatusSkippedCoverageGap:
		return "缺口跳过 · skipped_coverage_gap"
	case ir.RuleStatusPartialCoverage:
		return "部分覆盖 · partial_coverage"
	default:
		return string(s)
	}
}

func formatOutcome(o ir.SpanOutcome, lang string) string {
	if lang == "en" {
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
	case ir.OutcomeUnknown:
		return "未知"
	default:
		return string(o)
	}
}

func formatGapScope(s ir.CoverageGapScope, lang string) string {
	if lang == "en" {
		return string(s)
	}
	switch s {
	case ir.GapScopeSession:
		return "会话级"
	case ir.GapScopeRound:
		return "轮次级"
	case ir.GapScopeSpan:
		return "Span 级"
	default:
		return string(s)
	}
}

func formatCompactionSource(s ir.CompactionSource, lang string) string {
	if lang == "en" {
		return string(s)
	}
	switch s {
	case ir.CompactionNative:
		return "原生 (native)"
	case ir.CompactionInferred:
		return "推断 (inferred)"
	default:
		return string(s)
	}
}

func formatConfidence(c ir.Confidence, lang string) string {
	if lang == "en" {
		return string(c)
	}
	switch c {
	case ir.ConfidenceExact:
		return "精确 (exact)"
	case ir.ConfidenceHigh:
		return "高 (high)"
	case ir.ConfidenceMedium:
		return "中 (medium)"
	default:
		return string(c)
	}
}

func formatCacheBreakCause(c ir.CacheBreakCause, lang string) string {
	if lang == "en" {
		return string(c)
	}
	switch c {
	case ir.CacheBreakCompaction:
		return "上下文压缩 (compaction)"
	case ir.CacheBreakModelSwitch:
		return "模型切换 (model_switch)"
	case ir.CacheBreakIdleTTLGap:
		return "空闲超时失效 (idle_ttl_gap)"
	case ir.CacheBreakSessionRestart:
		return "会话重启 (session_restart)"
	case ir.CacheBreakToolOrPromptMutation:
		return "提示词/工具变更 (tool_or_prompt_mutation_unverified)"
	default:
		return string(c)
	}
}

func formatOccupancyBasis(b ir.ContextOccupancyBasis, lang string) string {
	if lang == "en" {
		if b == "" {
			return "unavailable"
		}
		return string(b)
	}
	switch b {
	case ir.OccupancyProviderMeasured:
		return "实测 (provider_measured)"
	case ir.OccupancyRuntimeEstimated:
		return "运行时估算 (runtime_estimated)"
	case ir.OccupancyUnavailable, "":
		return "未采集"
	default:
		return string(b)
	}
}

func formatWasteBasis(b ir.WasteBasis, lang string) string {
	if lang == "en" {
		return string(b)
	}
	switch b {
	case ir.WasteProviderMeasured:
		return "实测 (provider_measured)"
	case ir.WasteByteEstimated:
		return "字节估算 (byte_estimated)"
	default:
		return string(b)
	}
}

func ruleDisplayName(id ir.DiagnosticRuleID, lang string) string {
	if lang == "en" {
		return ""
	}
	switch id {
	case ir.RuleCompactionThrashing:
		return "压缩抖动"
	case ir.RuleCacheBreakCascade:
		return "缓存断裂级联"
	case ir.RuleLargeToolOutputAssassin:
		return "大工具输出刺客"
	case ir.RuleDuplicateFileRead:
		return "重复读取未改文件"
	case ir.RulePostCompactionAmnesiaReread:
		return "压缩后失忆重读"
	case ir.RuleRepeatedIdenticalCommand:
		return "重复执行相同命令"
	case ir.RulePatchSpiral:
		return "补丁螺旋修改"
	case ir.RuleRetryStorm:
		return "重试风暴"
	default:
		return ""
	}
}

// -----------------------------------------------------------------------------
// Formatting & CSS class helpers
// -----------------------------------------------------------------------------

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

func fmtInt64Ptr(p *int64) string {
	if p == nil {
		return "—"
	}
	return fmtTokens(*p)
}

func fmtLane(sub ir.LaneSubtotal) string {
	if sub.Sum == nil {
		return "—"
	}
	if sub.IsLowerBound {
		return fmt.Sprintf("≥%s (%d/%d)", fmtTokens(*sub.Sum), sub.Reported, sub.Observed)
	}
	return fmtTokens(*sub.Sum)
}

func fmtBilledInputLanes(u ir.BilledUsageTotals) string {
	lanes := []ir.LaneSubtotal{u.FreshInput, u.CacheRead, u.CacheCreation}
	var sum int64
	anyMeasured := false
	lowerBound := false
	minReported := -1
	maxObserved := 0

	for _, l := range lanes {
		if l.Observed > maxObserved {
			maxObserved = l.Observed
		}
		if l.Sum == nil {
			if l.Observed > 0 {
				lowerBound = true
			}
			continue
		}
		anyMeasured = true
		sum += *l.Sum
		if l.IsLowerBound {
			lowerBound = true
		}
		if minReported < 0 || l.Reported < minReported {
			minReported = l.Reported
		}
	}
	if !anyMeasured {
		return "—"
	}
	for _, l := range lanes {
		if l.Sum == nil {
			lowerBound = true
		}
	}
	base := fmtTokens(sum)
	if lowerBound {
		base = "≥" + base
	}
	if maxObserved > 0 && minReported >= 0 && minReported < maxObserved {
		return fmt.Sprintf("%s (%d/%d)", base, minReported, maxObserved)
	}
	return base
}

func fmtBytes(b int64) string {
	switch {
	case b >= 1024*1024:
		return fmt.Sprintf("%.2f MiB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KiB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func fmtDuration(ms int64) string {
	switch {
	case ms >= 3_600_000:
		hrs := ms / 3_600_000
		mins := (ms % 3_600_000) / 60_000
		return fmt.Sprintf("%dh%02dm", hrs, mins)
	case ms >= 60_000:
		return fmt.Sprintf("%.1fm", float64(ms)/60_000.0)
	case ms >= 1_000:
		return fmt.Sprintf("%.2fs", float64(ms)/1_000.0)
	default:
		return fmt.Sprintf("%dms", ms)
	}
}

func fmtDurationPtr(p *int64) string {
	if p == nil {
		return "—"
	}
	return fmtDuration(*p)
}

func healthClass(h ir.HeadlineHealth) string {
	switch h {
	case ir.HealthCritical:
		return "badge-crit"
	case ir.HealthWarning:
		return "badge-warn"
	case ir.HealthHealthy:
		return "badge-ok"
	default:
		return "badge-muted"
	}
}

func severityClass(s ir.Severity) string {
	switch s {
	case ir.SeverityCritical:
		return "badge-crit"
	case ir.SeverityWarning:
		return "badge-warn"
	default:
		return "badge-info"
	}
}

func findingSeverityRank(s ir.Severity) int {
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

func ruleStatusClass(s ir.RuleStatus) string {
	switch s {
	case ir.RuleStatusRan:
		return "badge-ok"
	case ir.RuleStatusPartialCoverage:
		return "badge-warn"
	default:
		return "badge-muted"
	}
}

func outcomeClass(o ir.SpanOutcome) string {
	switch o {
	case ir.OutcomeSucceeded:
		return "badge-ok"
	case ir.OutcomeFailed:
		return "badge-crit"
	case ir.OutcomeRetried, ir.OutcomeBlocked, ir.OutcomeWaiting:
		return "badge-warn"
	default:
		return "badge-muted"
	}
}

var reportTemplate = template.Must(template.New("agent-xray-report").Parse(`<!DOCTYPE html>
<html lang="{{.Copy.HTMLLang}}">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">
<title>Agent X-Ray — {{.Title}}</title>
<style>
  :root {
    --bg: #09090b;
    --panel: #101216;
    --elevated: #151820;
    --hover: #181c24;
    --border: #222630;
    --border-subtle: #1b1f28;
    --text: #f4f4f5;
    --text-body: #d4d4d8;
    --muted: #71717a;
    --dim: #52525b;
    --cyan: #7dd3fc;
    --emerald: #34d399;
    --indigo: #818cf8;
    --violet: #a78bfa;
    --magenta: #f472b6;
    --amber: #eab308;
    --red: #f87171;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 36px 28px 56px;
    background: var(--bg);
    color: var(--text-body);
    font-family: -apple-system, BlinkMacSystemFont, "Inter", "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", "Segoe UI", Roboto, Helvetica, Arial, sans-serif;
    font-size: 13.5px;
    line-height: 1.6;
    -webkit-font-smoothing: antialiased;
  }
  .container { max-width: 1280px; margin: 0 auto; }
  .mono { font-family: ui-monospace, SFMono-Regular, "SF Mono", Menlo, Monaco, Consolas, monospace; font-variant-numeric: tabular-nums; }

  header {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 22px 26px;
    margin-bottom: 18px;
  }
  .header-top { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; justify-content: space-between; }
  .title-wrap { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
  h1 { margin: 0; font-size: 19px; font-weight: 600; color: var(--text); letter-spacing: -0.015em; line-height: 1.35; }
  h2 { margin: 0 0 8px 0; font-size: 14.5px; font-weight: 600; color: var(--text); letter-spacing: -0.01em; }
  h3 { margin: 18px 0 10px 0; font-size: 12px; font-weight: 600; color: var(--muted); text-transform: uppercase; letter-spacing: 0.04em; }
  .section-sub { margin: 0 0 14px 0; font-size: 12px; color: var(--muted); }
  .section-head { margin-bottom: 14px; }
  .section-head h2 { margin-bottom: 3px; }
  .meta { margin-top: 12px; display: flex; flex-wrap: wrap; gap: 8px 20px; color: var(--muted); font-size: 12px; line-height: 1.5; }

  .badge {
    display: inline-flex;
    align-items: center;
    padding: 2px 8px;
    border-radius: 6px;
    font-size: 11px;
    font-weight: 500;
    line-height: 1.4;
    border: 1px solid var(--border);
    background: var(--elevated);
    color: var(--text-body);
    white-space: nowrap;
  }
  .badge-agent { border-color: #2e3442; color: var(--text); background: #181b22; font-weight: 600; letter-spacing: 0.04em; }
  .badge-crit { background: rgba(248, 113, 113, 0.09); border-color: rgba(248, 113, 113, 0.35); color: var(--red); }
  .badge-warn { background: rgba(234, 179, 8, 0.09); border-color: rgba(234, 179, 8, 0.35); color: var(--amber); }
  .badge-ok { background: rgba(52, 211, 153, 0.09); border-color: rgba(52, 211, 153, 0.32); color: var(--emerald); }
  .badge-info { background: rgba(125, 211, 252, 0.08); border-color: rgba(125, 211, 252, 0.30); color: var(--cyan); }
  .badge-muted { background: var(--elevated); border-color: var(--border); color: var(--muted); }

  .banner {
    background: rgba(234, 179, 8, 0.05);
    border: 1px solid rgba(234, 179, 8, 0.25);
    border-radius: 8px;
    padding: 14px 18px;
    margin-bottom: 18px;
    font-size: 12.5px;
    line-height: 1.6;
  }
  .banner strong { color: var(--amber); }
  .banner ul { margin: 8px 0 0 18px; padding: 0; color: var(--text-body); }
  .banner li { margin-bottom: 4px; }
  .banner li:last-child { margin-bottom: 0; }
  .banner code { background: var(--elevated); border: 1px solid var(--border); border-radius: 4px; padding: 0 4px; color: var(--text); }

  .kpi-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(190px, 1fr));
    gap: 12px;
    margin-bottom: 18px;
  }
  .kpi {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 8px;
    padding: 14px 16px;
  }
  .kpi-label { font-size: 11.5px; color: var(--muted); letter-spacing: 0.01em; }
  .kpi-val { font-size: 21px; font-weight: 600; color: var(--text); margin-top: 6px; line-height: 1.2; letter-spacing: -0.02em; }
  .kpi-sub { font-size: 11px; color: var(--muted); margin-top: 6px; line-height: 1.45; word-break: break-word; }
  .tone-cyan .kpi-val { color: var(--cyan); }
  .tone-emerald .kpi-val { color: var(--emerald); }
  .tone-violet .kpi-val { color: var(--violet); }
  .tone-amber .kpi-val { color: var(--amber); }
  .tone-magenta .kpi-val { color: var(--magenta); }

  /* Session Story & Top Touched Files Strip */
  .story-strip {
    display: grid;
    grid-template-columns: minmax(0, 1.25fr) minmax(0, 1fr);
    gap: 12px;
    margin-bottom: 18px;
  }
  .story-card {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 8px;
    padding: 15px 18px;
  }
  .story-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    margin-bottom: 10px;
  }
  .story-title { font-size: 12px; font-weight: 600; color: var(--muted); letter-spacing: 0.02em; }
  .story-meta { font-size: 11.5px; color: var(--muted); }
  .story-verdict {
    font-size: 13px;
    color: var(--text);
    margin-bottom: 12px;
    line-height: 1.45;
  }
  .story-bar {
    display: flex;
    height: 4px;
    border-radius: 999px;
    overflow: hidden;
    background: var(--elevated);
    gap: 2px;
    margin-bottom: 10px;
  }
  .story-seg { height: 100%; border-radius: 999px; min-width: 3px; }
  .seg-cyan { background: var(--cyan); }
  .seg-amber { background: var(--amber); }
  .seg-emerald { background: var(--emerald); }
  .seg-indigo { background: var(--indigo); }
  .seg-magenta { background: var(--magenta); }
  .seg-muted { background: var(--dim); }
  .story-legend {
    display: flex;
    flex-wrap: wrap;
    gap: 6px 14px;
    font-size: 11.5px;
    color: var(--muted);
  }
  .legend-dot {
    display: inline-block;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    margin-right: 5px;
    vertical-align: middle;
  }
  .file-list { display: flex; flex-direction: column; gap: 6px; }
  .file-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    font-size: 12px;
    padding: 4px 8px;
    border-radius: 6px;
    background: var(--elevated);
    border: 1px solid var(--border-subtle);
  }
  .file-name { color: var(--text); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .file-stats { display: inline-flex; align-items: center; gap: 8px; flex-shrink: 0; font-size: 11px; color: var(--muted); }
  .stat-edit { color: var(--indigo); }
  .stat-read { color: var(--cyan); }

  /* Sections & Tables */
  section {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 20px 24px;
    margin-bottom: 18px;
  }
  .svg-wrap, .table-wrap { width: 100%; overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; font-size: 12.5px; }
  th, td {
    text-align: left;
    padding: 9px 12px;
    border-bottom: 1px solid var(--border-subtle);
    vertical-align: top;
    line-height: 1.5;
  }
  th {
    color: var(--muted);
    font-size: 11px;
    font-weight: 600;
    letter-spacing: 0.03em;
    background: var(--elevated);
    white-space: nowrap;
  }
  tbody tr:hover td { background: var(--hover); }
  .num { text-align: right; white-space: nowrap; }

  /* pprof Hotspots Split Grid */
  .hotspot-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 16px;
  }
  .hotspot-panel {
    background: #0d0f14;
    border: 1px solid var(--border-subtle);
    border-radius: 8px;
    padding: 14px 16px;
  }
  .hotspot-panel-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    margin-bottom: 10px;
  }
  .hotspot-panel-head h3 { margin: 0; color: var(--text); text-transform: none; font-size: 13px; letter-spacing: 0; }
  .hotspot-table th, .hotspot-table td { padding: 7px 8px; font-size: 12px; }
  .frame-cell { display: flex; flex-direction: column; gap: 4px; min-width: 150px; }
  .frame-top { display: flex; align-items: center; gap: 6px; }
  .frame-key { color: var(--text); word-break: break-all; }
  .cat-dot { width: 6px; height: 6px; border-radius: 50%; flex-shrink: 0; }
  .cat-cyan { background: var(--cyan); }
  .cat-amber { background: var(--amber); }
  .cat-emerald { background: var(--emerald); }
  .cat-indigo { background: var(--indigo); }
  .cat-magenta { background: var(--magenta); }
  .cat-muted { background: var(--dim); }
  .bar-track {
    width: 100%;
    height: 3px;
    background: var(--elevated);
    border-radius: 999px;
    overflow: hidden;
  }
  .bar-fill { height: 100%; border-radius: 999px; }
  .bar-time { background: var(--cyan); }
  .bar-bytes { background: var(--amber); }

  .rule-name { font-weight: 600; color: var(--text); margin-bottom: 3px; }
  .finding-title { display: block; color: var(--text); margin-bottom: 3px; font-size: 13px; }
  .preview { color: var(--muted); font-size: 11.5px; max-width: 360px; word-break: break-word; }
  .hint {
    color: var(--cyan);
    font-size: 12px;
    margin-top: 7px;
    padding: 5px 10px;
    border-left: 2px solid rgba(125, 211, 252, 0.45);
    background: rgba(125, 211, 252, 0.05);
    border-radius: 0 5px 5px 0;
  }
  .empty { color: var(--muted); font-size: 12.5px; padding: 8px 0; }
  .sub-ledger { margin-top: 20px; }
  footer { color: var(--dim); font-size: 11.5px; text-align: center; margin-top: 28px; padding-top: 8px; }

  @media (max-width: 960px) {
    .story-strip, .hotspot-grid { grid-template-columns: 1fr; }
  }
</style>
</head>
<body>
<div class="container">
  <header>
    <div class="header-top">
      <div class="title-wrap">
        <span class="badge badge-agent mono">{{.AgentShort}}</span>
        <h1>{{.Title}}</h1>
        <span class="badge {{.HealthClass}}">{{.Health}}</span>
      </div>
      <div class="title-wrap">
        <span class="badge badge-muted mono">{{.Copy.IntegrityPrefix}}{{.Integrity}}</span>
        <span class="badge badge-info mono">{{.RedactionBadge}}</span>
      </div>
    </div>
    <div class="meta mono">
      <span>{{.Copy.AgentLabel}}: {{.AgentDisplay}}</span>
      {{if .NativeSessionID}}<span>{{.Copy.SessionLabel}}: {{.NativeSessionID}}</span>{{end}}
      <span>{{.Copy.ModelsLabel}}: {{.Models}}</span>
      {{if .CWD}}<span>{{.Copy.CWDLabel}}: {{.CWD}}</span>{{end}}
      {{if .StartedAt}}<span>{{.Copy.StartedLabel}}: {{.StartedAt}}</span>{{end}}
    </div>
  </header>

  {{if .CoverageGaps}}
  <div class="banner">
    <strong>{{.Copy.CoverageGapTitle}} ({{len .CoverageGaps}})</strong> — {{.Copy.CoverageGapNotePrefix}}<code>—</code>{{.Copy.CoverageGapNoteSuffix}}
    <ul>
      {{range .CoverageGaps}}<li><span class="badge badge-warn mono">{{.Code}}</span> <span class="mono">({{.Scope}})</span> {{.Reason}}</li>{{end}}
    </ul>
  </div>
  {{end}}

  {{if .IntegrityIssues}}
  <div class="banner">
    <strong>{{.Copy.IntegrityIssuesTitle}} ({{len .IntegrityIssues}})</strong>
    <ul>
      {{range .IntegrityIssues}}<li><span class="badge badge-crit mono">{{.Code}}</span>{{if .SpanID}} <span class="mono">[{{.SpanID}}]</span>{{end}} {{.Detail}}</li>{{end}}
    </ul>
  </div>
  {{end}}

  <div class="kpi-grid">
    {{range .KPIs}}
    <div class="kpi tone-{{.Tone}}">
      <div class="kpi-label">{{.Label}}</div>
      <div class="kpi-val mono">{{.Value}}</div>
      <div class="kpi-sub mono">{{.Sub}}</div>
    </div>
    {{end}}
  </div>

  <div class="story-strip">
    <div class="story-card">
      <div class="story-head">
        <span class="story-title">{{.Copy.StoryHeading}}</span>
        <span class="story-meta mono">{{.Copy.StoryActiveLabel}} {{.Story.ActiveTime}} · {{.Copy.StoryWallLabel}} {{.Story.WallTime}}</span>
      </div>
      <div class="story-verdict">{{.Story.Verdict}}</div>
      {{if .Story.Measured}}
      <div class="story-bar">
        {{range .Story.Segments}}<div class="story-seg seg-{{.Tone}}" style="width: {{.WidthCSS}}" title="{{.Label}} {{.PctText}}"></div>{{end}}
      </div>
      <div class="story-legend mono">
        {{range .Story.Segments}}<span><span class="legend-dot seg-{{.Tone}}"></span>{{.Label}} {{.PctText}}</span>{{end}}
      </div>
      {{else}}
      <div class="empty mono">{{.Story.UnmeasuredNote}}</div>
      {{end}}
    </div>

    <div class="story-card">
      <div class="story-head">
        <span class="story-title">{{.Copy.TopFilesHeading}}</span>
        {{if .Story.TotalTouchedCnt}}<span class="story-meta mono">{{.Story.TotalTouchedCnt}}</span>{{end}}
      </div>
      {{if .Story.TopFiles}}
      <div class="file-list">
        {{range .Story.TopFiles}}
        <div class="file-row mono" title="{{.FullPath}}">
          <span class="file-name">{{.ShortPath}}</span>
          <span class="file-stats">
            {{if .Edits}}<span class="stat-edit">{{$.Copy.TopFilesEditedTag}} ×{{.Edits}}</span>{{end}}
            {{if .Reads}}<span class="stat-read">{{$.Copy.TopFilesReadTag}} ×{{.Reads}}</span>{{end}}
            {{if .OutputBytes}}<span>{{.OutputBytes}}</span>{{end}}
          </span>
        </div>
        {{end}}
      </div>
      {{else}}
      <div class="empty">{{.Copy.TopFilesEmpty}}</div>
      {{end}}
    </div>
  </div>

  <section>
    <div class="section-head">
      <h2>{{.Copy.ECGHeading}}</h2>
      <p class="section-sub">{{.Copy.ECGSubtitle}}</p>
    </div>
    <div class="svg-wrap">{{.ECGSVG}}</div>
  </section>

  <section>
    <div class="section-head">
      <h2>{{.Copy.HotspotsHeading}}</h2>
      <p class="section-sub">{{.Copy.HotspotsSubtitle}}</p>
    </div>
    <div class="hotspot-grid">
      <div class="hotspot-panel">
        <div class="hotspot-panel-head">
          <h3>{{.Copy.HotspotTimeTitle}}</h3>
          {{if .TimeHotspots.Measured}}<span class="badge badge-muted mono">{{.Copy.HotspotTotalPrefix}}{{.TimeHotspots.Total}}</span>{{end}}
        </div>
        {{if .TimeHotspots.Rows}}
        <div class="table-wrap">
          <table class="hotspot-table">
            <thead><tr><th>{{.Copy.ColFrame}}</th><th class="num">{{.Copy.ColTimes}}</th><th class="num">{{.Copy.ColFlat}}</th><th class="num">{{.Copy.ColFlatPct}}</th><th class="num">{{.Copy.ColCum}}</th></tr></thead>
            <tbody>
            {{range .TimeHotspots.Rows}}
              <tr>
                <td>
                  <div class="frame-cell">
                    <div class="frame-top"><span class="cat-dot {{.CatClass}}"></span><span class="frame-key mono">{{.Key}}</span></div>
                    <div class="bar-track"><div class="bar-fill bar-time" style="width: {{.BarCSS}}"></div></div>
                  </div>
                </td>
                <td class="mono num">{{.Count}}</td>
                <td class="mono num">{{.Flat}}</td>
                <td class="mono num">{{.FlatPct}}</td>
                <td class="mono num">{{.Cum}}</td>
              </tr>
            {{end}}
            </tbody>
          </table>
        </div>
        {{else}}
        <div class="empty">{{.Copy.HotspotTimeEmpty}}</div>
        {{end}}
      </div>

      <div class="hotspot-panel">
        <div class="hotspot-panel-head">
          <h3>{{.Copy.HotspotBytesTitle}}</h3>
          {{if .BytesHotspots.Measured}}<span class="badge badge-muted mono">{{.Copy.HotspotTotalPrefix}}{{.BytesHotspots.Total}}</span>{{end}}
        </div>
        {{if .BytesHotspots.Rows}}
        <div class="table-wrap">
          <table class="hotspot-table">
            <thead><tr><th>{{.Copy.ColFrame}}</th><th class="num">{{.Copy.ColTimes}}</th><th class="num">{{.Copy.ColOutput}}</th><th class="num">{{.Copy.ColSharePct}}</th><th class="num">{{.Copy.ColSumPct}}</th></tr></thead>
            <tbody>
            {{range .BytesHotspots.Rows}}
              <tr>
                <td>
                  <div class="frame-cell">
                    <div class="frame-top"><span class="cat-dot {{.CatClass}}"></span><span class="frame-key mono">{{.Key}}</span></div>
                    <div class="bar-track"><div class="bar-fill bar-bytes" style="width: {{.BarCSS}}"></div></div>
                  </div>
                </td>
                <td class="mono num">{{.Count}}</td>
                <td class="mono num">{{.Flat}}</td>
                <td class="mono num">{{.FlatPct}}</td>
                <td class="mono num">{{.SumPct}}</td>
              </tr>
            {{end}}
            </tbody>
          </table>
        </div>
        {{else}}
        <div class="empty">{{.Copy.HotspotBytesEmpty}}</div>
        {{end}}
      </div>
    </div>
  </section>

  {{if or .Compactions .CacheBreaks}}
  <section>
    <h2>{{.Copy.LedgerHeading}}</h2>
    {{if .Compactions}}
    <h3>{{.Copy.CompactionsSubheading}} ({{len .Compactions}})</h3>
    <div class="table-wrap">
      <table>
        <thead><tr><th>{{.Copy.ColRound}}</th><th>{{.Copy.ColSource}}</th><th>{{.Copy.ColConfidence}}</th><th class="num">{{.Copy.ColBefore}}</th><th class="num">{{.Copy.ColAfter}}</th><th class="num">{{.Copy.ColDrop}}</th><th>{{.Copy.ColReason}}</th></tr></thead>
        <tbody>
        {{range .Compactions}}
          <tr>
            <td class="mono">{{.Round}}</td>
            <td class="mono">{{.Source}}</td>
            <td class="mono">{{.Confidence}}</td>
            <td class="mono num">{{.Before}}</td>
            <td class="mono num">{{.After}}</td>
            <td class="mono num">{{.Drop}}</td>
            <td>{{.Reason}}</td>
          </tr>
        {{end}}
        </tbody>
      </table>
    </div>
    {{end}}
    {{if .CacheBreaks}}
    <div class="{{if .Compactions}}sub-ledger{{end}}">
      <h3>{{.Copy.CacheBreaksSubheading}} ({{len .CacheBreaks}})</h3>
      <div class="table-wrap">
        <table>
          <thead><tr><th>{{.Copy.ColTransition}}</th><th class="num">{{.Copy.ColPrevCache}}</th><th class="num">{{.Copy.ColCurrCache}}</th><th class="num">{{.Copy.ColDrop}}</th><th class="num">{{.Copy.ColReplacement}}</th><th>{{.Copy.ColCause}}</th><th class="num">{{.Copy.ColIdleGap}}</th></tr></thead>
          <tbody>
          {{range .CacheBreaks}}
            <tr>
              <td class="mono">{{.Round}}</td>
              <td class="mono num">{{.PrevCache}}</td>
              <td class="mono num">{{.CurrCache}}</td>
              <td class="mono num">{{.Drop}}</td>
              <td class="mono num">{{.Replacement}}</td>
              <td class="mono">{{.Cause}}</td>
              <td class="mono num">{{.IdleGap}}</td>
            </tr>
          {{end}}
          </tbody>
        </table>
      </div>
    </div>
    {{end}}
  </section>
  {{end}}

  <section>
    <h2>{{.Copy.FindingsHeading}} ({{len .Findings}})</h2>
    {{if .Findings}}
    <div class="table-wrap">
      <table>
        <thead><tr><th>{{.Copy.ColSeverity}}</th><th>{{.Copy.ColRule}}</th><th>{{.Copy.ColFindingRem}}</th><th class="num">{{.Copy.ColWaste}}</th><th>{{.Copy.ColRounds}}</th></tr></thead>
        <tbody>
        {{range .Findings}}
          <tr>
            <td><span class="badge {{.SeverityClass}}">{{.Severity}}</span></td>
            <td>
              {{if .RuleName}}<div class="rule-name">{{.RuleName}}</div>{{end}}
              <span class="badge badge-muted mono">{{.RuleID}}</span>
            </td>
            <td>
              <strong class="finding-title">{{.Title}}</strong>
              <span>{{.Summary}}</span>
              {{if .RemediationHint}}<div class="hint">{{$.Copy.HintPrefix}}{{.RemediationHint}}</div>{{end}}
            </td>
            <td class="mono num">{{.Waste}}{{if .WasteBasis}}<div class="preview">{{.WasteBasis}}</div>{{end}}</td>
            <td class="mono">{{.Rounds}}</td>
          </tr>
        {{end}}
        </tbody>
      </table>
    </div>
    {{else}}
    <div class="empty">{{.Copy.FindingsEmpty}}</div>
    {{end}}
  </section>

  <section>
    <h2>{{.Copy.RuleMatrixHeading}}</h2>
    {{if .RuleStatuses}}
    <div class="table-wrap">
      <table>
        <thead><tr><th>{{.Copy.ColRule}}</th><th>{{.Copy.ColStatus}}</th><th>{{.Copy.ColMissingGaps}}</th><th class="num">{{.Copy.ColFindingsCount}}</th></tr></thead>
        <tbody>
        {{range .RuleStatuses}}
          <tr>
            <td>
              {{if .RuleName}}<div class="rule-name">{{.RuleName}}</div>{{end}}
              <span class="badge badge-muted mono">{{.RuleID}}</span>
            </td>
            <td><span class="badge {{.StatusClass}} mono">{{.Status}}</span></td>
            <td class="mono">{{.MissingGaps}}</td>
            <td class="mono num">{{.FindingCount}}</td>
          </tr>
        {{end}}
        </tbody>
      </table>
    </div>
    {{else}}
    <div class="empty">{{.Copy.RuleMatrixEmpty}}</div>
    {{end}}
  </section>

  <section>
    <h2>{{.Copy.TimelineHeading}} ({{.DisplayedSpanCount}}{{if .SpansTruncated}}{{.Copy.TimelineShownPrefix}}{{.TotalSpanCount}}{{.Copy.TimelineShownSuffix}}{{end}})</h2>
    {{if .Spans}}
    <div class="table-wrap">
      <table>
        <thead><tr><th>{{.Copy.ColSpan}}</th><th>{{.Copy.ColDomain}}</th><th>{{.Copy.ColRound}}</th><th>{{.Copy.ColKind}}</th><th>{{.Copy.ColLabelTarget}}</th><th class="num">{{.Copy.ColDuration}}</th><th class="num">{{.Copy.ColOutput}}</th><th>{{.Copy.ColOutcome}}</th><th>{{.Copy.ColPreview}}</th></tr></thead>
        <tbody>
        {{range .Spans}}
          <tr>
            <td class="mono">{{.SpanID}}</td>
            <td class="mono">{{.Domain}}</td>
            <td class="mono">{{.Round}}</td>
            <td class="mono">{{.Kind}}</td>
            <td class="mono">{{.Label}}</td>
            <td class="mono num">{{.Duration}}</td>
            <td class="mono num">{{.OutputBytes}}</td>
            <td><span class="badge {{.OutcomeCls}} mono">{{.Outcome}}</span></td>
            <td class="preview mono">{{.Preview}}</td>
          </tr>
        {{end}}
        </tbody>
      </table>
    </div>
    {{else}}
    <div class="empty">{{.Copy.TimelineEmpty}}</div>
    {{end}}
  </section>

  <footer class="mono">{{.Copy.FooterText}}</footer>
</div>
</body>
</html>
`))
