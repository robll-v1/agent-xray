package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const (
	auditHeaderLines = 2 // row 0: frameless pane header, row 1: blank breathing line
	maxHotspotRows   = 12
)

type auditItemKind int

const (
	auditItemHotspot auditItemKind = iota
	auditItemFinding
)

type auditItemRange struct {
	itemIdx    int // unified selectable index: [0..H-1] hotspots, [H..H+F-1] findings
	kind       auditItemKind
	hotspotIdx int
	findingIdx int
	startLine  int // inclusive virtual line index inside auditDoc
	endLine    int // exclusive virtual line index inside auditDoc
}

type auditDoc struct {
	lines        []string
	items        []auditItemRange
	hotspots     []hotspotRow
	findings     []ir.DiagnosticFinding
	hotspotCount int
	findingCount int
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

func sortedFindings(findings []ir.DiagnosticFinding) []ir.DiagnosticFinding {
	out := make([]ir.DiagnosticFinding, len(findings))
	copy(out, findings)
	sort.SliceStable(out, func(i, j int) bool {
		return severityRank(out[i].Severity) < severityRank(out[j].Severity)
	})
	return out
}

// buildAuditDoc builds the unified scrollable virtual viewport for Tab 3 (热点 / Hotspots):
// 1) pprof 风格热点排行 (m toggles Time <-> Bytes, Enter jumps to sample span in Timeline + Inspector)
// 2) 诊断发现 (Findings, Enter jumps to offending span in Timeline + Inspector)
// 3) 规则覆盖 (Rule Coverage Matrix — honest ran / partial / skipped).
func (m *Model) buildAuditDoc(sess *ir.TraceSession, contentW int) auditDoc {
	if sess == nil {
		return auditDoc{}
	}
	profile := buildHotspotProfile(sess, m.hotspotMetric, maxHotspotRows)
	findings := sortedFindings(sess.Findings)
	ruleStatuses := effectiveRuleStatuses(sess)

	totalSelectable := len(profile.rows) + len(findings)
	selIdx := 0
	if totalSelectable > 0 {
		selIdx = clampInt(m.auditCursor, 0, totalSelectable-1)
	}

	doc := auditDoc{
		lines:        make([]string, 0, len(profile.rows)+len(findings)*4+len(ruleStatuses)+18),
		items:        make([]auditItemRange, 0, totalSelectable),
		hotspots:     profile.rows,
		findings:     findings,
		hotspotCount: len(profile.rows),
		findingCount: len(findings),
	}

	// =========================================================================
	// Section 1: pprof 风格热点排行 (Hotspots — m toggles Time <-> Bytes)
	// =========================================================================
	modeChip := m.theme.LaneFresh.Render(m.hotspotMetric.label(m.isZH()))
	hotHdr := m.theme.FooterKey.Render(m.tr("热点排行", "pprof Hotspots")) + "  " +
		modeChip + "  " +
		m.theme.FooterDesc.Render(m.tr("m 切换耗时/体积 · enter 跳转时间轴", "m toggle time/bytes · enter jump"))
	doc.lines = append(doc.lines, padRight(hotHdr, contentW))
	doc.lines = append(doc.lines, "")

	if !profile.measured || len(profile.rows) == 0 {
		if m.hotspotMetric == HotspotTime {
			doc.lines = append(doc.lines, "  "+m.theme.Muted.Render(m.tr(
				"当前会话未记录有效耗时遥测（按 m 切换按输出体积排行）。",
				"No duration telemetry recorded (press m to inspect Output Bytes hotspots).",
			)))
		} else {
			doc.lines = append(doc.lines, "  "+m.theme.Muted.Render(m.tr(
				"当前会话未记录工具输出体积遥测（按 m 切换按耗时排行）。",
				"No tool output byte telemetry recorded (press m to inspect Time hotspots).",
			)))
		}
	} else {
		// Responsive tabular pprof columns:
		// cursor(2) + flat(9) + flat%(7) + sum%(7) + cum(9) + cnt(5) + bar(barW) + frame(rem)
		const (
			flatW = 10
			pctW  = 6
			sumW  = 6
			cumW  = 10
			cntW  = 4
		)
		showSum := contentW >= 86
		showCum := contentW >= 72
		barW := 0
		if contentW >= 96 {
			barW = clampInt(contentW/7, 8, 18)
		} else if contentW >= 78 {
			barW = 8
		}

		// Header line.
		var hh strings.Builder
		hh.WriteString("  ")
		hh.WriteString(padLeft(m.tr("独占(flat)", "FLAT"), flatW))
		hh.WriteString("  ")
		hh.WriteString(padLeft(m.tr("占比", "FLAT%"), pctW))
		if showSum {
			hh.WriteString("  ")
			hh.WriteString(padLeft(m.tr("累计", "SUM%"), sumW))
		}
		if showCum {
			hh.WriteString("  ")
			hh.WriteString(padLeft(m.tr("含子(cum)", "CUM"), cumW))
		}
		hh.WriteString("  ")
		hh.WriteString(padLeft(m.tr("次数", "CNT"), cntW))
		if barW > 0 {
			hh.WriteString("  ")
			hh.WriteString(padRight(m.tr("比例", "RATIO"), barW))
		}
		hh.WriteString("  ")
		hh.WriteString(m.tr("调用帧", "FRAME"))
		doc.lines = append(doc.lines, m.theme.Dim.Render(padRight(hh.String(), contentW)))

		maxFlat := profile.rows[0].flat
		if maxFlat <= 0 {
			maxFlat = 1
		}

		for i, hr := range profile.rows {
			startLine := len(doc.lines)
			itemIdx := i
			selected := totalSelectable > 0 && itemIdx == selIdx
			bg := ColorSelectBg
			spBg := withRowBg(lipgloss.NewStyle(), bg, selected)

			var cursor string
			if selected {
				cursor = withRowBg(m.theme.Primary, bg, true).Render("▸") + spBg.Render(" ")
			} else {
				cursor = "  "
			}

			flatVal := hr.flat
			cumVal := hr.cum
			var flatStr, cumStr string
			if m.hotspotMetric == HotspotBytes {
				flatStr = FormatBytes(&flatVal)
				cumStr = FormatBytes(&cumVal)
			} else {
				flatStr = FormatDuration(&flatVal)
				cumStr = FormatDuration(&cumVal)
			}
			fp := hr.flatPct
			sp := hr.sumPct
			flatPctStr := FormatPercent(&fp)
			sumPctStr := FormatPercent(&sp)
			cntStr := fmt.Sprintf("%dx", hr.count)

			flatStyle := withRowBg(m.theme.KPIValue, bg, selected)
			if selected {
				flatStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
			}
			pctStyle := withRowBg(m.theme.Text, bg, selected)
			if hr.flatPct >= 0.40 {
				pctStyle = withRowBg(m.theme.SevWarning, bg, selected)
			}
			mutedStyle := withRowBg(m.theme.Muted, bg, selected)
			dimStyle := withRowBg(m.theme.Dim, bg, selected)
			tagStyle := withRowBg(lipgloss.NewStyle().Foreground(hr.color), bg, selected)

			var row strings.Builder
			row.WriteString(cursor)
			row.WriteString(flatStyle.Render(padLeft(flatStr, flatW)))
			row.WriteString(spBg.Render("  "))
			row.WriteString(pctStyle.Render(padLeft(flatPctStr, pctW)))
			if showSum {
				row.WriteString(spBg.Render("  "))
				row.WriteString(dimStyle.Render(padLeft(sumPctStr, sumW)))
			}
			if showCum {
				row.WriteString(spBg.Render("  "))
				row.WriteString(mutedStyle.Render(padLeft(cumStr, cumW)))
			}
			row.WriteString(spBg.Render("  "))
			row.WriteString(mutedStyle.Render(padLeft(cntStr, cntW)))

			if barW > 0 {
				row.WriteString(spBg.Render("  "))
				fill := int(float64(hr.flat) / float64(maxFlat) * float64(barW))
				if fill < 1 && hr.flat > 0 {
					fill = 1
				}
				if fill > barW {
					fill = barW
				}
				row.WriteString(tagStyle.Render(strings.Repeat("━", fill)))
				if remBar := barW - fill; remBar > 0 {
					row.WriteString(spBg.Render(strings.Repeat(" ", remBar)))
				}
			}

			row.WriteString(spBg.Render("  "))
			row.WriteString(tagStyle.Render(padRight(hr.kindTag, 3)))
			row.WriteString(spBg.Render(" "))

			usedW := visualWidth(row.String())
			frameBudget := maxInt(4, contentW-usedW)
			frameStyle := m.theme.Text
			if selected {
				frameStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
			}
			row.WriteString(frameStyle.Render(padRight(truncateVisual(hr.frameLabel, frameBudget), frameBudget)))

			lineStr := row.String()
			if w := visualWidth(lineStr); w < contentW {
				lineStr += spBg.Render(strings.Repeat(" ", contentW-w))
			}
			doc.lines = append(doc.lines, padRight(lineStr, contentW))
			doc.items = append(doc.items, auditItemRange{
				itemIdx:    itemIdx,
				kind:       auditItemHotspot,
				hotspotIdx: i,
				findingIdx: -1,
				startLine:  startLine,
				endLine:    len(doc.lines),
			})
		}
	}

	// Generous breathing whitespace before Section 2.
	doc.lines = append(doc.lines, "")
	doc.lines = append(doc.lines, "")

	// =========================================================================
	// Section 2: 诊断发现 (Findings)
	// =========================================================================
	findingsHdr := m.theme.FooterKey.Render(fmt.Sprintf("%s (%d)", m.tr("诊断发现", "Findings"), len(findings))) + "  " +
		m.theme.FooterDesc.Render(m.tr("j/k 移动 · enter 跳转详情", "j/k nav · enter inspect"))
	doc.lines = append(doc.lines, padRight(findingsHdr, contentW))
	doc.lines = append(doc.lines, "")

	if len(findings) == 0 {
		doc.lines = append(doc.lines, "  "+m.theme.Healthy.Render("✓ ")+m.theme.Muted.Render(m.tr(
			"已执行规则未检出异常（请核对下方规则覆盖）。",
			"No findings triggered by evaluated rules (check Rule Coverage below).",
		)))
	} else {
		wrapW := maxInt(12, contentW-6)
		for i, f := range findings {
			startLine := len(doc.lines)
			itemIdx := len(profile.rows) + i
			selected := totalSelectable > 0 && itemIdx == selIdx
			bg := ColorSelectBg
			spBg := withRowBg(lipgloss.NewStyle(), bg, selected)

			var cursor string
			if selected {
				cursor = withRowBg(m.theme.Primary, bg, true).Render("▸")
			} else {
				cursor = " "
			}
			sev := m.theme.severityGlyphWithBg(f.Severity, bg, selected)

			shortName := ruleShortName(f.RuleID, m.isZH())
			idTag := "(" + string(f.RuleID) + ")"
			titleStr := cleanSingleLine(f.Title)

			waste := formatWasteInline(f.WasteEstimate)
			evStr := ""
			if len(f.EvidenceRoundIndices) > 0 {
				evStr = fmt.Sprintf("R%d", f.EvidenceRoundIndices[0]+1)
				if len(f.EvidenceRoundIndices) > 1 {
					evStr += fmt.Sprintf("+%d", len(f.EvidenceRoundIndices)-1)
				}
			} else if len(f.EvidenceSpanIDs) > 0 {
				if m.isZH() {
					evStr = fmt.Sprintf("%d条", len(f.EvidenceSpanIDs))
				} else {
					evStr = fmt.Sprintf("%d spans", len(f.EvidenceSpanIDs))
				}
			}

			var rightParts []string
			if waste != "" {
				rightParts = append(rightParts, withRowBg(m.theme.LaneCacheBreak, bg, selected).Render(waste))
			}
			if evStr != "" {
				rightParts = append(rightParts, withRowBg(m.theme.Muted, bg, selected).Render(evStr))
			}
			right := strings.Join(rightParts, spBg.Render("  "))
			rightW := visualWidth(right)

			nameStyle := m.theme.Text
			if selected {
				nameStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
			}
			idStyle := withRowBg(m.theme.Muted, bg, selected)
			titleStyle := withRowBg(m.theme.Text, bg, selected)
			if selected {
				titleStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
			}

			leadPrefix := cursor + spBg.Render(" ") + sev + spBg.Render(" ")
			ruleBlock := nameStyle.Render(shortName) + spBg.Render(" ") + idStyle.Render(idTag)
			minLeft := visualWidth(leadPrefix) + visualWidth(ruleBlock) + 1

			var rowStr string
			if right != "" && contentW-rightW-2 >= minLeft {
				leftBudget := maxInt(minLeft, contentW-rightW-2)
				remForTitle := leftBudget - visualWidth(leadPrefix) - visualWidth(ruleBlock)
				leftPart := leadPrefix + ruleBlock
				if remForTitle >= 4 && titleStr != "" {
					titleTrunc := truncateVisual(titleStr, remForTitle-2)
					leftPart += spBg.Render("  ") + titleStyle.Render(titleTrunc)
				}
				padGap := maxInt(2, contentW-visualWidth(leftPart)-rightW)
				rowStr = leftPart + spBg.Render(strings.Repeat(" ", padGap)) + right
			} else {
				leftPart := leadPrefix + ruleBlock
				remForTitle := contentW - visualWidth(leftPart)
				if remForTitle >= 4 && titleStr != "" {
					leftPart += spBg.Render("  ") + titleStyle.Render(truncateVisual(titleStr, remForTitle-2))
				}
				if w := visualWidth(leftPart); w < contentW {
					leftPart += spBg.Render(strings.Repeat(" ", contentW-w))
				}
				rowStr = leftPart
			}
			doc.lines = append(doc.lines, padRight(rowStr, contentW))

			if selected {
				if right != "" && contentW-rightW-2 < minLeft {
					var plainRight []string
					if waste != "" {
						plainRight = append(plainRight, m.theme.LaneCacheBreak.Render(waste))
					}
					if evStr != "" {
						plainRight = append(plainRight, m.theme.Muted.Render(evStr))
					}
					doc.lines = append(doc.lines, padRight("    "+strings.Join(plainRight, "  "), contentW))
				}
				if strings.TrimSpace(f.Summary) != "" {
					for _, wl := range wrapVisualLines(f.Summary, wrapW, 3) {
						doc.lines = append(doc.lines, padRight("    "+m.theme.Muted.Render(wl), contentW))
					}
				}
				hint := strings.TrimSpace(f.RemediationHint)
				if hint == "" {
					hint = m.tr("按 enter 跳转到对应时间轴区间并打开详情。", "Press enter to inspect the offending span in Timeline.")
				}
				wrappedHint := wrapVisualLines(hint, maxInt(10, wrapW-2), 3)
				for wi, wl := range wrappedHint {
					if wi == 0 {
						doc.lines = append(doc.lines, padRight("    "+m.theme.LaneFresh.Render("→ ")+m.theme.Text.Render(wl), contentW))
					} else {
						doc.lines = append(doc.lines, padRight("      "+m.theme.Text.Render(wl), contentW))
					}
				}
			}

			doc.items = append(doc.items, auditItemRange{
				itemIdx:    itemIdx,
				kind:       auditItemFinding,
				hotspotIdx: -1,
				findingIdx: i,
				startLine:  startLine,
				endLine:    len(doc.lines),
			})
		}
	}

	// Generous breathing whitespace before Section 3.
	doc.lines = append(doc.lines, "")
	doc.lines = append(doc.lines, "")

	// =========================================================================
	// Section 3: 规则覆盖矩阵 (Rule Coverage)
	// =========================================================================
	doc.lines = append(doc.lines, m.renderRuleCoverageSection(ruleStatuses, contentW)...)

	return doc
}

func (m *Model) scrollAudit(delta int, isPageOrWheel bool, contentW, paneH int) {
	if m.currentSession == nil {
		return
	}
	availH := maxInt(1, paneH-auditHeaderLines)
	doc := m.buildAuditDoc(m.currentSession, contentW)
	maxScroll := maxInt(0, len(doc.lines)-availH)

	if isPageOrWheel {
		m.auditScroll = clampInt(m.auditScroll+delta, 0, maxScroll)
		return
	}

	if delta > 0 {
		if len(doc.items) > 0 && m.auditCursor < len(doc.items)-1 {
			curRange := doc.items[clampInt(m.auditCursor, 0, len(doc.items)-1)]
			if m.auditScroll <= curRange.endLine {
				m.auditCursor++
				doc = m.buildAuditDoc(m.currentSession, contentW)
				maxScroll = maxInt(0, len(doc.lines)-availH)
				nr := doc.items[clampInt(m.auditCursor, 0, len(doc.items)-1)]
				if nr.endLine > m.auditScroll+availH {
					m.auditScroll = clampInt(nr.endLine-availH, 0, maxScroll)
				}
				if nr.startLine < m.auditScroll {
					m.auditScroll = clampInt(nr.startLine, 0, maxScroll)
				}
				return
			}
		}
		m.auditScroll = clampInt(m.auditScroll+delta, 0, maxScroll)
		return
	}

	if delta < 0 {
		if len(doc.items) > 0 {
			curIdx := clampInt(m.auditCursor, 0, len(doc.items)-1)
			curRange := doc.items[curIdx]
			if m.auditScroll > curRange.startLine {
				m.auditScroll = clampInt(m.auditScroll+delta, 0, maxScroll)
				return
			}
			if m.auditCursor > 0 {
				m.auditCursor--
				doc = m.buildAuditDoc(m.currentSession, contentW)
				maxScroll = maxInt(0, len(doc.lines)-availH)
				nr := doc.items[clampInt(m.auditCursor, 0, len(doc.items)-1)]
				if nr.startLine < m.auditScroll {
					m.auditScroll = clampInt(nr.startLine, 0, maxScroll)
				}
				return
			}
		}
		m.auditScroll = clampInt(m.auditScroll+delta, 0, maxScroll)
	}
}

func (m *Model) jumpAuditEdge(toBottom bool, contentW, paneH int) {
	if m.currentSession == nil {
		return
	}
	availH := maxInt(1, paneH-auditHeaderLines)
	doc := m.buildAuditDoc(m.currentSession, contentW)
	if toBottom {
		if len(doc.items) > 0 {
			m.auditCursor = len(doc.items) - 1
			doc = m.buildAuditDoc(m.currentSession, contentW)
		}
		m.auditScroll = maxInt(0, len(doc.lines)-availH)
		return
	}
	m.auditCursor = 0
	m.auditScroll = 0
}

func (m *Model) renderAuditView(width, height int) string {
	padH := panePadH(width)
	contentW := paneContentWidth(width)
	availH := maxInt(1, height-auditHeaderLines)
	title := m.tr("热点与体检", "Hotspots & Audit")

	if m.currentSession == nil {
		msg := m.tr("按 Esc 返回会话列表，选择一个会话查看 pprof 热点与体检。", "Press Esc to return to Sessions and inspect pprof Hotspots & Audit.")
		if m.loadingSessions {
			msg = m.tr("正在扫描本机日志…", "Scanning local agent logs…")
		} else if m.loadingSessionID != "" {
			msg = m.tr("正在解析…", "Loading session…")
		}
		return m.theme.renderFramelessPane(title, "", []string{m.theme.Muted.Render(msg)}, width, height, padH, m.focus == FocusMain)
	}

	sess := m.currentSession
	ruleStatuses := effectiveRuleStatuses(sess)
	skippedCount := 0
	for _, rs := range ruleStatuses {
		if rs.Status == ir.RuleStatusSkippedCoverageGap {
			skippedCount++
		}
	}

	doc := m.buildAuditDoc(sess, contentW)
	if len(doc.items) > 0 {
		m.auditCursor = clampInt(m.auditCursor, 0, len(doc.items)-1)
	} else {
		m.auditCursor = 0
	}

	maxScroll := maxInt(0, len(doc.lines)-availH)
	m.auditScroll = clampInt(m.auditScroll, 0, maxScroll)
	viewLines := doc.lines[m.auditScroll:minInt(len(doc.lines), m.auditScroll+availH)]

	var meta string
	if m.isZH() {
		meta = m.theme.Muted.Render(fmt.Sprintf("%s · %d 热点 · %d 发现 · %d 跳过 · %d/%d",
			m.hotspotMetric.shortLabel(true), doc.hotspotCount, len(sess.Findings), skippedCount, m.auditScroll+1, maxInt(1, len(doc.lines))))
	} else {
		meta = m.theme.Muted.Render(fmt.Sprintf("%s · %d hot · %d findings · %d skipped · %d/%d",
			m.hotspotMetric.shortLabel(false), doc.hotspotCount, len(sess.Findings), skippedCount, m.auditScroll+1, maxInt(1, len(doc.lines))))
	}
	return m.theme.renderFramelessPane(title, meta, viewLines, width, height, padH, m.focus == FocusMain)
}

func (m *Model) renderRuleCoverageSection(statuses []ir.RuleEvaluationStatus, width int) []string {
	ranCount := 0
	skipCount := 0
	for _, rs := range statuses {
		switch rs.Status {
		case ir.RuleStatusRan:
			ranCount++
		case ir.RuleStatusSkippedCoverageGap:
			skipCount++
		}
	}

	lines := make([]string, 0, len(statuses)+4)
	summary := fmt.Sprintf(m.tr("已执行 %d · 跳过 %d", "ran %d · skipped %d"), ranCount, skipCount)
	hdr := m.theme.FooterKey.Render(m.tr("规则覆盖", "Rule Coverage")) + "  " + m.theme.FooterDesc.Render(summary)
	lines = append(lines, padRight(hdr, width))
	lines = append(lines, "")

	var ranRules []ir.RuleEvaluationStatus
	var gapRules []ir.RuleEvaluationStatus
	for _, rs := range statuses {
		if rs.Status == ir.RuleStatusRan {
			ranRules = append(ranRules, rs)
		} else {
			gapRules = append(gapRules, rs)
		}
	}

	if width >= 78 && len(ranRules) >= 2 {
		colGap := 3
		colW := (width - colGap) / 2
		formatRanCell := func(rs ir.RuleEvaluationStatus) string {
			glyph := m.theme.Healthy.Render("✓")
			var countStr string
			if rs.FindingCount > 0 {
				countStr = m.theme.SevWarning.Render(fmt.Sprintf("%d", rs.FindingCount))
			} else {
				countStr = m.theme.Dim.Render("0")
			}
			countW := visualWidth(countStr)
			nameBudget := maxInt(8, colW-4-countW)
			var label string
			if m.isZH() {
				short := ruleShortName(rs.RuleID, true)
				idParen := "(" + string(rs.RuleID) + ")"
				if visualWidth(short)+1+visualWidth(idParen) <= nameBudget {
					label = m.theme.Text.Render(short) + " " + m.theme.Dim.Render(idParen)
				} else {
					label = m.theme.Text.Render(truncateVisual(short, nameBudget))
				}
			} else {
				label = m.theme.Text.Render(truncateVisual(string(rs.RuleID), nameBudget))
			}
			left := "  " + glyph + " " + label
			gap := maxInt(1, colW-visualWidth(left)-countW)
			return padRight(left+strings.Repeat(" ", gap)+countStr, colW)
		}

		for i := 0; i < len(ranRules); i += 2 {
			leftCell := formatRanCell(ranRules[i])
			if i+1 < len(ranRules) {
				rightCell := formatRanCell(ranRules[i+1])
				lines = append(lines, padRight(leftCell+strings.Repeat(" ", colGap)+rightCell, width))
			} else {
				lines = append(lines, padRight(leftCell, width))
			}
		}
	} else {
		for _, rs := range ranRules {
			glyph := m.theme.Healthy.Render("✓")
			var detail string
			if rs.FindingCount > 0 {
				detail = m.theme.SevWarning.Render(fmt.Sprintf(m.tr("%d 发现", "%d found"), rs.FindingCount))
			} else {
				detail = m.theme.Dim.Render("0")
			}
			detailW := visualWidth(detail)
			labelBudget := maxInt(10, width-6-detailW)
			label := truncateVisual(ruleDisplayName(rs.RuleID, m.isZH()), labelBudget)
			left := "  " + glyph + " " + m.theme.Text.Render(label)
			gap := maxInt(1, width-visualWidth(left)-detailW)
			lines = append(lines, padRight(left+strings.Repeat(" ", gap)+detail, width))
		}
	}

	for _, rs := range gapRules {
		var glyph, statusTag, detail string
		switch rs.Status {
		case ir.RuleStatusPartialCoverage:
			glyph = m.theme.SevWarning.Render("!")
			statusTag = m.theme.SevWarning.Render(m.tr("部分", "partial"))
			if gapText := joinGapCodes(rs.MissingGaps); gapText != "" {
				detail = m.theme.Muted.Render(fmt.Sprintf("%d · %s", rs.FindingCount, gapText))
			} else {
				detail = m.theme.Muted.Render(fmt.Sprintf("%d", rs.FindingCount))
			}
		case ir.RuleStatusSkippedCoverageGap:
			glyph = m.theme.SevCritical.Render("×")
			statusTag = m.theme.SevCritical.Render(m.tr("已跳过", "skipped"))
			gapText := joinGapCodes(rs.MissingGaps)
			if gapText == "" {
				gapText = m.tr("缺少遥测", "missing telemetry")
			}
			detail = m.theme.Muted.Render(gapText)
		default:
			glyph = m.theme.LaneUnknown.Render("·")
			statusTag = m.theme.Muted.Render(m.tr("未知", "unknown"))
			detail = m.theme.Dim.Render("—")
		}
		short := ruleShortName(rs.RuleID, m.isZH())
		idParen := "(" + string(rs.RuleID) + ")"
		row := "  " + glyph + " " + m.theme.Text.Render(short) + " " + m.theme.Dim.Render(idParen) + "  " + statusTag + " · " + detail
		lines = append(lines, padRight(row, width))
	}

	return lines
}

func effectiveRuleStatuses(sess *ir.TraceSession) []ir.RuleEvaluationStatus {
	if sess == nil {
		return nil
	}
	if len(sess.RuleStatuses) > 0 {
		return sess.RuleStatuses
	}
	counts := make(map[ir.DiagnosticRuleID]int, len(sess.Findings))
	for _, f := range sess.Findings {
		counts[f.RuleID]++
	}
	all := ir.AllDiagnosticRules()
	out := make([]ir.RuleEvaluationStatus, 0, len(all))
	for _, id := range all {
		out = append(out, ir.RuleEvaluationStatus{
			RuleID:       id,
			Status:       ir.RuleStatusRan,
			FindingCount: counts[id],
		})
	}
	return out
}

func joinGapCodes(gaps []ir.CoverageGapCode) string {
	if len(gaps) == 0 {
		return ""
	}
	parts := make([]string, len(gaps))
	for i, g := range gaps {
		parts[i] = string(g)
	}
	return strings.Join(parts, ", ")
}

func formatWasteInline(w *ir.WasteEstimate) string {
	if w == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	isEst := w.Basis == ir.WasteByteEstimated
	if w.WastedTokens != nil {
		parts = append(parts, FormatTokensQualified(w.WastedTokens, false, isEst)+" tok")
	}
	if w.WastedBytes != nil {
		parts = append(parts, FormatBytes(w.WastedBytes))
	}
	if w.WastedMs != nil {
		parts = append(parts, FormatDuration(w.WastedMs))
	}
	return strings.Join(parts, " · ")
}
