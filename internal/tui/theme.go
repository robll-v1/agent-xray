package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"agent-xray/internal/ir"
)

// Minimalist 90% monochrome Zinc palette + 3 restrained muted semantic accents.
// All chrome inherits the user's native terminal background (transparent).
const (
	// Legacy palette constants preserved for package API compatibility.
	ColorCanvas     = lipgloss.Color("#09090b")
	ColorPanel      = lipgloss.Color("#111318")
	ColorElevated   = lipgloss.Color("#141820")
	ColorBorder     = lipgloss.Color("#272c36")
	ColorFocus      = lipgloss.Color("#f4f4f5")
	ColorPrimary    = lipgloss.Color("#f4f4f5")
	ColorText       = lipgloss.Color("#d4d4d8")
	ColorTextMuted  = lipgloss.Color("#71717a")
	ColorTextDim    = lipgloss.Color("#3f3f46")
	ColorHairline   = lipgloss.Color("#272c36")
	ColorFooterKey  = lipgloss.Color("#a1a1aa")
	ColorFooterDesc = lipgloss.Color("#52525b")
	ColorSelectBg   = lipgloss.Color("#1a1f29")
	ColorSelectSoft = lipgloss.Color("#141821")
	ColorModalBg    = lipgloss.Color("#141820")

	// Restrained semantic ink (foreground only — never background blocks).
	ColorFreshInput = lipgloss.Color("#7dd3fc") // cool ice
	ColorCacheRead  = lipgloss.Color("#34d399") // muted emerald
	ColorCacheWrite = lipgloss.Color("#818cf8") // calm slate-indigo
	ColorOutput     = lipgloss.Color("#a78bfa") // soft violet
	ColorCompaction = lipgloss.Color("#f472b6") // soft rose
	ColorCacheBreak = lipgloss.Color("#f59e0b") // warm amber
	ColorWait       = lipgloss.Color("#eab308") // warm amber
	ColorError      = lipgloss.Color("#f87171") // soft coral
	ColorEstimated  = lipgloss.Color("#71717a") // zinc muted
	ColorUnknown    = lipgloss.Color("#3f3f46") // zinc dim

	// Health / severity semantic accents.
	ColorHealthy  = lipgloss.Color("#34d399")
	ColorWarning  = lipgloss.Color("#eab308")
	ColorCritical = lipgloss.Color("#f87171")
	ColorInfo     = lipgloss.Color("#7dd3fc")
)

// Theme centralizes prebuilt Lipgloss styles so rendering avoids repeated allocations.
type Theme struct {
	TopBar        lipgloss.Style
	Brand         lipgloss.Style
	TabActive     lipgloss.Style
	TabInactive   lipgloss.Style
	PillLive      lipgloss.Style
	PillIdle      lipgloss.Style
	PillSnap      lipgloss.Style
	PillRedactOn  lipgloss.Style
	PillRedactOff lipgloss.Style
	PillGap       lipgloss.Style
	PillPin       lipgloss.Style

	KPIBar   lipgloss.Style
	KPILabel lipgloss.Style
	KPIValue lipgloss.Style

	PaneTitle        lipgloss.Style
	PaneTitleFocused lipgloss.Style
	BorderNormal     lipgloss.Style
	BorderFocused    lipgloss.Style
	Hairline         lipgloss.Style

	RowSelected lipgloss.Style
	RowNormal   lipgloss.Style
	Primary     lipgloss.Style
	Text        lipgloss.Style
	Muted       lipgloss.Style
	Dim         lipgloss.Style
	Bold        lipgloss.Style

	LaneFresh      lipgloss.Style
	LaneCacheRead  lipgloss.Style
	LaneCacheWrite lipgloss.Style
	LaneOutput     lipgloss.Style
	LaneCompaction lipgloss.Style
	LaneCacheBreak lipgloss.Style
	LaneWait       lipgloss.Style
	LaneError      lipgloss.Style
	LaneEstimated  lipgloss.Style
	LaneUnknown    lipgloss.Style

	SevCritical lipgloss.Style
	SevWarning  lipgloss.Style
	SevInfo     lipgloss.Style
	Healthy     lipgloss.Style

	BannerWarn  lipgloss.Style
	BannerError lipgloss.Style
	HelpBar     lipgloss.Style
	FooterKey   lipgloss.Style
	FooterDesc  lipgloss.Style
	ToastInfo   lipgloss.Style
	ToastError  lipgloss.Style
	HelpModal   lipgloss.Style
}

// DefaultTheme builds the minimalist transparent-canvas Zinc Lipgloss theme.
func DefaultTheme() Theme {
	return Theme{
		TopBar:      lipgloss.NewStyle().Foreground(ColorText),
		Brand:       lipgloss.NewStyle().Foreground(ColorFooterKey).Bold(true),
		TabActive:   lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true),
		TabInactive: lipgloss.NewStyle().Foreground(ColorTextMuted),

		// Status indicators: plain understated foreground ink, zero background blocks.
		PillLive:      lipgloss.NewStyle().Foreground(ColorCacheRead),
		PillIdle:      lipgloss.NewStyle().Foreground(ColorWait),
		PillSnap:      lipgloss.NewStyle().Foreground(ColorTextMuted),
		PillRedactOn:  lipgloss.NewStyle().Foreground(ColorTextMuted),
		PillRedactOff: lipgloss.NewStyle().Foreground(ColorError).Bold(true),
		PillGap:       lipgloss.NewStyle().Foreground(ColorWarning),
		PillPin:       lipgloss.NewStyle().Foreground(ColorCacheWrite),

		KPIBar:   lipgloss.NewStyle().Foreground(ColorText),
		KPILabel: lipgloss.NewStyle().Foreground(ColorTextMuted),
		KPIValue: lipgloss.NewStyle().Foreground(lipgloss.Color("#e4e4e7")),

		PaneTitle:        lipgloss.NewStyle().Foreground(ColorTextMuted),
		PaneTitleFocused: lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true),
		BorderNormal:     lipgloss.NewStyle().Foreground(ColorHairline),
		BorderFocused:    lipgloss.NewStyle().Foreground(ColorFooterDesc),
		Hairline:         lipgloss.NewStyle().Foreground(ColorHairline),

		// Only subtle row highlight uses a whisper-faint background fill.
		RowSelected: lipgloss.NewStyle().
			Background(ColorSelectBg).
			Foreground(ColorPrimary),
		RowNormal: lipgloss.NewStyle().Foreground(ColorText),
		Primary:   lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true),
		Text:      lipgloss.NewStyle().Foreground(ColorText),
		Muted:     lipgloss.NewStyle().Foreground(ColorTextMuted),
		Dim:       lipgloss.NewStyle().Foreground(ColorTextDim),
		Bold:      lipgloss.NewStyle().Foreground(ColorPrimary).Bold(true),

		LaneFresh:      lipgloss.NewStyle().Foreground(ColorFreshInput),
		LaneCacheRead:  lipgloss.NewStyle().Foreground(ColorCacheRead),
		LaneCacheWrite: lipgloss.NewStyle().Foreground(ColorCacheWrite),
		LaneOutput:     lipgloss.NewStyle().Foreground(ColorOutput),
		LaneCompaction: lipgloss.NewStyle().Foreground(ColorCompaction),
		LaneCacheBreak: lipgloss.NewStyle().Foreground(ColorCacheBreak),
		LaneWait:       lipgloss.NewStyle().Foreground(ColorWait),
		LaneError:      lipgloss.NewStyle().Foreground(ColorError),
		LaneEstimated:  lipgloss.NewStyle().Foreground(ColorEstimated),
		LaneUnknown:    lipgloss.NewStyle().Foreground(ColorUnknown),

		SevCritical: lipgloss.NewStyle().Foreground(ColorCritical),
		SevWarning:  lipgloss.NewStyle().Foreground(ColorWarning),
		SevInfo:     lipgloss.NewStyle().Foreground(ColorTextMuted),
		Healthy:     lipgloss.NewStyle().Foreground(ColorHealthy),

		BannerWarn:  lipgloss.NewStyle().Foreground(lipgloss.Color("#a16207")),
		BannerError: lipgloss.NewStyle().Foreground(ColorError),
		HelpBar:     lipgloss.NewStyle().Foreground(ColorFooterDesc),
		FooterKey:   lipgloss.NewStyle().Foreground(ColorFooterKey),
		FooterDesc:  lipgloss.NewStyle().Foreground(ColorFooterDesc),
		ToastInfo:   lipgloss.NewStyle().Foreground(ColorText),
		ToastError:  lipgloss.NewStyle().Foreground(ColorError),

		// Centered '?' Help modal is the sole bordered card in the UI.
		HelpModal: lipgloss.NewStyle().
			Background(ColorModalBg).
			Foreground(ColorText).
			Border(lipgloss.RoundedBorder()).
			BorderForeground(ColorTextDim).
			Padding(1, 3),
	}
}

func agentTagColor(agent ir.AgentKind) lipgloss.Color {
	switch agent {
	case ir.AgentClaudeCode:
		return lipgloss.Color("#d49a6a") // understated muted sand
	case ir.AgentCodex:
		return lipgloss.Color("#5ec29a") // understated muted sage
	case ir.AgentAstra:
		return lipgloss.Color("#7dd3fc") // understated cool ice
	case ir.AgentKiro:
		return lipgloss.Color("#a78bfa") // understated soft lavender
	case ir.AgentAntigravity:
		return lipgloss.Color("#d4b46a") // understated muted ochre
	default:
		return ColorTextMuted
	}
}

// AgentChip renders a clean 3-letter lowercase monospace agent tag with zero brackets or background fill.
func AgentChip(agent ir.AgentKind) string {
	return agentChipWithBg(agent, "", false)
}

func agentChipWithBg(agent ir.AgentKind, bg lipgloss.Color, useBg bool) string {
	code := strings.ToLower(agent.ShortCode())
	if code == "" {
		code = "agt"
	}
	st := lipgloss.NewStyle().Foreground(agentTagColor(agent))
	if useBg {
		st = st.Background(bg)
	}
	return st.Render(padRight(code, 3))
}

func withRowBg(s lipgloss.Style, bg lipgloss.Color, useBg bool) lipgloss.Style {
	if !useBg {
		return s
	}
	return s.Background(bg)
}

// HealthDot renders the restrained health status glyph for a session.
func (t Theme) HealthDot(h ir.HeadlineHealth) string {
	return t.healthDotWithBg(h, "", false)
}

func (t Theme) healthDotWithBg(h ir.HeadlineHealth, bg lipgloss.Color, useBg bool) string {
	switch h {
	case ir.HealthHealthy:
		return withRowBg(t.Healthy, bg, useBg).Render("●")
	case ir.HealthWarning:
		return withRowBg(t.SevWarning, bg, useBg).Render("●")
	case ir.HealthCritical:
		return withRowBg(t.SevCritical, bg, useBg).Render("●")
	default:
		return withRowBg(lipgloss.NewStyle(), bg, useBg).Render(" ")
	}
}

// HealthBadge renders a quiet English health label with no heavy chrome.
func (t Theme) HealthBadge(h ir.HeadlineHealth) string {
	switch h {
	case ir.HealthHealthy:
		return t.Healthy.Render("healthy")
	case ir.HealthWarning:
		return t.SevWarning.Render("warn")
	case ir.HealthCritical:
		return t.SevCritical.Render("critical")
	default:
		return t.Muted.Render("unknown")
	}
}

// SeverityBadge renders a crisp single-glyph minimalist severity indicator.
func (t Theme) SeverityBadge(s ir.Severity) string {
	return t.severityGlyphWithBg(s, "", false)
}

func (t Theme) severityGlyphWithBg(s ir.Severity, bg lipgloss.Color, useBg bool) string {
	switch s {
	case ir.SeverityCritical:
		return withRowBg(t.SevCritical, bg, useBg).Render("×")
	case ir.SeverityWarning:
		return withRowBg(t.SevWarning, bg, useBg).Render("!")
	default:
		return withRowBg(t.Dim, bg, useBg).Render("·")
	}
}

// ComparabilityBadge renders an epistemic comparability indicator in muted parens.
func (t Theme) ComparabilityBadge(c ir.Comparability) string {
	switch c {
	case ir.ComparabilityExact:
		return t.Healthy.Render("(exact)")
	case ir.ComparabilityLowerBound:
		return t.SevWarning.Render("(lower_bound)")
	case ir.ComparabilityIncomparableGap:
		return t.LaneError.Render("(incomparable_gap)")
	default:
		return t.Muted.Render("(" + string(c) + ")")
	}
}

// SpanColor chooses a restrained semantic Lipgloss color for a span.
func SpanColor(span ir.TraceSpan) lipgloss.Color {
	if span.Outcome == ir.OutcomeFailed {
		return ColorError
	}
	switch span.Kind {
	case ir.SpanCompaction:
		return ColorCompaction
	case ir.SpanWait:
		return ColorWait
	case ir.SpanErrorEvent:
		return ColorError
	case ir.SpanThinking:
		return ColorOutput
	case ir.SpanModelRound, ir.SpanProviderAttempt:
		return ColorFreshInput
	case ir.SpanSubagent:
		return ColorCacheWrite
	case ir.SpanToolCall:
		if span.Tool != nil {
			if span.Tool.IsError != nil && *span.Tool.IsError {
				return ColorError
			}
			switch span.Tool.ToolCategory {
			case ir.ToolRead:
				return ColorFreshInput
			case ir.ToolWriteEdit:
				return ColorCacheWrite
			case ir.ToolShell:
				return ColorCacheBreak
			case ir.ToolSearch:
				return ColorCacheRead
			case ir.ToolWeb:
				return ColorFreshInput
			case ir.ToolSubagent:
				return ColorCompaction
			case ir.ToolMCP:
				return ColorOutput
			}
		}
		return ColorEstimated
	default:
		return ColorTextMuted
	}
}

// FormatTokens formats a token count strictly distinguishing nil ("—") from 0 ("0").
func FormatTokens(v *int64) string {
	if v == nil {
		return "—"
	}
	return formatCompactInt64(*v)
}

// FormatTokensQualified formats tokens with optional lower-bound ("≥") or estimated ("~") prefix.
func FormatTokensQualified(v *int64, lowerBound, estimated bool) string {
	if v == nil {
		return "—"
	}
	prefix := ""
	if lowerBound {
		prefix += "≥"
	}
	if estimated {
		prefix += "~"
	}
	return prefix + formatCompactInt64(*v)
}

// FormatSignedTokens formats a signed token delta ("+12.3K", "-4.5K", "0", or "—" for nil).
func FormatSignedTokens(v *int64) string {
	if v == nil {
		return "—"
	}
	if *v > 0 {
		return "+" + formatCompactInt64(*v)
	}
	return formatCompactInt64(*v)
}

// FormatLaneSubtotal formats a disjoint lane rollup with lower-bound and coverage ratio honesty.
func FormatLaneSubtotal(l ir.LaneSubtotal) string {
	if l.Sum == nil {
		return "—"
	}
	base := FormatTokensQualified(l.Sum, l.IsLowerBound, false)
	if l.Observed > 0 && l.Reported < l.Observed {
		return fmt.Sprintf("%s (%d/%d)", base, l.Reported, l.Observed)
	}
	return base
}

func formatCompactInt64(n int64) string {
	sign := ""
	absVal := float64(n)
	if n < 0 {
		sign = "-"
		absVal = -absVal
	}
	switch {
	case absVal < 1000:
		return fmt.Sprintf("%s%d", sign, int64(math.Round(absVal)))
	case absVal < 1_000_000:
		return fmt.Sprintf("%s%.1fK", sign, absVal/1000.0)
	case absVal < 1_000_000_000:
		return fmt.Sprintf("%s%.2fM", sign, absVal/1_000_000.0)
	default:
		return fmt.Sprintf("%s%.2fB", sign, absVal/1_000_000_000.0)
	}
}

// FormatBytes formats a byte count strictly returning "—" for nil.
func FormatBytes(v *int64) string {
	if v == nil {
		return "—"
	}
	n := *v
	sign := ""
	absVal := float64(n)
	if n < 0 {
		sign = "-"
		absVal = -absVal
	}
	switch {
	case absVal < 1024:
		return fmt.Sprintf("%s%d B", sign, int64(math.Round(absVal)))
	case absVal < 1024*1024:
		return fmt.Sprintf("%s%.1f KiB", sign, absVal/1024.0)
	case absVal < 1024*1024*1024:
		return fmt.Sprintf("%s%.1f MiB", sign, absVal/(1024.0*1024.0))
	default:
		return fmt.Sprintf("%s%.2f GiB", sign, absVal/(1024.0*1024.0*1024.0))
	}
}

// FormatDuration formats milliseconds strictly returning "—" for nil.
func FormatDuration(ms *int64) string {
	if ms == nil {
		return "—"
	}
	n := *ms
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	switch {
	case n < 1000:
		return fmt.Sprintf("%s%dms", sign, n)
	case n < 60_000:
		return fmt.Sprintf("%s%.1fs", sign, float64(n)/1000.0)
	case n < 3_600_000:
		mins := n / 60_000
		secs := (n % 60_000) / 1000
		return fmt.Sprintf("%s%dm%02ds", sign, mins, secs)
	default:
		hrs := n / 3_600_000
		mins := (n % 3_600_000) / 60_000
		return fmt.Sprintf("%s%dh%02dm", sign, hrs, mins)
	}
}

// formatDurationCompact formats durations ultra-tersely for 1-line Explorer rows ("7m", "45s", "2h", "—").
func formatDurationCompact(ms *int64) string {
	if ms == nil {
		return "—"
	}
	n := *ms
	if n < 0 {
		n = -n
	}
	switch {
	case n < 1000:
		return fmt.Sprintf("%dms", n)
	case n < 60_000:
		return fmt.Sprintf("%ds", int64(math.Round(float64(n)/1000.0)))
	case n < 3_600_000:
		return fmt.Sprintf("%dm", int64(math.Round(float64(n)/60_000.0)))
	default:
		return fmt.Sprintf("%dh", int64(math.Round(float64(n)/3_600_000.0)))
	}
}

// FormatPercent formats a ratio in [0, 1] as a percentage, returning "—" for nil, NaN, or Inf.
func FormatPercent(ratio *float64) string {
	if ratio == nil || math.IsNaN(*ratio) || math.IsInf(*ratio, 0) {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", (*ratio)*100.0)
}

// FormatInt formats an optional integer strictly returning "—" for nil.
func FormatInt(v *int) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%d", *v)
}

// cleanSingleLine neutralizes embedded line breaks and tabs so a single rendered row never splits.
func cleanSingleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n\t") {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\t", "  ")
	return s
}

// visualWidth returns the conservative display width in terminal cells using both
// lipgloss.Width and ansi.StringWidth so double-width CJK and symbols never overflow.
func visualWidth(s string) int {
	w1 := lipgloss.Width(s)
	w2 := ansi.StringWidth(s)
	if w2 > w1 {
		return w2
	}
	return w1
}

// truncateVisual truncates a string (including ANSI escape sequences and double-width CJK)
// to fit strictly within maxWidth cells under both lipgloss.Width and ansi.StringWidth.
func truncateVisual(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	s = cleanSingleLine(s)
	if visualWidth(s) <= maxWidth {
		return s
	}
	if maxWidth == 1 {
		out := ansi.Truncate(s, 1, "")
		if visualWidth(out) > 1 {
			return ""
		}
		return out
	}
	out := ansi.Truncate(s, maxWidth, "…")
	for budget := maxWidth - 1; visualWidth(out) > maxWidth && budget >= 1; budget-- {
		out = ansi.Truncate(s, budget, "…")
	}
	if visualWidth(out) > maxWidth {
		out = ansi.Truncate(s, maxWidth, "")
	}
	return out
}

// padRight truncates or right-pads s with spaces to exact visual width (CJK & ANSI safe).
func padRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = truncateVisual(s, width)
	w := visualWidth(s)
	if w >= width {
		return s
	}
	return s + strings.Repeat(" ", width-w)
}

// padLeft truncates or left-pads s with spaces to exact visual width (tabular right-align, CJK & ANSI safe).
func padLeft(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = truncateVisual(s, width)
	w := visualWidth(s)
	if w >= width {
		return s
	}
	return strings.Repeat(" ", width-w) + s
}

// renderSingleLine styles a single line at exact display width without ever wrapping onto a second line.
func renderSingleLine(style lipgloss.Style, s string, width int) string {
	if width <= 0 {
		return ""
	}
	padded := padRight(s, width)
	rendered := style.Inline(true).Render(padded)
	if visualWidth(rendered) > width {
		return truncateVisual(rendered, width)
	}
	return rendered
}

// wrapVisualLines wraps plain text by actual terminal display width (CJK-safe, never counts runes as 1 cell).
func wrapVisualLines(s string, maxWidth, maxLines int) []string {
	if maxWidth < 4 {
		maxWidth = 4
	}
	if maxLines <= 0 {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\t", "  ")
	rawLines := strings.Split(s, "\n")
	out := make([]string, 0, minInt(len(rawLines), maxLines))
	for _, rl := range rawLines {
		if len(out) >= maxLines {
			break
		}
		if rl == "" {
			out = append(out, "")
			continue
		}
		var cur strings.Builder
		curW := 0
		for _, r := range rl {
			rs := string(r)
			rw := visualWidth(rs)
			if rw <= 0 {
				rw = 0
			}
			if curW > 0 && curW+rw > maxWidth {
				out = append(out, cur.String())
				if len(out) >= maxLines {
					break
				}
				cur.Reset()
				curW = 0
			}
			if rw > maxWidth {
				continue
			}
			cur.WriteRune(r)
			curW += rw
		}
		if len(out) < maxLines && cur.Len() > 0 {
			out = append(out, cur.String())
		}
	}
	return out
}

func clampInt(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// panePadH returns generous horizontal breathing margin inside a frameless Main/Inspector pane.
func panePadH(outerWidth int) int {
	switch {
	case outerWidth >= 36:
		return 2
	case outerWidth >= 14:
		return 1
	default:
		return 0
	}
}

// explorerPadH returns clean left/right margin inside the frameless Explorer column.
func explorerPadH(outerWidth int) int {
	if outerWidth >= 14 {
		return 1
	}
	return 0
}

// paneContentWidth returns the usable single-line width inside a frameless Main/Inspector pane.
func paneContentWidth(outerWidth int) int {
	pad := panePadH(outerWidth)
	return maxInt(1, outerWidth-pad*2)
}

// explorerContentWidth returns the usable single-line width inside the frameless Explorer pane.
func explorerContentWidth(outerWidth int) int {
	pad := explorerPadH(outerWidth)
	return maxInt(1, outerWidth-pad*2)
}

// renderPaneHeader renders a quiet frameless pane title bar (Row 0 of a pane)
// with a crisp leading dot '●' on the focused pane and right-aligned muted metadata.
func (t Theme) renderPaneHeader(title, rightMeta string, contentW int, focused bool) string {
	var left string
	if focused {
		left = t.PaneTitleFocused.Render("● " + title)
	} else {
		left = t.PaneTitle.Render(title)
	}
	if rightMeta == "" {
		return padRight(left, contentW)
	}
	maxMeta := maxInt(0, contentW-visualWidth(left)-2)
	if maxMeta < 2 {
		return padRight(left, contentW)
	}
	meta := truncateVisual(rightMeta, maxMeta)
	gap := maxInt(1, contentW-visualWidth(left)-visualWidth(meta))
	return padRight(left+strings.Repeat(" ", gap)+meta, contentW)
}

// renderFramelessPane frames lines inside a borderless pane of exact (width x height)
// with horizontal breathing margins and a quiet header + 1 blank line.
func (t Theme) renderFramelessPane(title, rightMeta string, bodyLines []string, width, height, padH int, focused bool) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	contentW := maxInt(1, width-padH*2)
	all := make([]string, 0, height)
	all = append(all, t.renderPaneHeader(title, rightMeta, contentW, focused))
	if height >= 2 {
		all = append(all, "")
	}
	all = append(all, bodyLines...)
	return renderFramelessLines(all, width, height, padH)
}

// renderFramelessLines pads a slice of content lines cleanly into exact (width x height) cells.
func renderFramelessLines(lines []string, width, height, padH int) string {
	if width <= 0 || height <= 0 {
		return ""
	}
	contentW := maxInt(1, width-padH*2)
	sidePad := strings.Repeat(" ", padH)
	out := make([]string, height)
	for i := 0; i < height; i++ {
		if i < len(lines) && lines[i] != "" {
			out[i] = padRight(sidePad+padRight(lines[i], contentW)+sidePad, width)
		} else {
			out[i] = strings.Repeat(" ", width)
		}
	}
	return strings.Join(out, "\n")
}

// renderHairlineRow draws a full-width subtle hairline '─' with optional '┬'/'┴' intersections
// aligned precisely with vertical pane divider columns.
func (t Theme) renderHairlineRow(width int, intersections []int, junction rune) string {
	if width <= 0 {
		return ""
	}
	runes := make([]rune, width)
	for i := range runes {
		runes[i] = '─'
	}
	if junction != 0 {
		for _, x := range intersections {
			if x >= 0 && x < width {
				runes[x] = junction
			}
		}
	}
	return t.Hairline.Render(string(runes))
}

// renderVerticalHairline draws a 1-column subtle vertical hairline '│' spanning height rows.
func (t Theme) renderVerticalHairline(height int) string {
	if height <= 0 {
		return ""
	}
	pipe := t.Hairline.Render("│")
	lines := make([]string, height)
	for i := range lines {
		lines[i] = pipe
	}
	return strings.Join(lines, "\n")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
