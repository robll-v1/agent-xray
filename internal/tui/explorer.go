package tui

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const (
	explorerHeaderLines   = 2 // compact rail row 0: header or / search input, row 1: blank breathing line
	explorerItemHeight    = 1 // ultra-clean 1-line minimalist rows
	smartFilterMinCorpus  = 50
	heavyFilterMinBytes   = 512 * 1024
	heavyFilterMinRounds  = 10
	meatinessMinSizeBytes = 100 * 1024
	tinyAstraMaxBytes     = 120_000
)

// noiseFilterMode controls Session Index / Explorer signal-to-noise filtering cycled via 'f'.
type noiseFilterMode int

const (
	FilterSmart noiseFilterMode = iota // 精选 (default)
	FilterAll                          // 全部
	FilterHeavy                        // 长/重
)

func nextNoiseFilter(cur noiseFilterMode) noiseFilterMode {
	switch cur {
	case FilterSmart:
		return FilterAll
	case FilterAll:
		return FilterHeavy
	default:
		return FilterSmart
	}
}

func (f noiseFilterMode) label(zh bool) string {
	if zh {
		switch f {
		case FilterAll:
			return "全部"
		case FilterHeavy:
			return "长/重"
		default:
			return "精选"
		}
	}
	switch f {
	case FilterAll:
		return "all"
	case FilterHeavy:
		return "heavy"
	default:
		return "smart"
	}
}

var boilerplateNoisePatterns = []string{
	"strictly read-only",
	"you are a thorough",
	"you are analyzing",
	"you are wave",
	"you are investigating",
	"you are this swarm",
	"you are the wave",
	"interruption:",
	"perform an independent",
}

func isEvaluatedHealth(h ir.HeadlineHealth) bool {
	return h == ir.HealthHealthy || h == ir.HealthWarning || h == ir.HealthCritical
}

func isImportantHealth(h ir.HeadlineHealth) bool {
	return h == ir.HealthWarning || h == ir.HealthCritical
}

// isSmartFilterNoise detects obvious automated patrol, subagent, or tiny headless Astra
// one-shot sessions on large (>50) real-world corpora while preserving Warning/Critical sessions.
func isSmartFilterNoise(s ir.TraceSessionSummary) bool {
	if isImportantHealth(s.HeadlineHealth) {
		return false
	}
	if strings.TrimSpace(s.ParentSessionID) != "" {
		return true
	}
	lowerTitle := strings.ToLower(strings.TrimSpace(s.Title))
	if lowerTitle != "" {
		for _, pat := range boilerplateNoisePatterns {
			if strings.Contains(lowerTitle, pat) {
				return true
			}
		}
	}
	if s.Agent == ir.AgentAstra && strings.TrimSpace(s.CWD) == "" && s.SourceSizeBytes < tinyAstraMaxBytes {
		return true
	}
	return false
}

// isHeavySession identifies large, deep, or unhealthy sessions for FilterHeavy ("长/重").
func isHeavySession(s ir.TraceSessionSummary) bool {
	if s.SourceSizeBytes >= heavyFilterMinBytes {
		return true
	}
	if s.RoundCount != nil && *s.RoundCount >= heavyFilterMinRounds {
		return true
	}
	return isImportantHealth(s.HeadlineHealth)
}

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

// applyFilters rebuilds m.filtered from m.sessions using m.noiseFilter, m.agentFilter, and m.searchQuery.
func (m *Model) applyFilters() {
	prevSelectedID := ""
	if m.explorerCursor >= 0 && m.explorerCursor < len(m.filtered) {
		prevSelectedID = m.filtered[m.explorerCursor].ID
	} else if m.currentSummary != nil {
		prevSelectedID = m.currentSummary.ID
	}

	q := strings.ToLower(strings.TrimSpace(m.searchQuery))
	applySmartNoise := m.noiseFilter == FilterSmart && len(m.sessions) > smartFilterMinCorpus
	filtered := make([]ir.TraceSessionSummary, 0, len(m.sessions))
	for _, s := range m.sessions {
		if applySmartNoise && isSmartFilterNoise(s) {
			continue
		}
		if m.noiseFilter == FilterHeavy && !isHeavySession(s) {
			continue
		}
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

func isGenericSessionTitle(title string, s ir.TraceSessionSummary) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return true
	}
	lower := strings.ToLower(t)
	if lower == strings.ToLower(s.ID) || (s.NativeSessionID != "" && lower == strings.ToLower(s.NativeSessionID)) {
		return true
	}
	if strings.HasPrefix(lower, "rollout-") || strings.HasPrefix(lower, "session-") || strings.HasPrefix(lower, "untitled") || strings.HasPrefix(t, "<") {
		return true
	}
	switch lower {
	case "hi", "hello", "hey", "ok", "yes", "go", "test", "fix", "help", "?", "continue", "proceed", "resume", "继续", "好的", "开始", "测试":
		return true
	}
	return len([]rune(t)) <= 3
}

func repoBaseName(cwd string) string {
	cleaned := strings.TrimRight(strings.TrimSpace(cwd), "/\\")
	if cleaned == "" {
		return ""
	}
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == "/" || base == `\` {
		return ""
	}
	return cleanSingleLine(base)
}

func sessionDisplayTitle(s ir.TraceSessionSummary) string {
	title := cleanSingleLine(strings.TrimSpace(s.Title))
	title = strings.TrimSpace(strings.TrimLeft(title, "#"))
	repo := repoBaseName(s.CWD)

	if title != "" {
		if repo != "" && isGenericSessionTitle(title, s) && !strings.Contains(strings.ToLower(title), strings.ToLower(repo)) {
			return repo + " · " + title
		}
		return title
	}
	if repo != "" {
		return repo
	}
	if s.NativeSessionID != "" {
		return s.NativeSessionID
	}
	return s.ID
}

// splitRepoAndTitle returns an optional quiet repo prefix ("matrixone · ") and main title
// for the full-width ViewIndex table without duplicating the repo when already in the title.
func splitRepoAndTitle(s ir.TraceSessionSummary) (repoPrefix string, mainTitle string) {
	title := cleanSingleLine(strings.TrimSpace(s.Title))
	title = strings.TrimSpace(strings.TrimLeft(title, "#"))
	repo := repoBaseName(s.CWD)

	if title == "" {
		if repo != "" {
			return "", repo
		}
		if s.NativeSessionID != "" {
			return "", s.NativeSessionID
		}
		return "", s.ID
	}
	if repo != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(repo)) {
		return repo + " · ", title
	}
	return "", title
}

func parseSessionTimestamp(s ir.TraceSessionSummary) (time.Time, bool) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, raw := range []string{s.UpdatedAtISO, s.StartedAtISO} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		for _, layout := range layouts {
			if ts, err := time.Parse(layout, raw); err == nil {
				return ts, true
			}
		}
	}
	if s.SourceMtimeUnix > 0 {
		return time.Unix(s.SourceMtimeUnix, 0), true
	}
	return time.Time{}, false
}

// sessionCompactTime formats UpdatedAtISO / StartedAtISO / SourceMtimeUnix concisely:
// "15:20" when on the same local calendar day as now, or "12-25" otherwise.
func sessionCompactTime(s ir.TraceSessionSummary, now time.Time) string {
	ts, ok := parseSessionTimestamp(s)
	if !ok {
		return ""
	}
	loc := now.Location()
	localTS := ts.In(loc)
	localNow := now.In(loc)
	if localTS.Year() == localNow.Year() && localTS.Month() == localNow.Month() && localTS.Day() == localNow.Day() {
		return localTS.Format("15:04")
	}
	return localTS.Format("01-02")
}

func sessionFullTime(s ir.TraceSessionSummary, now time.Time) string {
	ts, ok := parseSessionTimestamp(s)
	if !ok {
		return "—"
	}
	return ts.In(now.Location()).Format("2006-01-02 15:04:05")
}

// indexMacroStats computes lightweight macro counts from m.sessions timestamps (zero extra I/O!).
type indexMacroStats struct {
	today int
	week7 int
}

func computeIndexMacroStats(sessions []ir.TraceSessionSummary, now time.Time) indexMacroStats {
	loc := now.Location()
	localNow := now.In(loc)
	weekCutoff := localNow.Add(-7 * 24 * time.Hour)
	var st indexMacroStats
	for _, s := range sessions {
		ts, ok := parseSessionTimestamp(s)
		if !ok {
			continue
		}
		lt := ts.In(loc)
		if lt.Year() == localNow.Year() && lt.Month() == localNow.Month() && lt.Day() == localNow.Day() {
			st.today++
		}
		if !lt.Before(weekCutoff) {
			st.week7++
		}
	}
	return st
}

// formatSessionScale returns a right-aligned meatiness signal for compact Explorer rail rows.
func formatSessionScale(s ir.TraceSessionSummary) (text string, isHeavy bool) {
	if s.SourceSizeBytes >= meatinessMinSizeBytes {
		return formatCompactSizeShort(s.SourceSizeBytes), s.SourceSizeBytes >= heavyFilterMinBytes
	}
	if s.RoundCount != nil && *s.RoundCount > 0 {
		return fmt.Sprintf("%dr", *s.RoundCount), *s.RoundCount >= heavyFilterMinRounds
	}
	if s.WallDurationMs != nil && *s.WallDurationMs > 0 {
		return formatDurationCompact(s.WallDurationMs), *s.WallDurationMs >= 30*60_000
	}
	if s.SourceSizeBytes >= 1024 {
		return formatCompactSizeShort(s.SourceSizeBytes), false
	}
	return "—", false
}

// formatIndexScale formats size + rounds cleanly for the spacious ViewIndex table ("5.1M · 42r" or "2.9M").
func formatIndexScale(s ir.TraceSessionSummary, wide bool) (text string, isHeavy bool) {
	hasSize := s.SourceSizeBytes >= 1024
	hasRounds := s.RoundCount != nil && *s.RoundCount > 0
	isHeavy = s.SourceSizeBytes >= heavyFilterMinBytes || (hasRounds && *s.RoundCount >= heavyFilterMinRounds)

	if wide && hasSize && hasRounds {
		return fmt.Sprintf("%s · %dr", formatCompactSizeShort(s.SourceSizeBytes), *s.RoundCount), isHeavy
	}
	if s.SourceSizeBytes >= meatinessMinSizeBytes {
		return formatCompactSizeShort(s.SourceSizeBytes), isHeavy
	}
	if hasRounds {
		return fmt.Sprintf("%dr", *s.RoundCount), isHeavy
	}
	if hasSize {
		return formatCompactSizeShort(s.SourceSizeBytes), isHeavy
	}
	if s.WallDurationMs != nil && *s.WallDurationMs > 0 {
		return formatDurationCompact(s.WallDurationMs), *s.WallDurationMs >= 30*60_000
	}
	return "—", false
}

func formatCompactSizeShort(bytes int64) string {
	b := float64(bytes)
	switch {
	case bytes < 1024:
		return fmt.Sprintf("%dB", bytes)
	case bytes < 1024*1024:
		return fmt.Sprintf("%dK", int64(math.Round(b/1024.0)))
	case bytes < 10*1024*1024:
		return fmt.Sprintf("%.1fM", b/(1024.0*1024.0))
	case bytes < 1024*1024*1024:
		return fmt.Sprintf("%.0fM", b/(1024.0*1024.0))
	default:
		return fmt.Sprintf("%.1fG", b/(1024.0*1024.0*1024.0))
	}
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

// indexLayoutGeom defines exact row geometry for full-screen ViewIndex rendering and mouse hit-testing.
type indexLayoutGeom struct {
	width       int
	height      int
	padH        int
	contentW    int
	filterBarY  int // Row 2
	headerRowY  int // Row 3
	tableStartY int // Row 4
	tableRows   int
	hasBlank    bool
	hasPreview  bool
}

func (m Model) computeIndexLayout() indexLayoutGeom {
	w := maxInt(20, m.width)
	h := maxInt(10, m.height)
	padH := 1
	if w >= 100 {
		padH = 2
	}
	if w < 44 {
		padH = 0
	}
	contentW := maxInt(1, w-padH*2)

	const topChrome = 4    // Row 0: topBar, Row 1: hairline, Row 2: filterBar, Row 3: table header
	const bottomChrome = 2 // Row h-2: hairline, Row h-1: bottom hint/toast

	hasPreview := h >= 16
	hasBlank := h >= 20
	previewOverhead := 0
	if hasPreview {
		previewOverhead = 2
		if hasBlank {
			previewOverhead = 3
		}
	}
	tableRows := maxInt(1, h-topChrome-bottomChrome-previewOverhead)

	return indexLayoutGeom{
		width:       w,
		height:      h,
		padH:        padH,
		contentW:    contentW,
		filterBarY:  2,
		headerRowY:  3,
		tableStartY: 4,
		tableRows:   tableRows,
		hasBlank:    hasBlank,
		hasPreview:  hasPreview,
	}
}

func (m *Model) activeIndexVisibleRows() int {
	if m.viewMode == ViewIndex {
		return m.computeIndexLayout().tableRows
	}
	return m.explorerVisibleItems(m.bodyPaneHeight())
}

func (m *Model) explorerVisibleItems(paneH int) int {
	avail := paneH - explorerHeaderLines
	return maxInt(1, avail/explorerItemHeight)
}

func (m *Model) clampExplorerScrollForVisible(visibleItems int) {
	if visibleItems < 1 {
		visibleItems = 1
	}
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

func (m *Model) clampExplorerScroll(paneH int) {
	m.clampExplorerScrollForVisible(m.explorerVisibleItems(paneH))
}

func (m *Model) effectiveNoiseFilterLabel() string {
	switch m.noiseFilter {
	case FilterSmart:
		if len(m.sessions) > smartFilterMinCorpus {
			return m.tr("精选", "smart")
		}
		return m.tr("全部", "all")
	case FilterHeavy:
		return m.tr("长/重", "heavy")
	default:
		return m.tr("全部", "all")
	}
}

func (m *Model) explorerFilterHeaderLabel() string {
	noiseLbl := m.effectiveNoiseFilterLabel()
	if m.agentFilter == "" {
		return noiseLbl
	}
	agentCode := strings.ToLower(m.agentFilter.ShortCode())
	if (m.noiseFilter == FilterSmart && len(m.sessions) > smartFilterMinCorpus) || m.noiseFilter == FilterHeavy {
		return agentCode + "·" + noiseLbl
	}
	return agentCode
}

// renderIndexTopBar renders Row 0 of ViewIndex: crisp "agent-xray" + right-aligned macro stats
// ("今日 N · 近7天 M · 精选 X/Y · 脱敏"), computed purely from m.sessions timestamps with zero I/O.
func (m Model) renderIndexTopBar(width int, now time.Time) string {
	brand := m.theme.Primary.Render(" agent-xray")
	if width < 48 {
		brand = m.theme.Primary.Render(" xray")
	}

	stats := computeIndexMacroStats(m.sessions, now)
	filterLbl := m.effectiveNoiseFilterLabel()
	countPart := fmt.Sprintf("%s %d", filterLbl, len(m.filtered))
	if len(m.filtered) != len(m.sessions) {
		countPart = fmt.Sprintf("%s %d/%d", filterLbl, len(m.filtered), len(m.sessions))
	}

	var redactStr string
	if m.redact {
		redactStr = m.theme.PillRedactOn.Render(m.tr("脱敏", "redact"))
	} else {
		redactStr = m.theme.PillRedactOff.Render(m.tr("未脱敏", "unredacted"))
	}

	dot := m.theme.Dim.Render(" · ")
	var rightParts []string
	if width >= 72 {
		if m.isZH() {
			rightParts = append(rightParts,
				m.theme.Muted.Render(fmt.Sprintf("今日 %d", stats.today)),
				m.theme.Muted.Render(fmt.Sprintf("近7天 %d", stats.week7)),
			)
		} else {
			rightParts = append(rightParts,
				m.theme.Muted.Render(fmt.Sprintf("today %d", stats.today)),
				m.theme.Muted.Render(fmt.Sprintf("7d %d", stats.week7)),
			)
		}
	}
	rightParts = append(rightParts, m.theme.Muted.Render(countPart), redactStr)
	right := strings.Join(rightParts, dot) + " "

	if visualWidth(brand)+2+visualWidth(right) > width {
		// Compact fallback on very narrow screens: keep count + redact only.
		right = m.theme.Muted.Render(countPart) + dot + redactStr + " "
	}
	if visualWidth(brand)+1+visualWidth(right) > width {
		right = redactStr + " "
	}

	gap := maxInt(1, width-visualWidth(brand)-visualWidth(right))
	return padRight(brand+strings.Repeat(" ", gap)+right, width)
}

// renderIndexFilterBar renders Row 2 of ViewIndex: "● 会话  a:全部  f:精选  / 搜索" + pinned [A] + scroll index.
func (m *Model) renderIndexFilterBar(geom indexLayoutGeom) string {
	cw := geom.contentW
	sidePad := strings.Repeat(" ", geom.padH)

	title := m.theme.PaneTitleFocused.Render("● " + m.tr("会话", "Sessions"))

	agentVal := m.tr("全部", "all")
	agentStyle := m.theme.Muted
	if m.agentFilter != "" {
		agentVal = strings.ToLower(m.agentFilter.ShortCode())
		agentStyle = lipgloss.NewStyle().Foreground(agentTagColor(m.agentFilter))
	}
	agentChip := m.theme.FooterKey.Render("a:") + agentStyle.Render(agentVal)

	noiseVal := m.effectiveNoiseFilterLabel()
	noiseStyle := m.theme.Muted
	if m.noiseFilter != FilterAll && (m.noiseFilter == FilterHeavy || len(m.sessions) > smartFilterMinCorpus) {
		noiseStyle = m.theme.LaneFresh
	}
	noiseChip := m.theme.FooterKey.Render("f:") + noiseStyle.Render(noiseVal)

	var searchPart string
	if m.searchActive {
		m.searchInput.Width = clampInt(cw/3, 8, 34)
		searchPart = m.theme.Primary.Render("/") + " " + m.searchInput.View()
	} else if m.searchQuery != "" {
		searchPart = m.theme.LaneFresh.Render("/" + truncateVisual(m.searchQuery, 26))
	} else {
		searchPart = m.theme.FooterKey.Render("/") + " " + m.theme.FooterDesc.Render(m.tr("搜索", "search"))
	}

	left := title + "   " + agentChip + "  " + noiseChip + "   " + searchPart

	var rightParts []string
	if m.pinnedSummaryA != nil {
		pinTitle := truncateVisual(sessionDisplayTitle(*m.pinnedSummaryA), 22)
		rightParts = append(rightParts, m.theme.PillPin.Render("[A] ")+m.theme.Muted.Render(pinTitle))
	}
	if len(m.filtered) > 0 {
		rightParts = append(rightParts, m.theme.Dim.Render(fmt.Sprintf("%d/%d", m.explorerCursor+1, len(m.filtered))))
	}
	right := strings.Join(rightParts, m.theme.Dim.Render("  "))

	var content string
	if right != "" && visualWidth(left)+2+visualWidth(right) <= cw {
		gap := cw - visualWidth(left) - visualWidth(right)
		content = left + strings.Repeat(" ", gap) + right
	} else if right != "" && cw >= 30 {
		leftBudget := maxInt(10, cw-visualWidth(right)-2)
		lt := truncateVisual(left, leftBudget)
		gap := maxInt(1, cw-visualWidth(lt)-visualWidth(right))
		content = lt + strings.Repeat(" ", gap) + right
	} else {
		content = padRight(left, cw)
	}
	return padRight(sidePad+padRight(content, cw)+sidePad, geom.width)
}

// renderIndexView renders the entire 100% full-screen ViewIndex master table (k9s x tig x Linear).
func (m *Model) renderIndexView() string {
	geom := m.computeIndexLayout()
	w := geom.width
	h := geom.height
	cw := geom.contentW
	sidePad := strings.Repeat(" ", geom.padH)
	now := time.Now()

	// Column layout: generous 50-136 cols for Title/Repo, right-aligned tabular numbers.
	const (
		cursorW = 2 // "▸ "
		timeW   = 5 // "15:20" or "12-25"
		agentW  = 4 // fits 4-cell "代理" and 3-char "cdx " cleanly
		gutter  = 2
	)
	showTime := cw >= 46
	showModel := cw >= 86
	showStatus := cw >= 60

	modelW := 0
	if showModel {
		switch {
		case cw >= 180:
			modelW = 24
		case cw >= 130:
			modelW = 20
		case cw >= 106:
			modelW = 17
		default:
			modelW = 14
		}
	}
	scaleW := 7
	wideScale := false
	if cw >= 94 {
		scaleW = 11 // e.g. "5.1M · 42r"
		wideScale = true
	} else if cw < 52 {
		scaleW = 6
	}
	statusW := 0
	if showStatus {
		statusW = 4 // fits "[A]" or "●" cleanly
	}

	leftFixed := cursorW + agentW + gutter
	if showTime {
		leftFixed += timeW + gutter
	}
	rightFixed := gutter + scaleW
	if showModel {
		rightFixed += gutter + modelW
	}
	if showStatus {
		rightFixed += gutter + statusW
	}
	titleW := maxInt(8, cw-leftFixed-rightFixed)

	// Build Row 3: precision table column header.
	var hdr strings.Builder
	hdr.WriteString(strings.Repeat(" ", cursorW))
	if showTime {
		hdr.WriteString(padRight(m.tr("时间", "TIME"), timeW))
		hdr.WriteString(strings.Repeat(" ", gutter))
	}
	hdr.WriteString(padRight(m.tr("代理", "AGT"), agentW))
	hdr.WriteString(strings.Repeat(" ", gutter))
	hdr.WriteString(padRight(m.tr("任务标题 / 仓库", "TASK TITLE / REPO"), titleW))
	if showModel {
		hdr.WriteString(strings.Repeat(" ", gutter))
		hdr.WriteString(padRight(m.tr("模型", "MODEL"), modelW))
	}
	hdr.WriteString(strings.Repeat(" ", gutter))
	hdr.WriteString(padLeft(m.tr("规模", "SCALE"), scaleW))
	if showStatus {
		hdr.WriteString(strings.Repeat(" ", gutter))
		hdr.WriteString(padLeft(m.tr("状态", "ST"), statusW))
	}
	headerLine := padRight(sidePad+m.theme.Dim.Render(padRight(hdr.String(), cw))+sidePad, w)

	// Assemble full screen rows.
	lines := make([]string, 0, h)
	lines = append(lines, m.renderIndexTopBar(w, now))
	lines = append(lines, m.theme.renderHairlineRow(w, nil, 0))
	lines = append(lines, m.renderIndexFilterBar(geom))
	lines = append(lines, headerLine)

	// Table body rows.
	m.clampExplorerScrollForVisible(geom.tableRows)

	if m.loadingSessions && len(m.sessions) == 0 {
		lines = append(lines, padRight(sidePad+m.theme.Muted.Render(m.tr("正在扫描本机日志…", "Scanning local agent logs…"))+sidePad, w))
		for i := 1; i < geom.tableRows; i++ {
			lines = append(lines, strings.Repeat(" ", w))
		}
	} else if len(m.filtered) == 0 {
		lines = append(lines, padRight(sidePad+m.theme.Muted.Render(m.tr("没有匹配会话", "No matching sessions"))+sidePad, w))
		if geom.tableRows >= 2 && (m.agentFilter != "" || m.searchQuery != "" || m.noiseFilter != FilterAll) {
			lines = append(lines, padRight(sidePad+m.theme.Dim.Render(m.tr("按 f / a 或 / esc 重置筛选", "Press f / a or / esc to reset filters"))+sidePad, w))
			for i := 2; i < geom.tableRows; i++ {
				lines = append(lines, strings.Repeat(" ", w))
			}
		} else {
			for i := 1; i < geom.tableRows; i++ {
				lines = append(lines, strings.Repeat(" ", w))
			}
		}
	} else {
		end := minInt(len(m.filtered), m.explorerScroll+geom.tableRows)
		gapStr := strings.Repeat(" ", gutter)
		for idx := m.explorerScroll; idx < end; idx++ {
			s := m.filtered[idx]
			selected := idx == m.explorerCursor
			isPinnedA := m.pinnedSummaryA != nil && m.pinnedSummaryA.ID == s.ID
			isLoaded := m.currentSummary != nil && m.currentSummary.ID == s.ID

			bg := ColorSelectBg
			sp := withRowBg(lipgloss.NewStyle(), bg, selected)

			var cursorCell string
			if selected {
				cursorCell = withRowBg(m.theme.Primary, bg, true).Render("▸") + sp.Render(" ")
			} else if isLoaded {
				cursorCell = m.theme.Muted.Render("·") + " "
			} else {
				cursorCell = "  "
			}

			var row strings.Builder
			row.WriteString(cursorCell)

			if showTime {
				ts := sessionCompactTime(s, now)
				if ts == "" {
					ts = "—"
				}
				row.WriteString(withRowBg(m.theme.Muted, bg, selected).Render(padRight(ts, timeW)))
				row.WriteString(sp.Render(gapStr))
			}

			row.WriteString(agentChipWithBg(s.Agent, bg, selected))
			row.WriteString(sp.Render(" " + gapStr))

			// Title cell with quiet dim repo prefix ("matrixone · ") + full title.
			repoPrefix, mainTitle := splitRepoAndTitle(s)
			var titleCell string
			titleStyle := m.theme.Text
			if selected {
				titleStyle = lipgloss.NewStyle().Foreground(ColorPrimary).Background(bg)
			}
			repoStyle := withRowBg(m.theme.Muted, bg, selected)
			if repoPrefix != "" && visualWidth(repoPrefix)+6 <= titleW {
				remTitleW := titleW - visualWidth(repoPrefix)
				titleCell = repoStyle.Render(repoPrefix) + titleStyle.Render(padRight(truncateVisual(mainTitle, remTitleW), remTitleW))
			} else {
				full := repoPrefix + mainTitle
				titleCell = titleStyle.Render(padRight(truncateVisual(full, titleW), titleW))
			}
			row.WriteString(titleCell)

			if showModel {
				mdl := primaryModelShort(s.Models)
				mdlStyle := withRowBg(m.theme.Muted, bg, selected)
				if mdl == "—" {
					mdlStyle = withRowBg(m.theme.Dim, bg, selected)
				}
				row.WriteString(sp.Render(gapStr))
				row.WriteString(mdlStyle.Render(padRight(truncateVisual(mdl, modelW), modelW)))
			}

			// Scale cell (right-aligned tabular).
			scaleStr, isHeavy := formatIndexScale(s, wideScale)
			scaleStyle := withRowBg(m.theme.Muted, bg, selected)
			if isHeavy {
				scaleStyle = withRowBg(m.theme.FooterKey, bg, selected)
			}
			row.WriteString(sp.Render(gapStr))
			row.WriteString(scaleStyle.Render(padLeft(scaleStr, scaleW)))

			// Status cell: [A] if pinned, live ●, or colored ● ONLY when evaluated (ZERO '◌' spam!).
			if showStatus {
				row.WriteString(sp.Render(gapStr))
				var stParts []string
				if isPinnedA {
					stParts = append(stParts, withRowBg(m.theme.PillPin, bg, selected).Render("A"))
				}
				if m.watchActive && m.watchSessionID == s.ID && m.watchState == "active" {
					stParts = append(stParts, withRowBg(m.theme.Healthy, bg, selected).Render("●"))
				} else if isEvaluatedHealth(s.HeadlineHealth) {
					stParts = append(stParts, m.theme.healthDotWithBg(s.HeadlineHealth, bg, selected))
				}
				stText := strings.Join(stParts, sp.Render(" "))
				stW := visualWidth(stText)
				if stW < statusW {
					row.WriteString(sp.Render(strings.Repeat(" ", statusW-stW)))
				}
				row.WriteString(stText)
			}

			rowContent := row.String()
			if rw := visualWidth(rowContent); rw < cw {
				rowContent += sp.Render(strings.Repeat(" ", cw-rw))
			}
			lines = append(lines, padRight(sidePad+padRight(rowContent, cw)+sidePad, w))
		}
		for filled := end - m.explorerScroll; filled < geom.tableRows; filled++ {
			lines = append(lines, strings.Repeat(" ", w))
		}
	}

	// Optional breathing blank + 2-line subtle preview footer above bottom hairline.
	if geom.hasPreview {
		if geom.hasBlank {
			lines = append(lines, strings.Repeat(" ", w))
		}
		p1, p2 := m.renderIndexPreviewFooter(cw, now)
		lines = append(lines, padRight(sidePad+padRight(p1, cw)+sidePad, w))
		lines = append(lines, padRight(sidePad+padRight(p2, cw)+sidePad, w))
	}

	lines = append(lines, m.theme.renderHairlineRow(w, nil, 0))
	lines = append(lines, m.renderBottomBar(w))

	// Enforce exact height and width.
	if len(lines) > h {
		lines = lines[:h]
	}
	for len(lines) < h {
		lines = append(lines, strings.Repeat(" ", w))
	}
	for i := range lines {
		lines[i] = padRight(lines[i], w)
	}
	return strings.Join(lines, "\n")
}

// renderIndexPreviewFooter renders a subtle 2-line preview of the highlighted session
// (full CWD path, exact timestamp, source size, rounds, tools, models) with zero chrome.
func (m *Model) renderIndexPreviewFooter(contentW int, now time.Time) (string, string) {
	if len(m.filtered) == 0 {
		return "", ""
	}
	idx := clampInt(m.explorerCursor, 0, len(m.filtered)-1)
	s := m.filtered[idx]

	pathStr := strings.TrimSpace(s.CWD)
	if pathStr == "" {
		pathStr = strings.TrimSpace(s.SourcePath)
	}
	if pathStr == "" {
		pathStr = s.ID
	}

	line1 := "  " + m.theme.Muted.Render(m.tr("路径 ", "path ")) + m.theme.Text.Render(cleanSingleLine(pathStr))
	if s.NativeSessionID != "" && visualWidth(line1)+len(s.NativeSessionID)+6 <= contentW {
		line1 += m.theme.Dim.Render("  ·  " + s.NativeSessionID)
	}

	var meta []string
	meta = append(meta, sessionFullTime(s, now))
	if s.SourceSizeBytes > 0 {
		sz := s.SourceSizeBytes
		meta = append(meta, FormatBytes(&sz))
	}
	if s.RoundCount != nil {
		meta = append(meta, fmt.Sprintf("%d%s", *s.RoundCount, m.tr(" 轮", " rounds")))
	}
	if s.ToolCallCount != nil && *s.ToolCallCount > 0 {
		meta = append(meta, fmt.Sprintf("%d%s", *s.ToolCallCount, m.tr(" 工具", " tools")))
	}
	if s.WallDurationMs != nil {
		meta = append(meta, FormatDuration(s.WallDurationMs))
	}
	if len(s.Models) > 0 {
		meta = append(meta, strings.Join(s.Models, ", "))
	}
	meta = append(meta, s.Agent.DisplayName())

	line2 := "  " + m.theme.Dim.Render(strings.Join(meta, " · "))
	return truncateVisual(line1, contentW), truncateVisual(line2, contentW)
}

// renderExplorer renders the optional compact left quick-switcher rail when toggled via '['
// inside ViewDetail on wide terminals (>= 140 cols).
func (m *Model) renderExplorer(width, height int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	padH := explorerPadH(width)
	contentW := explorerContentWidth(width)

	lines := make([]string, 0, height)

	if m.searchActive {
		m.searchInput.Width = maxInt(4, contentW-3)
		searchLine := m.theme.Primary.Render("/") + " " + m.searchInput.View()
		lines = append(lines, padRight(searchLine, contentW))
	} else {
		filterLabel := m.explorerFilterHeaderLabel()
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
		if m.agentFilter != "" || m.searchQuery != "" || m.noiseFilter != FilterAll {
			lines = append(lines, m.theme.Dim.Render(m.tr("按 f/a 或 / esc 重置", "Press f/a or / esc to reset")))
		}
		return renderFramelessLines(lines, width, height, padH)
	}

	m.clampExplorerScroll(height)
	visibleItems := m.explorerVisibleItems(height)
	end := minInt(len(m.filtered), m.explorerScroll+visibleItems)
	now := time.Now()

	anyDotVisible := false
	for idx := m.explorerScroll; idx < end; idx++ {
		s := m.filtered[idx]
		if isEvaluatedHealth(s.HeadlineHealth) || (m.watchActive && m.watchSessionID == s.ID && m.watchState == "active") {
			anyDotVisible = true
			break
		}
	}

	showTime := contentW >= 26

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

		timePart := ""
		if showTime {
			if ts := sessionCompactTime(s, now); ts != "" {
				timePart = withRowBg(m.theme.Dim, rowBg, selected).Render(ts) + sp.Render(" ")
			}
		}

		tag := agentChipWithBg(s.Agent, rowBg, selected)

		var rightParts []string
		if isPinnedA {
			rightParts = append(rightParts, withRowBg(m.theme.PillPin, rowBg, selected).Render("A"))
		}
		if contentW >= 18 {
			scaleStr, isHeavy := formatSessionScale(s)
			scaleStyle := m.theme.Muted
			if isHeavy {
				scaleStyle = m.theme.FooterKey
			}
			rightParts = append(rightParts, withRowBg(scaleStyle, rowBg, selected).Render(scaleStr))
		}
		if m.watchActive && m.watchSessionID == s.ID && m.watchState == "active" {
			rightParts = append(rightParts, withRowBg(m.theme.Healthy, rowBg, selected).Render("●"))
		} else if isEvaluatedHealth(s.HeadlineHealth) {
			rightParts = append(rightParts, m.theme.healthDotWithBg(s.HeadlineHealth, rowBg, selected))
		} else if anyDotVisible {
			rightParts = append(rightParts, sp.Render(" "))
		}

		rightJoin := sp.Render(" ")
		rightBlock := ""
		if len(rightParts) > 0 {
			rightBlock = rightJoin + strings.Join(rightParts, rightJoin)
		}
		rightW := visualWidth(rightBlock)

		midGap := " "
		if contentW >= 32 && timePart == "" {
			midGap = "  "
		}
		prefixStr := cursorStr + sp.Render(" ") + timePart + tag + sp.Render(midGap)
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
		} else {
			titleRendered = m.theme.Text.Render(titleText)
		}

		row := prefixStr + titleRendered + rightBlock
		lines = append(lines, padRight(row, contentW))
	}

	return renderFramelessLines(lines, width, height, padH)
}
