package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const diffHeaderLines = 2 // row 0: frameless pane header, row 1: blank breathing line

func (m *Model) renderDiffView(width, height int) string {
	padH := panePadH(width)
	contentW := paneContentWidth(width)
	availH := maxInt(1, height-diffHeaderLines)
	title := m.tr("对比", "Diff")

	alignLabel := m.diffAlignMode
	if alignLabel == "" {
		alignLabel = "progress"
	}
	meta := m.theme.Muted.Render(fmt.Sprintf("%s · %s",
		alignModeLabel(alignLabel, m.isZH()),
		m.tr("t 切换", "t toggle"),
	))

	if m.pinnedSessionA == nil {
		var lines []string
		if m.isZH() {
			lines = []string{
				m.theme.Primary.Render("会话横向对比"),
				"",
				m.theme.Muted.Render("1. 在左侧列表选中基线会话，按 ") + m.theme.Primary.Render("c") + m.theme.Muted.Render(" 固定为 A"),
				m.theme.Muted.Render("2. 用 ") + m.theme.Primary.Render("j/k") + m.theme.Muted.Render(" 或点击选择目标会话 B"),
				m.theme.Muted.Render("3. 按 ") + m.theme.Primary.Render("4") + m.theme.Muted.Render(" 或 ") + m.theme.Primary.Render("c") + m.theme.Muted.Render(" 查看 A vs B 差异"),
			}
		} else {
			lines = []string{
				m.theme.Primary.Render("Side-by-Side Session Diff"),
				"",
				m.theme.Muted.Render("1. Highlight a baseline session in Explorer and press ") + m.theme.Primary.Render("c") + m.theme.Muted.Render(" to pin A"),
				m.theme.Muted.Render("2. Select target session B with ") + m.theme.Primary.Render("j/k") + m.theme.Muted.Render(" or click"),
				m.theme.Muted.Render("3. Press ") + m.theme.Primary.Render("4") + m.theme.Muted.Render(" or ") + m.theme.Primary.Render("c") + m.theme.Muted.Render(" to compare A vs B"),
			}
		}
		return m.theme.renderFramelessPane(title, meta, lines, width, height, padH, m.focus == FocusMain)
	}

	if m.currentSession == nil {
		lines := []string{
			m.theme.LaneFresh.Render("A") + "  " + AgentChip(m.pinnedSessionA.Agent) + "  " + sessionDisplayTitle(m.pinnedSessionA.TraceSessionSummary),
			"",
			m.theme.Muted.Render(m.tr("正在加载目标会话 B…", "Loading target session B…")),
		}
		return m.theme.renderFramelessPane(title, meta, lines, width, height, padH, m.focus == FocusMain)
	}

	if m.pinnedSessionA.ID == m.currentSession.ID {
		lines := []string{
			m.theme.LaneFresh.Render("A") + "  " + AgentChip(m.pinnedSessionA.Agent) + "  " + sessionDisplayTitle(m.pinnedSessionA.TraceSessionSummary),
			"",
			m.theme.Muted.Render(m.tr(
				"当前已选中基线会话 A，请在左侧列表选择另一个会话 B 查看对比差值。",
				"Baseline A is currently selected. Pick a different session B in Explorer (j/k) to compare.",
			)),
		}
		return m.theme.renderFramelessPane(title, meta, lines, width, height, padH, m.focus == FocusMain)
	}

	report := m.diffReport
	if report == nil && m.backend != nil {
		report = m.backend.CompareSessions(m.pinnedSessionA, m.currentSession, alignLabel)
		m.diffReport = report
	}
	if report == nil {
		return m.theme.renderFramelessPane(title, meta, []string{m.theme.Muted.Render(m.tr("对比报告不可用。", "Diff report unavailable."))}, width, height, padH, m.focus == FocusMain)
	}

	allLines := m.buildDiffContentLines(report, contentW, alignLabel)
	maxScroll := maxInt(0, len(allLines)-availH)
	m.diffScroll = clampInt(m.diffScroll, 0, maxScroll)

	visible := allLines[m.diffScroll:minInt(len(allLines), m.diffScroll+availH)]
	scrollInfo := fmt.Sprintf("%s · %d/%d", alignModeLabel(alignLabel, m.isZH()), m.diffScroll+1, maxInt(1, len(allLines)))
	return m.theme.renderFramelessPane(title, m.theme.Muted.Render(scrollInfo), visible, width, height, padH, m.focus == FocusMain)
}

func (m *Model) buildDiffContentLines(r *ir.SessionDiffReport, width int, alignMode string) []string {
	lines := make([]string, 0, 64)

	rndUnit := m.tr("轮", "r")
	lineA := m.theme.LaneFresh.Render("A") + "  " + AgentChip(r.SessionA.Agent) + "  " +
		m.theme.KPIValue.Render(sessionDisplayTitle(r.SessionA)) + "  " +
		m.theme.Muted.Render(primaryModelShort(r.SessionA.Models)+" · "+FormatInt(r.SessionA.RoundCount)+rndUnit)
	lineB := m.theme.LaneOutput.Render("B") + "  " + AgentChip(r.SessionB.Agent) + "  " +
		m.theme.KPIValue.Render(sessionDisplayTitle(r.SessionB)) + "  " +
		m.theme.Muted.Render(primaryModelShort(r.SessionB.Models)+" · "+FormatInt(r.SessionB.RoundCount)+rndUnit)
	lines = append(lines, padRight(lineA, width))
	lines = append(lines, padRight(lineB, width))
	lines = append(lines, "")

	// 1. Epistemic KPI Delta Matrix.
	lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("指标差异", "Metric Deltas")), width))
	labelW := clampInt(width*18/100, 14, 18)
	valW := clampInt(width*12/100, 9, 11)
	deltaW := clampInt(width*20/100, 12, 18)
	hdr := padRight(m.tr("指标", "METRIC"), labelW) + " " +
		padLeft("A", valW) + " " +
		padLeft("B", valW) + " " +
		padLeft(m.tr("变化", "DELTA"), deltaW) + "  " +
		m.tr("可比性", "COMPARABILITY")
	lines = append(lines, m.theme.Dim.Render(padRight(hdr, width)))

	for _, row := range r.Metrics {
		valA := formatDiffMetricValue(row.ValueA, row.Unit, row.Key)
		valB := formatDiffMetricValue(row.ValueB, row.Unit, row.Key)
		deltaStr := m.formatDiffDelta(row)
		badge := m.theme.ComparabilityBadgeLocalized(row.Comparability, m.isZH())
		notes := ""
		if row.NoteA != "" || row.NoteB != "" {
			notes = " " + m.theme.Dim.Render(strings.TrimSpace(strings.Join([]string{row.NoteA, row.NoteB}, " / ")))
		}
		line := m.theme.Text.Render(padRight(diffMetricLabel(row, m.isZH()), labelW)) + " " +
			m.theme.LaneFresh.Render(padLeft(valA, valW)) + " " +
			m.theme.LaneOutput.Render(padLeft(valB, valW)) + " " +
			padLeft(deltaStr, deltaW) + "  " +
			badge + notes
		lines = append(lines, padRight(line, width))
	}

	// 2. Dual-Row ECG Sparkline Comparison.
	lines = append(lines, "")
	lines = append(lines, "")
	ecgSubtitle := m.tr(
		alignModeLabel(alignMode, true)+" · ▒ 估算 · · 缺失",
		alignMode+" · ▒ est · · nil",
	)
	lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("心电图对比", "Context ECG"))+"  "+m.theme.FooterDesc.Render(ecgSubtitle), width))
	points := r.ECGNormalized
	if alignMode == "round" || len(points) == 0 {
		if len(r.ECGByRound) > 0 {
			points = r.ECGByRound
		}
	}
	if len(points) == 0 {
		lines = append(lines, "  "+m.theme.Muted.Render(m.tr("无可对比的心电图采样点。", "No ECG points available to compare.")))
	} else {
		sparkW := clampInt(width-18, 12, 72)
		rowA, rowB, peakVal := renderDualECGSparklines(points, sparkW, m.theme)
		peakLabel := FormatTokens(&peakVal)
		lines = append(lines, padRight(fmt.Sprintf("  %s  %s  %s", m.theme.LaneFresh.Render("A"), rowA, m.theme.Muted.Render(peakLabel)), width))
		lines = append(lines, padRight(fmt.Sprintf("  %s  %s  %s", m.theme.LaneOutput.Render("B"), rowB, m.theme.Dim.Render(fmt.Sprintf("%d %s", len(points), m.tr("点", "pts")))), width))
	}

	// 3. Tool Category Delta Bars.
	if len(r.ToolCategoryDeltas) > 0 {
		lines = append(lines, "")
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("工具分布变化", "Tool Category Deltas")), width))
		catW := 10
		callsW := 13
		dCallW := 6
		bytesW := 21
		errW := 7
		th := padRight(m.tr("类别", "CAT"), catW) + " " +
			padLeft(m.tr("次数 A→B", "CALLS"), callsW) + " " +
			padLeft("Δ", dCallW) + "  " +
			padLeft(m.tr("输出 A→B", "BYTES"), bytesW) + "  " +
			padLeft(m.tr("错 A/B", "ERR"), errW) + "  " +
			m.tr("趋势", "SHIFT")
		lines = append(lines, m.theme.Dim.Render(padRight(th, width)))

		maxAbsDelta := 1
		for _, tc := range r.ToolCategoryDeltas {
			d := tc.DeltaCalls
			if d < 0 {
				d = -d
			}
			if d > maxAbsDelta {
				maxAbsDelta = d
			}
		}

		for _, tc := range r.ToolCategoryDeltas {
			ba := tc.BytesA
			bb := tc.BytesB
			deltaCallsStr := fmt.Sprintf("%+d", tc.DeltaCalls)
			if tc.DeltaCalls == 0 {
				deltaCallsStr = "0"
			}
			bar := renderSignedDeltaBar(tc.DeltaCalls, maxAbsDelta, 10, m.theme)
			callsCell := fmt.Sprintf("%d→%d", tc.CallsA, tc.CallsB)
			bytesCell := fmt.Sprintf("%s→%s", FormatBytes(&ba), FormatBytes(&bb))
			errCell := fmt.Sprintf("%d/%d", tc.ErrorsA, tc.ErrorsB)
			row := m.theme.Text.Render(padRight(toolCategoryLabel(tc.Category, m.isZH()), catW)) + " " +
				m.theme.Muted.Render(padLeft(callsCell, callsW)) + " " +
				m.theme.KPIValue.Render(padLeft(deltaCallsStr, dCallW)) + "  " +
				m.theme.Muted.Render(padLeft(bytesCell, bytesW)) + "  " +
				m.theme.Muted.Render(padLeft(errCell, errW)) + "  " +
				bar
			lines = append(lines, padRight(row, width))
		}
	}

	// 4. File Touch Overlap Table.
	if len(r.FileTouches) > 0 {
		lines = append(lines, "")
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("文件重叠", "File Touch Overlap")), width))
		matchW := 6
		statW := 9
		pathW := clampInt(width-matchW-statW*4-5, 14, 48)
		fh := padRight(m.tr("重叠", "MATCH"), matchW) + " " +
			padRight(m.tr("路径", "PATH"), pathW) + " " +
			padLeft(m.tr("A(读/改)", "A R/E"), statW) + " " +
			padLeft(m.tr("B(读/改)", "B R/E"), statW) + " " +
			padLeft("A", statW) + " " +
			padLeft("B", statW)
		lines = append(lines, m.theme.Dim.Render(padRight(fh, width)))

		maxShow := minInt(len(r.FileTouches), 15)
		for i := 0; i < maxShow; i++ {
			ft := r.FileTouches[i]
			tag := m.theme.Dim.Render(padRight(m.tr("单侧", "only"), matchW))
			if ft.InBoth {
				tag = m.theme.Healthy.Render(padRight(m.tr("双侧", "both"), matchW))
			}
			ba := ft.ReadBytesA
			bb := ft.ReadBytesB
			row := tag + " " +
				m.theme.Text.Render(padRight(ft.Path, pathW)) + " " +
				m.theme.Muted.Render(padLeft(fmt.Sprintf("%d/%d", ft.ReadsA, ft.EditsA), statW)) + " " +
				m.theme.Muted.Render(padLeft(fmt.Sprintf("%d/%d", ft.ReadsB, ft.EditsB), statW)) + " " +
				m.theme.Muted.Render(padLeft(FormatBytes(&ba), statW)) + " " +
				m.theme.Muted.Render(padLeft(FormatBytes(&bb), statW))
			lines = append(lines, padRight(row, width))
		}
	}

	// 5. Coverage Gap Comparison Footer.
	if len(r.SharedCoverageGaps) > 0 || len(r.OnlyAGaps) > 0 || len(r.OnlyBGaps) > 0 {
		lines = append(lines, "")
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("覆盖缺口", "Coverage Gaps")), width))
		if len(r.SharedCoverageGaps) > 0 {
			lines = append(lines, padRight("  "+m.theme.Muted.Render(m.tr("共同  ", "shared  "))+m.theme.Dim.Render(joinGapCodes(r.SharedCoverageGaps)), width))
		}
		if len(r.OnlyAGaps) > 0 {
			lines = append(lines, padRight("  "+m.theme.LaneFresh.Render(m.tr("仅 A  ", "only A  "))+m.theme.Dim.Render(joinGapCodes(r.OnlyAGaps)), width))
		}
		if len(r.OnlyBGaps) > 0 {
			lines = append(lines, padRight("  "+m.theme.LaneOutput.Render(m.tr("仅 B  ", "only B  "))+m.theme.Dim.Render(joinGapCodes(r.OnlyBGaps)), width))
		}
	}

	return lines
}

func formatDiffMetricValue(v *float64, unit, _ string) string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return "—"
	}
	u := strings.ToLower(strings.TrimSpace(unit))
	switch u {
	case "tok", "tokens", "token":
		n := int64(math.Round(*v))
		return FormatTokens(&n)
	case "ms", "duration_ms":
		n := int64(math.Round(*v))
		return FormatDuration(&n)
	case "b", "bytes", "byte":
		n := int64(math.Round(*v))
		return FormatBytes(&n)
	case "ratio":
		return FormatPercent(v)
	case "%", "pct", "percent":
		return fmt.Sprintf("%.1f%%", *v)
	case "x":
		if math.Abs(*v-math.Round(*v)) < 1e-6 {
			return fmt.Sprintf("%dx", int64(math.Round(*v)))
		}
		return fmt.Sprintf("%.1fx", *v)
	default:
		if math.Abs(*v-math.Round(*v)) < 1e-6 {
			return fmt.Sprintf("%d", int64(math.Round(*v)))
		}
		return fmt.Sprintf("%.2f", *v)
	}
}

func (m *Model) formatDiffDelta(row ir.DiffMetricRow) string {
	if row.Comparability == ir.ComparabilityIncomparableGap || row.Delta == nil || math.IsNaN(*row.Delta) || math.IsInf(*row.Delta, 0) {
		return m.theme.Dim.Render("—")
	}
	d := *row.Delta
	u := strings.ToLower(strings.TrimSpace(row.Unit))
	var raw string
	if u == "%" || u == "pct" || u == "percent" {
		raw = fmt.Sprintf("%+.1fpp", d)
	} else {
		raw = formatDiffMetricValue(&d, row.Unit, row.Key)
		if d > 0 && !strings.HasPrefix(raw, "+") {
			raw = "+" + raw
		}
		if row.DeltaPct != nil && !math.IsNaN(*row.DeltaPct) && !math.IsInf(*row.DeltaPct, 0) {
			pct := *row.DeltaPct
			raw = fmt.Sprintf("%s (%+.0f%%)", raw, pct)
		}
	}
	if d == 0 {
		return m.theme.Muted.Render(raw)
	}
	worse := (d > 0 && row.HigherIsWorse) || (d < 0 && !row.HigherIsWorse)
	if worse {
		return m.theme.SevCritical.Render(raw)
	}
	return m.theme.Healthy.Render(raw)
}

func renderDualECGSparklines(points []ir.DiffECGPoint, width int, t Theme) (string, string, int64) {
	blocks := []rune{'▁', '▂', '▃', '▄', '▅', '▆', '▇', '█'}

	var maxOcc int64
	for _, p := range points {
		if p.OccupancyA != nil && *p.OccupancyA > maxOcc {
			maxOcc = *p.OccupancyA
		}
		if p.OccupancyB != nil && *p.OccupancyB > maxOcc {
			maxOcc = *p.OccupancyB
		}
	}
	if maxOcc <= 0 {
		maxOcc = 1
	}

	cols := minInt(width, len(points))
	if cols < 1 {
		cols = 1
	}

	var sbA, sbB strings.Builder
	for c := 0; c < cols; c++ {
		idx := c
		if len(points) > cols {
			idx = c * (len(points) - 1) / maxInt(1, cols-1)
		}
		p := points[idx]
		sbA.WriteString(sparkGlyph(p.OccupancyA, p.BasisA, maxOcc, blocks, t.LaneFresh, t.LaneEstimated, t.LaneUnknown))
		sbB.WriteString(sparkGlyph(p.OccupancyB, p.BasisB, maxOcc, blocks, t.LaneOutput, t.LaneEstimated, t.LaneUnknown))
	}
	return sbA.String(), sbB.String(), maxOcc
}

func sparkGlyph(val *int64, basis ir.ContextOccupancyBasis, maxVal int64, blocks []rune, measuredStyle, estStyle, nilStyle lipgloss.Style) string {
	if val == nil || basis == ir.OccupancyUnavailable {
		return nilStyle.Render("·")
	}
	if basis == ir.OccupancyRuntimeEstimated {
		return estStyle.Render("▒")
	}
	frac := float64(*val) / float64(maxVal)
	idx := clampInt(int(math.Round(frac*float64(len(blocks)-1))), 0, len(blocks)-1)
	return measuredStyle.Render(string(blocks[idx]))
}

func renderSignedDeltaBar(delta, maxAbs, halfW int, t Theme) string {
	if maxAbs <= 0 {
		maxAbs = 1
	}
	mag := delta
	if mag < 0 {
		mag = -mag
	}
	n := int(math.Round(float64(mag) / float64(maxAbs) * float64(halfW)))
	if delta != 0 && n == 0 {
		n = 1
	}
	if delta < 0 {
		return t.Healthy.Render(strings.Repeat("━", n))
	}
	if delta > 0 {
		return t.SevCritical.Render(strings.Repeat("━", n))
	}
	return t.Dim.Render("·")
}
