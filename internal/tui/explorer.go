package tui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const (
	explorerHeaderLines = 2 // row 0: header or / search input, row 1: blank breathing line
	explorerItemHeight  = 1 // ultra-clean 1-line minimalist rows
)

// agentFilterCycle defines the canonical order cycled by the 'a' shortcut.
var agentFilterCycle = []ir.AgentKind{
	"",
	ir.AgentCodex,
	ir.AgentAstra,
	ir.AgentAntigravity,
	ir.AgentKiro,
	ir.AgentClaudeCode,
}

func nextAgentFilter(cur ir.AgentKind) ir.AgentKind {
	for i, k := range agentFilterCycle {
		if k == cur {
			return agentFilterCycle[(i+1)%len(agentFilterCycle)]
		}
	}
	return ""
}

// applyFilters rebuilds m.filtered from m.sessions using m.agentFilter and m.searchQuery.
func (m *Model) applyFilters() {
	prevSelectedID := ""
	if m.explorerCursor >= 0 && m.explorerCursor < len(m.filtered) {
		prevSelectedID = m.filtered[m.explorerCursor].ID
	} else if m.currentSummary != nil {
		prevSelectedID = m.currentSummary.ID
	}

	q := strings.ToLower(strings.TrimSpace(m.searchQuery))
	filtered := make([]ir.TraceSessionSummary, 0, len(m.sessions))
	for _, s := range m.sessions {
		if m.agentFilter != "" && s.Agent != m.agentFilter {
			continue
		}
		if q != "" && !matchesSessionSearch(s, q) {
			continue
		}
		filtered = append(filtered, s)
	}
	m.filtered = filtered

	if len(m.filtered) == 0 {
		m.explorerCursor = 0
		m.explorerScroll = 0
		return
	}

	// Preserve cursor on the previously selected session when still visible.
	found := false
	if prevSelectedID != "" {
		for i, s := range m.filtered {
			if s.ID == prevSelectedID {
				m.explorerCursor = i
				found = true
				break
			}
		}
	}
	if !found {
		m.explorerCursor = clampInt(m.explorerCursor, 0, len(m.filtered)-1)
	}
}

func matchesSessionSearch(s ir.TraceSessionSummary, query string) bool {
	tokens := strings.Fields(query)
	if len(tokens) == 0 {
		return true
	}
	fields := make([]string, 0, 6+len(s.Models))
	fields = append(fields,
		strings.ToLower(s.Title),
		strings.ToLower(s.ID),
		strings.ToLower(s.NativeSessionID),
		strings.ToLower(s.CWD),
		strings.ToLower(s.Agent.DisplayName()),
		strings.ToLower(s.Agent.ShortCode()),
	)
	for _, mdl := range s.Models {
		fields = append(fields, strings.ToLower(mdl))
	}

	for _, tok := range tokens {
		matched := false
		for _, f := range fields {
			if f == "" {
				continue
			}
			if strings.Contains(f, tok) || compactFuzzyMatch(f, tok) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// compactFuzzyMatch matches needle as an in-order subsequence inside a single field
// only when the matched character span stays tight (avoiding noisy false positives
// across unrelated words in long paths or titles).
func compactFuzzyMatch(field, needle string) bool {
	nr := []rune(needle)
	if len(nr) < 2 {
		return false
	}
	fr := []rune(field)
	maxSpan := len(nr)*2 + 1
	for start := 0; start < len(fr); start++ {
		if fr[start] != nr[0] {
			continue
		}
		ni := 1
		for j := start + 1; j < len(fr) && j-start < maxSpan; j++ {
			if fr[j] == nr[ni] {
				ni++
				if ni == len(nr) {
					return true
				}
			}
		}
	}
	return false
}

func sessionDisplayTitle(s ir.TraceSessionSummary) string {
	if strings.TrimSpace(s.Title) != "" {
		return cleanSingleLine(strings.TrimSpace(s.Title))
	}
	if strings.TrimSpace(s.CWD) != "" {
		return filepath.Base(s.CWD)
	}
	if s.NativeSessionID != "" {
		return s.NativeSessionID
	}
	return s.ID
}

func primaryModelShort(models []string) string {
	if len(models) == 0 {
		return "—"
	}
	m := strings.TrimSpace(models[0])
	if m == "" {
		return "—"
	}
	if len(models) > 1 {
		return fmt.Sprintf("%s+%d", m, len(models)-1)
	}
	return m
}

func (m *Model) explorerVisibleItems(paneH int) int {
	avail := paneH - explorerHeaderLines
	return maxInt(1, avail/explorerItemHeight)
}

func (m *Model) clampExplorerScroll(paneH int) {
	visibleItems := m.explorerVisibleItems(paneH)
	if len(m.filtered) == 0 {
		m.explorerCursor = 0
		m.explorerScroll = 0
		return
	}
	m.explorerCursor = clampInt(m.explorerCursor, 0, len(m.filtered)-1)
	if m.explorerCursor < m.explorerScroll {
		m.explorerScroll = m.explorerCursor
	}
	if m.explorerCursor >= m.explorerScroll+visibleItems {
		m.explorerScroll = m.explorerCursor - visibleItems + 1
	}
	maxScroll := maxInt(0, len(m.filtered)-visibleItems)
	m.explorerScroll = clampInt(m.explorerScroll, 0, maxScroll)
}

func (m *Model) renderExplorer(width, height int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	padH := explorerPadH(width)
	contentW := explorerContentWidth(width)

	lines := make([]string, 0, height)

	// Row 0: clean frameless header ("● 会话  全部 1721") or live "/ search" input.
	if m.searchActive {
		m.searchInput.Width = maxInt(4, contentW-3)
		searchLine := m.theme.Primary.Render("/") + " " + m.searchInput.View()
		lines = append(lines, padRight(searchLine, contentW))
	} else {
		filterLabel := m.tr("全部", "all")
		if m.agentFilter != "" {
			filterLabel = strings.ToLower(m.agentFilter.ShortCode())
		}
		countStr := fmt.Sprintf("%s %d", filterLabel, len(m.filtered))
		if len(m.filtered) != len(m.sessions) {
			countStr = fmt.Sprintf("%s %d/%d", filterLabel, len(m.filtered), len(m.sessions))
		}
		var hdr string
		if m.focus == FocusExplorer {
			hdr = m.theme.PaneTitleFocused.Render("● " + m.tr("会话", "Sessions"))
		} else {
			hdr = m.theme.PaneTitle.Render(m.tr("会话", "Sessions"))
		}
		hdr += "  " + m.theme.Muted.Render(countStr)
		if m.searchQuery != "" {
			hdr += "  " + m.theme.LaneFresh.Render("/"+m.searchQuery)
		}
		lines = append(lines, padRight(hdr, contentW))
	}

	// Row 1: blank breathing line.
	lines = append(lines, "")

	availRows := height - len(lines)
	if availRows <= 0 {
		return renderFramelessLines(lines, width, height, padH)
	}

	if m.loadingSessions && len(m.sessions) == 0 {
		lines = append(lines, m.theme.Muted.Render(m.tr("正在扫描本机日志…", "Scanning local logs…")))
		return renderFramelessLines(lines, width, height, padH)
	}

	if len(m.filtered) == 0 {
		lines = append(lines, m.theme.Muted.Render(m.tr("没有匹配会话", "No matching sessions")))
		if m.agentFilter != "" || m.searchQuery != "" {
			lines = append(lines, m.theme.Dim.Render(m.tr("按 a 或 / esc 重置", "Press a or / esc to reset")))
		}
		return renderFramelessLines(lines, width, height, padH)
	}

	m.clampExplorerScroll(height)
	visibleItems := m.explorerVisibleItems(height)
	end := minInt(len(m.filtered), m.explorerScroll+visibleItems)

	for idx := m.explorerScroll; idx < end; idx++ {
		s := m.filtered[idx]
		selected := idx == m.explorerCursor
		isPinnedA := m.pinnedSummaryA != nil && m.pinnedSummaryA.ID == s.ID
		isLoaded := m.currentSummary != nil && m.currentSummary.ID == s.ID

		rowBg := ColorSelectBg
		if m.focus != FocusExplorer {
			rowBg = ColorSelectSoft
		}

		sp := withRowBg(lipgloss.NewStyle(), rowBg, selected)

		// Cursor glyph.
		var cursorStr string
		if selected {
			curStyle := m.theme.Primary
			if m.focus != FocusExplorer {
				curStyle = m.theme.Muted
			}
			cursorStr = withRowBg(curStyle, rowBg, true).Render("▸")
		} else if isLoaded {
			cursorStr = m.theme.Muted.Render("·")
		} else {
			cursorStr = " "
		}

		// Minimalist 3-char lowercase agent tag.
		tag := agentChipWithBg(s.Agent, rowBg, selected)

		// Right-aligned compact metadata: optional quiet "A", compact duration ("7m"), and health dot.
		var rightParts []string
		if isPinnedA {
			rightParts = append(rightParts, withRowBg(m.theme.PillPin, rowBg, selected).Render("A"))
		}
		if contentW >= 20 {
			durStr := formatDurationCompact(s.WallDurationMs)
			rightParts = append(rightParts, withRowBg(m.theme.Muted, rowBg, selected).Render(durStr))
		}
		if m.watchActive && m.watchSessionID == s.ID && m.watchState == "active" {
			rightParts = append(rightParts, withRowBg(m.theme.Healthy, rowBg, selected).Render("●"))
		} else {
			rightParts = append(rightParts, m.theme.healthDotWithBg(s.HeadlineHealth, rowBg, selected))
		}
		rightJoin := sp.Render(" ")
		rightBlock := rightJoin + strings.Join(rightParts, rightJoin)
		rightW := visualWidth(rightBlock)

		midGap := "  "
		if contentW < 24 {
			midGap = " "
		}
		prefixStr := cursorStr + sp.Render(" ") + tag + sp.Render(midGap)
		prefixW := visualWidth(prefixStr)

		titleBudget := maxInt(1, contentW-prefixW-rightW)
		titleText := padRight(truncateVisual(sessionDisplayTitle(s), titleBudget), titleBudget)
		var titleRendered string
		if selected {
			titleStyle := lipgloss.NewStyle().Foreground(ColorPrimary).Background(rowBg)
			if m.focus != FocusExplorer {
				titleStyle = lipgloss.NewStyle().Foreground(ColorText).Background(rowBg)
			}
			titleRendered = titleStyle.Render(titleText)
		} else if isLoaded {
			titleRendered = m.theme.Text.Render(titleText)
		} else {
			titleRendered = m.theme.Text.Render(titleText)
		}

		row := prefixStr + titleRendered + rightBlock
		lines = append(lines, padRight(row, contentW))
	}

	return renderFramelessLines(lines, width, height, padH)
}
