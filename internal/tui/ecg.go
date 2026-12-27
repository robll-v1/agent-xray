package tui

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const ecgHeaderLines = 2 // row 0: frameless pane header, row 1: blank breathing line

type breakdownBucket struct {
	key     string
	labelZH string
	labelEN string
	ms      int64
	count   int
	pct     float64
	order   int
}

type activeBreakdown struct {
	activeMs             int64
	wallMs               int64
	hasWall              bool
	hasMeasuredDurations bool
	hasIdleGaps          bool
	totalBucketMs        int64
	totalCount           int
	buckets              []breakdownBucket
}

func primaryClockDomainID(sess *ir.TraceSession) string {
	if sess == nil {
		return "root"
	}
	for _, d := range sess.ClockDomains {
		if d.Kind == ir.ClockDomainRoot && d.ClockDomainID != "" {
			return d.ClockDomainID
		}
	}
	if len(sess.ClockDomains) > 0 && sess.ClockDomains[0].ClockDomainID != "" {
		return sess.ClockDomains[0].ClockDomainID
	}
	for _, sp := range sess.Spans {
		if sp.ClockDomainID != "" {
			return sp.ClockDomainID
		}
	}
	return "root"
}

func spanBucketKey(sp ir.TraceSpan) (string, bool) {
	switch sp.Kind {
	case ir.SpanSession, ir.SpanTurn, ir.SpanToolBatch, ir.SpanPreparation, ir.SpanErrorEvent, ir.SpanSubagent:
		return "", false
	case ir.SpanModelRound, ir.SpanProviderAttempt, ir.SpanThinking, ir.SpanAuxiliaryCall:
		return "model", true
	case ir.SpanCompaction:
		return "compact", true
	case ir.SpanWait:
		return "wait", true
	case ir.SpanToolCall:
		if sp.Tool != nil {
			switch sp.Tool.ToolCategory {
			case ir.ToolShell:
				return "shell", true
			case ir.ToolWriteEdit:
				return "edit", true
			case ir.ToolRead, ir.ToolSearch, ir.ToolWeb, ir.ToolMCP, ir.ToolSubagent, ir.ToolOther:
				return "read_search", true
			}
		}
		return "read_search", true
	default:
		return "", false
	}
}

// computeActiveBreakdown merges overlapping non-container leaf/round/tool intervals
// (excluding Session/Turn/ToolBatch containers and idle gaps > 60s) to compute true
// active work time alongside a 6-bucket category breakdown (with honest count fallback
// when durations are unmeasured).
func computeActiveBreakdown(sess *ir.TraceSession) activeBreakdown {
	if sess == nil {
		return activeBreakdown{}
	}

	bd := activeBreakdown{}
	if sess.WallDurationMs != nil && *sess.WallDurationMs >= 0 {
		bd.wallMs = *sess.WallDurationMs
		bd.hasWall = true
	}

	primaryDomain := primaryClockDomainID(sess)

	bucketDefs := []breakdownBucket{
		{key: "model", labelZH: "模型", labelEN: "Model", order: 0},
		{key: "shell", labelZH: "Shell", labelEN: "Shell", order: 1},
		{key: "read_search", labelZH: "读搜", labelEN: "Read", order: 2},
		{key: "edit", labelZH: "编辑", labelEN: "Edit", order: 3},
		{key: "compact", labelZH: "压缩", labelEN: "Cmp", order: 4},
		{key: "wait", labelZH: "等待", labelEN: "Wait", order: 5},
	}
	byKey := make(map[string]*breakdownBucket, len(bucketDefs))
	for i := range bucketDefs {
		byKey[bucketDefs[i].key] = &bucketDefs[i]
	}

	spanByID := make(map[string]ir.TraceSpan, len(sess.Spans))
	for _, sp := range sess.Spans {
		spanByID[sp.SpanID] = sp
	}

	coveredRoundSpanIDs := make(map[string]bool, len(sess.Spans))
	intervals := make([]timeInterval, 0, len(sess.Spans)+len(sess.Rounds))
	var fallbackDurSum int64
	hasCompactionSpan := false

	for _, sp := range sess.Spans {
		dID := sp.ClockDomainID
		if dID == "" {
			dID = "root"
		}
		if dID != primaryDomain {
			continue
		}
		if sp.Kind == ir.SpanModelRound && sp.SpanID != "" {
			coveredRoundSpanIDs[sp.SpanID] = true
		}
		if sp.Kind == ir.SpanCompaction {
			hasCompactionSpan = true
		}

		bKey, ok := spanBucketKey(sp)
		if !ok {
			continue
		}

		// Avoid double-counting child Thinking/ProviderAttempt duration if parent ModelRound is measured.
		skipNestedModelDur := false
		if (sp.Kind == ir.SpanThinking || sp.Kind == ir.SpanProviderAttempt) && sp.ParentSpanID != "" {
			if parent, exists := spanByID[sp.ParentSpanID]; exists && parent.Kind == ir.SpanModelRound && parent.DurationMs != nil && *parent.DurationMs > 0 {
				skipNestedModelDur = true
			}
		}

		bucket := byKey[bKey]
		if !skipNestedModelDur {
			bucket.count++
			bd.totalCount++
		}

		if sp.DurationMs != nil && *sp.DurationMs > 0 {
			if !skipNestedModelDur {
				bucket.ms += *sp.DurationMs
				bd.totalBucketMs += *sp.DurationMs
				bd.hasMeasuredDurations = true
			}
			if s, e, hasIV := spanMeasuredInterval(sp); hasIV && e > s {
				intervals = append(intervals, timeInterval{start: s, end: e})
			} else if !skipNestedModelDur {
				fallbackDurSum += *sp.DurationMs
			}
		} else if s, e, hasIV := spanMeasuredInterval(sp); hasIV && e > s {
			d := e - s
			if !skipNestedModelDur {
				bucket.ms += d
				bd.totalBucketMs += d
				bd.hasMeasuredDurations = true
			}
			intervals = append(intervals, timeInterval{start: s, end: e})
		}
	}

	// Include primary-domain rounds not already represented by a SpanModelRound in sess.Spans.
	for _, r := range sess.Rounds {
		dID := r.ClockDomainID
		if dID == "" {
			dID = "root"
		}
		if dID != primaryDomain {
			continue
		}
		if r.SpanID != "" && coveredRoundSpanIDs[r.SpanID] {
			continue
		}
		bucket := byKey["model"]
		bucket.count++
		bd.totalCount++
		if r.DurationMs != nil && *r.DurationMs > 0 {
			bucket.ms += *r.DurationMs
			bd.totalBucketMs += *r.DurationMs
			bd.hasMeasuredDurations = true
			if r.StartOffsetMs != nil {
				s := *r.StartOffsetMs
				intervals = append(intervals, timeInterval{start: s, end: s + *r.DurationMs})
			} else {
				fallbackDurSum += *r.DurationMs
			}
		}
	}

	if !hasCompactionSpan && len(sess.Compactions) > 0 {
		byKey["compact"].count += len(sess.Compactions)
		bd.totalCount += len(sess.Compactions)
	}

	if len(intervals) > 0 {
		sort.Slice(intervals, func(i, j int) bool {
			if intervals[i].start != intervals[j].start {
				return intervals[i].start < intervals[j].start
			}
			return intervals[i].end < intervals[j].end
		})
		cur := intervals[0]
		var mergedSum int64
		for _, iv := range intervals[1:] {
			if iv.start <= cur.end {
				if iv.end > cur.end {
					cur.end = iv.end
				}
			} else {
				if iv.start-cur.end > idleGapThresholdMs {
					bd.hasIdleGaps = true
				}
				mergedSum += cur.end - cur.start
				cur = iv
			}
		}
		mergedSum += cur.end - cur.start
		bd.activeMs = mergedSum
	} else if fallbackDurSum > 0 {
		bd.activeMs = fallbackDurSum
		if bd.hasWall && bd.wallMs > 0 && bd.activeMs > bd.wallMs {
			bd.activeMs = bd.wallMs
		}
	}

	nonZero := make([]breakdownBucket, 0, len(bucketDefs))
	for _, b := range bucketDefs {
		if bd.hasMeasuredDurations {
			if b.ms <= 0 {
				continue
			}
			if bd.totalBucketMs > 0 {
				b.pct = float64(b.ms) / float64(bd.totalBucketMs)
			}
			nonZero = append(nonZero, b)
		} else {
			if b.count <= 0 {
				continue
			}
			nonZero = append(nonZero, b)
		}
	}

	sort.SliceStable(nonZero, func(i, j int) bool {
		if bd.hasMeasuredDurations {
			if nonZero[i].ms != nonZero[j].ms {
				return nonZero[i].ms > nonZero[j].ms
			}
		} else {
			if nonZero[i].count != nonZero[j].count {
				return nonZero[i].count > nonZero[j].count
			}
		}
		return nonZero[i].order < nonZero[j].order
	})
	bd.buckets = nonZero
	return bd
}

func breakdownBucketGlyphAndStyle(key string, t Theme) (string, lipgloss.Style) {
	switch key {
	case "model":
		return "━", t.LaneFresh
	case "shell":
		return "━", t.LaneCacheBreak
	case "read_search":
		return "━", t.LaneCacheRead
	case "edit":
		return "━", t.LaneCacheWrite
	case "compact":
		return "━", t.LaneCompaction
	default:
		return "─", t.Muted
	}
}

func renderBreakdownBar(buckets []breakdownBucket, barW int, t Theme) string {
	if barW <= 0 || len(buckets) == 0 {
		return ""
	}
	widths := make([]int, len(buckets))
	rem := make([]float64, len(buckets))
	used := 0
	for i, b := range buckets {
		exact := b.pct * float64(barW)
		w := int(math.Floor(exact))
		if w == 0 && b.pct >= 0.03 && used < barW {
			w = 1
		}
		widths[i] = w
		rem[i] = exact - float64(w)
		used += w
	}
	for used > barW {
		best := -1
		for i, w := range widths {
			if w > 1 && (best < 0 || w > widths[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		widths[best]--
		used--
	}
	for used < barW {
		best := -1
		for i := range buckets {
			if best < 0 || rem[i] > rem[best] {
				best = i
			}
		}
		if best < 0 {
			break
		}
		widths[best]++
		rem[best] = -1
		used++
	}

	var sb strings.Builder
	for i, b := range buckets {
		if widths[i] <= 0 {
			continue
		}
		ch, st := breakdownBucketGlyphAndStyle(b.key, t)
		sb.WriteString(st.Render(strings.Repeat(ch, widths[i])))
	}
	return sb.String()
}

// renderActiveBreakdownLines produces the razor-sharp thin '━' Active Time breakdown line
// (with honest count fallback when durations are unmeasured).
func (m *Model) renderActiveBreakdownLines(bd activeBreakdown, contentW int, compact bool) []string {
	if len(bd.buckets) == 0 || contentW < 12 {
		return nil
	}

	if !bd.hasMeasuredDurations {
		parts := make([]string, 0, len(bd.buckets))
		for _, b := range bd.buckets {
			lbl := b.labelEN
			if m.isZH() {
				lbl = b.labelZH
			}
			parts = append(parts, m.theme.Muted.Render(lbl+" ")+m.theme.KPIValue.Render(fmt.Sprintf("%d", b.count)))
		}
		note := m.theme.Muted.Render(m.tr("耗时未测", "Duration unmeasured"))
		line := note + m.theme.Dim.Render("  ·  ") + strings.Join(parts, m.theme.Dim.Render(" · "))
		return []string{padRight(line, contentW)}
	}

	dispMs := bd.activeMs
	if dispMs <= 0 {
		dispMs = bd.totalBucketMs
	}
	head := m.theme.KPILabel.Render(m.tr("活跃 ", "Active ")) + m.theme.KPIValue.Render(FormatDuration(&dispMs))

	barW := 20
	if contentW < 92 {
		barW = 16
	}
	if contentW < 52 {
		barW = 0
	}
	barStr := ""
	if barW > 0 {
		barStr = renderBreakdownBar(bd.buckets, barW, m.theme)
	}

	legendParts := make([]string, 0, len(bd.buckets))
	for _, b := range bd.buckets {
		if math.IsNaN(b.pct) || math.IsInf(b.pct, 0) {
			continue
		}
		lbl := b.labelEN
		if m.isZH() {
			lbl = b.labelZH
		}
		pctFloat := b.pct * 100.0
		pctStr := fmt.Sprintf("%.0f%%", math.Round(pctFloat))
		if pctFloat > 0 && pctFloat < 0.5 {
			pctStr = "<1%"
		}
		_, st := breakdownBucketGlyphAndStyle(b.key, m.theme)
		legendParts = append(legendParts, m.theme.Muted.Render(lbl+" ")+st.Render(pctStr))
	}
	legend := strings.Join(legendParts, m.theme.Dim.Render(" · "))

	leftPart := head
	if barStr != "" {
		leftPart += "  " + barStr
	}

	singleLine := leftPart
	if legend != "" {
		singleLine += "  " + legend
	}
	if visualWidth(singleLine) <= contentW || compact {
		return []string{padRight(singleLine, contentW)}
	}
	if legend == "" {
		return []string{padRight(leftPart, contentW)}
	}
	return []string{
		padRight(leftPart, contentW),
		padRight(legend, contentW),
	}
}

// renderHumanStoryLines builds the 1-second 3-line Human Story Header at the top of Tab 1:
// Line 1: Clean untruncated task title (+ dim CWD suffix) + 1-line diagnosis verdict
// Line 2: Thin '━' proportional Active Time Breakdown (or honest unmeasured counts)
// Line 3: Top Touched Files ("改: ... · 读: ...", omitted cleanly when no file tools exist).
func (m *Model) renderHumanStoryLines(sess *ir.TraceSession, contentW int, compact bool) []string {
	if sess == nil || contentW < 18 {
		return nil
	}
	lines := make([]string, 0, 3)

	// Line 1: Task Title (+ quiet CWD suffix) + concise Diagnosis Verdict.
	verdict := m.renderStoryVerdict(sess)
	verdictW := visualWidth(verdict)

	titleRaw := sessionDisplayTitle(sess.TraceSessionSummary)
	cwdSuffix := ""
	if strings.TrimSpace(sess.CWD) != "" {
		cwdSuffix = " · " + cleanSingleLine(strings.TrimSpace(sess.CWD))
	}

	if verdict != "" && contentW >= verdictW+18 {
		leftBudget := contentW - verdictW - 2
		leftRendered := m.theme.Primary.Render(truncateVisual(titleRaw, leftBudget))
		if cwdSuffix != "" && visualWidth(titleRaw)+visualWidth(cwdSuffix) <= leftBudget {
			leftRendered = m.theme.Primary.Render(titleRaw) + m.theme.Dim.Render(cwdSuffix)
		} else if cwdSuffix != "" && visualWidth(titleRaw)+10 <= leftBudget {
			rem := leftBudget - visualWidth(titleRaw)
			leftRendered = m.theme.Primary.Render(titleRaw) + m.theme.Dim.Render(truncateVisual(cwdSuffix, rem))
		}
		gap := maxInt(2, contentW-visualWidth(leftRendered)-verdictW)
		lines = append(lines, padRight(leftRendered+strings.Repeat(" ", gap)+verdict, contentW))
	} else {
		leftRendered := m.theme.Primary.Render(truncateVisual(titleRaw, contentW))
		lines = append(lines, padRight(leftRendered, contentW))
	}

	// Line 2: Active Time Breakdown (thin '━' bar or honest unmeasured counts).
	bd := computeActiveBreakdown(sess)
	if bdLines := m.renderActiveBreakdownLines(bd, contentW, true); len(bdLines) > 0 {
		lines = append(lines, bdLines[0])
	}

	// Line 3: Top Touched Files (omitted cleanly when no file tools or ultra-compact viewport).
	if !compact {
		if fileLine := m.renderTopTouchedFilesLine(sess, contentW); fileLine != "" {
			lines = append(lines, fileLine)
		}
	}

	return lines
}

func (m *Model) renderStoryVerdict(sess *ir.TraceSession) string {
	if sess == nil {
		return ""
	}
	findings := sortedFindings(sess.Findings)
	if len(findings) == 0 {
		if sess.HeadlineHealth == ir.HealthHealthy {
			return m.theme.Healthy.Render(m.tr("✓ 正常", "✓ Healthy"))
		}
		if sess.HeadlineHealth == ir.HealthWarning {
			return m.theme.SevWarning.Render(m.tr("! 警告", "! Warning"))
		}
		if sess.HeadlineHealth == ir.HealthCritical {
			return m.theme.SevCritical.Render(m.tr("× 严重", "× Critical"))
		}
		return m.theme.Muted.Render(m.tr("✓ 无异常发现", "✓ No findings"))
	}

	top := findings[0]
	var st lipgloss.Style
	switch top.Severity {
	case ir.SeverityCritical:
		st = m.theme.SevCritical
	case ir.SeverityWarning:
		st = m.theme.SevWarning
	default:
		st = m.theme.Muted
	}
	prefix := severityVerdictPrefix(top.Severity, m.isZH())
	msg := cleanSingleLine(top.Title)
	if msg == "" {
		msg = ruleShortName(top.RuleID, m.isZH())
	}
	msg = truncateVisual(msg, 34)
	idSuffix := " (" + string(top.RuleID) + ")"
	return st.Render(prefix+msg) + m.theme.Dim.Render(idSuffix)
}

func (m *Model) renderTopTouchedFilesLine(sess *ir.TraceSession, contentW int) string {
	summary := extractTouchedFiles(sess, 4)
	if len(summary.edited) == 0 && len(summary.read) == 0 {
		return ""
	}

	formatGroup := func(files []touchedFileStat, isEdit bool) string {
		items := make([]string, 0, len(files))
		for _, f := range files {
			cnt := f.reads
			if isEdit {
				cnt = f.edits
			}
			if cnt > 1 {
				items = append(items, fmt.Sprintf("%s×%d", f.shortName, cnt))
			} else {
				items = append(items, f.shortName)
			}
		}
		return strings.Join(items, ", ")
	}

	var sections []string
	if len(summary.edited) > 0 {
		lbl := m.tr("改: ", "Edit: ")
		sections = append(sections, m.theme.LaneCacheWrite.Render(lbl)+m.theme.Text.Render(formatGroup(summary.edited, true)))
	}
	if len(summary.read) > 0 {
		lbl := m.tr("读: ", "Read: ")
		sections = append(sections, m.theme.LaneFresh.Render(lbl)+m.theme.Muted.Render(formatGroup(summary.read, false)))
	}
	return padRight(strings.Join(sections, m.theme.Dim.Render("  ·  ")), contentW)
}

type ecgBucket struct {
	startIdx  int // inclusive index into sess.Rounds
	endIdx    int // exclusive index into sess.Rounds
	peakIdx   int // index of round with highest occupancy in [startIdx, endIdx)
	peakRound ir.TraceRound
	hasComp   bool
	hasBreak  bool
}

type ecgPlotGeom struct {
	hasChart     bool
	storyLines   []string
	storyBlank   bool
	pinRowY      int
	chartStartY  int
	chartEndY    int // exclusive
	axisRowY     int
	yAxisW       int
	threshTagW   int
	threshPrefix string
	rightTagW    int
	rangeTag     string
	plotW        int
	colW         int
	chartRows    int
	downsampled  bool
	buckets      []ecgBucket
	braille      braillePlotResult
	startIdx     int
	endIdx       int
	yMax         int64
	maxOcc       int64
	windowLimit  int64
	row100       int
	row75        int
	selectedCol  int
	compByRound  map[int]ir.CompactionMarker
	breakByRound map[int]ir.CacheBreakMarker
}

func (g ecgPlotGeom) roundCellCol(roundIdx int) int {
	n := g.endIdx - g.startIdx
	if n <= 1 || g.plotW <= 1 {
		return 0
	}
	idx := clampInt(roundIdx, 0, n-1)
	pxW := g.plotW * 2
	if n > pxW {
		return clampInt(idx*g.plotW/n, 0, g.plotW-1)
	}
	px := int(math.Round(float64(idx) * float64(pxW-1) / float64(n-1)))
	return clampInt(px>>1, 0, g.plotW-1)
}

func (m *Model) computeECGPlotGeom(sess *ir.TraceSession, contentW, paneH int) ecgPlotGeom {
	if sess == nil || len(sess.Rounds) == 0 {
		return ecgPlotGeom{}
	}
	rounds := sess.Rounds
	availBodyH := maxInt(1, paneH-ecgHeaderLines)

	// 3-Line Human Story Header above the Braille ECG (compact on small heights, omitted only on ultra-tiny <10 rows).
	var storyLines []string
	if availBodyH >= 10 {
		compactStory := availBodyH < 17
		storyLines = m.renderHumanStoryLines(sess, contentW, compactStory)
	}
	storyBlank := len(storyLines) > 0 && availBodyH >= 15
	topOffset := ecgHeaderLines + len(storyLines)
	if storyBlank {
		topOffset++
	}

	remainingH := paneH - topOffset
	gapFootnoteH := 0
	if len(sess.CoverageGaps) > 0 {
		gapFootnoteH = 1
	}

	ledgerMinH := 0
	if remainingH >= 17 {
		ledgerMinH = minInt(maxInt(5, remainingH/3), 9)
	} else if remainingH >= 12 {
		ledgerMinH = 3
	}
	// Overhead around Braille rows: pin(1) + axis(1) + blank(1) + detail(1) + legend(1) + gapFootnoteH.
	overhead := 5 + gapFootnoteH
	chartRows := remainingH - ledgerMinH - overhead
	if chartRows < 4 {
		chartRows = clampInt(remainingH-4-gapFootnoteH, 2, 6)
	}
	if chartRows > 11 {
		chartRows = 11
	}
	if chartRows < 1 {
		chartRows = 1
	}

	var maxOcc int64
	var windowLimit int64
	for _, r := range rounds {
		if r.ContextOccupancyTokens != nil && *r.ContextOccupancyTokens > maxOcc {
			maxOcc = *r.ContextOccupancyTokens
		}
		if r.ContextWindowLimitTokens != nil && *r.ContextWindowLimitTokens > windowLimit {
			windowLimit = *r.ContextWindowLimitTokens
		}
	}

	var yMax int64
	if m.ecgScaleWindow && windowLimit > 0 {
		yMax = windowLimit
		if maxOcc > yMax {
			yMax = int64(math.Ceil(float64(maxOcc) * 1.08))
		}
	} else {
		if maxOcc > 0 {
			yMax = int64(math.Ceil(float64(maxOcc) * 1.12))
			if windowLimit > 0 && maxOcc <= windowLimit && yMax > windowLimit {
				yMax = windowLimit
			}
		} else if windowLimit > 0 {
			yMax = windowLimit
		} else {
			yMax = 100_000
		}
	}
	if yMax < 1 {
		yMax = 1
	}

	row100 := -1
	row75 := -1
	if windowLimit > 0 {
		if r100, ok := valueToPlotRowStrict(windowLimit, yMax, chartRows); ok {
			row100 = r100
		}
		if r75, ok := valueToPlotRowStrict(int64(math.Round(float64(windowLimit)*0.75)), yMax, chartRows); ok {
			row75 = r75
		}
	}

	yAxisW := 8 // e.g. "200.0K  " (6-char right-aligned tick + 2 spaces)
	threshPrefix := "  "
	if contentW < 48 {
		threshPrefix = " "
	}
	threshTagW := 0
	if row100 >= 0 || row75 >= 0 {
		threshTagW = visualWidth(threshPrefix + "100%")
	}

	rangeLead := "  "
	if contentW < 48 {
		rangeLead = " "
	}
	var rangeTag string
	if len(rounds) == 1 {
		rangeTag = fmt.Sprintf("%sR%d", rangeLead, rounds[0].RoundIndex+1)
	} else {
		rangeTag = fmt.Sprintf("%sR%d–R%d", rangeLead, rounds[0].RoundIndex+1, rounds[len(rounds)-1].RoundIndex+1)
	}
	rangeTagW := visualWidth(rangeTag)

	rightTagW := maxInt(threshTagW, rangeTagW)
	plotW := contentW - yAxisW - rightTagW
	if plotW < 6 {
		threshPrefix = " "
		if row100 >= 0 || row75 >= 0 {
			threshTagW = visualWidth(threshPrefix + "100%")
		}
		if len(rounds) == 1 {
			rangeTag = fmt.Sprintf(" R%d", rounds[0].RoundIndex+1)
		} else {
			rangeTag = fmt.Sprintf(" R%d–R%d", rounds[0].RoundIndex+1, rounds[len(rounds)-1].RoundIndex+1)
		}
		rangeTagW = visualWidth(rangeTag)
		rightTagW = maxInt(threshTagW, rangeTagW)
		plotW = contentW - yAxisW - rightTagW
	}
	if plotW < 4 {
		threshTagW = 0
		row100 = -1
		row75 = -1
		plotW = maxInt(2, contentW-yAxisW-rangeTagW)
		if plotW < 2 {
			rangeTag = ""
			rightTagW = 0
			plotW = maxInt(2, contentW-yAxisW)
		}
	}

	compByRound := make(map[int]ir.CompactionMarker, len(sess.Compactions))
	for _, c := range sess.Compactions {
		compByRound[c.RoundIndex] = c
	}
	breakByRound := make(map[int]ir.CacheBreakMarker, len(sess.CacheBreaks))
	for _, b := range sess.CacheBreaks {
		breakByRound[b.RoundIndex] = b
	}

	selIdx := clampInt(m.ecgSelectedRoundIdx, 0, len(rounds)-1)
	br := buildECGBraillePlot(rounds, plotW, chartRows, yMax, selIdx, compByRound, breakByRound)

	return ecgPlotGeom{
		hasChart:     true,
		storyLines:   storyLines,
		storyBlank:   storyBlank,
		pinRowY:      topOffset,
		chartStartY:  topOffset + 1,
		chartEndY:    topOffset + 1 + chartRows,
		axisRowY:     topOffset + 1 + chartRows,
		yAxisW:       yAxisW,
		threshTagW:   threshTagW,
		threshPrefix: threshPrefix,
		rightTagW:    rightTagW,
		rangeTag:     rangeTag,
		plotW:        plotW,
		colW:         1,
		chartRows:    chartRows,
		downsampled:  br.downsampled,
		buckets:      br.cellBuckets,
		braille:      br,
		startIdx:     0,
		endIdx:       len(rounds),
		yMax:         yMax,
		maxOcc:       maxOcc,
		windowLimit:  windowLimit,
		row100:       row100,
		row75:        row75,
		selectedCol:  br.selectedCol,
		compByRound:  compByRound,
		breakByRound: breakByRound,
	}
}

func (m *Model) renderECGView(width, height int) string {
	padH := panePadH(width)
	contentW := paneContentWidth(width)
	title := m.tr("概览 · 上下文心电图", "Overview · Context ECG")
	if contentW < 48 {
		title = m.tr("概览", "Overview")
	}

	if m.currentSession == nil {
		msg := m.tr("按 Esc 返回会话列表，选择一个会话查看诊断概览。", "Press Esc to return to Sessions and open a trace.")
		if m.loadingSessions {
			msg = m.tr("正在扫描本机日志…", "Scanning local agent logs…")
		} else if m.loadingSessionID != "" {
			if m.currentSummary != nil {
				msg = m.tr("正在解析 ", "Loading ") + sessionDisplayTitle(*m.currentSummary) + "…"
			} else {
				msg = m.tr("正在解析…", "Loading session…")
			}
		}
		return m.theme.renderFramelessPane(title, "", []string{m.theme.Muted.Render(msg)}, width, height, padH, m.focus == FocusMain)
	}

	sess := m.currentSession
	availBodyH := maxInt(1, height-ecgHeaderLines)
	lines := make([]string, 0, availBodyH)

	rounds := sess.Rounds
	if len(rounds) == 0 {
		if story := m.renderHumanStoryLines(sess, contentW, false); len(story) > 0 {
			lines = append(lines, story...)
			lines = append(lines, "")
		}
		lines = append(lines, m.theme.Muted.Render(m.tr("当前会话未记录模型轮次。", "No model rounds observed in this session.")))
		if len(sess.CoverageGaps) > 0 {
			lines = append(lines, "")
			lines = append(lines, m.theme.BannerWarn.Render(formatCoverageGapBannerLocalized(sess.CoverageGaps, m.isZH())))
		}
		if len(sess.Compactions) > 0 || len(sess.CacheBreaks) > 0 {
			lines = append(lines, "")
			lines = append(lines, m.renderEventLedger(sess, contentW, maxInt(1, availBodyH-len(lines)))...)
		}
		return m.theme.renderFramelessPane(title, m.theme.Muted.Render(m.tr("0 轮", "0 rounds")), lines, width, height, padH, m.focus == FocusMain)
	}

	m.ecgSelectedRoundIdx = clampInt(m.ecgSelectedRoundIdx, 0, len(rounds)-1)
	geom := m.computeECGPlotGeom(sess, contentW, height)

	// 1. 3-Line Human Story Header ("一眼看懂干了什么").
	if len(geom.storyLines) > 0 {
		lines = append(lines, geom.storyLines...)
		if geom.storyBlank {
			lines = append(lines, "")
		}
	}

	// 2. Pin row above the Braille chart: crisp ↓ (compaction) and × (cache break) at exact X columns.
	lines = append(lines, padRight(renderBraillePinRow(geom.yAxisW, geom.plotW, geom.braille.cellHasComp, geom.braille.cellHasBrk, m.theme), contentW))

	// 3. High-resolution 2x4 Unicode Braille Context ECG rows (top-to-bottom).
	midRow := geom.chartRows / 2
	for row := 0; row < geom.chartRows; row++ {
		var tickLabel string
		if row == 0 || (geom.chartRows >= 4 && row == midRow) {
			rowVal := int64(float64(geom.yMax) * float64(geom.chartRows-row) / float64(geom.chartRows))
			tickLabel = m.theme.Muted.Render(padLeft(FormatTokens(&rowVal), geom.yAxisW-2)) + "  "
		} else {
			tickLabel = strings.Repeat(" ", geom.yAxisW)
		}

		var sb strings.Builder
		sb.WriteString(tickLabel)
		sb.WriteString(geom.braille.canvas.renderRow(row, m.theme))

		// Quiet right-edge threshold micro-labels ONLY when strictly within [0, chartRows-1] and guaranteed unclipped!
		if geom.threshTagW > 0 && (row == geom.row100 || (row == geom.row75 && geom.row75 != geom.row100)) {
			if row == geom.row100 {
				sb.WriteString(geom.threshPrefix + m.theme.LaneError.Render("100%"))
			} else {
				sb.WriteString(geom.threshPrefix + m.theme.BannerWarn.Render("75%"))
			}
		}

		lines = append(lines, padRight(sb.String(), contentW))
	}

	// 4. Single ultra-faint baseline '─' + bright cursor pointer '▴' + unclipped rangeTag ("R1–R189").
	rangeTagW := visualWidth(geom.rangeTag)
	maxAxisDashes := minInt(geom.plotW, maxInt(0, contentW-geom.yAxisW-rangeTagW))
	var axisRow strings.Builder
	axisRow.WriteString(m.theme.Muted.Render(padLeft("0", geom.yAxisW-2)) + "  ")
	if maxAxisDashes > 0 {
		selCol := clampInt(geom.selectedCol, 0, maxAxisDashes-1)
		if selCol > 0 {
			axisRow.WriteString(m.theme.Hairline.Render(strings.Repeat("─", selCol)))
		}
		axisRow.WriteString(m.theme.Primary.Render("▴"))
		if tail := maxAxisDashes - selCol - 1; tail > 0 {
			axisRow.WriteString(m.theme.Hairline.Render(strings.Repeat("─", tail)))
		}
	}
	if geom.rangeTag != "" && geom.yAxisW+maxAxisDashes+rangeTagW <= contentW {
		axisRow.WriteString(m.theme.Muted.Render(geom.rangeTag))
	}
	lines = append(lines, padRight(axisRow.String(), contentW))

	// Breathing blank line before selected round summary.
	if availBodyH-len(lines) >= 3 {
		lines = append(lines, "")
	}

	// 5. Crisp 1-line selected round summary.
	sel := rounds[m.ecgSelectedRoundIdx]
	occStr := FormatTokensQualified(sel.ContextOccupancyTokens, false, sel.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated)
	_, selHasComp := geom.compByRound[sel.RoundIndex]
	if !selHasComp && sel.CompactionMarkerID != "" {
		selHasComp = true
	}
	_, selHasBreak := geom.breakByRound[sel.RoundIndex]
	if !selHasBreak && sel.CacheBreakMarkerID != "" {
		selHasBreak = true
	}

	roundTitle := fmt.Sprintf("R%d", sel.RoundIndex+1)
	if geom.downsampled && geom.selectedCol >= 0 && geom.selectedCol < len(geom.buckets) {
		b := geom.buckets[geom.selectedCol]
		if b.endIdx-b.startIdx > 1 {
			firstR := rounds[b.startIdx].RoundIndex + 1
			lastR := rounds[b.endIdx-1].RoundIndex + 1
			if b.peakIdx != m.ecgSelectedRoundIdx && b.peakRound.ContextOccupancyTokens != nil {
				peakStr := FormatTokensQualified(b.peakRound.ContextOccupancyTokens, false, b.peakRound.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated)
				roundTitle = fmt.Sprintf("R%d (R%d–R%d %s %s)", sel.RoundIndex+1, firstR, lastR, m.tr("峰值", "peak"), peakStr)
			} else {
				roundTitle = fmt.Sprintf("R%d (R%d–R%d)", sel.RoundIndex+1, firstR, lastR)
			}
		}
	}

	var detailParts []string
	detailParts = append(detailParts,
		m.theme.Primary.Render(roundTitle)+" "+
			m.theme.Dim.Render("·")+" "+
			m.theme.KPIValue.Render(occStr),
	)
	if sel.CacheHitRate != nil {
		detailParts = append(detailParts, m.theme.Muted.Render(m.tr("缓存 ", "cache "))+m.theme.LaneCacheRead.Render(FormatPercent(sel.CacheHitRate)))
	} else {
		detailParts = append(detailParts, m.theme.Muted.Render(m.tr("缓存 ", "cache "))+m.theme.Muted.Render("—"))
	}
	if sel.Usage.FreshInputTokens != nil || sel.Usage.CacheReadTokens != nil {
		detailParts = append(detailParts,
			m.theme.Muted.Render(m.tr("新鲜 ", "fresh "))+m.theme.LaneFresh.Render(FormatTokens(sel.Usage.FreshInputTokens)),
			m.theme.Muted.Render(m.tr("缓读 ", "read "))+m.theme.LaneCacheRead.Render(FormatTokens(sel.Usage.CacheReadTokens)),
		)
	}
	if sel.Usage.OutputTokens != nil {
		detailParts = append(detailParts, m.theme.Muted.Render(m.tr("输出 ", "out "))+m.theme.KPIValue.Render(FormatTokens(sel.Usage.OutputTokens)))
	}
	if selHasComp {
		detailParts = append(detailParts, m.theme.LaneCompaction.Render(m.tr("↓ 压缩 ", "↓ cmp ")+FormatSignedTokens(sel.ContextDeltaTokens)))
	} else if sel.ContextDeltaTokens != nil {
		detailParts = append(detailParts, formatDeltaStyle(sel.ContextDeltaTokens, m.theme))
	}
	if selHasBreak {
		detailParts = append(detailParts, m.theme.LaneCacheBreak.Render(m.tr("× 断裂", "× break")))
	}
	if len(sel.ToolCallSpanIDs) > 0 {
		if m.isZH() {
			detailParts = append(detailParts, m.theme.Muted.Render(fmt.Sprintf("%d 工具", len(sel.ToolCallSpanIDs))))
		} else {
			detailParts = append(detailParts, m.theme.Muted.Render(fmt.Sprintf("%d tools", len(sel.ToolCallSpanIDs))))
		}
	}
	lines = append(lines, padRight(strings.Join(detailParts, "  "), contentW))

	// 6. Quiet minimalist Braille legend row.
	var legend string
	if m.isZH() {
		legend = m.theme.LaneCacheRead.Render("⣿") + m.theme.Muted.Render(" 高缓存  ") +
			m.theme.LaneFresh.Render("⣿") + m.theme.Muted.Render(" 新鲜为主  ") +
			m.theme.LaneEstimated.Render("⣿") + m.theme.Muted.Render(" 估算  ") +
			m.theme.Primary.Render("⣿") + m.theme.Muted.Render(" 选中  ") +
			m.theme.LaneCompaction.Render("↓") + m.theme.Muted.Render(" 压缩  ") +
			m.theme.LaneCacheBreak.Render("×") + m.theme.Muted.Render(" 断裂")
		scaleHint := "   " + m.theme.FooterKey.Render("s") + m.theme.FooterDesc.Render(" 缩放")
		if visualWidth(legend)+visualWidth(scaleHint) <= contentW {
			legend += scaleHint
		}
	} else {
		legend = m.theme.LaneCacheRead.Render("⣿") + m.theme.Muted.Render(" cached  ") +
			m.theme.LaneFresh.Render("⣿") + m.theme.Muted.Render(" fresh  ") +
			m.theme.LaneEstimated.Render("⣿") + m.theme.Muted.Render(" est  ") +
			m.theme.Primary.Render("⣿") + m.theme.Muted.Render(" cursor  ") +
			m.theme.LaneCompaction.Render("↓") + m.theme.Muted.Render(" compact  ") +
			m.theme.LaneCacheBreak.Render("×") + m.theme.Muted.Render(" break")
		scaleHint := "   " + m.theme.FooterKey.Render("s") + m.theme.FooterDesc.Render(" scale")
		if visualWidth(legend)+visualWidth(scaleHint) <= contentW {
			legend += scaleHint
		}
	}
	lines = append(lines, padRight(legend, contentW))

	// 7. Quiet coverage-gap footnote.
	if len(sess.CoverageGaps) > 0 {
		footnote := formatCoverageGapBannerLocalized(sess.CoverageGaps, m.isZH())
		lines = append(lines, padRight(m.theme.BannerWarn.Render(footnote), contentW))
	}

	// 8. Breathing blank line + sleek Compaction & Cache Break ledger.
	remForLedger := availBodyH - len(lines)
	if remForLedger >= 4 {
		lines = append(lines, "")
		remForLedger--
	}
	if remForLedger >= 2 {
		lines = append(lines, m.renderEventLedger(sess, contentW, remForLedger)...)
	}

	var metaParts []string
	if m.isZH() {
		metaParts = append(metaParts, fmt.Sprintf("%d 轮", len(rounds)))
	} else {
		metaParts = append(metaParts, fmt.Sprintf("%d rounds", len(rounds)))
	}
	if geom.windowLimit > 0 {
		wl := geom.windowLimit
		if m.isZH() {
			if m.ecgScaleWindow {
				metaParts = append(metaParts, fmt.Sprintf("窗口上限 %s", FormatTokens(&wl)))
			} else {
				metaParts = append(metaParts, fmt.Sprintf("上限 %s", FormatTokens(&wl)))
			}
		} else {
			if m.ecgScaleWindow {
				metaParts = append(metaParts, fmt.Sprintf("window %s", FormatTokens(&wl)))
			} else {
				metaParts = append(metaParts, fmt.Sprintf("cap %s", FormatTokens(&wl)))
			}
		}
	}
	if len(sess.Compactions) > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d ↓", len(sess.Compactions)))
	}
	if len(sess.CacheBreaks) > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d ×", len(sess.CacheBreaks)))
	}
	meta := m.theme.Muted.Render(strings.Join(metaParts, " · "))
	return m.theme.renderFramelessPane(title, meta, lines, width, height, padH, m.focus == FocusMain)
}

// renderBraillePinRow renders exact-column ↓ (compaction) and × (cache break) pins above the Braille ECG.
// When both a compaction and a cache-break land on the exact same cell column cx, it keeps ↓ at cx
// and gracefully places × in an unoccupied adjacent column if available so neither marker is lost.
func renderBraillePinRow(yAxisW, plotW int, hasComp, hasBrk []bool, t Theme) string {
	if plotW <= 0 {
		return strings.Repeat(" ", maxInt(0, yAxisW))
	}
	// pinCode: 0 = empty, 1 = comp (↓), 2 = break (×)
	pins := make([]uint8, plotW)
	for cx := 0; cx < plotW; cx++ {
		if cx < len(hasComp) && hasComp[cx] {
			pins[cx] = 1
		}
	}
	for cx := 0; cx < plotW; cx++ {
		if cx < len(hasBrk) && hasBrk[cx] {
			if pins[cx] == 0 {
				pins[cx] = 2
			} else if cx+1 < plotW && pins[cx+1] == 0 {
				pins[cx+1] = 2
			} else if cx-1 >= 0 && pins[cx-1] == 0 {
				pins[cx-1] = 2
			}
		}
	}

	var sb strings.Builder
	sb.WriteString(strings.Repeat(" ", maxInt(0, yAxisW)))
	for cx := 0; cx < plotW; cx++ {
		switch pins[cx] {
		case 1:
			sb.WriteString(t.LaneCompaction.Render("↓"))
		case 2:
			sb.WriteString(t.LaneCacheBreak.Render("×"))
		default:
			sb.WriteByte(' ')
		}
	}
	return sb.String()
}

// valueToPlotRowStrict maps val into [0, chartRows-1] ONLY when 0 <= val <= yMax,
// preventing out-of-range reference labels (like 100% or 75% above adaptive yMax)
// from being pinned inaccurately onto row 0.
func valueToPlotRowStrict(val, yMax int64, chartRows int) (int, bool) {
	if yMax <= 0 || chartRows <= 0 || val < 0 || val > yMax {
		return -1, false
	}
	frac := float64(val) / float64(yMax)
	row := chartRows - 1 - int(math.Round(frac*float64(chartRows-1)))
	if row < 0 || row >= chartRows {
		return -1, false
	}
	return row, true
}

func formatDeltaStyle(delta *int64, t Theme) string {
	if delta == nil {
		return t.Muted.Render("—")
	}
	s := FormatSignedTokens(delta)
	if *delta > 0 {
		return t.Muted.Render(s)
	}
	if *delta < 0 {
		return t.LaneCompaction.Render(s)
	}
	return t.Muted.Render(s)
}

type ledgerRow struct {
	roundIdx int
	kind     string
	badge    string
	change   string
	ratio    string
	cause    string
	detail   string
}

func (m *Model) renderEventLedger(sess *ir.TraceSession, width, height int) []string {
	lines := make([]string, 0, height)
	title := m.theme.FooterKey.Render(m.tr("压缩与断裂", "Compactions & Cache Breaks"))
	lines = append(lines, padRight(title, width))

	if height <= 1 {
		return lines
	}

	typeW := 7
	rndW := 4
	ratioW := 7
	const fixedOverhead = 23

	changeW := 26
	causeW := 18
	showDetail := true
	detailW := width - (fixedOverhead + changeW + causeW + 1)
	if detailW < 6 {
		changeW = 24
		causeW = 15
		detailW = width - (fixedOverhead + changeW + causeW + 1)
	}
	if detailW < 6 {
		showDetail = false
		detailW = 0
		if width >= 62 {
			changeW = 24
		} else {
			changeW = clampInt(width-fixedOverhead-14, 12, 17)
		}
		causeW = maxInt(6, width-(fixedOverhead+changeW))
	}
	compactChange := changeW < 23

	rows := make([]ledgerRow, 0, len(sess.Compactions)+len(sess.CacheBreaks))
	for _, c := range sess.Compactions {
		var change string
		if compactChange {
			change = fmt.Sprintf("%s → %s", FormatTokens(c.BeforeTokens), FormatTokens(c.AfterTokens))
		} else {
			change = fmt.Sprintf("%s → %s (%s)", FormatTokens(c.BeforeTokens), FormatTokens(c.AfterTokens), FormatSignedTokens(negPtr(c.DropTokens)))
		}
		ratio := FormatPercent(c.DropRatio)
		if ratio != "—" {
			ratio = "-" + ratio
		}
		cause := fmt.Sprintf("%s (%s)", c.Source, c.Confidence)
		detail := c.TriggerReason
		if detail == "" && len(c.EvidenceSpanIDs) > 0 {
			detail = strings.Join(c.EvidenceSpanIDs, ",")
		}
		rows = append(rows, ledgerRow{
			roundIdx: c.RoundIndex,
			kind:     "compact",
			badge:    m.theme.LaneCompaction.Render(m.tr("↓ 压缩", "↓ cmp")),
			change:   change,
			ratio:    ratio,
			cause:    cause,
			detail:   detail,
		})
	}
	for _, b := range sess.CacheBreaks {
		prev := b.PrevCacheReadTokens
		curr := b.CurrCacheReadTokens
		drop := -b.DropTokens
		dr := b.DropRatio
		var change string
		if compactChange {
			change = fmt.Sprintf("%s → %s", FormatTokens(&prev), FormatTokens(&curr))
		} else {
			change = fmt.Sprintf("%s → %s (%s)", FormatTokens(&prev), FormatTokens(&curr), FormatSignedTokens(&drop))
		}
		ratio := "-" + FormatPercent(&dr)
		detail := b.SpanID
		if b.IdleGapMs != nil {
			detail = fmt.Sprintf("%s %s", m.tr("空闲", "idle"), FormatDuration(b.IdleGapMs))
		}
		rows = append(rows, ledgerRow{
			roundIdx: b.RoundIndex,
			kind:     "break",
			badge:    m.theme.LaneCacheBreak.Render(m.tr("× 断裂", "× brk")),
			change:   change,
			ratio:    ratio,
			cause:    string(b.AttributedCause),
			detail:   detail,
		})
	}

	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j].roundIdx < rows[j-1].roundIdx; j-- {
			rows[j], rows[j-1] = rows[j-1], rows[j]
		}
	}

	if len(rows) == 0 {
		lines = append(lines, m.theme.Muted.Render(m.tr("未检测到上下文压缩或提示词缓存断裂。", "No compactions or prompt-cache breaks detected.")))
		return lines
	}

	header := padRight(m.tr("事件", "EVENT"), typeW) + " " +
		padRight(m.tr("轮次", "RND"), rndW) + " " +
		padRight(m.tr("变化", "CHANGE"), changeW) + " " +
		padLeft(m.tr("降幅", "DROP"), ratioW) + "  " +
		padRight(m.tr("归因", "CAUSE"), causeW)
	if showDetail {
		header += " " + padRight(m.tr("依据", "EVIDENCE"), detailW)
	}
	lines = append(lines, m.theme.Dim.Render(padRight(header, width)))

	avail := height - len(lines)
	if avail <= 0 {
		return lines
	}
	maxScroll := maxInt(0, len(rows)-avail)
	m.ecgLedgerScroll = clampInt(m.ecgLedgerScroll, 0, maxScroll)

	end := minInt(len(rows), m.ecgLedgerScroll+avail)
	for _, row := range rows[m.ecgLedgerScroll:end] {
		line := padRight(row.badge, typeW) + " " +
			m.theme.Muted.Render(padRight(fmt.Sprintf("R%d", row.roundIdx+1), rndW)) + " " +
			m.theme.Text.Render(padRight(row.change, changeW)) + " " +
			m.theme.Muted.Render(padLeft(row.ratio, ratioW)) + "  " +
			m.theme.Muted.Render(padRight(row.cause, causeW))
		if showDetail {
			line += " " + m.theme.Dim.Render(padRight(row.detail, detailW))
		}
		lines = append(lines, padRight(line, width))
	}
	return lines
}

func negPtr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	n := -(*v)
	return &n
}
