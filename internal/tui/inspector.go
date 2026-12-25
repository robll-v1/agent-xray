package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const (
	maxPayloadWindowBytes int64 = 64 * 1024
	inspectorHeaderLines        = 2 // row 0: frameless pane header, row 1: blank breathing line
)

func (m *Model) resolveInspectedTarget() (*ir.TraceSpan, *ir.TraceRound) {
	if m.currentSession == nil {
		return nil, nil
	}
	sess := m.currentSession
	var span *ir.TraceSpan
	var round *ir.TraceRound

	if m.inspectorSpanID != "" {
		for i := range sess.Spans {
			if sess.Spans[i].SpanID == m.inspectorSpanID {
				sp := sess.Spans[i]
				span = &sp
				break
			}
		}
	}

	if m.inspectorRoundIndex != nil {
		for i := range sess.Rounds {
			if sess.Rounds[i].RoundIndex == *m.inspectorRoundIndex {
				r := sess.Rounds[i]
				round = &r
				break
			}
		}
	}

	// Cross-resolve round <-> span when only one was initially targeted.
	if span != nil && round == nil {
		for i := range sess.Rounds {
			r := sess.Rounds[i]
			if r.SpanID == span.SpanID || (span.RoundIndex != nil && r.RoundIndex == *span.RoundIndex) {
				round = &r
				break
			}
		}
	}
	if round != nil && span == nil && round.SpanID != "" {
		for i := range sess.Spans {
			if sess.Spans[i].SpanID == round.SpanID {
				sp := sess.Spans[i]
				span = &sp
				break
			}
		}
	}
	return span, round
}

func (m *Model) activeInspectorSourceRef() (*ir.SourceByteRef, string) {
	span, _ := m.resolveInspectedTarget()
	if span == nil {
		return nil, ""
	}
	if span.SourceRef != nil && span.SourceRef.FilePath != "" {
		return span.SourceRef, "span"
	}
	if span.Tool != nil {
		if span.Tool.SourceRef != nil && span.Tool.SourceRef.FilePath != "" {
			return span.Tool.SourceRef, "tool_call"
		}
		if span.Tool.ResultSourceRef != nil && span.Tool.ResultSourceRef.FilePath != "" {
			return span.Tool.ResultSourceRef, "tool_result"
		}
	}
	return nil, ""
}

func (m *Model) nextInspectorSourceRef() (*ir.SourceByteRef, string) {
	span, _ := m.resolveInspectedTarget()
	if span == nil {
		return nil, ""
	}
	primary, primaryLabel := m.activeInspectorSourceRef()
	if primary != nil && span.Tool != nil && span.Tool.ResultSourceRef != nil && span.Tool.ResultSourceRef.FilePath != "" {
		resRef := span.Tool.ResultSourceRef
		if m.payloadRef != nil && *m.payloadRef == *primary && *resRef != *primary {
			return resRef, "tool_result"
		}
	}
	return primary, primaryLabel
}

func (m *Model) renderInspector(width, height int) string {
	padH := panePadH(width)
	contentW := paneContentWidth(width)
	availH := maxInt(1, height-inspectorHeaderLines)
	title := m.tr("详情", "Inspector")

	overlay := m.isInspectorOverlay()
	span, round := m.resolveInspectedTarget()
	if span == nil && round == nil {
		closeHint := m.tr("esc 关闭", "esc close")
		if overlay {
			closeHint = m.tr("Esc 返回", "Esc back")
		}
		return m.theme.renderFramelessPane(title, m.theme.Muted.Render(closeHint), []string{m.theme.Muted.Render(m.tr("未选中执行区间或轮次。", "No span or round selected."))}, width, height, padH, m.focus == FocusInspector)
	}

	lines := m.buildInspectorLines(span, round, contentW)
	maxScroll := maxInt(0, len(lines)-availH)
	m.inspectorScroll = clampInt(m.inspectorScroll, 0, maxScroll)

	visible := lines[m.inspectorScroll:minInt(len(lines), m.inspectorScroll+availH)]
	var meta string
	if overlay {
		meta = m.theme.Primary.Render(m.tr("Esc 返回", "Esc back")) + "  " +
			m.theme.Muted.Render(fmt.Sprintf("%d/%d", m.inspectorScroll+1, maxInt(1, len(lines))))
	} else if m.isZH() {
		meta = m.theme.Muted.Render(fmt.Sprintf("%d/%d · n/p · L 原文 · esc", m.inspectorScroll+1, maxInt(1, len(lines))))
	} else {
		meta = m.theme.Muted.Render(fmt.Sprintf("%d/%d · n/p · L raw · esc", m.inspectorScroll+1, maxInt(1, len(lines))))
	}
	return m.theme.renderFramelessPane(title, meta, visible, width, height, padH, m.focus == FocusInspector)
}

func (m *Model) buildInspectorLines(span *ir.TraceSpan, round *ir.TraceRound, width int) []string {
	lines := make([]string, 0, 48)
	wrapW := maxInt(10, width-2)

	// 1. Identity Header.
	if span != nil {
		spStyle := lipgloss.NewStyle().Foreground(SpanColor(*span))
		hdr := fmt.Sprintf("%s  %s  %s", spStyle.Render(spanKindShort(*span)), m.theme.Primary.Render(cleanSingleLine(span.Label)), outcomeGlyph(span.Outcome, m.theme))
		lines = append(lines, padRight(hdr, width))
		sub := fmt.Sprintf("%s · %s · %s", span.SpanID, span.ClockDomainID, string(span.Outcome))
		if span.Conflicted {
			sub += " · " + m.theme.SevCritical.Render(m.tr("冲突", "conflicted"))
		}
		lines = append(lines, m.theme.Muted.Render(padRight(sub, width)))
	} else if round != nil {
		hdr := fmt.Sprintf("%s  %s R%d  %s", m.theme.LaneFresh.Render("llm"), m.theme.Primary.Render(m.tr("轮次", "Round")), round.RoundIndex+1, m.theme.Muted.Render(round.Model))
		lines = append(lines, padRight(hdr, width))
		sub := fmt.Sprintf("%s · %s", round.SpanID, round.ClockDomainID)
		lines = append(lines, m.theme.Muted.Render(padRight(sub, width)))
	}

	var redactText string
	if m.redact {
		redactText = m.theme.PillRedactOn.Render(m.tr("脱敏", "redact"))
	} else {
		redactText = m.theme.PillRedactOff.Render(m.tr("未脱敏", "unredacted"))
	}
	actionHint := m.tr("r 脱敏  L 原文  n/p 步进", "r redact  L raw  n/p step")
	lines = append(lines, padRight(redactText+"  "+m.theme.Dim.Render("·")+"  "+m.theme.FooterDesc.Render(actionHint), width))
	lines = append(lines, "")

	// 2. Timing section.
	lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("时间", "Timing")), width))
	if span != nil {
		lines = append(lines, padRight(fmt.Sprintf("  %s %s   %s %s   %s %s",
			m.theme.Muted.Render(m.tr("起点", "start")), m.theme.Text.Render(FormatDuration(span.StartOffsetMs)),
			m.theme.Muted.Render(m.tr("终点", "end")), m.theme.Text.Render(FormatDuration(span.EndOffsetMs)),
			m.theme.Muted.Render(m.tr("耗时", "dur")), m.theme.KPIValue.Render(FormatDuration(span.DurationMs)),
		), width))
		flags := fmt.Sprintf("  start_obs %v · term_obs %v", span.StartObserved, span.TerminalObserved)
		if span.WallStartISO != "" {
			flags += " · " + span.WallStartISO
		}
		lines = append(lines, m.theme.Dim.Render(padRight(flags, width)))
	} else if round != nil {
		lines = append(lines, padRight(fmt.Sprintf("  %s %s   %s %s   %s",
			m.theme.Muted.Render(m.tr("起点", "start")), m.theme.Text.Render(FormatDuration(round.StartOffsetMs)),
			m.theme.Muted.Render(m.tr("耗时", "dur")), m.theme.KPIValue.Render(FormatDuration(round.DurationMs)),
			m.theme.Dim.Render(nonEmptyOrDash(round.WallStartISO)),
		), width))
	}

	// 3. 5-Lane Disjoint Token Bill + UsageBasis.
	var lanes *ir.TokenLanes
	if span != nil && span.Usage != nil {
		lanes = span.Usage
	} else if round != nil {
		u := round.Usage
		lanes = &u
	}
	lines = append(lines, "")
	if lanes != nil {
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("Token 计量", "Token Lanes"))+"  "+m.theme.Dim.Render("("+string(lanes.Basis)+")"), width))
		if width >= 46 {
			lines = append(lines, padRight(fmt.Sprintf("  %s %s   %s %s",
				m.theme.Muted.Render(padRight(m.tr("新鲜", "fresh"), 6)), m.theme.LaneFresh.Render(padLeft(FormatTokens(lanes.FreshInputTokens), 8)),
				m.theme.Muted.Render(padRight(m.tr("缓读", "read"), 6)), m.theme.LaneCacheRead.Render(padLeft(FormatTokens(lanes.CacheReadTokens), 8)),
			), width))
			lines = append(lines, padRight(fmt.Sprintf("  %s %s   %s %s",
				m.theme.Muted.Render(padRight(m.tr("缓写", "write"), 6)), m.theme.LaneCacheWrite.Render(padLeft(FormatTokens(lanes.CacheCreationTokens), 8)),
				m.theme.Muted.Render(padRight(m.tr("输出", "out"), 6)), m.theme.KPIValue.Render(padLeft(FormatTokens(lanes.OutputTokens), 8)),
			), width))
			measStr := ""
			if lanes.MeasuredInputTokens != nil {
				measStr = fmt.Sprintf("   %s %s", m.theme.Muted.Render(m.tr("实测入", "meas")), m.theme.Text.Render(FormatTokens(lanes.MeasuredInputTokens)))
			}
			lines = append(lines, padRight(fmt.Sprintf("  %s %s%s",
				m.theme.Muted.Render(padRight(m.tr("思考", "reason"), 6)), m.theme.Text.Render(padLeft(FormatTokens(lanes.ReasoningTokens), 8)),
				measStr,
			), width))
		} else {
			lines = append(lines, padRight(fmt.Sprintf("  %s %s  %s %s",
				m.theme.Muted.Render(m.tr("新鲜", "fr")), m.theme.LaneFresh.Render(padLeft(FormatTokens(lanes.FreshInputTokens), 7)),
				m.theme.Muted.Render(m.tr("缓读", "cr")), m.theme.LaneCacheRead.Render(padLeft(FormatTokens(lanes.CacheReadTokens), 7)),
			), width))
			lines = append(lines, padRight(fmt.Sprintf("  %s %s  %s %s",
				m.theme.Muted.Render(m.tr("缓写", "cw")), m.theme.LaneCacheWrite.Render(padLeft(FormatTokens(lanes.CacheCreationTokens), 7)),
				m.theme.Muted.Render(m.tr("输出", "out")), m.theme.KPIValue.Render(padLeft(FormatTokens(lanes.OutputTokens), 7)),
			), width))
			lines = append(lines, padRight(fmt.Sprintf("  %s %s",
				m.theme.Muted.Render(m.tr("思考", "rsn")), m.theme.Text.Render(padLeft(FormatTokens(lanes.ReasoningTokens), 7)),
			), width))
		}
	} else {
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("Token 计量", "Token Lanes"))+"  "+m.theme.Dim.Render(m.tr("(无数据 —)", "(unavailable —)")), width))
	}
	if round != nil {
		occStr := FormatTokensQualified(round.ContextOccupancyTokens, false, round.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated)
		ctxLine := fmt.Sprintf("  %s %s   %s %s   %s",
			m.theme.Muted.Render(m.tr("上下文", "ctx")), m.theme.KPIValue.Render(occStr),
			m.theme.Muted.Render(m.tr("命中", "hit")), m.theme.LaneCacheRead.Render(FormatPercent(round.CacheHitRate)),
			formatDeltaStyle(round.ContextDeltaTokens, m.theme),
		)
		basisTag := "  " + m.theme.Dim.Render("("+string(round.ContextOccupancyBasis)+")")
		if visualWidth(ctxLine)+visualWidth(basisTag) <= width {
			ctxLine += basisTag
		}
		lines = append(lines, padRight(ctxLine, width))
	}

	// 4. Linked Findings.
	linked := m.linkedFindingsFor(span, round)
	if len(linked) > 0 {
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(fmt.Sprintf("%s (%d)", m.tr("关联发现", "Linked Findings"), len(linked))), width))
		for _, f := range linked {
			lines = append(lines, padRight(fmt.Sprintf("  %s %s %s  %s",
				m.theme.SeverityBadgeLocalized(f.Severity, m.isZH()),
				m.theme.Text.Render(ruleShortName(f.RuleID, m.isZH())),
				m.theme.Dim.Render("("+string(f.RuleID)+")"),
				m.theme.Muted.Render(cleanSingleLine(f.Title)),
			), width))
		}
	}

	// 5. Tool Detail & Bounded Previews.
	if span != nil && span.Tool != nil {
		td := span.Tool
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("工具详情", "Tool Detail"))+"  "+m.theme.Dim.Render("("+toolCategoryLabel(td.ToolCategory, m.isZH())+")"), width))
		lines = append(lines, padRight(fmt.Sprintf("  %s %s   %s %s   %s %s",
			m.theme.Muted.Render(m.tr("工具", "tool")), m.theme.KPIValue.Render(td.ToolName),
			m.theme.Muted.Render("call"), m.theme.Dim.Render(nonEmptyOrDash(td.CallID)),
			m.theme.Muted.Render(m.tr("退出", "exit")), m.theme.Text.Render(FormatInt(td.ExitCode)),
		), width))
		if td.TargetPath != "" {
			rng := ""
			if td.TargetLineRange != nil {
				rng = fmt.Sprintf(":%d-%d", td.TargetLineRange[0], td.TargetLineRange[1])
			}
			lines = append(lines, padRight("  "+m.theme.Muted.Render(m.tr("目标 ", "path "))+m.theme.Text.Render(td.TargetPath+rng), width))
		}
		if td.CommandSignature != "" {
			ver := ""
			if td.IsVerificationCmd {
				ver = "  " + m.theme.Healthy.Render(m.tr("验证", "verify"))
			}
			lines = append(lines, padRight("  "+m.theme.Muted.Render(m.tr("命令 ", "cmd  "))+m.theme.Text.Render(cleanSingleLine(td.CommandSignature))+ver, width))
		}
		lines = append(lines, padRight(fmt.Sprintf("  %s %s   %s %s   %s %s",
			m.theme.Muted.Render(m.tr("参数", "args")), m.theme.Text.Render(FormatBytes(td.ArgsBytes)),
			m.theme.Muted.Render(m.tr("输出", "out")), m.theme.KPIValue.Render(FormatBytes(td.OutputBytes)),
			m.theme.Muted.Render(m.tr("估算", "est")), m.theme.Muted.Render(FormatTokensQualified(td.OutputEstimatedTokens, false, true)),
		), width))
		if td.IsError != nil && *td.IsError {
			lines = append(lines, padRight("  "+m.theme.SevCritical.Render(m.tr("错误 ", "error ")+nonEmptyOrDash(td.ErrorKind)), width))
		}

		if td.ArgsPreview != "" {
			lines = append(lines, "")
			lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("参数预览", "Args Preview")), width))
			for _, wl := range wrapVisualLines(td.ArgsPreview, wrapW, 12) {
				lines = append(lines, padRight("  "+m.theme.Text.Render(wl), width))
			}
		}
		if td.OutputPreview != "" {
			lines = append(lines, "")
			lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("输出预览", "Output Preview")), width))
			for _, wl := range wrapVisualLines(td.OutputPreview, wrapW, 16) {
				lines = append(lines, padRight("  "+m.theme.Text.Render(wl), width))
			}
		}
	}

	// 6. Text preview if present on the span.
	if span != nil && span.TextPreview != "" {
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("文本预览", "Text Preview")), width))
		for _, wl := range wrapVisualLines(span.TextPreview, wrapW, 12) {
			lines = append(lines, padRight("  "+m.theme.Text.Render(wl), width))
		}
	}

	// 7. Associated Tool Calls when inspecting a model_round directly.
	if round != nil && len(round.ToolCallSpanIDs) > 0 && (span == nil || span.Tool == nil) && m.currentSession != nil {
		spanByID := make(map[string]ir.TraceSpan, len(m.currentSession.Spans))
		for _, sp := range m.currentSession.Spans {
			spanByID[sp.SpanID] = sp
		}
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(fmt.Sprintf("%s (%d)", m.tr("本轮工具", "Round Tools"), len(round.ToolCallSpanIDs))), width))
		for _, tid := range round.ToolCallSpanIDs {
			if tsp, ok := spanByID[tid]; ok && tsp.Tool != nil {
				lines = append(lines, padRight(fmt.Sprintf("  %s  %s  %s",
					lipgloss.NewStyle().Foreground(SpanColor(tsp)).Render(spanKindShort(tsp)),
					m.theme.Text.Render(truncateVisual(tsp.Tool.ToolName+" "+tsp.Tool.TargetPath, maxInt(10, width-20))),
					m.theme.Muted.Render(FormatBytes(tsp.Tool.OutputBytes)),
				), width))
			}
		}
	}

	// 8. Source Provenance & Lazy 64 KiB Raw Window.
	lines = append(lines, "")
	lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("日志定位", "Source Provenance")), width))
	ref, refLabel := m.activeInspectorSourceRef()
	if ref != nil {
		lines = append(lines, padRight(fmt.Sprintf("  %s  %s:%d  %s",
			m.theme.Dim.Render(refLabel),
			m.theme.Text.Render(ref.FilePath),
			ref.LineStart,
			m.theme.Dim.Render(fmt.Sprintf("off %d len %d", ref.ByteOffset, ref.ByteLength)),
		), width))
		if span != nil && span.Tool != nil && span.Tool.ResultSourceRef != nil && span.Tool.ResultSourceRef.FilePath != "" && *span.Tool.ResultSourceRef != *ref {
			rr := span.Tool.ResultSourceRef
			lines = append(lines, m.theme.Dim.Render(padRight(fmt.Sprintf("  tool_result  %s:%d  off %d len %d", rr.FilePath, rr.LineStart, rr.ByteOffset, rr.ByteLength), width)))
		}
	} else {
		lines = append(lines, "  "+m.theme.Dim.Render(m.tr("该区间未记录原始字节偏移。", "No SourceByteRef recorded for this span.")))
	}

	if m.payloadLoading {
		lines = append(lines, "  "+m.theme.Muted.Render(m.tr("正在读取 64 KiB 原始日志…", "Loading 64 KiB raw source window…")))
	} else if m.payloadErr != "" {
		lines = append(lines, "  "+m.theme.SevCritical.Render(m.tr("读取失败 ", "error ")+m.payloadErr))
	} else if m.payloadWindow != nil {
		pw := m.payloadWindow
		redBadge := formatRedactionSummaryLocalized(pw.Redacted, pw.RedactionCounts, m.theme, m.isZH())
		lines = append(lines, "")
		lines = append(lines, padRight(m.theme.FooterKey.Render(m.tr("原始窗口", "Raw Window"))+"  "+redBadge, width))
		lines = append(lines, m.theme.Dim.Render(padRight(fmt.Sprintf("  %d..%d / %d B", pw.ByteOffset, pw.NextOffset, pw.TotalBytes), width)))
		for _, wl := range wrapVisualLines(pw.Content, wrapW, 80) {
			lines = append(lines, m.theme.Muted.Render(padRight("  "+wl, width)))
		}
	} else if ref != nil {
		lines = append(lines, "  "+m.theme.Dim.Render(m.tr("按 L 按需读取最多 64 KiB 原始日志。", "Press L to load up to 64 KiB raw source from disk.")))
	}

	return lines
}

func (m *Model) linkedFindingsFor(span *ir.TraceSpan, round *ir.TraceRound) []ir.DiagnosticFinding {
	if m.currentSession == nil {
		return nil
	}
	var out []ir.DiagnosticFinding
	for _, f := range m.currentSession.Findings {
		matched := false
		if span != nil {
			for _, id := range f.EvidenceSpanIDs {
				if id == span.SpanID {
					matched = true
					break
				}
			}
		}
		if !matched && round != nil {
			for _, rIdx := range f.EvidenceRoundIndices {
				if rIdx == round.RoundIndex {
					matched = true
					break
				}
			}
		}
		if matched {
			out = append(out, f)
		}
	}
	return out
}

func formatRedactionSummary(redacted bool, counts map[string]int, t Theme) string {
	return formatRedactionSummaryLocalized(redacted, counts, t, false)
}

func formatRedactionSummaryLocalized(redacted bool, counts map[string]int, t Theme, zh bool) string {
	if !redacted {
		if zh {
			return t.PillRedactOff.Render("未脱敏")
		}
		return t.PillRedactOff.Render("unredacted")
	}
	total := 0
	keys := make([]string, 0, len(counts))
	for k, v := range counts {
		if v > 0 {
			total += v
			keys = append(keys, k)
		}
	}
	if total == 0 {
		if zh {
			return t.Healthy.Render("已脱敏 0")
		}
		return t.Healthy.Render("redacted 0")
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, counts[k]))
	}
	if zh {
		return t.Healthy.Render(fmt.Sprintf("已脱敏 %d", total)) + " " + t.Dim.Render("("+strings.Join(parts, ", ")+")")
	}
	return t.Healthy.Render(fmt.Sprintf("redacted %d", total)) + " " + t.Dim.Render("("+strings.Join(parts, ", ")+")")
}

func nonEmptyOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return cleanSingleLine(s)
}
