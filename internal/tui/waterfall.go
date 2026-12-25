package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const waterfallHeaderLines = 3 // row 0: pane title, row 1: quiet legend, row 2: blank breathing line

type waterfallRow struct {
	isHeader      bool
	domainID      string
	domainLabel   string
	domainKind    ir.ClockDomainKind
	domainExtent  *int64
	peakOverlap   *int
	span          ir.TraceSpan
	depth         int
	hasChildren   bool
	collapsed     bool
	isLastSibling bool
	treePrefix    string
}

func (m *Model) buildWaterfallRows(sess *ir.TraceSession) []waterfallRow {
	if sess == nil || len(sess.Spans) == 0 {
		return nil
	}

	domainOrder := make([]string, 0, len(sess.ClockDomains)+1)
	domainMap := make(map[string]ir.ClockDomain, len(sess.ClockDomains)+1)
	for _, d := range sess.ClockDomains {
		id := d.ClockDomainID
		if id == "" {
			id = "root"
		}
		if _, exists := domainMap[id]; !exists {
			domainOrder = append(domainOrder, id)
			domainMap[id] = d
		}
	}

	spansByDomain := make(map[string][]ir.TraceSpan)
	for _, sp := range sess.Spans {
		dID := sp.ClockDomainID
		if dID == "" {
			dID = "root"
		}
		if _, exists := domainMap[dID]; !exists {
			domainOrder = append(domainOrder, dID)
			domainMap[dID] = ir.ClockDomain{
				ClockDomainID: dID,
				Kind:          ir.ClockDomainRoot,
				Label:         dID,
			}
		}
		spansByDomain[dID] = append(spansByDomain[dID], sp)
	}

	rows := make([]waterfallRow, 0, len(sess.Spans)+len(domainOrder))
	for _, dID := range domainOrder {
		dSpans := spansByDomain[dID]
		if len(dSpans) == 0 {
			continue
		}
		dom := domainMap[dID]
		extent := dom.ExtentMs
		if extent == nil || *extent <= 0 {
			computed := computeDomainExtentMs(dSpans)
			if computed > 0 {
				extent = &computed
			}
		}
		var overlap *int
		if sess.Totals.PeakOverlapPerDomain != nil {
			overlap = sess.Totals.PeakOverlapPerDomain[dID]
		}
		label := dom.Label
		if label == "" {
			label = dID
		}
		rows = append(rows, waterfallRow{
			isHeader:     true,
			domainID:     dID,
			domainLabel:  label,
			domainKind:   dom.Kind,
			domainExtent: extent,
			peakOverlap:  overlap,
		})

		if m.waterfallTreeMode {
			rows = append(rows, m.buildTreeRowsForDomain(dID, extent, dSpans)...)
		} else {
			rows = append(rows, buildTimelineRowsForDomain(dID, extent, dSpans)...)
		}
	}

	return rows
}

func computeDomainExtentMs(spans []ir.TraceSpan) int64 {
	var maxEnd int64
	for _, sp := range spans {
		if sp.EndOffsetMs != nil && *sp.EndOffsetMs > maxEnd {
			maxEnd = *sp.EndOffsetMs
		}
		if sp.StartOffsetMs != nil {
			end := *sp.StartOffsetMs
			if sp.DurationMs != nil && *sp.DurationMs > 0 {
				end += *sp.DurationMs
			}
			if end > maxEnd {
				maxEnd = end
			}
		} else if sp.DurationMs != nil && *sp.DurationMs > maxEnd {
			maxEnd = *sp.DurationMs
		}
	}
	return maxEnd
}

func buildTimelineRowsForDomain(domainID string, extent *int64, spans []ir.TraceSpan) []waterfallRow {
	parentOf := make(map[string]string, len(spans))
	exists := make(map[string]bool, len(spans))
	for _, sp := range spans {
		exists[sp.SpanID] = true
		parentOf[sp.SpanID] = sp.ParentSpanID
	}

	depthOf := func(id string) int {
		depth := 0
		seen := make(map[string]bool, 8)
		cur := id
		for depth < 12 {
			p := parentOf[cur]
			if p == "" || !exists[p] || seen[p] {
				break
			}
			seen[p] = true
			depth++
			cur = p
		}
		return depth
	}

	rows := make([]waterfallRow, 0, len(spans))
	for _, sp := range spans {
		rows = append(rows, waterfallRow{
			domainID:     domainID,
			domainExtent: extent,
			span:         sp,
			depth:        depthOf(sp.SpanID),
		})
	}
	return rows
}

func (m *Model) buildTreeRowsForDomain(domainID string, extent *int64, spans []ir.TraceSpan) []waterfallRow {
	byID := make(map[string]ir.TraceSpan, len(spans))
	children := make(map[string][]ir.TraceSpan, len(spans))
	roots := make([]ir.TraceSpan, 0, len(spans))

	for _, sp := range spans {
		byID[sp.SpanID] = sp
	}
	for _, sp := range spans {
		if sp.ParentSpanID != "" && sp.ParentSpanID != sp.SpanID {
			if _, ok := byID[sp.ParentSpanID]; ok {
				children[sp.ParentSpanID] = append(children[sp.ParentSpanID], sp)
				continue
			}
		}
		roots = append(roots, sp)
	}

	visited := make(map[string]bool, len(spans))
	rows := make([]waterfallRow, 0, len(spans))

	var walk func(nodes []ir.TraceSpan, depth int, prefix string)
	walk = func(nodes []ir.TraceSpan, depth int, prefix string) {
		for i, sp := range nodes {
			if visited[sp.SpanID] {
				continue
			}
			visited[sp.SpanID] = true
			kids := children[sp.SpanID]
			isLast := i == len(nodes)-1
			collapsed := m.waterfallCollapsed[sp.SpanID]

			branch := ""
			nextPrefix := ""
			if depth > 0 {
				if isLast {
					branch = prefix + "└─"
					nextPrefix = prefix + "  "
				} else {
					branch = prefix + "├─"
					nextPrefix = prefix + "│ "
				}
			}

			rows = append(rows, waterfallRow{
				domainID:      domainID,
				domainExtent:  extent,
				span:          sp,
				depth:         depth,
				hasChildren:   len(kids) > 0,
				collapsed:     collapsed,
				isLastSibling: isLast,
				treePrefix:    branch,
			})
			if len(kids) > 0 && !collapsed {
				walk(kids, depth+1, nextPrefix)
			}
		}
	}

	walk(roots, 0, "")
	for _, sp := range spans {
		if !visited[sp.SpanID] {
			walk([]ir.TraceSpan{sp}, 0, "")
		}
	}
	return rows
}

func firstSelectableWaterfallRow(rows []waterfallRow) int {
	for i, r := range rows {
		if !r.isHeader {
			return i
		}
	}
	return 0
}

func lastSelectableWaterfallRow(rows []waterfallRow) int {
	for i := len(rows) - 1; i >= 0; i-- {
		if !rows[i].isHeader {
			return i
		}
	}
	return 0
}

func (m *Model) moveWaterfallCursor(delta int) {
	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		m.waterfallCursor = 0
		m.selectedSpanID = ""
		return
	}
	cur := clampInt(m.waterfallCursor, 0, len(rows)-1)
	if delta == 0 {
		if rows[cur].isHeader {
			cur = firstSelectableWaterfallRow(rows)
		}
		m.waterfallCursor = cur
		if !rows[cur].isHeader {
			m.selectedSpanID = rows[cur].span.SpanID
		}
		return
	}

	step := 1
	steps := delta
	if delta < 0 {
		step = -1
		steps = -delta
	}
	pos := cur
	for moved := 0; moved < steps; moved++ {
		next := pos + step
		for next >= 0 && next < len(rows) && rows[next].isHeader {
			next += step
		}
		if next < 0 || next >= len(rows) {
			break
		}
		pos = next
	}
	if pos >= 0 && pos < len(rows) && !rows[pos].isHeader {
		m.waterfallCursor = pos
		m.selectedSpanID = rows[pos].span.SpanID
	}
}

func (m *Model) jumpWaterfallEdge(toBottom bool, paneH int) {
	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		m.waterfallCursor = 0
		m.waterfallScroll = 0
		m.selectedSpanID = ""
		return
	}
	if toBottom {
		m.waterfallCursor = lastSelectableWaterfallRow(rows)
	} else {
		m.waterfallCursor = firstSelectableWaterfallRow(rows)
	}
	if !rows[m.waterfallCursor].isHeader {
		m.selectedSpanID = rows[m.waterfallCursor].span.SpanID
	}
	m.clampWaterfallScroll(rows, paneH)
}

func (m *Model) clampWaterfallScroll(rows []waterfallRow, paneH int) {
	avail := maxInt(1, paneH-waterfallHeaderLines)
	if m.waterfallCursor < m.waterfallScroll {
		m.waterfallScroll = m.waterfallCursor
	}
	if m.waterfallCursor >= m.waterfallScroll+avail {
		m.waterfallScroll = m.waterfallCursor - avail + 1
	}
	if m.waterfallCursor > 0 && m.waterfallCursor < len(rows) && rows[m.waterfallCursor-1].isHeader && m.waterfallScroll == m.waterfallCursor {
		m.waterfallScroll = m.waterfallCursor - 1
	}
	maxScroll := maxInt(0, len(rows)-avail)
	m.waterfallScroll = clampInt(m.waterfallScroll, 0, maxScroll)
}

func (m *Model) syncWaterfallCursorBySpanID(spanID string) {
	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		m.waterfallCursor = 0
		return
	}
	if spanID != "" {
		for i, r := range rows {
			if !r.isHeader && r.span.SpanID == spanID {
				m.waterfallCursor = i
				m.selectedSpanID = spanID
				return
			}
		}
	}
	m.waterfallCursor = clampInt(m.waterfallCursor, 0, len(rows)-1)
	if rows[m.waterfallCursor].isHeader {
		m.waterfallCursor = firstSelectableWaterfallRow(rows)
	}
	if m.waterfallCursor < len(rows) && !rows[m.waterfallCursor].isHeader {
		m.selectedSpanID = rows[m.waterfallCursor].span.SpanID
	}
}

func (m *Model) selectedWaterfallRow() *waterfallRow {
	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		return nil
	}
	idx := clampInt(m.waterfallCursor, 0, len(rows)-1)
	if rows[idx].isHeader {
		idx = firstSelectableWaterfallRow(rows)
	}
	if idx < len(rows) && !rows[idx].isHeader {
		r := rows[idx]
		return &r
	}
	return nil
}

func (m *Model) selectedWaterfallSpan() *ir.TraceSpan {
	r := m.selectedWaterfallRow()
	if r == nil {
		return nil
	}
	sp := r.span
	return &sp
}

func (m *Model) renderWaterfallView(width, height int) string {
	padH := panePadH(width)
	contentW := paneContentWidth(width)

	title := m.tr("瀑布图", "Timeline Waterfall")
	if m.waterfallTreeMode {
		title = m.tr("执行树", "Execution Tree")
	}

	if m.currentSession == nil {
		msg := m.tr("选择一个会话以查看时间轴与执行树。", "Select a session to inspect its timeline spans.")
		if m.loadingSessions {
			msg = m.tr("正在扫描本机日志…", "Scanning local agent logs…")
		}
		return m.theme.renderFramelessPane(title, "", []string{m.theme.Muted.Render(msg)}, width, height, padH, m.focus == FocusMain)
	}

	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		return m.theme.renderFramelessPane(title, m.theme.Muted.Render(m.tr("0 条", "0 spans")), []string{m.theme.Muted.Render(m.tr("当前会话无执行区间记录。", "No execution spans recorded in this session."))}, width, height, padH, m.focus == FocusMain)
	}

	m.waterfallCursor = clampInt(m.waterfallCursor, 0, len(rows)-1)
	if rows[m.waterfallCursor].isHeader {
		m.waterfallCursor = firstSelectableWaterfallRow(rows)
	}

	var meta string
	if m.isZH() {
		meta = m.theme.Muted.Render(fmt.Sprintf("%d 条 · %d/%d", len(m.currentSession.Spans), m.waterfallCursor+1, len(rows)))
	} else {
		meta = m.theme.Muted.Render(fmt.Sprintf("%d spans · %d/%d", len(m.currentSession.Spans), m.waterfallCursor+1, len(rows)))
	}

	lines := make([]string, 0, height)
	// Row 0: frameless pane header.
	lines = append(lines, m.theme.renderPaneHeader(title, meta, contentW, m.focus == FocusMain))

	// Row 1: quiet legend & mode toggle hint (zero background bars or brackets).
	var legend string
	if m.isZH() {
		modeHint := m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" 执行树")
		if m.waterfallTreeMode {
			modeHint = m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" 瀑布图  ") +
				m.theme.FooterKey.Render("h/l") + m.theme.FooterDesc.Render(" 折叠")
		}
		legend = modeHint + "   " +
			m.theme.LaneFresh.Render("━━") + m.theme.Muted.Render(" 耗时  ") +
			m.theme.LaneWait.Render("░░") + m.theme.Muted.Render(" 等待  ") +
			m.theme.Muted.Render("◆ 未测  ") +
			m.theme.LaneCacheBreak.Render("┄") + m.theme.Muted.Render(" 未闭合  ") +
			m.theme.LaneError.Render("×") + m.theme.Muted.Render(" 错误")
	} else {
		modeHint := m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" tree")
		if m.waterfallTreeMode {
			modeHint = m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" waterfall  ") +
				m.theme.FooterKey.Render("h/l") + m.theme.FooterDesc.Render(" fold")
		}
		legend = modeHint + "   " +
			m.theme.LaneFresh.Render("━━") + m.theme.Muted.Render(" span  ") +
			m.theme.LaneWait.Render("░░") + m.theme.Muted.Render(" wait  ") +
			m.theme.Muted.Render("◆ unmeasured  ") +
			m.theme.LaneCacheBreak.Render("┄") + m.theme.Muted.Render(" open  ") +
			m.theme.LaneError.Render("×") + m.theme.Muted.Render(" err")
	}
	lines = append(lines, padRight(legend, contentW))

	// Row 2: blank breathing line.
	lines = append(lines, "")

	avail := height - len(lines)
	if avail <= 0 {
		return renderFramelessLines(lines, width, height, padH)
	}

	m.clampWaterfallScroll(rows, height)

	end := minInt(len(rows), m.waterfallScroll+avail)
	durW := 8
	labelW := clampInt(contentW*42/100, 18, 42)
	barW := contentW - labelW - durW - 4
	if m.waterfallTreeMode || barW < 10 {
		barW = 0
	}

	for i := m.waterfallScroll; i < end; i++ {
		r := rows[i]
		if r.isHeader {
			var parts []string
			parts = append(parts, string(r.domainKind))
			parts = append(parts, FormatDuration(r.domainExtent))
			if r.peakOverlap != nil {
				parts = append(parts, fmt.Sprintf("%s %d", m.tr("并发", "parallel"), *r.peakOverlap))
			}
			hdr := m.theme.FooterKey.Render("▾ "+r.domainLabel) + "  " +
				m.theme.Muted.Render(strings.Join(parts, " · "))
			lines = append(lines, padRight(hdr, contentW))
			continue
		}

		selected := i == m.waterfallCursor
		if m.waterfallTreeMode {
			lines = append(lines, m.renderTreeRow(r, contentW, selected))
		} else {
			lines = append(lines, m.renderWaterfallRow(r, labelW, barW, durW, contentW, selected))
		}
	}

	return renderFramelessLines(lines, width, height, padH)
}

func (m *Model) renderWaterfallRow(r waterfallRow, labelW, barW, durW, contentW int, selected bool) string {
	sp := r.span
	bg := ColorSelectBg
	spBg := withRowBg(lipgloss.NewStyle(), bg, selected)

	indent := strings.Repeat(" ", minInt(r.depth, 5)*2)
	kindTag := spanKindShort(sp)
	spStyle := withRowBg(lipgloss.NewStyle().Foreground(SpanColor(sp)), bg, selected)

	var cursor string
	if selected {
		cursor = withRowBg(m.theme.Primary, bg, true).Render("▸")
	} else {
		cursor = " "
	}

	conflicted := ""
	if sp.Conflicted {
		conflicted = " !"
	}
	outcomeMark := outcomeGlyphWithBg(sp.Outcome, m.theme, bg, selected)
	rawLabel := cleanSingleLine(sp.Label)
	if rawLabel == "" {
		rawLabel = sp.SpanID
	}

	prefix := cursor + spBg.Render(" "+indent) + spStyle.Render(kindTag) + spBg.Render(" ")
	prefixW := visualWidth(prefix)
	lblBudget := maxInt(1, labelW-prefixW)
	lblText := padRight(truncateVisual(rawLabel+conflicted, lblBudget), lblBudget)
	lblStyle := m.theme.Text
	if selected {
		lblStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
	}
	labelCell := prefix + lblStyle.Render(lblText)

	durStyle := withRowBg(m.theme.Muted, bg, selected)
	if selected {
		durStyle = lipgloss.NewStyle().Foreground(ColorText).Background(bg)
	}
	durCell := durStyle.Render(padLeft(FormatDuration(sp.DurationMs), durW))

	sep := spBg.Render(" ")
	var line string
	if barW > 0 {
		bar := renderSpanBarWithBg(sp, r.domainExtent, barW, m.watchActive && m.watchState == "active", m.theme, bg, selected)
		line = labelCell + sep + bar + sep + durCell + sep + outcomeMark
	} else {
		extra := ""
		if sp.Tool != nil && sp.Tool.OutputBytes != nil {
			extra = sep + withRowBg(m.theme.Muted, bg, selected).Render(FormatBytes(sp.Tool.OutputBytes))
		}
		narrowLabelW := maxInt(10, contentW-durW-visualWidth(extra)-3)
		narrowBudget := maxInt(1, narrowLabelW-prefixW)
		narrowLbl := lblStyle.Render(padRight(truncateVisual(rawLabel+conflicted, narrowBudget), narrowBudget))
		line = prefix + narrowLbl + sep + durCell + extra + sep + outcomeMark
	}

	if w := visualWidth(line); w < contentW {
		line += spBg.Render(strings.Repeat(" ", contentW-w))
	}
	return padRight(line, contentW)
}

func (m *Model) renderTreeRow(r waterfallRow, contentW int, selected bool) string {
	sp := r.span
	bg := ColorSelectBg
	spBg := withRowBg(lipgloss.NewStyle(), bg, selected)

	var cursor string
	if selected {
		cursor = withRowBg(m.theme.Primary, bg, true).Render("▸")
	} else {
		cursor = " "
	}
	foldGlyph := "·"
	if r.hasChildren {
		if r.collapsed {
			foldGlyph = "▸"
		} else {
			foldGlyph = "▾"
		}
	}
	spStyle := withRowBg(lipgloss.NewStyle().Foreground(SpanColor(sp)), bg, selected)
	label := cleanSingleLine(sp.Label)
	if label == "" {
		label = sp.SpanID
	}
	rnd := ""
	if sp.RoundIndex != nil {
		rnd = fmt.Sprintf(" R%d", *sp.RoundIndex+1)
	}
	meta := FormatDuration(sp.DurationMs)
	if sp.Tool != nil && sp.Tool.OutputBytes != nil {
		meta += " · " + FormatBytes(sp.Tool.OutputBytes)
	}
	if !sp.TerminalObserved {
		meta += " ┄"
	}

	sep := spBg.Render(" ")
	right := withRowBg(m.theme.Muted, bg, selected).Render(meta) + sep + outcomeGlyphWithBg(sp.Outcome, m.theme, bg, selected)
	rightW := visualWidth(right)

	leftPrefix := cursor +
		withRowBg(m.theme.Dim, bg, selected).Render(r.treePrefix) +
		withRowBg(m.theme.Muted, bg, selected).Render(foldGlyph) + sep +
		spStyle.Render(spanKindShort(sp)) + sep
	leftBudget := maxInt(4, contentW-rightW-1-visualWidth(leftPrefix))
	lblStyle := m.theme.Text
	if selected {
		lblStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
	}
	lblAndRnd := padRight(truncateVisual(label+rnd, leftBudget), leftBudget)
	line := leftPrefix + lblStyle.Render(lblAndRnd) + sep + right
	if w := visualWidth(line); w < contentW {
		line += spBg.Render(strings.Repeat(" ", contentW-w))
	}
	return padRight(line, contentW)
}

func renderSpanBar(sp ir.TraceSpan, domainExtent *int64, width int, isLive bool, t Theme) string {
	return renderSpanBarWithBg(sp, domainExtent, width, isLive, t, "", false)
}

// renderSpanBarWithBg floats crisp horizontal bars ('━━━', '░░░', '◆', '┄') in pure negative space
// with zero dot-matrix noise filler.
func renderSpanBarWithBg(sp ir.TraceSpan, domainExtent *int64, width int, isLive bool, t Theme, bg lipgloss.Color, useBg bool) string {
	if width <= 0 {
		return ""
	}
	extent := int64(0)
	if domainExtent != nil {
		extent = *domainExtent
	}

	startCol := 0
	if sp.StartOffsetMs != nil && extent > 0 {
		frac := float64(*sp.StartOffsetMs) / float64(extent)
		startCol = clampInt(int(math.Floor(frac*float64(width-1))), 0, width-1)
	}

	spStyle := withRowBg(lipgloss.NewStyle().Foreground(SpanColor(sp)), bg, useBg)
	blankStyle := withRowBg(lipgloss.NewStyle(), bg, useBg)
	openStyle := withRowBg(t.LaneCacheBreak, bg, useBg)
	unresolved := !sp.TerminalObserved && !isLive

	// Unmeasured duration: either right-open unresolved historical span ('┄') or floating diamond ('◆').
	if sp.DurationMs == nil {
		var sb strings.Builder
		if startCol > 0 {
			sb.WriteString(blankStyle.Render(strings.Repeat(" ", startCol)))
		}
		if unresolved {
			rem := width - startCol
			sb.WriteString(openStyle.Render(strings.Repeat("┄", rem)))
		} else {
			sb.WriteString(spStyle.Render("◆"))
			if startCol+1 < width {
				sb.WriteString(blankStyle.Render(strings.Repeat(" ", width-startCol-1)))
			}
		}
		return sb.String()
	}

	// Measured duration.
	barLen := 1
	if extent > 0 && *sp.DurationMs > 0 {
		frac := float64(*sp.DurationMs) / float64(extent)
		barLen = int(math.Round(frac * float64(width)))
		if barLen < 1 {
			barLen = 1
		}
	}
	if startCol+barLen > width {
		barLen = maxInt(1, width-startCol)
	}

	fillCh := "━"
	if sp.Kind == ir.SpanWait {
		fillCh = "░"
	}

	var sb strings.Builder
	if startCol > 0 {
		sb.WriteString(blankStyle.Render(strings.Repeat(" ", startCol)))
	}
	if unresolved && barLen >= 2 {
		sb.WriteString(spStyle.Render(strings.Repeat(fillCh, barLen-1)))
		sb.WriteString(openStyle.Render("┄"))
	} else if unresolved {
		sb.WriteString(openStyle.Render("┄"))
	} else {
		sb.WriteString(spStyle.Render(strings.Repeat(fillCh, barLen)))
	}
	trail := width - startCol - barLen
	if trail > 0 {
		if unresolved {
			sb.WriteString(openStyle.Render(strings.Repeat("┄", trail)))
		} else {
			sb.WriteString(blankStyle.Render(strings.Repeat(" ", trail)))
		}
	}
	return sb.String()
}

// spanKindShort returns a compact 3-character lowercase tag with zero bracket clutter.
func spanKindShort(sp ir.TraceSpan) string {
	switch sp.Kind {
	case ir.SpanSession:
		return "ses"
	case ir.SpanTurn:
		return "trn"
	case ir.SpanModelRound:
		return "llm"
	case ir.SpanProviderAttempt:
		return "att"
	case ir.SpanThinking:
		return "thk"
	case ir.SpanToolBatch:
		return "bch"
	case ir.SpanToolCall:
		if sp.Tool != nil {
			switch sp.Tool.ToolCategory {
			case ir.ToolRead:
				return "rd "
			case ir.ToolWriteEdit:
				return "wr "
			case ir.ToolShell:
				return "sh "
			case ir.ToolSearch:
				return "src"
			case ir.ToolWeb:
				return "web"
			case ir.ToolSubagent:
				return "sub"
			case ir.ToolMCP:
				return "mcp"
			}
		}
		return "tl "
	case ir.SpanCompaction:
		return "cmp"
	case ir.SpanWait:
		return "wt "
	case ir.SpanSubagent:
		return "sub"
	case ir.SpanPreparation:
		return "prp"
	case ir.SpanAuxiliaryCall:
		return "aux"
	case ir.SpanErrorEvent:
		return "err"
	default:
		return "spn"
	}
}

func outcomeGlyph(o ir.SpanOutcome, t Theme) string {
	return outcomeGlyphWithBg(o, t, "", false)
}

func outcomeGlyphWithBg(o ir.SpanOutcome, t Theme, bg lipgloss.Color, useBg bool) string {
	switch o {
	case ir.OutcomeSucceeded:
		return withRowBg(t.Healthy, bg, useBg).Render("✓")
	case ir.OutcomeFailed:
		return withRowBg(t.SevCritical, bg, useBg).Render("×")
	case ir.OutcomeWaiting, ir.OutcomeBlocked:
		return withRowBg(t.LaneWait, bg, useBg).Render("◌")
	case ir.OutcomeRetried:
		return withRowBg(t.SevWarning, bg, useBg).Render("↻")
	case ir.OutcomeCancelled, ir.OutcomeInterrupted:
		return withRowBg(t.LaneCompaction, bg, useBg).Render("—")
	default:
		return withRowBg(t.LaneUnknown, bg, useBg).Render("·")
	}
}
