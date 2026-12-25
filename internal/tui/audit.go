package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const auditHeaderLines = 2 // row 0: frameless pane header, row 1: blank breathing line

type toolAssassin struct {
	spanID    string
	toolName  string
	target    string
	bytes     int64
	estTokens *int64
	roundIdx  *int
}

type auditFindingRange struct {
	findingIdx int
	startLine  int // inclusive virtual line index inside auditDoc
	endLine    int // exclusive virtual line index inside auditDoc
}

type auditDoc struct {
	lines         []string
	findingRanges []auditFindingRange
	findingsCount int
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

func topToolAssassins(spans []ir.TraceSpan, limit int) []toolAssassin {
	out := make([]toolAssassin, 0, 16)
	for _, sp := range spans {
		if sp.Tool == nil || sp.Tool.OutputBytes == nil || *sp.Tool.OutputBytes <= 0 {
			continue
		}
		target := sp.Tool.TargetPath
		if target == "" {
			target = sp.Tool.CommandSignature
		}
		if target == "" {
			target = sp.Label
		}
		out = append(out, toolAssassin{
			spanID:    sp.SpanID,
			toolName:  sp.Tool.ToolName,
			target:    cleanSingleLine(target),
			bytes:     *sp.Tool.OutputBytes,
			estTokens: sp.Tool.OutputEstimatedTokens,
			roundIdx:  sp.RoundIndex,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].bytes > out[j].bytes
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// buildAuditDoc builds the unified scrollable virtual line buffer containing:
// 1) 诊断发现 (Findings) with exact line ranges,
// 2) 大输出排行 (Top Tool Outputs), and
// 3) 规则覆盖 (Rule Coverage) — separated by generous whitespace.
func (m *Model) buildAuditDoc(sess *ir.TraceSession, contentW int) auditDoc {
	if sess == nil {
		return auditDoc{}
	}
	findings := sortedFindings(sess.Findings)
	assassins := topToolAssassins(sess.Spans, 10)
	ruleStatuses := effectiveRuleStatuses(sess)

	doc := auditDoc{
		lines:         make([]string, 0, len(findings)*4+len(assassins)+len(ruleStatuses)+14),
		findingRanges: make([]auditFindingRange, 0, len(findings)),
		findingsCount: len(findings),
	}

	// Section 1: 诊断发现 (Findings).
	findingsHdr := m.theme.FooterKey.Render(m.tr("诊断发现", "Findings")) + "  " +
		m.theme.FooterDesc.Render(m.tr("j/k 移动 · enter 跳转详情", "j/k nav · enter inspect"))
	doc.lines = append(doc.lines, padRight(findingsHdr, contentW))
	doc.lines = append(doc.lines, "")

	if len(findings) == 0 {
		doc.lines = append(doc.lines, "  "+m.theme.Healthy.Render("✓ ")+m.theme.Muted.Render(m.tr(
			"已执行规则未检出异常（请核对下方规则覆盖）。",
			"No findings triggered by evaluated rules (check Rule Coverage below).",
		)))
	} else {
		selIdx := clampInt(m.auditCursor, 0, len(findings)-1)
		wrapW := maxInt(12, contentW-6)

		for i, f := range findings {
			startLine := len(doc.lines)
			selected := i == selIdx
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

			// Selected finding expands with airy indentation underneath.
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
					hint = m.tr("按 enter 跳转到对应瀑布区间并打开详情。", "Press enter to inspect the offending span in Waterfall.")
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

			endLine := len(doc.lines)
			doc.findingRanges = append(doc.findingRanges, auditFindingRange{
				findingIdx: i,
				startLine:  startLine,
				endLine:    endLine,
			})
		}
	}

	// Generous breathing space before Section 2.
	doc.lines = append(doc.lines, "")
	doc.lines = append(doc.lines, "")

	// Section 2: 大输出排行 (Top Tool Outputs).
	doc.lines = append(doc.lines, m.renderAssassinsSection(assassins, contentW)...)

	// Generous breathing space before Section 3.
	doc.lines = append(doc.lines, "")
	doc.lines = append(doc.lines, "")

	// Section 3: 规则覆盖 (Rule Coverage).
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
		if len(doc.findingRanges) > 0 && m.auditCursor < len(doc.findingRanges)-1 {
			curRange := doc.findingRanges[clampInt(m.auditCursor, 0, len(doc.findingRanges)-1)]
			if m.auditScroll <= curRange.endLine {
				m.auditCursor++
				doc = m.buildAuditDoc(m.currentSession, contentW)
				maxScroll = maxInt(0, len(doc.lines)-availH)
				nr := doc.findingRanges[m.auditCursor]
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
		if len(doc.findingRanges) > 0 {
			curIdx := clampInt(m.auditCursor, 0, len(doc.findingRanges)-1)
			curRange := doc.findingRanges[curIdx]
			if m.auditScroll > curRange.startLine {
				m.auditScroll = clampInt(m.auditScroll+delta, 0, maxScroll)
				return
			}
			if m.auditCursor > 0 {
				m.auditCursor--
				doc = m.buildAuditDoc(m.currentSession, contentW)
				maxScroll = maxInt(0, len(doc.lines)-availH)
				nr := doc.findingRanges[m.auditCursor]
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
	findings := sortedFindings(m.currentSession.Findings)
	if toBottom {
		if len(findings) > 0 {
			m.auditCursor = len(findings) - 1
		}
		doc := m.buildAuditDoc(m.currentSession, contentW)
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
	title := m.tr("体检", "Audit")

	if m.currentSession == nil {
		msg := m.tr("选择一个会话以执行浪费与死循环体检。", "Select a session to run Waste & Loop Audit.")
		if m.loadingSessions {
			msg = m.tr("正在扫描本机日志…", "Scanning local agent logs…")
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

	if len(sess.Findings) > 0 {
		m.auditCursor = clampInt(m.auditCursor, 0, len(sess.Findings)-1)
	} else {
		m.auditCursor = 0
	}

	doc := m.buildAuditDoc(sess, contentW)
	maxScroll := maxInt(0, len(doc.lines)-availH)
	m.auditScroll = clampInt(m.auditScroll, 0, maxScroll)
	viewLines := doc.lines[m.auditScroll:minInt(len(doc.lines), m.auditScroll+availH)]

	var meta string
	if m.isZH() {
		meta = m.theme.Muted.Render(fmt.Sprintf("%d 发现 · %d 跳过 · %d/%d",
			len(sess.Findings), skippedCount, m.auditScroll+1, maxInt(1, len(doc.lines))))
	} else {
		meta = m.theme.Muted.Render(fmt.Sprintf("%d findings · %d skipped · %d/%d",
			len(sess.Findings), skippedCount, m.auditScroll+1, maxInt(1, len(doc.lines))))
	}
	return m.theme.renderFramelessPane(title, meta, viewLines, width, height, padH, m.focus == FocusMain)
}

func (m *Model) renderAssassinsSection(assassins []toolAssassin, width int) []string {
	lines := make([]string, 0, len(assassins)+3)
	hdr := m.theme.FooterKey.Render(m.tr("大输出排行", "Top Tool Outputs")) + "  " +
		m.theme.FooterDesc.Render(m.tr("字节 / ~估算 token", "bytes / ~est tok"))
	lines = append(lines, padRight(hdr, width))
	lines = append(lines, "")

	if len(assassins) == 0 {
		lines = append(lines, "  "+m.theme.Muted.Render(m.tr("当前会话未记录工具输出字节遥测。", "No tool output byte telemetry recorded.")))
		return lines
	}

	maxBytes := assassins[0].bytes
	if maxBytes <= 0 {
		maxBytes = 1
	}

	barW := clampInt(width/5, 4, 16)
	bytesW := 10
	estW := 9
	rankW := 3
	nameW := maxInt(8, width-rankW-barW-bytesW-estW-4)

	for i, a := range assassins {
		b := a.bytes
		fill := int(float64(a.bytes) / float64(maxBytes) * float64(barW))
		if fill < 1 {
			fill = 1
		}
		barColor := ColorCacheBreak
		if a.bytes >= 131072 {
			barColor = ColorCritical
		} else if a.bytes < 32768 {
			barColor = ColorFreshInput
		}
		// Clean thin horizontal bar floating in pure whitespace (zero background noise).
		bar := lipgloss.NewStyle().Foreground(barColor).Render(strings.Repeat("━", fill)) +
			strings.Repeat(" ", maxInt(0, barW-fill))

		label := a.toolName
		if a.target != "" && a.target != a.toolName {
			label += " " + a.target
		}
		estStr := FormatTokensQualified(a.estTokens, false, true)
		row := m.theme.Dim.Render(padLeft(fmt.Sprintf("%d", i+1), rankW)) + " " +
			m.theme.Text.Render(padRight(label, nameW)) + " " +
			bar + " " +
			m.theme.KPIValue.Render(padLeft(FormatBytes(&b), bytesW)) + " " +
			m.theme.Muted.Render(padLeft(estStr, estW))
		lines = append(lines, padRight(row, width))
	}
	return lines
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

	// Separate clean RAN rules (which fit in an airy 2-column grid on wide screens)
	// from Skipped / Partial rules (which keep full-width rows so missing gap codes are never clipped).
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

	// Render Skipped / Partial rules on full-width rows (explicitly NEVER report "0 findings" for skipped rules).
	for _, rs := range gapRules {
		var glyph, statusTag, detail string
		switch rs.Status {
		case ir.RuleStatusPartialCoverage:
			glyph = m.theme.SevWarning.Render("!")
			statusTag = m.theme.SevWarning.Render(m.tr("部分", "partial"))
			detail = m.theme.Muted.Render(fmt.Sprintf("%d · %s", rs.FindingCount, joinGapCodes(rs.MissingGaps)))
		case ir.RuleStatusSkippedCoverageGap:
			glyph = m.theme.SevCritical.Render("×")
			statusTag = m.theme.SevCritical.Render(m.tr("已跳过", "skipped"))
			gapText := joinGapCodes(rs.MissingGaps)
			if gapText == "" {
				gapText = m.tr("缺少遥测", "missing telemetry")
			}
			detail = m.theme.Muted.Render(gapText)
		default:
			glyph = m.theme.LaneUnknown.Render("◌")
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
