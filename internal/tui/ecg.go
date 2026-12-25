package tui

import (
	"fmt"
	"math"
	"strings"

	"agent-xray/internal/ir"
)

const ecgHeaderLines = 2 // row 0: frameless pane header, row 1: blank breathing line

type ecgPlotGeom struct {
	hasChart    bool
	pinRowY     int
	chartStartY int
	chartEndY   int // exclusive
	axisRowY    int
	yAxisW      int
	rightTagW   int
	plotW       int
	colW        int
	chartRows   int
	startIdx    int
	endIdx      int
}

func (m *Model) computeECGPlotGeom(sess *ir.TraceSession, contentW, paneH int) ecgPlotGeom {
	if sess == nil || len(sess.Rounds) == 0 {
		return ecgPlotGeom{}
	}
	rounds := sess.Rounds
	topOffset := ecgHeaderLines

	remainingH := paneH - topOffset
	gapFootnoteH := 0
	if len(sess.CoverageGaps) > 0 {
		gapFootnoteH = 1
	}

	ledgerMinH := 0
	if remainingH >= 16 {
		ledgerMinH = minInt(maxInt(5, remainingH/3), 9)
	} else if remainingH >= 11 {
		ledgerMinH = 3
	}
	// Chart overhead below/above bars:
	// pin row (1) + baseline axis (1) + blank (1) + selected summary (1) + legend (1) + gapFootnoteH.
	overhead := 5 + gapFootnoteH
	chartRows := remainingH - ledgerMinH - overhead
	if chartRows < 4 {
		chartRows = clampInt(remainingH-4-gapFootnoteH, 2, 6)
	}
	if chartRows > 13 {
		chartRows = 13
	}
	if chartRows < 1 {
		chartRows = 1
	}

	yAxisW := 8 // e.g. "200.0K  " (6-char right-aligned tick + 2 breathing spaces)
	rightTagW := 6
	plotW := contentW - yAxisW - rightTagW
	if plotW < 10 {
		rightTagW = 0
		plotW = maxInt(4, contentW-yAxisW)
	}

	colW := 1
	if len(rounds)*2 <= plotW {
		colW = 2
	}
	maxVisibleRounds := maxInt(1, plotW/colW)
	selIdx := clampInt(m.ecgSelectedRoundIdx, 0, len(rounds)-1)
	startIdx := 0
	if len(rounds) > maxVisibleRounds {
		startIdx = selIdx - maxVisibleRounds/2
		startIdx = clampInt(startIdx, 0, len(rounds)-maxVisibleRounds)
	}
	endIdx := minInt(len(rounds), startIdx+maxVisibleRounds)

	return ecgPlotGeom{
		hasChart:    true,
		pinRowY:     topOffset,
		chartStartY: topOffset + 1,
		chartEndY:   topOffset + 1 + chartRows,
		axisRowY:    topOffset + 1 + chartRows,
		yAxisW:      yAxisW,
		rightTagW:   rightTagW,
		plotW:       plotW,
		colW:        colW,
		chartRows:   chartRows,
		startIdx:    startIdx,
		endIdx:      endIdx,
	}
}

func (m *Model) renderECGView(width, height int) string {
	padH := panePadH(width)
	contentW := paneContentWidth(width)
	title := m.tr("上下文心电图", "Context ECG")

	if m.currentSession == nil {
		msg := m.tr("在左侧会话列表选择一个会话以查看上下文心电图。", "Select a session in Explorer to inspect its Context ECG.")
		if m.loadingSessions {
			msg = m.tr("正在扫描本机日志…", "Scanning local agent logs…")
		} else if m.loadingSessionID != "" {
			msg = m.tr("正在解析…", "Loading session…")
		}
		return m.theme.renderFramelessPane(title, "", []string{m.theme.Muted.Render(msg)}, width, height, padH, m.focus == FocusMain)
	}

	sess := m.currentSession
	availBodyH := maxInt(1, height-ecgHeaderLines)
	lines := make([]string, 0, availBodyH)

	rounds := sess.Rounds
	if len(rounds) == 0 {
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

	compByRound := make(map[int]ir.CompactionMarker, len(sess.Compactions))
	for _, c := range sess.Compactions {
		compByRound[c.RoundIndex] = c
	}
	breakByRound := make(map[int]ir.CacheBreakMarker, len(sess.CacheBreaks))
	for _, b := range sess.CacheBreaks {
		breakByRound[b.RoundIndex] = b
	}

	// Determine Y-axis scale (max of PeakContext and WindowLimit, fallback 100K).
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
	yMax := maxOcc
	if windowLimit > yMax {
		yMax = windowLimit
	}
	if yMax <= 0 {
		yMax = 100_000
	} else if windowLimit == 0 {
		yMax = int64(float64(yMax) * 1.08)
	}

	visRounds := rounds[geom.startIdx:geom.endIdx]

	row100 := -1
	row75 := -1
	if windowLimit > 0 {
		row100 = valueToPlotRow(windowLimit, yMax, geom.chartRows)
		row75 = valueToPlotRow(int64(float64(windowLimit)*0.75), yMax, geom.chartRows)
	}

	// Pin row above the chart: crisp ↓ (compaction) and × (cache break) markers.
	var pinRow strings.Builder
	pinRow.WriteString(strings.Repeat(" ", geom.yAxisW))
	for _, r := range visRounds {
		_, hasComp := compByRound[r.RoundIndex]
		if !hasComp && r.CompactionMarkerID != "" {
			hasComp = true
		}
		_, hasBreak := breakByRound[r.RoundIndex]
		if !hasBreak && r.CacheBreakMarkerID != "" {
			hasBreak = true
		}
		pinRow.WriteString(ecgPinCell(hasComp, hasBreak, geom.colW, m.theme))
	}
	lines = append(lines, padRight(pinRow.String(), contentW))

	// Render ultra-clean stacked ECG rows top-to-bottom (zero grid cage / dash noise).
	midRow := geom.chartRows / 2
	for row := 0; row < geom.chartRows; row++ {
		var tickLabel string
		if row == 0 || (geom.chartRows >= 4 && row == midRow) {
			rowVal := int64(float64(yMax) * float64(geom.chartRows-row) / float64(geom.chartRows))
			tickLabel = m.theme.Muted.Render(padLeft(FormatTokens(&rowVal), geom.yAxisW-2)) + "  "
		} else {
			tickLabel = strings.Repeat(" ", geom.yAxisW)
		}

		var sb strings.Builder
		sb.WriteString(tickLabel)

		for i, r := range visRounds {
			absIdx := geom.startIdx + i
			isSelected := absIdx == m.ecgSelectedRoundIdx
			glyph := ecgCellGlyph(r, row, geom.chartRows, yMax, isSelected, m.theme)
			for rep := 0; rep < geom.colW; rep++ {
				sb.WriteString(glyph)
			}
		}

		usedPlotCols := len(visRounds) * geom.colW
		if usedPlotCols < geom.plotW {
			sb.WriteString(strings.Repeat(" ", geom.plotW-usedPlotCols))
		}

		// Quiet right-edge threshold micro-labels only (no horizontal dash clutter).
		if geom.rightTagW > 0 {
			if row == row100 {
				sb.WriteString("  " + m.theme.LaneError.Render("100%"))
			} else if row == row75 && row75 != row100 {
				sb.WriteString("  " + m.theme.BannerWarn.Render("75%"))
			}
		}

		lines = append(lines, padRight(sb.String(), contentW))
	}

	// Single ultra-faint baseline '─' + bright cursor pointer '▴'.
	var axisRow strings.Builder
	axisRow.WriteString(m.theme.Muted.Render(padLeft("0", geom.yAxisW-2)) + "  ")
	for i := range visRounds {
		absIdx := geom.startIdx + i
		if absIdx == m.ecgSelectedRoundIdx {
			axisRow.WriteString(m.theme.Primary.Render("▴"))
			if geom.colW > 1 {
				axisRow.WriteString(m.theme.Hairline.Render(strings.Repeat("─", geom.colW-1)))
			}
		} else {
			axisRow.WriteString(m.theme.Hairline.Render(strings.Repeat("─", geom.colW)))
		}
	}
	rangeTag := fmt.Sprintf("  R%d–R%d/%d", visRounds[0].RoundIndex+1, visRounds[len(visRounds)-1].RoundIndex+1, len(rounds))
	if geom.startIdx > 0 {
		rangeTag = " ‹" + rangeTag
	}
	if geom.endIdx < len(rounds) {
		rangeTag += " ›"
	}
	axisRow.WriteString(m.theme.Muted.Render(rangeTag))
	lines = append(lines, padRight(axisRow.String(), contentW))

	// Breathing blank line before selected round summary.
	if availBodyH-len(lines) >= 3 {
		lines = append(lines, "")
	}

	// Crisp 1-line selected round summary.
	sel := rounds[m.ecgSelectedRoundIdx]
	occStr := FormatTokensQualified(sel.ContextOccupancyTokens, false, sel.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated)
	_, selHasComp := compByRound[sel.RoundIndex]
	if !selHasComp && sel.CompactionMarkerID != "" {
		selHasComp = true
	}
	_, selHasBreak := breakByRound[sel.RoundIndex]
	if !selHasBreak && sel.CacheBreakMarkerID != "" {
		selHasBreak = true
	}

	var detailParts []string
	detailParts = append(detailParts,
		m.theme.Primary.Render(fmt.Sprintf("R%d", sel.RoundIndex+1))+" "+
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

	// Quiet minimalist legend row.
	var legend string
	if m.isZH() {
		legend = m.theme.LaneCacheRead.Render("█") + m.theme.Muted.Render(" 缓读  ") +
			m.theme.LaneCacheWrite.Render("▓") + m.theme.Muted.Render(" 缓写  ") +
			m.theme.LaneFresh.Render("░") + m.theme.Muted.Render(" 新鲜  ") +
			m.theme.LaneEstimated.Render("▒") + m.theme.Muted.Render(" 估算  ") +
			m.theme.LaneCompaction.Render("↓") + m.theme.Muted.Render(" 压缩  ") +
			m.theme.LaneCacheBreak.Render("×") + m.theme.Muted.Render(" 断裂")
	} else {
		legend = m.theme.LaneCacheRead.Render("█") + m.theme.Muted.Render(" read  ") +
			m.theme.LaneCacheWrite.Render("▓") + m.theme.Muted.Render(" write  ") +
			m.theme.LaneFresh.Render("░") + m.theme.Muted.Render(" fresh  ") +
			m.theme.LaneEstimated.Render("▒") + m.theme.Muted.Render(" est  ") +
			m.theme.LaneCompaction.Render("↓") + m.theme.Muted.Render(" compact  ") +
			m.theme.LaneCacheBreak.Render("×") + m.theme.Muted.Render(" break")
	}
	lines = append(lines, padRight(legend, contentW))

	// Quiet muted footnote for coverage gaps (ZERO yellow banner bar!).
	if len(sess.CoverageGaps) > 0 {
		footnote := formatCoverageGapBannerLocalized(sess.CoverageGaps, m.isZH())
		lines = append(lines, padRight(m.theme.BannerWarn.Render(footnote), contentW))
	}

	// Breathing blank line + minimalist Compaction & Cache Break ledger.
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
	if len(sess.Compactions) > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d ↓", len(sess.Compactions)))
	}
	if len(sess.CacheBreaks) > 0 {
		metaParts = append(metaParts, fmt.Sprintf("%d ×", len(sess.CacheBreaks)))
	}
	meta := m.theme.Muted.Render(strings.Join(metaParts, " · "))
	return m.theme.renderFramelessPane(title, meta, lines, width, height, padH, m.focus == FocusMain)
}

// ecgPinCell renders a crisp ↓ / × pin cell guaranteed to occupy exact width colW.
func ecgPinCell(hasComp, hasBreak bool, colW int, t Theme) string {
	if colW <= 0 {
		return ""
	}
	if !hasComp && !hasBreak {
		return strings.Repeat(" ", colW)
	}
	if hasComp && hasBreak {
		if colW >= 2 {
			return padRight(t.LaneCompaction.Render("↓")+t.LaneCacheBreak.Render("×"), colW)
		}
		return padRight(t.LaneCompaction.Render("↓"), colW)
	}
	if hasComp {
		return padRight(t.LaneCompaction.Render("↓"), colW)
	}
	return padRight(t.LaneCacheBreak.Render("×"), colW)
}

func valueToPlotRow(val, yMax int64, chartRows int) int {
	if yMax <= 0 || chartRows <= 0 {
		return 0
	}
	frac := float64(val) / float64(yMax)
	if frac > 1.0 {
		frac = 1.0
	}
	if frac < 0 {
		frac = 0
	}
	row := chartRows - 1 - int(math.Round(frac*float64(chartRows-1)))
	return clampInt(row, 0, chartRows-1)
}

func ecgCellGlyph(r ir.TraceRound, row, chartRows int, yMax int64, isSelected bool, t Theme) string {
	// Empty/nil occupancy renders a subtle baseline dot only, never a fake 0 bar.
	if r.ContextOccupancyTokens == nil || r.ContextOccupancyBasis == ir.OccupancyUnavailable {
		if row == chartRows-1 {
			if isSelected {
				return t.Primary.Render("·")
			}
			return t.LaneUnknown.Render("·")
		}
		return " "
	}

	occ := *r.ContextOccupancyTokens
	if occ <= 0 {
		if row == chartRows-1 {
			return t.Dim.Render("_")
		}
		return " "
	}

	rowFromBottom := chartRows - 1 - row
	rowLo := float64(rowFromBottom) / float64(chartRows) * float64(yMax)
	rowMid := (float64(rowFromBottom) + 0.35) / float64(chartRows) * float64(yMax)

	if float64(occ) < rowMid && !(rowFromBottom == 0 && occ > 0) {
		return " "
	}

	// Runtime estimated occupancy uses hatched '▒' strictly in muted gray.
	if r.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated {
		if isSelected {
			return t.Text.Render("▒")
		}
		return t.LaneEstimated.Render("▒")
	}

	// Measured stacked disjoint lanes bottom-to-top: cache_read -> cache_write -> fresh_input -> residual.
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

	level := rowLo + (float64(yMax)/float64(chartRows))*0.5
	var glyph string
	style := t.LaneEstimated
	switch {
	case level < float64(cacheRead):
		glyph = "█"
		style = t.LaneCacheRead
	case level < float64(cacheRead+cacheWrite):
		glyph = "▓"
		style = t.LaneCacheWrite
	case level < float64(cacheRead+cacheWrite+fresh):
		glyph = "░"
		style = t.LaneFresh
	default:
		glyph = "▒"
		style = t.LaneEstimated
	}
	if isSelected {
		return style.Bold(true).Render(glyph)
	}
	return style.Render(glyph)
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

	// Compute responsive column widths before formatting rows so narrow 3-pane splits
	// (e.g. contentW=56 with Inspector open) never clip into double ellipses ("……")
	// or leave an orphaned "…" on the header row.
	typeW := 7
	rndW := 4
	ratioW := 7
	const fixedOverhead = 23 // typeW(7) + " " + rndW(4) + " " + " " + ratioW(7) + "  "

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

	// Stable sort by round index ascending.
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
