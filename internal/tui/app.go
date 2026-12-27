package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

const (
	explorerLoadDebounce = 120 * time.Millisecond
	mouseWheelStep       = 3
)

// ViewMode controls the full-screen 2-level Master-Detail navigation:
// ViewIndex is the default 100%-width session table;
// ViewDetail is the 100%-width 4-tab diagnostic studio.
type ViewMode int

const (
	ViewIndex ViewMode = iota
	ViewDetail
)

// Tab identifies one of the four primary diagnostic views inside ViewDetail.
type Tab int

const (
	TabECG Tab = iota
	TabWaterfall
	TabAudit
	TabDiff
)

// FocusArea tracks which panel receives keyboard navigation.
type FocusArea int

const (
	FocusExplorer FocusArea = iota
	FocusMain
	FocusInspector
)

type paneRect struct {
	x0, x1  int // [x0, x1)
	y0, y1  int // [y0, y1)
	visible bool
}

func (r paneRect) contains(x, y int) bool {
	return r.visible && x >= r.x0 && x < r.x1 && y >= r.y0 && y < r.y1
}

func (r paneRect) width() int {
	return maxInt(0, r.x1-r.x0)
}

func (r paneRect) height() int {
	return maxInt(0, r.y1-r.y0)
}

type tabHitRect struct {
	tab    Tab
	x0, x1 int
}

type layoutRects struct {
	width            int
	height           int
	bodyY            int
	bodyH            int
	explorer         paneRect
	main             paneRect
	inspector        paneRect
	dividers         []int // exact X columns of vertical hairlines '│'
	inspectorOverlay bool
	backRect         tabHitRect // clickable "← 会话" / "← Sessions" in ViewDetail top bar
	tabs             [4]tabHitRect
}

// Async Bubble Tea messages.
type sessionsLoadedMsg struct {
	sessions []ir.TraceSessionSummary
	err      error
}

type loadDebounceMsg struct {
	seq     int
	summary ir.TraceSessionSummary
}

type sessionLoadedMsg struct {
	seq           int
	summary       ir.TraceSessionSummary
	session       *ir.TraceSession
	err           error
	preserveState bool
}

type pinnedSessionALoadedMsg struct {
	session *ir.TraceSession
	err     error
}

type payloadLoadedMsg struct {
	seq    int
	ref    ir.SourceByteRef
	window *adapters.SourceWindow
	err    error
}

type exportDoneMsg struct {
	outPath string
	err     error
}

type handoffDoneMsg struct {
	lines    int
	redacted bool
	err      error
}

type watchStartedMsg struct {
	seq       int
	sessionID string
	ch        <-chan WatchEvent
	cancel    context.CancelFunc
	err       error
}

type watchEventMsg struct {
	seq   int
	event WatchEvent
}

// Model is the root Bubble Tea state machine for Agent X-Ray.
type Model struct {
	backend Backend
	theme   Theme
	lang    string // "zh" (default) or "en"

	width  int
	height int

	viewMode          ViewMode
	activeTab         Tab
	focus             FocusArea
	explorerCollapsed bool // true by default inside ViewDetail so all 4 tabs enjoy 100% full width

	searchActive bool
	searchInput  textinput.Model
	searchQuery  string
	agentFilter  ir.AgentKind
	noiseFilter  noiseFilterMode

	sessions         []ir.TraceSessionSummary
	filtered         []ir.TraceSessionSummary
	explorerCursor   int
	explorerScroll   int
	loadingSessions  bool
	loadingSessionID string
	loadSeq          int
	loadCancel       context.CancelFunc
	debounceSeq      int

	currentSummary *ir.TraceSessionSummary
	currentSession *ir.TraceSession

	redact      bool
	maskHomeDir bool

	// Tab 1 (Overview + Braille ECG) state.
	ecgSelectedRoundIdx int
	ecgLedgerScroll     int
	ecgScaleWindow      bool

	// Tab 2 (Timeline / Execution Tree) state.
	waterfallTreeMode  bool
	waterfallScaleMode waterfallScaleMode
	waterfallCursor    int
	waterfallScroll    int
	waterfallCollapsed map[string]bool
	selectedSpanID     string

	// Tab 3 (pprof Hotspots + Audit) state.
	hotspotMetric hotspotMetric
	auditCursor   int
	auditScroll   int

	// Tab 4 (Diff) state.
	pinnedSummaryA *ir.TraceSessionSummary
	pinnedSessionA *ir.TraceSession
	diffAlignMode  string
	diffReport     *ir.SessionDiffReport
	diffScroll     int

	// Inspector state.
	inspectorOpen       bool
	inspectorSpanID     string
	inspectorRoundIndex *int
	inspectorScroll     int
	payloadSeq          int
	payloadLoading      bool
	payloadRef          *ir.SourceByteRef
	payloadWindow       *adapters.SourceWindow
	payloadErr          string

	// Live Watch state.
	watchActive    bool
	watchState     string // "active" | "idle" | "closed" | ""
	watchSessionID string
	watchSeq       int
	watchCancel    context.CancelFunc
	watchCh        <-chan WatchEvent

	// Overlays & toast feedback.
	helpOpen   bool
	toast      string
	toastIsErr bool
}

// NewModel initializes a standalone Bubble Tea Model with secret redaction enabled
// and Chinese ("zh") as the default UI language.
func NewModel(backend Backend, initialAgent ir.AgentKind) Model {
	return NewModelWithOptions(backend, Options{
		InitialAgent: initialAgent,
		Redact:       true,
		Lang:         LangZH,
	})
}

// NewModelWithRedact initializes a standalone Bubble Tea Model with explicit initial
// secret-redaction state and default Chinese ("zh") UI language.
func NewModelWithRedact(backend Backend, initialAgent ir.AgentKind, redact bool) Model {
	return NewModelWithOptions(backend, Options{
		InitialAgent: initialAgent,
		Redact:       redact,
		Lang:         LangZH,
	})
}

// NewModelWithOptions initializes a standalone Bubble Tea Model with full Options
// (defaulting Lang to "zh" when empty) starting in full-screen ViewIndex.
func NewModelWithOptions(backend Backend, opts Options) Model {
	lang := normalizeLang(opts.Lang)
	ti := textinput.New()
	if lang == LangEN {
		ti.Placeholder = "filter sessions…"
	} else {
		ti.Placeholder = "搜索会话…"
	}
	ti.CharLimit = 96
	ti.Prompt = ""
	ti.TextStyle = lipgloss.NewStyle().Foreground(ColorText)
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(ColorTextDim)

	return Model{
		backend:            backend,
		theme:              DefaultTheme(),
		lang:               lang,
		width:              120,
		height:             36,
		viewMode:           ViewIndex,
		activeTab:          TabECG,
		focus:              FocusExplorer,
		explorerCollapsed:  true,
		searchInput:        ti,
		agentFilter:        opts.InitialAgent,
		loadingSessions:    true,
		redact:             opts.Redact,
		waterfallCollapsed: make(map[string]bool),
		diffAlignMode:      "progress",
	}
}

func (m Model) parseOptions() adapters.ParseOptions {
	opts := adapters.DefaultParseOptions()
	opts.Redact = m.redact
	opts.MaskHomeDir = m.maskHomeDir
	return opts
}

// Init kicks off initial read-only session discovery.
func (m Model) Init() tea.Cmd {
	if m.backend == nil {
		return nil
	}
	return listSessionsCmd(m.backend)
}

func listSessionsCmd(b Backend) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sessions, err := b.ListSessions(ctx)
		return sessionsLoadedMsg{sessions: sessions, err: err}
	}
}

func loadSessionCmd(ctx context.Context, cancel context.CancelFunc, b Backend, summary ir.TraceSessionSummary, opts adapters.ParseOptions, seq int, preserveState bool) tea.Cmd {
	return func() tea.Msg {
		defer cancel()
		sess, err := b.LoadSession(ctx, summary, opts)
		return sessionLoadedMsg{
			seq:           seq,
			summary:       summary,
			session:       sess,
			err:           err,
			preserveState: preserveState,
		}
	}
}

func loadPinnedACmd(b Backend, summary ir.TraceSessionSummary, opts adapters.ParseOptions) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		sess, err := b.LoadSession(ctx, summary, opts)
		return pinnedSessionALoadedMsg{session: sess, err: err}
	}
}

func readPayloadCmd(b Backend, ref ir.SourceByteRef, opts adapters.ParseOptions, seq int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		win, err := b.ReadPayload(ctx, ref, opts, maxPayloadWindowBytes)
		return payloadLoadedMsg{
			seq:    seq,
			ref:    ref,
			window: win,
			err:    err,
		}
	}
}

func exportHTMLCmd(b Backend, sess *ir.TraceSession, opts adapters.ParseOptions) tea.Cmd {
	return func() tea.Msg {
		outPath, err := b.ExportHTML(sess, opts)
		return exportDoneMsg{outPath: outPath, err: err}
	}
}

func copyHandoffCmd(exp HandoffExporter, sess *ir.TraceSession, opts adapters.ParseOptions, lang string) tea.Cmd {
	return func() tea.Msg {
		lines, err := exp.CopyHandoff(sess, opts, lang)
		return handoffDoneMsg{
			lines:    lines,
			redacted: opts.Redact,
			err:      err,
		}
	}
}

func startWatchCmd(b Backend, summary ir.TraceSessionSummary, opts adapters.ParseOptions, seq int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := b.WatchSession(ctx, summary, opts)
		if err != nil {
			cancel()
			return watchStartedMsg{seq: seq, sessionID: summary.ID, err: err}
		}
		return watchStartedMsg{
			seq:       seq,
			sessionID: summary.ID,
			ch:        ch,
			cancel:    cancel,
		}
	}
}

func waitWatchEventCmd(seq int, ch <-chan WatchEvent) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return watchEventMsg{
				seq:   seq,
				event: WatchEvent{LiveState: "closed"},
			}
		}
		return watchEventMsg{seq: seq, event: ev}
	}
}

func (m *Model) cancelInFlightLoad() {
	m.debounceSeq++
	if m.loadCancel != nil {
		m.loadCancel()
		m.loadCancel = nil
	}
}

func (m *Model) stopWatch() {
	m.watchSeq++
	if m.watchCancel != nil {
		m.watchCancel()
		m.watchCancel = nil
	}
	m.watchCh = nil
	m.watchActive = false
	m.watchState = ""
	m.watchSessionID = ""
}

func (m *Model) setToast(msg string, isErr bool) {
	m.toast = msg
	m.toastIsErr = isErr
}

func (m *Model) ensureVisibleFocus() {
	if m.viewMode == ViewIndex {
		m.focus = FocusExplorer
		return
	}
	layout := m.computeLayout()
	switch m.focus {
	case FocusExplorer:
		if !layout.explorer.visible {
			if layout.main.visible {
				m.focus = FocusMain
			} else if layout.inspector.visible {
				m.focus = FocusInspector
			}
		}
	case FocusMain:
		if !layout.main.visible {
			if layout.inspector.visible {
				m.focus = FocusInspector
			} else if layout.explorer.visible {
				m.focus = FocusExplorer
			}
		}
	case FocusInspector:
		if !layout.inspector.visible {
			if layout.main.visible {
				m.focus = FocusMain
			} else if layout.explorer.visible {
				m.focus = FocusExplorer
			}
		}
	}
}

// Update handles terminal resize, mouse actions, keyboard commands, and async backend messages.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
		if msg.Height > 0 {
			m.height = msg.Height
		}
		m.ensureVisibleFocus()
		return m, nil

	case sessionsLoadedMsg:
		m.loadingSessions = false
		if msg.err != nil {
			m.setToast(m.tr("扫描失败: ", "Scan failed: ")+msg.err.Error(), true)
			return m, nil
		}
		m.sessions = msg.sessions
		m.applyFilters()
		// On ViewIndex: ZERO background parsing storms! Wait for Enter / Click / 1-4 / c.
		// If user pressed 'R' while inside ViewDetail, refresh the currently viewed session in place.
		if m.viewMode == ViewDetail && m.currentSummary != nil {
			for _, s := range m.sessions {
				if s.ID == m.currentSummary.ID {
					return m, m.dispatchLoadSession(s, true)
				}
			}
		}
		return m, nil

	case loadDebounceMsg:
		if msg.seq != m.debounceSeq {
			return m, nil
		}
		return m, m.dispatchLoadSession(msg.summary, false)

	case sessionLoadedMsg:
		if msg.seq != m.loadSeq {
			return m, nil
		}
		m.loadCancel = nil
		m.loadingSessionID = ""
		if msg.err != nil {
			m.setToast(m.tr("加载失败: ", "Load failed: ")+msg.err.Error(), true)
			return m, nil
		}
		if msg.session == nil {
			return m, nil
		}
		if msg.preserveState && m.currentSession != nil && m.currentSession.ID == msg.session.ID {
			m.applyInPlaceSessionUpdate(msg.session)
			if m.inspectorOpen && m.payloadRef != nil && m.backend != nil {
				ref := *m.payloadRef
				m.payloadSeq++
				m.payloadLoading = true
				m.payloadErr = ""
				return m, readPayloadCmd(m.backend, ref, m.parseOptions(), m.payloadSeq)
			}
			return m, nil
		}

		// Switched to a new session.
		sCopy := msg.session.TraceSessionSummary
		m.currentSummary = &sCopy
		m.currentSession = msg.session
		m.updateSessionSummaryInLists(msg.session.TraceSessionSummary)

		// Stop watch if it belonged to a different session.
		if m.watchActive && m.watchSessionID != msg.session.ID {
			m.stopWatch()
		}

		m.ecgSelectedRoundIdx = 0
		m.ecgLedgerScroll = 0
		m.waterfallScaleMode = ScaleActive
		m.waterfallCursor = 0
		m.waterfallScroll = 0
		m.selectedSpanID = ""
		m.waterfallCollapsed = make(map[string]bool)
		m.syncWaterfallCursorBySpanID("")
		m.auditCursor = 0
		m.auditScroll = 0
		m.diffScroll = 0
		m.inspectorOpen = false
		m.inspectorSpanID = ""
		m.inspectorRoundIndex = nil
		m.inspectorScroll = 0
		m.payloadLoading = false
		m.payloadRef = nil
		m.payloadWindow = nil
		m.payloadErr = ""
		if m.focus == FocusInspector {
			m.focus = FocusMain
		}

		m.refreshDiffIfReady()
		return m, nil

	case pinnedSessionALoadedMsg:
		if msg.err != nil || msg.session == nil {
			return m, nil
		}
		m.pinnedSessionA = msg.session
		sCopy := msg.session.TraceSessionSummary
		m.pinnedSummaryA = &sCopy
		m.updateSessionSummaryInLists(sCopy)
		m.refreshDiffIfReady()
		return m, nil

	case payloadLoadedMsg:
		if msg.seq != m.payloadSeq {
			return m, nil
		}
		m.payloadLoading = false
		if msg.err != nil {
			m.payloadErr = msg.err.Error()
			m.payloadWindow = nil
			m.setToast(m.tr("原文读取失败: ", "Payload read failed: ")+msg.err.Error(), true)
			return m, nil
		}
		refCopy := msg.ref
		m.payloadRef = &refCopy
		m.payloadWindow = msg.window
		m.payloadErr = ""
		if m.inspectorOpen {
			span, round := m.resolveInspectedTarget()
			total := len(m.buildInspectorLines(span, round, m.inspectorContentWidth()))
			availH := maxInt(1, m.bodyPaneHeight()-inspectorHeaderLines)
			if total > availH {
				m.inspectorScroll = total - availH
			}
		}
		return m, nil

	case exportDoneMsg:
		if msg.err != nil {
			m.setToast(m.tr("导出 HTML 失败: ", "HTML export failed: ")+msg.err.Error(), true)
			return m, nil
		}
		m.setToast(m.tr("已导出离线报告 -> ", "Exported HTML -> ")+msg.outPath, false)
		return m, nil

	case handoffDoneMsg:
		if msg.err != nil {
			m.setToast(m.tr("复制交接简报失败: ", "Copy Handoff failed: ")+msg.err.Error(), true)
			return m, nil
		}
		if msg.redacted {
			m.setToast(fmt.Sprintf(m.tr("已复制脱敏交接简报到剪贴板 (%d 行)", "Copied redacted Handoff brief to clipboard (%d lines)"), msg.lines), false)
		} else {
			m.setToast(fmt.Sprintf(m.tr("已复制交接简报到剪贴板 (%d 行 · 未脱敏)", "Copied unredacted Handoff brief to clipboard (%d lines)"), msg.lines), false)
		}
		return m, nil

	case watchStartedMsg:
		if msg.seq != m.watchSeq {
			if msg.cancel != nil {
				msg.cancel()
			}
			return m, nil
		}
		if msg.err != nil {
			m.watchActive = false
			m.watchState = ""
			m.setToast(m.tr("实时跟踪启动失败: ", "Live Watch failed: ")+msg.err.Error(), true)
			return m, nil
		}
		m.watchActive = true
		m.watchState = "active"
		m.watchSessionID = msg.sessionID
		m.watchCh = msg.ch
		m.watchCancel = msg.cancel
		m.setToast(m.tr("已开启实时跟踪（本机只读增量尾随）", "Live Watch active (local read-only tail)"), false)
		return m, waitWatchEventCmd(m.watchSeq, m.watchCh)

	case watchEventMsg:
		if msg.seq != m.watchSeq {
			return m, nil
		}
		ev := msg.event
		if ev.Err != nil {
			m.setToast(m.tr("跟踪告警: ", "Watch warning: ")+ev.Err.Error(), true)
		}
		if ev.LiveState != "" {
			m.watchState = ev.LiveState
		}
		if ev.Session != nil {
			// Live Watch Invariant: update session in place WITHOUT resetting tab,
			// inspector open state, selected span/round ID, or search filter!
			m.applyInPlaceSessionUpdate(ev.Session)
		}
		if ev.LiveState == "closed" {
			m.stopWatch()
			m.setToast(m.tr("实时跟踪已结束", "Live Watch closed"), false)
			return m, nil
		}
		return m, waitWatchEventCmd(m.watchSeq, m.watchCh)

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

// dispatchLoadSession cancels any pending debounce or in-flight load and starts loading summary immediately (0ms).
func (m *Model) dispatchLoadSession(summary ir.TraceSessionSummary, preserveState bool) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	m.cancelInFlightLoad()
	m.loadSeq++
	m.loadingSessionID = summary.ID
	if !preserveState {
		sCopy := summary
		m.currentSummary = &sCopy
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	m.loadCancel = cancel
	return loadSessionCmd(ctx, cancel, m.backend, summary, m.parseOptions(), m.loadSeq, preserveState)
}

// scheduleDebouncedLoad cancels any in-flight load and schedules LoadSession after explorerLoadDebounce (120ms)
// when browsing inside the optional ViewDetail quick-switcher rail.
func (m *Model) scheduleDebouncedLoad(summary ir.TraceSessionSummary) tea.Cmd {
	if m.backend == nil {
		return nil
	}
	m.cancelInFlightLoad()
	m.loadSeq++
	if m.currentSession != nil && m.currentSession.ID == summary.ID {
		m.loadingSessionID = ""
		return nil
	}
	m.loadingSessionID = summary.ID
	seq := m.debounceSeq
	sCopy := summary
	return tea.Tick(explorerLoadDebounce, func(time.Time) tea.Msg {
		return loadDebounceMsg{seq: seq, summary: sCopy}
	})
}

func (m *Model) clearToast() {
	m.toast = ""
	m.toastIsErr = false
}

func (m *Model) openSessionInDetail(summary ir.TraceSessionSummary, targetTab *Tab) tea.Cmd {
	m.clearToast()
	isDifferent := m.currentSession == nil || m.currentSession.ID != summary.ID
	m.viewMode = ViewDetail
	if targetTab != nil {
		m.activeTab = *targetTab
	} else if isDifferent {
		m.activeTab = TabECG
	}
	if m.searchActive {
		m.searchActive = false
		m.searchInput.Blur()
	}
	m.focus = FocusMain
	if !isDifferent {
		m.cancelInFlightLoad()
		m.loadingSessionID = ""
		m.refreshDiffIfReady()
		return nil
	}
	// Clear stale session from another ID so ViewDetail shows crisp inline loading for this session.
	m.currentSession = nil
	sCopy := summary
	m.currentSummary = &sCopy
	m.inspectorOpen = false
	return m.dispatchLoadSession(summary, false)
}

func (m *Model) returnToIndex() {
	m.clearToast()
	m.viewMode = ViewIndex
	m.inspectorOpen = false
	m.payloadLoading = false
	m.focus = FocusExplorer
}

func (m *Model) applyInPlaceSessionUpdate(updated *ir.TraceSession) {
	if updated == nil {
		return
	}
	var prevRoundNumber *int
	if m.currentSession != nil && m.ecgSelectedRoundIdx >= 0 && m.ecgSelectedRoundIdx < len(m.currentSession.Rounds) {
		rn := m.currentSession.Rounds[m.ecgSelectedRoundIdx].RoundIndex
		prevRoundNumber = &rn
	}
	prevSpanID := m.selectedSpanID

	m.currentSession = updated
	sCopy := updated.TraceSessionSummary
	m.currentSummary = &sCopy
	m.updateSessionSummaryInLists(updated.TraceSessionSummary)

	if len(updated.Rounds) > 0 {
		if prevRoundNumber != nil {
			matched := false
			for i, r := range updated.Rounds {
				if r.RoundIndex == *prevRoundNumber {
					m.ecgSelectedRoundIdx = i
					matched = true
					break
				}
			}
			if !matched {
				m.ecgSelectedRoundIdx = clampInt(m.ecgSelectedRoundIdx, 0, len(updated.Rounds)-1)
			}
		} else {
			m.ecgSelectedRoundIdx = clampInt(m.ecgSelectedRoundIdx, 0, len(updated.Rounds)-1)
		}
	} else {
		m.ecgSelectedRoundIdx = 0
	}

	m.syncWaterfallCursorBySpanID(prevSpanID)

	doc := m.buildAuditDoc(updated, m.mainContentWidth())
	if len(doc.items) > 0 {
		m.auditCursor = clampInt(m.auditCursor, 0, len(doc.items)-1)
	} else {
		m.auditCursor = 0
	}

	if m.pinnedSessionA != nil && m.pinnedSessionA.ID == updated.ID {
		m.pinnedSessionA = updated
		m.pinnedSummaryA = &sCopy
	}
	m.refreshDiffIfReady()
}

func (m *Model) updateSessionSummaryInLists(sum ir.TraceSessionSummary) {
	for i := range m.sessions {
		if m.sessions[i].ID == sum.ID {
			m.sessions[i] = sum
			break
		}
	}
	for i := range m.filtered {
		if m.filtered[i].ID == sum.ID {
			m.filtered[i] = sum
			break
		}
	}
}

func (m *Model) refreshDiffIfReady() {
	if m.backend == nil || m.pinnedSessionA == nil || m.currentSession == nil {
		return
	}
	if m.pinnedSessionA.ID == m.currentSession.ID {
		m.diffReport = nil
		return
	}
	m.diffReport = m.backend.CompareSessions(m.pinnedSessionA, m.currentSession, m.diffAlignMode)
}

// computeLayout is the single source of truth for ViewDetail rendering and mouse hit-testing.
// Vertical grid:
//
//	Row 0: TopBar ("← 会话 │ ● 1 概览  2 时间轴  3 热点  4 对比" + status)
//	Row 1: Full-width KPI Strip
//	Row 2: Full-width subtle hairline '─' (with '┬' ONLY at visible vertical dividers)
//	Rows 3 .. h-3: Pure 100% full-screen Main canvas (plus optional '[' rail on >=140 cols & Inspector split)
//	Row h-2: Full-width subtle hairline '─' (with '┴' ONLY at visible vertical dividers)
//	Row h-1: Minimalist footer hint / toast
func (m Model) computeLayout() layoutRects {
	w := maxInt(20, m.width)
	h := maxInt(10, m.height)
	bodyY := 3
	bodyH := maxInt(3, h-5)

	l := layoutRects{
		width:  w,
		height: h,
		bodyY:  bodyY,
		bodyH:  bodyH,
	}

	_, _, l.backRect, l.tabs = m.topBarLayout(w)

	// Inside ViewDetail, default is pure 100% full-screen (m.explorerCollapsed == true).
	// Pressing '[' on wide terminals (>= 140 cols) toggles an optional left quick-switcher rail.
	explorerVisible := !m.explorerCollapsed && w >= 140

	explorerW := 0
	if explorerVisible {
		if m.inspectorOpen && w < 164 {
			explorerW = 32
		} else {
			explorerW = 34
		}
		if w-explorerW-1 < 48 {
			explorerVisible = false
			explorerW = 0
		}
	}

	remX := 0
	remW := w
	if explorerVisible && explorerW > 0 {
		l.explorer = paneRect{
			x0:      0,
			x1:      explorerW,
			y0:      bodyY,
			y1:      bodyY + bodyH,
			visible: true,
		}
		l.dividers = append(l.dividers, explorerW)
		remX = explorerW + 1
		remW = w - remX
	}

	if m.inspectorOpen {
		if w < 96 {
			l.inspectorOverlay = true
			l.inspector = paneRect{
				x0:      remX,
				x1:      w,
				y0:      bodyY,
				y1:      bodyY + bodyH,
				visible: true,
			}
		} else {
			inspW := clampInt((remW-1)*42/100, 38, 66)
			tabW := remW - 1 - inspW
			if tabW < 30 {
				l.inspectorOverlay = true
				l.inspector = paneRect{
					x0:      remX,
					x1:      w,
					y0:      bodyY,
					y1:      bodyY + bodyH,
					visible: true,
				}
			} else {
				l.main = paneRect{
					x0:      remX,
					x1:      remX + tabW,
					y0:      bodyY,
					y1:      bodyY + bodyH,
					visible: true,
				}
				divX := remX + tabW
				l.dividers = append(l.dividers, divX)
				l.inspector = paneRect{
					x0:      divX + 1,
					x1:      w,
					y0:      bodyY,
					y1:      bodyY + bodyH,
					visible: true,
				}
			}
		}
	} else {
		l.main = paneRect{
			x0:      remX,
			x1:      w,
			y0:      bodyY,
			y1:      bodyY + bodyH,
			visible: true,
		}
	}

	return l
}

func (m Model) isInspectorOverlay() bool {
	return m.computeLayout().inspectorOverlay
}

func (m Model) bodyPaneHeight() int {
	return m.computeLayout().bodyH
}

func (m Model) mainContentWidth() int {
	l := m.computeLayout()
	if l.main.visible {
		return paneContentWidth(l.main.width())
	}
	return paneContentWidth(maxInt(20, l.width-l.explorer.width()))
}

func (m Model) inspectorContentWidth() int {
	l := m.computeLayout()
	if l.inspector.visible {
		return paneContentWidth(l.inspector.width())
	}
	return paneContentWidth(maxInt(20, l.width))
}

func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.helpOpen {
		if msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress {
			m.helpOpen = false
		}
		return m, nil
	}

	if m.viewMode == ViewIndex {
		return m.handleIndexMouse(msg)
	}

	layout := m.computeLayout()
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		return m.handleMouseWheel(layout, msg.X, msg.Y, -mouseWheelStep)
	case tea.MouseButtonWheelDown:
		return m.handleMouseWheel(layout, msg.X, msg.Y, mouseWheelStep)
	case tea.MouseButtonLeft:
		if msg.Action != tea.MouseActionPress {
			return m, nil
		}
		return m.handleMouseLeftClick(layout, msg.X, msg.Y)
	}
	return m, nil
}

func (m Model) handleIndexMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	geom := m.computeIndexLayout()
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		return m.moveIndexCursor(-mouseWheelStep), nil
	case tea.MouseButtonWheelDown:
		return m.moveIndexCursor(mouseWheelStep), nil
	case tea.MouseButtonLeft:
		if msg.Action != tea.MouseActionPress {
			return m, nil
		}
		if msg.Y >= geom.tableStartY && msg.Y < geom.tableStartY+geom.tableRows && len(m.filtered) > 0 {
			m.clampExplorerScrollForVisible(geom.tableRows)
			idx := m.explorerScroll + (msg.Y - geom.tableStartY)
			if idx >= 0 && idx < len(m.filtered) {
				m.explorerCursor = idx
				return m, m.openSessionInDetail(m.filtered[idx], nil)
			}
		}
	}
	return m, nil
}

func (m Model) handleMouseWheel(layout layoutRects, x, y, delta int) (tea.Model, tea.Cmd) {
	if layout.explorer.contains(x, y) {
		return m.moveExplorerCursor(delta, true)
	}
	if layout.inspector.contains(x, y) {
		m.scrollInspector(delta)
		return m, nil
	}
	if layout.main.contains(x, y) {
		m.scrollMain(delta, true)
		return m, nil
	}
	return m.scrollActive(delta, true)
}

func (m Model) handleMouseLeftClick(layout layoutRects, x, y int) (tea.Model, tea.Cmd) {
	// 1. Click Top Bar (Y == 0): "← 会话" returns to ViewIndex; tabs switch ViewDetail tab.
	if y == 0 {
		if layout.backRect.x1 > layout.backRect.x0 && x >= layout.backRect.x0 && x < layout.backRect.x1 {
			m.returnToIndex()
			return m, nil
		}
		for _, tr := range layout.tabs {
			if tr.x1 > tr.x0 && x >= tr.x0 && x < tr.x1 {
				return m.switchTab(tr.tab)
			}
		}
		return m, nil
	}

	// 2. Click optional quick-switcher Explorer rail -> select & load immediately (0ms).
	if layout.explorer.contains(x, y) {
		m.focus = FocusExplorer
		if m.searchActive {
			m.searchActive = false
			m.searchInput.Blur()
		}
		innerY := y - layout.explorer.y0
		if innerY >= explorerHeaderLines && len(m.filtered) > 0 {
			m.clampExplorerScroll(layout.bodyH)
			idx := m.explorerScroll + (innerY-explorerHeaderLines)/explorerItemHeight
			if idx >= 0 && idx < len(m.filtered) {
				m.explorerCursor = idx
				sel := m.filtered[idx]
				if m.currentSession == nil || m.currentSession.ID != sel.ID {
					return m, m.dispatchLoadSession(sel, false)
				}
				m.cancelInFlightLoad()
				m.loadingSessionID = ""
			}
		}
		return m, nil
	}

	// 3. Click Inspector pane -> focus Inspector.
	if layout.inspector.contains(x, y) {
		m.focus = FocusInspector
		return m, nil
	}

	// 4. Click Main pane -> focus Main + hit-test active tab item.
	if layout.main.contains(x, y) {
		m.focus = FocusMain
		if m.currentSession == nil {
			return m, nil
		}
		innerY := y - layout.main.y0
		innerX := x - (layout.main.x0 + panePadH(layout.main.width()))
		paneH := layout.bodyH
		contentW := paneContentWidth(layout.main.width())

		switch m.activeTab {
		case TabWaterfall:
			rows := m.buildWaterfallRows(m.currentSession)
			if len(rows) > 0 && innerY >= waterfallHeaderLines {
				m.clampWaterfallScroll(rows, paneH)
				rowIdx := m.waterfallScroll + (innerY - waterfallHeaderLines)
				if rowIdx >= 0 && rowIdx < len(rows) && rows[rowIdx].isSelectable() {
					clickedID := rows[rowIdx].span.SpanID
					if rowIdx == m.waterfallCursor && m.selectedSpanID == clickedID {
						m.openInspectorTarget(clickedID, rows[rowIdx].span.RoundIndex)
					} else {
						m.waterfallCursor = rowIdx
						m.selectedSpanID = clickedID
					}
				}
			}
		case TabAudit:
			if innerY >= auditHeaderLines {
				doc := m.buildAuditDoc(m.currentSession, contentW)
				availH := maxInt(1, paneH-auditHeaderLines)
				maxScroll := maxInt(0, len(doc.lines)-availH)
				m.auditScroll = clampInt(m.auditScroll, 0, maxScroll)
				vLine := m.auditScroll + (innerY - auditHeaderLines)
				for _, item := range doc.items {
					if vLine >= item.startLine && vLine < item.endLine {
						if item.itemIdx == m.auditCursor {
							m.jumpFromSelectedAuditItem(doc)
						} else {
							m.auditCursor = item.itemIdx
						}
						break
					}
				}
			}
		case TabECG:
			geom := m.computeECGPlotGeom(m.currentSession, contentW, paneH)
			if geom.hasChart && innerY >= geom.pinRowY && innerY <= geom.axisRowY && innerX >= geom.yAxisW && geom.colW > 0 {
				col := (innerX - geom.yAxisW) / geom.colW
				if col >= 0 && col < len(geom.buckets) {
					b := geom.buckets[col]
					if m.ecgSelectedRoundIdx >= b.startIdx && m.ecgSelectedRoundIdx < b.endIdx {
						r := m.currentSession.Rounds[m.ecgSelectedRoundIdx]
						rn := r.RoundIndex
						m.openInspectorTarget(r.SpanID, &rn)
					} else {
						m.ecgSelectedRoundIdx = b.peakIdx
					}
				}
			}
		}
		return m, nil
	}

	return m, nil
}

func (m *Model) scrollInspector(delta int) {
	span, round := m.resolveInspectedTarget()
	total := len(m.buildInspectorLines(span, round, m.inspectorContentWidth()))
	availH := maxInt(1, m.bodyPaneHeight()-inspectorHeaderLines)
	maxScroll := maxInt(0, total-availH)
	m.inspectorScroll = clampInt(m.inspectorScroll+delta, 0, maxScroll)
}

func (m *Model) scrollMain(delta int, isPageOrWheel bool) {
	paneH := m.bodyPaneHeight()
	contentW := m.mainContentWidth()
	switch m.activeTab {
	case TabECG:
		maxLedger := 0
		if m.currentSession != nil {
			maxLedger = maxInt(0, len(m.currentSession.Compactions)+len(m.currentSession.CacheBreaks)-1)
		}
		m.ecgLedgerScroll = clampInt(m.ecgLedgerScroll+delta, 0, maxLedger)
	case TabWaterfall:
		m.moveWaterfallCursor(delta)
		rows := m.buildWaterfallRows(m.currentSession)
		m.clampWaterfallScroll(rows, paneH)
	case TabAudit:
		m.scrollAudit(delta, isPageOrWheel, contentW, paneH)
	case TabDiff:
		maxScroll := 0
		if m.diffReport != nil {
			align := m.diffAlignMode
			if align == "" {
				align = "progress"
			}
			total := len(m.buildDiffContentLines(m.diffReport, contentW, align))
			availH := maxInt(1, paneH-diffHeaderLines)
			maxScroll = maxInt(0, total-availH)
		}
		m.diffScroll = clampInt(m.diffScroll+delta, 0, maxScroll)
	}
}

func (m Model) scrollActive(delta int, isPageOrWheel bool) (tea.Model, tea.Cmd) {
	m.clearToast()
	if m.viewMode == ViewIndex {
		return m.moveIndexCursor(delta), nil
	}
	layout := m.computeLayout()
	if m.focus == FocusInspector && layout.inspector.visible {
		m.scrollInspector(delta)
		return m, nil
	}
	if m.focus == FocusExplorer && layout.explorer.visible {
		return m.moveExplorerCursor(delta, true)
	}
	m.scrollMain(delta, isPageOrWheel)
	return m, nil
}

func (m Model) jumpActiveEdge(toBottom bool) (tea.Model, tea.Cmd) {
	m.clearToast()
	if m.viewMode == ViewIndex {
		if len(m.filtered) == 0 {
			return m, nil
		}
		if toBottom {
			m.explorerCursor = len(m.filtered) - 1
		} else {
			m.explorerCursor = 0
		}
		m.clampExplorerScrollForVisible(m.computeIndexLayout().tableRows)
		return m, nil
	}

	layout := m.computeLayout()
	paneH := m.bodyPaneHeight()
	contentW := m.mainContentWidth()

	if m.focus == FocusInspector && layout.inspector.visible {
		if toBottom {
			span, round := m.resolveInspectedTarget()
			total := len(m.buildInspectorLines(span, round, m.inspectorContentWidth()))
			availH := maxInt(1, paneH-inspectorHeaderLines)
			m.inspectorScroll = maxInt(0, total-availH)
		} else {
			m.inspectorScroll = 0
		}
		return m, nil
	}
	if m.focus == FocusExplorer && layout.explorer.visible {
		if len(m.filtered) == 0 {
			return m, nil
		}
		target := 0
		if toBottom {
			target = len(m.filtered) - 1
		}
		return m.moveExplorerCursor(target-m.explorerCursor, true)
	}

	switch m.activeTab {
	case TabECG:
		if toBottom {
			if m.currentSession != nil {
				m.ecgLedgerScroll = maxInt(0, len(m.currentSession.Compactions)+len(m.currentSession.CacheBreaks)-1)
			}
		} else {
			m.ecgLedgerScroll = 0
		}
	case TabWaterfall:
		m.jumpWaterfallEdge(toBottom, paneH)
	case TabAudit:
		m.jumpAuditEdge(toBottom, contentW, paneH)
	case TabDiff:
		if toBottom {
			if m.diffReport != nil {
				align := m.diffAlignMode
				if align == "" {
					align = "progress"
				}
				total := len(m.buildDiffContentLines(m.diffReport, contentW, align))
				availH := maxInt(1, paneH-diffHeaderLines)
				m.diffScroll = maxInt(0, total-availH)
			}
		} else {
			m.diffScroll = 0
		}
	}
	return m, nil
}

func (m Model) halfPageStep() int {
	if m.viewMode == ViewIndex {
		return maxInt(3, m.computeIndexLayout().tableRows/2)
	}
	layout := m.computeLayout()
	paneH := m.bodyPaneHeight()
	if m.focus == FocusExplorer && layout.explorer.visible {
		return maxInt(2, m.explorerVisibleItems(paneH)/2)
	}
	return maxInt(4, (paneH-2)/2)
}

// moveIndexCursor moves the ViewIndex cursor at 0ms with ZERO background parsing storms!
func (m Model) moveIndexCursor(delta int) Model {
	if len(m.filtered) == 0 {
		return m
	}
	m.explorerCursor = clampInt(m.explorerCursor+delta, 0, len(m.filtered)-1)
	m.clampExplorerScrollForVisible(m.computeIndexLayout().tableRows)
	return m
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Always allow Ctrl+C immediate clean exit.
	if key == "ctrl+c" {
		m.cancelInFlightLoad()
		m.stopWatch()
		return m, tea.Quit
	}

	// Help modal intercepts keys cleanly.
	if m.helpOpen {
		if key == "?" || key == "esc" || key == "q" {
			m.helpOpen = false
		}
		return m, nil
	}

	// Active fuzzy search input handling (works inline in ViewIndex FilterBar AND ViewDetail '[' rail).
	if m.searchActive {
		switch key {
		case "esc":
			m.searchActive = false
			m.searchInput.Blur()
			m.searchInput.SetValue("")
			m.searchQuery = ""
			m.applyFilters()
			m.clampExplorerScrollForVisible(m.activeIndexVisibleRows())
			if m.viewMode == ViewDetail {
				return m, m.maybeLoadSelectedExplorerSession()
			}
			return m, nil
		case "enter":
			m.searchActive = false
			m.searchInput.Blur()
			m.searchQuery = m.searchInput.Value()
			m.applyFilters()
			m.clampExplorerScrollForVisible(m.activeIndexVisibleRows())
			if m.viewMode == ViewDetail {
				return m, m.maybeLoadSelectedExplorerSession()
			}
			return m, nil
		case "up", "ctrl+p":
			if m.viewMode == ViewIndex {
				return m.moveIndexCursor(-1), nil
			}
			return m.moveExplorerCursor(-1, true)
		case "down", "ctrl+n":
			if m.viewMode == ViewIndex {
				return m.moveIndexCursor(1), nil
			}
			return m.moveExplorerCursor(1, true)
		default:
			var cmd tea.Cmd
			m.searchInput, cmd = m.searchInput.Update(msg)
			m.searchQuery = m.searchInput.Value()
			m.applyFilters()
			m.clampExplorerScrollForVisible(m.activeIndexVisibleRows())
			return m, cmd
		}
	}

	switch key {
	case "q":
		m.cancelInFlightLoad()
		m.stopWatch()
		return m, tea.Quit

	case "?":
		m.helpOpen = true
		return m, nil

	case "y", "f2":
		if m.isZH() {
			m.lang = LangEN
			m.searchInput.Placeholder = "filter sessions…"
			m.setToast("UI language switched to English (press y / F2 for 中文)", false)
		} else {
			m.lang = LangZH
			m.searchInput.Placeholder = "搜索会话…"
			m.setToast("已切换界面语言：中文（按 y / F2 切换英文）", false)
		}
		return m, nil

	case "backspace":
		if m.viewMode == ViewDetail {
			m.returnToIndex()
			return m, nil
		}
		return m, nil

	case "esc":
		if m.viewMode == ViewDetail {
			// Layered back-out inside ViewDetail: Inspector -> return smoothly to ViewIndex!
			if m.inspectorOpen {
				m.inspectorOpen = false
				m.payloadLoading = false
				m.focus = FocusMain
				m.ensureVisibleFocus()
				return m, nil
			}
			m.returnToIndex()
			return m, nil
		}
		// Inside ViewIndex: clear search filter -> clear toast.
		if m.searchQuery != "" {
			m.searchQuery = ""
			m.searchInput.SetValue("")
			m.applyFilters()
			m.clampExplorerScrollForVisible(m.computeIndexLayout().tableRows)
			return m, nil
		}
		m.toast = ""
		return m, nil

	case "1":
		return m.switchTab(TabECG)
	case "2":
		return m.switchTab(TabWaterfall)
	case "3":
		return m.switchTab(TabAudit)
	case "4":
		return m.switchTab(TabDiff)

	case "[":
		if m.viewMode == ViewIndex {
			return m, nil
		}
		if m.inspectorOpen && m.focus == FocusInspector {
			m.stepInspector(-1)
			return m, nil
		}
		if m.width < 140 {
			m.setToast(m.tr("窄屏默认全屏视图 — 按 Esc 返回完整会话列表", "Full-screen canvas on <140 cols — press Esc for Sessions"), false)
			return m, nil
		}
		m.explorerCollapsed = !m.explorerCollapsed
		if m.explorerCollapsed && m.focus == FocusExplorer {
			m.focus = FocusMain
		}
		return m, nil

	case "]":
		if m.viewMode == ViewDetail && m.inspectorOpen && m.focus == FocusInspector {
			m.stepInspector(1)
			return m, nil
		}
		return m, nil

	case "n":
		if m.viewMode == ViewDetail && m.inspectorOpen {
			m.stepInspector(1)
			return m, nil
		}
		return m, nil

	case "p":
		if m.viewMode == ViewDetail && m.inspectorOpen {
			m.stepInspector(-1)
			return m, nil
		}
		return m, nil

	case "tab":
		if m.viewMode == ViewDetail {
			m.cycleFocus(1)
		}
		return m, nil

	case "shift+tab":
		if m.viewMode == ViewDetail {
			m.cycleFocus(-1)
		}
		return m, nil

	case "/":
		if m.viewMode == ViewIndex {
			m.searchActive = true
			m.searchInput.SetValue(m.searchQuery)
			m.searchInput.Focus()
			return m, textinput.Blink
		}
		// In ViewDetail: open search in quick-switcher rail if wide, or pop to ViewIndex search!
		if m.width >= 140 && !m.explorerCollapsed {
			m.focus = FocusExplorer
		} else {
			m.returnToIndex()
		}
		m.searchActive = true
		m.searchInput.SetValue(m.searchQuery)
		m.searchInput.Focus()
		return m, textinput.Blink

	case "a":
		m.agentFilter = nextAgentFilter(m.agentFilter)
		m.applyFilters()
		m.clampExplorerScrollForVisible(m.activeIndexVisibleRows())
		label := m.tr("全部", "ALL")
		if m.agentFilter != "" {
			label = m.agentFilter.DisplayName()
		}
		m.setToast(m.tr("代理筛选: ", "Agent filter: ")+label, false)
		if m.viewMode == ViewDetail && !m.explorerCollapsed {
			return m, m.maybeLoadSelectedExplorerSession()
		}
		return m, nil

	case "f":
		m.noiseFilter = nextNoiseFilter(m.noiseFilter)
		m.applyFilters()
		m.clampExplorerScrollForVisible(m.activeIndexVisibleRows())
		lbl := m.noiseFilter.label(m.isZH())
		m.setToast(fmt.Sprintf("%s%s (%d/%d)", m.tr("会话筛选: ", "Session filter: "), lbl, len(m.filtered), len(m.sessions)), false)
		if m.viewMode == ViewDetail && !m.explorerCollapsed {
			return m, m.maybeLoadSelectedExplorerSession()
		}
		return m, nil

	case "s":
		if m.viewMode == ViewDetail && m.activeTab == TabECG {
			m.ecgScaleWindow = !m.ecgScaleWindow
			if m.ecgScaleWindow {
				m.setToast(m.tr("心电图 Y 轴: 窗口上限", "ECG Y-axis: window limit"), false)
			} else {
				m.setToast(m.tr("心电图 Y 轴: 自适应", "ECG Y-axis: adaptive"), false)
			}
		}
		return m, nil

	case "m":
		if m.viewMode == ViewDetail && m.activeTab == TabAudit {
			m.hotspotMetric = nextHotspotMetric(m.hotspotMetric)
			m.auditCursor = 0
			m.auditScroll = 0
			m.setToast(m.tr("热点排序: ", "Hotspots metric: ")+m.hotspotMetric.label(m.isZH()), false)
		}
		return m, nil

	case "z":
		if m.viewMode == ViewDetail && m.activeTab == TabWaterfall {
			prevID := m.selectedSpanID
			if m.waterfallTreeMode {
				m.waterfallTreeMode = false
			}
			m.waterfallScaleMode = nextWaterfallScaleMode(m.waterfallScaleMode)
			m.syncWaterfallCursorBySpanID(prevID)
			rows := m.buildWaterfallRows(m.currentSession)
			m.clampWaterfallScroll(rows, m.bodyPaneHeight())
			m.setToast(m.tr("时间轴比例: ", "Timeline scale: ")+m.waterfallScaleMode.label(m.isZH()), false)
		}
		return m, nil

	case "R":
		if m.backend == nil {
			return m, nil
		}
		m.loadingSessions = true
		m.setToast(m.tr("正在重新扫描本机代理日志…", "Rescanning local agent logs…"), false)
		return m, listSessionsCmd(m.backend)

	case "r":
		m.redact = !m.redact
		if m.redact {
			m.setToast(m.tr("脱敏已开启", "Redaction ON"), false)
		} else {
			m.setToast(m.tr("脱敏已关闭", "Redaction OFF"), false)
		}
		var cmds []tea.Cmd
		if m.currentSummary != nil && m.currentSession != nil && m.backend != nil {
			cmds = append(cmds, m.dispatchLoadSession(*m.currentSummary, true))
		}
		if m.pinnedSummaryA != nil && m.backend != nil && (m.currentSummary == nil || m.pinnedSummaryA.ID != m.currentSummary.ID) {
			cmds = append(cmds, loadPinnedACmd(m.backend, *m.pinnedSummaryA, m.parseOptions()))
		}
		if m.watchActive && m.currentSummary != nil && m.backend != nil {
			sum := *m.currentSummary
			m.stopWatch()
			m.watchSeq++
			m.watchActive = true
			m.watchState = "active"
			m.watchSessionID = sum.ID
			cmds = append(cmds, startWatchCmd(m.backend, sum, m.parseOptions(), m.watchSeq))
		}
		return m, tea.Batch(cmds...)

	case "w":
		if m.watchActive {
			m.stopWatch()
			m.setToast(m.tr("已停止实时跟踪", "Live Watch stopped"), false)
			return m, nil
		}
		var target *ir.TraceSessionSummary
		if m.viewMode == ViewDetail && m.currentSummary != nil {
			target = m.currentSummary
		} else if len(m.filtered) > 0 {
			s := m.filtered[clampInt(m.explorerCursor, 0, len(m.filtered)-1)]
			target = &s
		}
		if target == nil || m.backend == nil {
			m.setToast(m.tr("请先选中一个会话再开启实时跟踪", "Select a session before starting Live Watch"), true)
			return m, nil
		}
		m.watchSeq++
		m.watchActive = true
		m.watchState = "active"
		m.watchSessionID = target.ID
		return m, startWatchCmd(m.backend, *target, m.parseOptions(), m.watchSeq)

	case "e":
		if m.currentSession == nil || m.backend == nil {
			m.setToast(m.tr("请先打开一个会话再导出 HTML 报告", "Open a session before exporting HTML"), true)
			return m, nil
		}
		m.setToast(m.tr("正在导出离线 HTML 报告…", "Exporting offline HTML snapshot…"), false)
		return m, exportHTMLCmd(m.backend, m.currentSession, m.parseOptions())

	case "x":
		return m.handleCopyHandoff()

	case "c":
		return m.handlePinOrDiff(false)

	case "C":
		return m.handlePinOrDiff(true)

	case "t":
		if m.viewMode == ViewDetail && m.activeTab == TabWaterfall {
			m.clearToast()
			prevID := m.selectedSpanID
			m.waterfallTreeMode = !m.waterfallTreeMode
			m.syncWaterfallCursorBySpanID(prevID)
			return m, nil
		}
		if m.viewMode == ViewDetail && m.activeTab == TabDiff {
			if m.diffAlignMode == "round" {
				m.diffAlignMode = "progress"
			} else {
				m.diffAlignMode = "round"
			}
			m.refreshDiffIfReady()
			m.setToast(m.tr("对比对齐方式: ", "Diff alignment: ")+alignModeLabel(m.diffAlignMode, m.isZH()), false)
			return m, nil
		}
		return m, nil

	case "i":
		if m.viewMode == ViewIndex {
			return m.handleEnter()
		}
		if m.inspectorOpen {
			m.inspectorOpen = false
			m.focus = FocusMain
			m.ensureVisibleFocus()
			return m, nil
		}
		m.openInspectorForCurrentContext()
		return m, nil

	case "enter":
		return m.handleEnter()

	case "L":
		if m.viewMode == ViewDetail {
			return m.handleLoadRawPayload()
		}
		return m, nil

	case "j", "down":
		return m.scrollActive(1, false)

	case "k", "up":
		return m.scrollActive(-1, false)

	case " ", "pgdown", "ctrl+d":
		return m.scrollActive(m.halfPageStep(), true)

	case "b", "pgup", "ctrl+u":
		return m.scrollActive(-m.halfPageStep(), true)

	case "g":
		return m.jumpActiveEdge(false)

	case "G":
		return m.jumpActiveEdge(true)

	case "h", "left":
		return m.handleHorizontal(-1)

	case "l", "right":
		return m.handleHorizontal(1)
	}

	return m, nil
}

func (m Model) handleCopyHandoff() (tea.Model, tea.Cmd) {
	if m.backend == nil {
		return m, nil
	}
	if m.currentSession == nil {
		m.setToast(m.tr("请先按 Enter 打开会话后再复制交接简报", "Open a session before copying a Handoff brief"), false)
		return m, nil
	}
	exp, ok := m.backend.(HandoffExporter)
	if !ok {
		m.setToast(m.tr("当前后端未启用剪贴板交接简报导出", "Clipboard Handoff export not enabled on this backend"), false)
		return m, nil
	}
	return m, copyHandoffCmd(exp, m.currentSession, m.parseOptions(), m.lang)
}

func (m Model) switchTab(tab Tab) (tea.Model, tea.Cmd) {
	m.clearToast()
	// Pressing 1/2/3/4 while on ViewIndex immediately loads the highlighted session and enters ViewDetail on that tab!
	if m.viewMode == ViewIndex {
		if len(m.filtered) == 0 {
			m.activeTab = tab
			m.viewMode = ViewDetail
			m.focus = FocusMain
			return m, nil
		}
		sel := m.filtered[clampInt(m.explorerCursor, 0, len(m.filtered)-1)]
		tCopy := tab
		return m, m.openSessionInDetail(sel, &tCopy)
	}

	m.activeTab = tab
	if m.inspectorOpen && m.isInspectorOverlay() {
		m.inspectorOpen = false
	}
	m.focus = FocusMain
	if tab == TabDiff {
		m.refreshDiffIfReady()
	}
	m.ensureVisibleFocus()
	return m, nil
}

func (m *Model) cycleFocus(dir int) {
	layout := m.computeLayout()
	order := make([]FocusArea, 0, 3)
	if layout.explorer.visible {
		order = append(order, FocusExplorer)
	}
	if layout.main.visible {
		order = append(order, FocusMain)
	}
	if layout.inspector.visible {
		order = append(order, FocusInspector)
	}
	if len(order) == 0 {
		return
	}
	idx := -1
	for i, f := range order {
		if f == m.focus {
			idx = i
			break
		}
	}
	if idx < 0 {
		m.focus = order[0]
		return
	}
	next := (idx + dir + len(order)) % len(order)
	m.focus = order[next]
}

// moveExplorerCursor moves cursor in the optional ViewDetail quick-switcher rail with 120ms debounce.
func (m Model) moveExplorerCursor(delta int, debounced bool) (tea.Model, tea.Cmd) {
	if len(m.filtered) == 0 {
		return m, nil
	}
	next := clampInt(m.explorerCursor+delta, 0, len(m.filtered)-1)
	if next == m.explorerCursor {
		return m, nil
	}
	m.explorerCursor = next
	m.clampExplorerScroll(m.bodyPaneHeight())

	sel := m.filtered[m.explorerCursor]
	if m.currentSession != nil && m.currentSession.ID == sel.ID {
		m.cancelInFlightLoad()
		m.loadingSessionID = ""
		return m, nil
	}
	if debounced {
		return m, m.scheduleDebouncedLoad(sel)
	}
	return m, m.dispatchLoadSession(sel, false)
}

func (m *Model) maybeLoadSelectedExplorerSession() tea.Cmd {
	if len(m.filtered) == 0 {
		return nil
	}
	sel := m.filtered[m.explorerCursor]
	if m.currentSession != nil && m.currentSession.ID == sel.ID {
		m.cancelInFlightLoad()
		m.loadingSessionID = ""
		return nil
	}
	return m.dispatchLoadSession(sel, false)
}

func (m Model) handleHorizontal(dir int) (tea.Model, tea.Cmd) {
	m.clearToast()
	if m.viewMode == ViewIndex {
		if dir > 0 {
			return m.handleEnter()
		}
		return m, nil
	}

	layout := m.computeLayout()

	if m.focus == FocusExplorer {
		if dir > 0 && layout.main.visible {
			m.focus = FocusMain
		}
		return m, nil
	}

	if m.focus == FocusInspector {
		if dir < 0 && layout.main.visible {
			m.focus = FocusMain
		}
		return m, nil
	}

	// FocusMain behavior.
	if m.activeTab == TabECG && m.currentSession != nil && len(m.currentSession.Rounds) > 0 {
		if dir < 0 {
			if m.ecgSelectedRoundIdx > 0 {
				m.ecgSelectedRoundIdx--
				return m, nil
			}
			if layout.explorer.visible {
				m.focus = FocusExplorer
			}
			return m, nil
		}
		if dir > 0 {
			if m.ecgSelectedRoundIdx < len(m.currentSession.Rounds)-1 {
				m.ecgSelectedRoundIdx++
				return m, nil
			}
			if layout.inspector.visible {
				m.focus = FocusInspector
			}
			return m, nil
		}
	}

	if m.activeTab == TabWaterfall && m.waterfallTreeMode {
		if r := m.selectedWaterfallRow(); r != nil {
			if dir < 0 && r.hasChildren && !r.collapsed {
				m.waterfallCollapsed[r.span.SpanID] = true
				m.syncWaterfallCursorBySpanID(r.span.SpanID)
				return m, nil
			}
			if dir > 0 && r.hasChildren && r.collapsed {
				delete(m.waterfallCollapsed, r.span.SpanID)
				m.syncWaterfallCursorBySpanID(r.span.SpanID)
				return m, nil
			}
		}
	}

	if dir < 0 && layout.explorer.visible {
		m.focus = FocusExplorer
	} else if dir > 0 && layout.inspector.visible {
		m.focus = FocusInspector
	}
	return m, nil
}

// stepInspector seamlessly steps to the next/previous span or round without closing the Inspector.
func (m *Model) stepInspector(dir int) {
	if !m.inspectorOpen || m.currentSession == nil {
		return
	}
	prevFocus := m.focus
	if m.activeTab == TabECG && len(m.currentSession.Rounds) > 0 {
		nextIdx := clampInt(m.ecgSelectedRoundIdx+dir, 0, len(m.currentSession.Rounds)-1)
		if nextIdx != m.ecgSelectedRoundIdx {
			m.ecgSelectedRoundIdx = nextIdx
			r := m.currentSession.Rounds[nextIdx]
			rn := r.RoundIndex
			m.openInspectorTarget(r.SpanID, &rn)
			m.focus = prevFocus
		}
		return
	}

	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) > 0 {
		m.moveWaterfallCursor(dir)
		m.clampWaterfallScroll(rows, m.bodyPaneHeight())
		if sp := m.selectedWaterfallSpan(); sp != nil {
			m.openInspectorTarget(sp.SpanID, sp.RoundIndex)
			m.focus = prevFocus
		}
		return
	}
	if len(m.currentSession.Rounds) > 0 {
		nextIdx := clampInt(m.ecgSelectedRoundIdx+dir, 0, len(m.currentSession.Rounds)-1)
		m.ecgSelectedRoundIdx = nextIdx
		r := m.currentSession.Rounds[nextIdx]
		rn := r.RoundIndex
		m.openInspectorTarget(r.SpanID, &rn)
		m.focus = prevFocus
	}
}

func (m Model) handlePinOrDiff(forceRepin bool) (tea.Model, tea.Cmd) {
	if m.viewMode == ViewIndex {
		if len(m.filtered) == 0 {
			m.setToast(m.tr("当前没有可固定用于对比的会话", "No session available to pin for Diff"), true)
			return m, nil
		}
		sel := m.filtered[clampInt(m.explorerCursor, 0, len(m.filtered)-1)]
		if forceRepin || m.pinnedSummaryA == nil {
			sCopy := sel
			m.pinnedSummaryA = &sCopy
			m.diffReport = nil
			var cmd tea.Cmd
			if m.currentSession != nil && m.currentSession.ID == sel.ID {
				m.pinnedSessionA = m.currentSession
			} else {
				m.pinnedSessionA = nil
				if m.backend != nil {
					cmd = loadPinnedACmd(m.backend, sel, m.parseOptions())
				}
			}
			m.setToast(m.tr(
				"已固定基线 [A] "+sessionDisplayTitle(sCopy)+" — 高亮目标会话再按 c 立即对比",
				"Pinned [A] "+sessionDisplayTitle(sCopy)+" — highlight target B and press c to compare",
			), false)
			return m, cmd
		}
		if m.pinnedSummaryA.ID == sel.ID {
			m.pinnedSummaryA = nil
			m.pinnedSessionA = nil
			m.diffReport = nil
			m.setToast(m.tr("已清除对比基线 [A]", "Cleared Diff baseline [A]"), false)
			return m, nil
		}
		// Second distinct session pressed with 'c' directly from ViewIndex -> jump straight into full-screen 4 对比!
		tabDiff := TabDiff
		m.diffScroll = 0
		var cmds []tea.Cmd
		if m.pinnedSessionA == nil && m.backend != nil {
			cmds = append(cmds, loadPinnedACmd(m.backend, *m.pinnedSummaryA, m.parseOptions()))
		}
		if loadCmd := m.openSessionInDetail(sel, &tabDiff); loadCmd != nil {
			cmds = append(cmds, loadCmd)
		}
		m.setToast(m.tr(
			"正在对比 A vs B ("+alignModeLabel(m.diffAlignMode, true)+")",
			"Comparing A vs B ("+m.diffAlignMode+")",
		), false)
		return m, tea.Batch(cmds...)
	}

	// Inside ViewDetail.
	if m.currentSession == nil {
		m.setToast(m.tr("当前没有可固定用于对比的会话", "No session loaded to pin for Diff"), true)
		return m, nil
	}
	if forceRepin || m.pinnedSessionA == nil {
		sCopy := m.currentSession.TraceSessionSummary
		m.pinnedSummaryA = &sCopy
		m.pinnedSessionA = m.currentSession
		m.diffReport = nil
		m.returnToIndex()
		m.setToast(m.tr(
			"已固定基线 [A] "+sessionDisplayTitle(sCopy)+" — 选择目标会话 B 按 c 立即对比",
			"Pinned [A] "+sessionDisplayTitle(sCopy)+" — select session B and press c to compare",
		), false)
		return m, nil
	}
	if m.pinnedSessionA.ID == m.currentSession.ID {
		if m.activeTab == TabDiff {
			m.pinnedSummaryA = nil
			m.pinnedSessionA = nil
			m.diffReport = nil
			m.setToast(m.tr("已清除对比基线 [A]", "Cleared Diff baseline [A]"), false)
			return m, nil
		}
		m.returnToIndex()
		m.setToast(m.tr(
			"已固定基线 [A] — 请选择另一个会话 B 按 c 对比",
			"Baseline [A] already pinned — pick session B and press c to compare",
		), false)
		return m, nil
	}
	m.activeTab = TabDiff
	m.focus = FocusMain
	m.diffScroll = 0
	m.refreshDiffIfReady()
	m.setToast(m.tr(
		"正在对比 A vs B ("+alignModeLabel(m.diffAlignMode, true)+")",
		"Comparing A vs B ("+m.diffAlignMode+")",
	), false)
	return m, nil
}

func (m Model) handleEnter() (tea.Model, tea.Cmd) {
	if m.viewMode == ViewIndex {
		if len(m.filtered) == 0 {
			return m, nil
		}
		sel := m.filtered[clampInt(m.explorerCursor, 0, len(m.filtered)-1)]
		return m, m.openSessionInDetail(sel, nil)
	}

	if m.focus == FocusExplorer {
		if len(m.filtered) == 0 {
			return m, nil
		}
		sel := m.filtered[m.explorerCursor]
		m.focus = FocusMain
		if m.currentSession == nil || m.currentSession.ID != sel.ID {
			return m, m.dispatchLoadSession(sel, false)
		}
		m.cancelInFlightLoad()
		m.loadingSessionID = ""
		return m, nil
	}

	if m.activeTab == TabAudit && m.currentSession != nil {
		doc := m.buildAuditDoc(m.currentSession, m.mainContentWidth())
		m.jumpFromSelectedAuditItem(doc)
		return m, nil
	}

	m.openInspectorForCurrentContext()
	return m, nil
}

// jumpFromSelectedAuditItem jumps from either a pprof Hotspot row OR a DiagnosticFinding row
// straight to its sample/offending span in Tab 2 (时间轴) and opens the Inspector!
func (m *Model) jumpFromSelectedAuditItem(doc auditDoc) {
	if m.currentSession == nil {
		return
	}
	if len(doc.items) == 0 {
		m.openInspectorForCurrentContext()
		return
	}
	idx := clampInt(m.auditCursor, 0, len(doc.items)-1)
	item := doc.items[idx]

	if item.kind == auditItemHotspot && item.hotspotIdx >= 0 && item.hotspotIdx < len(doc.hotspots) {
		hr := doc.hotspots[item.hotspotIdx]
		targetSpanID := hr.sampleSpanID
		var targetRoundIdx *int
		for _, sp := range m.currentSession.Spans {
			if sp.SpanID == targetSpanID {
				targetRoundIdx = sp.RoundIndex
				break
			}
		}
		m.activeTab = TabWaterfall
		m.syncWaterfallCursorBySpanID(targetSpanID)
		if targetSpanID == "" {
			if sp := m.selectedWaterfallSpan(); sp != nil {
				targetSpanID = sp.SpanID
				targetRoundIdx = sp.RoundIndex
			}
		}
		m.openInspectorTarget(targetSpanID, targetRoundIdx)
		return
	}

	if item.kind == auditItemFinding && item.findingIdx >= 0 && item.findingIdx < len(doc.findings) {
		f := doc.findings[item.findingIdx]
		targetSpanID := ""
		var targetRoundIdx *int
		if len(f.EvidenceSpanIDs) > 0 {
			targetSpanID = f.EvidenceSpanIDs[0]
		}
		if len(f.EvidenceRoundIndices) > 0 {
			rIdx := f.EvidenceRoundIndices[0]
			targetRoundIdx = &rIdx
			for i, r := range m.currentSession.Rounds {
				if r.RoundIndex == rIdx {
					m.ecgSelectedRoundIdx = i
					if targetSpanID == "" {
						if len(r.ToolCallSpanIDs) > 0 {
							targetSpanID = r.ToolCallSpanIDs[0]
						} else if r.SpanID != "" {
							targetSpanID = r.SpanID
						}
					}
					break
				}
			}
		}
		m.activeTab = TabWaterfall
		m.syncWaterfallCursorBySpanID(targetSpanID)
		if targetSpanID == "" {
			if sp := m.selectedWaterfallSpan(); sp != nil {
				targetSpanID = sp.SpanID
			}
		}
		m.openInspectorTarget(targetSpanID, targetRoundIdx)
		return
	}

	m.openInspectorForCurrentContext()
}

func (m *Model) openInspectorForCurrentContext() {
	if m.currentSession == nil {
		return
	}
	switch m.activeTab {
	case TabECG:
		if len(m.currentSession.Rounds) > 0 {
			idx := clampInt(m.ecgSelectedRoundIdx, 0, len(m.currentSession.Rounds)-1)
			r := m.currentSession.Rounds[idx]
			rn := r.RoundIndex
			m.openInspectorTarget(r.SpanID, &rn)
			return
		}
	case TabWaterfall:
		if sp := m.selectedWaterfallSpan(); sp != nil {
			m.openInspectorTarget(sp.SpanID, sp.RoundIndex)
			return
		}
	case TabAudit:
		doc := m.buildAuditDoc(m.currentSession, m.mainContentWidth())
		m.jumpFromSelectedAuditItem(doc)
		return
	}
	if len(m.currentSession.Spans) > 0 {
		sp := m.currentSession.Spans[0]
		m.openInspectorTarget(sp.SpanID, sp.RoundIndex)
	} else if len(m.currentSession.Rounds) > 0 {
		r := m.currentSession.Rounds[0]
		rn := r.RoundIndex
		m.openInspectorTarget(r.SpanID, &rn)
	}
}

func (m *Model) openInspectorTarget(spanID string, roundIdx *int) {
	changed := m.inspectorSpanID != spanID
	if !changed {
		if (m.inspectorRoundIndex == nil) != (roundIdx == nil) {
			changed = true
		} else if m.inspectorRoundIndex != nil && roundIdx != nil && *m.inspectorRoundIndex != *roundIdx {
			changed = true
		}
	}
	m.inspectorOpen = true
	m.inspectorSpanID = spanID
	if roundIdx != nil {
		v := *roundIdx
		m.inspectorRoundIndex = &v
	} else {
		m.inspectorRoundIndex = nil
	}
	if changed {
		m.inspectorScroll = 0
		m.payloadLoading = false
		m.payloadRef = nil
		m.payloadWindow = nil
		m.payloadErr = ""
	}
	m.focus = FocusInspector
}

func (m Model) handleLoadRawPayload() (tea.Model, tea.Cmd) {
	if m.currentSession == nil || m.backend == nil {
		return m, nil
	}
	if !m.inspectorOpen {
		m.openInspectorForCurrentContext()
	}
	ref, _ := m.nextInspectorSourceRef()
	if ref == nil {
		m.setToast(m.tr("当前区间无原始字节偏移记录", "No SourceByteRef available for inspected span"), true)
		return m, nil
	}
	m.payloadSeq++
	m.payloadLoading = true
	m.payloadErr = ""
	return m, readPayloadCmd(m.backend, *ref, m.parseOptions(), m.payloadSeq)
}

// View renders either the full-screen ViewIndex master table or the full-screen ViewDetail diagnostic studio,
// strictly sized to (m.width x m.height).
func (m Model) View() string {
	w := maxInt(20, m.width)
	h := maxInt(10, m.height)

	if m.helpOpen {
		return m.renderHelpOverlay(w, h)
	}

	if m.viewMode == ViewIndex {
		return m.renderIndexView()
	}

	layout := m.computeLayout()
	w = layout.width
	h = layout.height

	topBar := m.renderTopBar(w)
	kpiBar := m.renderKPIStrip(w)
	topRule := m.theme.renderHairlineRow(w, layout.dividers, '┬')
	bottomRule := m.theme.renderHairlineRow(w, layout.dividers, '┴')
	bottomBar := m.renderBottomBar(w)

	var panes []string
	if layout.explorer.visible {
		panes = append(panes, m.renderExplorer(layout.explorer.width(), layout.bodyH))
	}
	if layout.main.visible {
		panes = append(panes, m.renderActiveTab(layout.main.width(), layout.bodyH))
	}
	if layout.inspector.visible {
		panes = append(panes, m.renderInspector(layout.inspector.width(), layout.bodyH))
	}

	body := ""
	if len(panes) == 1 {
		body = panes[0]
	} else if len(panes) > 1 {
		vRule := m.theme.renderVerticalHairline(layout.bodyH)
		joined := make([]string, 0, len(panes)*2-1)
		for i, p := range panes {
			if i > 0 {
				joined = append(joined, vRule)
			}
			joined = append(joined, p)
		}
		body = lipgloss.JoinHorizontal(lipgloss.Top, joined...)
	}

	all := make([]string, 0, h)
	all = append(all, topBar)
	all = append(all, kpiBar)
	all = append(all, topRule)
	all = append(all, strings.Split(body, "\n")...)
	all = append(all, bottomRule)
	all = append(all, bottomBar)

	if len(all) > h {
		all = all[:h]
	}
	for len(all) < h {
		all = append(all, strings.Repeat(" ", w))
	}
	for i := range all {
		all[i] = padRight(all[i], w)
	}
	return strings.Join(all, "\n")
}

func (m *Model) renderActiveTab(w, h int) string {
	switch m.activeTab {
	case TabWaterfall:
		return m.renderWaterfallView(w, h)
	case TabAudit:
		return m.renderAuditView(w, h)
	case TabDiff:
		return m.renderDiffView(w, h)
	default:
		return m.renderECGView(w, h)
	}
}

func (m Model) topBarLayout(width int) (string, string, tabHitRect, [4]tabHitRect) {
	findingsCount := 0
	gapsCount := 0
	if m.currentSession != nil {
		findingsCount = len(m.currentSession.Findings)
		gapsCount = len(m.currentSession.CoverageGaps)
	}

	var labels [4]string
	if m.isZH() {
		hotLbl := "3 热点"
		if findingsCount > 0 {
			hotLbl = fmt.Sprintf("3 热点(%d)", findingsCount)
		}
		labels = [4]string{"1 概览", "2 时间轴", hotLbl, "4 对比"}
	} else {
		hotLbl := "3 Hotspots"
		if findingsCount > 0 {
			hotLbl = fmt.Sprintf("3 Hotspots(%d)", findingsCount)
		}
		labels = [4]string{"1 Overview", "2 Timeline", hotLbl, "4 Diff"}
	}

	backText := m.tr(" ← 会话", " ← Sessions")
	sepText := "  │  "
	tabGap := "   "
	if width < 104 {
		sepText = " │ "
		tabGap = "  "
	}
	if width <= 76 {
		backText = m.tr(" ←", " ←")
		sepText = " │ "
		tabGap = " "
	}

	var sb strings.Builder
	backRendered := m.theme.FooterKey.Render(backText)
	sb.WriteString(backRendered)
	backW := visualWidth(backRendered)
	backRect := tabHitRect{x0: 0, x1: backW}

	sepRendered := m.theme.Hairline.Render(sepText)
	sb.WriteString(sepRendered)
	cursorX := backW + visualWidth(sepRendered)

	var rects [4]tabHitRect
	tabsOrder := [4]Tab{TabECG, TabWaterfall, TabAudit, TabDiff}
	for i, t := range tabsOrder {
		var rendered string
		if m.activeTab == t {
			rendered = m.theme.TabActive.Render("● " + labels[i])
		} else {
			rendered = m.theme.TabInactive.Render(labels[i])
		}
		tw := visualWidth(rendered)
		rects[i] = tabHitRect{tab: t, x0: cursorX, x1: cursorX + tw}
		sb.WriteString(rendered)
		cursorX += tw
		if i < 3 {
			sb.WriteString(tabGap)
			cursorX += len(tabGap)
		}
	}

	// Right status: plain understated text separated by " · ", zero background pills.
	var statusItems []string
	if m.pinnedSummaryA != nil {
		statusItems = append(statusItems, m.theme.PillPin.Render("[A]"))
	}
	if m.redact {
		statusItems = append(statusItems, m.theme.PillRedactOn.Render(m.tr("脱敏", "redact")))
	} else {
		statusItems = append(statusItems, m.theme.PillRedactOff.Render(m.tr("未脱敏", "unredacted")))
	}
	switch {
	case m.watchActive && m.watchState == "active":
		statusItems = append(statusItems, m.theme.PillLive.Render(m.tr("实时 ●", "live ●")))
	case m.watchActive && m.watchState == "idle":
		statusItems = append(statusItems, m.theme.PillIdle.Render(m.tr("待机", "idle")))
	default:
		statusItems = append(statusItems, m.theme.PillSnap.Render(m.tr("快照", "snap")))
	}
	if gapsCount > 0 {
		statusItems = append(statusItems, m.theme.PillGap.Render(fmt.Sprintf(m.tr("缺口 %d", "gaps %d"), gapsCount)))
	}
	right := strings.Join(statusItems, m.theme.Dim.Render(" · ")) + " "

	left := sb.String()
	leftW := visualWidth(left)
	rightW := visualWidth(right)
	if width-leftW-rightW < 1 {
		leftBudget := maxInt(1, width-rightW-1)
		left = truncateVisual(left, leftBudget)
		if backRect.x1 > leftBudget {
			backRect.x1 = leftBudget
		}
		for i := range rects {
			if rects[i].x0 >= leftBudget {
				rects[i].x0 = 0
				rects[i].x1 = 0
			} else if rects[i].x1 > leftBudget {
				rects[i].x1 = leftBudget
			}
		}
	}

	return left, right, backRect, rects
}

func (m Model) renderTopBar(width int) string {
	left, right, _, _ := m.topBarLayout(width)
	gap := maxInt(0, width-visualWidth(left)-visualWidth(right))
	return padRight(left+strings.Repeat(" ", gap)+right, width)
}

// renderKPIStrip renders 1 airy tabular KPI strip directly on the native terminal background.
func (m Model) renderKPIStrip(width int) string {
	if m.currentSession == nil {
		msg := m.tr(
			" 按 Esc 返回会话列表选择会话",
			" Press Esc to return to Sessions",
		)
		if m.loadingSessions {
			msg = m.tr(" 正在扫描本机日志…", " Scanning local agent logs…")
		} else if m.loadingSessionID != "" {
			if m.currentSummary != nil {
				msg = m.tr(" 正在解析 ", " Loading ") + sessionDisplayTitle(*m.currentSummary) + "…"
			} else {
				msg = m.tr(" 正在解析…", " Loading session…")
			}
		}
		return padRight(m.theme.Muted.Render(msg), width)
	}

	sess := m.currentSession
	bd := computeActiveBreakdown(sess)
	inStr := formatBilledInputKPI(sess.Totals.BilledUsage)
	outStr := formatBilledOutputKPI(sess.Totals.BilledUsage)
	wallStr := FormatDuration(sess.WallDurationMs)
	hitStr := FormatPercent(sess.Totals.OverallCacheHitRate)
	peakStr := FormatTokensQualified(sess.Totals.PeakContextTokens, false, sess.Totals.PeakContextBasis == ir.OccupancyRuntimeEstimated)

	hitStyle := m.theme.Muted
	if sess.Totals.OverallCacheHitRate != nil {
		r := *sess.Totals.OverallCacheHitRate
		switch {
		case r >= 0.50:
			hitStyle = m.theme.LaneCacheRead
		case r < 0.20:
			hitStyle = m.theme.SevWarning
		default:
			hitStyle = m.theme.KPIValue
		}
	}

	compVal := fmt.Sprintf("%d", len(sess.Compactions))
	compStyle := m.theme.Muted
	if len(sess.Compactions) >= 3 {
		compStyle = m.theme.SevCritical
	} else if len(sess.Compactions) > 0 {
		compStyle = m.theme.LaneCompaction
	}

	gap := "   "
	if width < 104 {
		gap = "  "
	}

	var lblWall, lblIn, lblOut, lblCache, lblPeak, lblComp string
	if m.isZH() {
		lblWall, lblIn, lblOut, lblCache, lblPeak, lblComp = "耗时 ", "输入 ", "输出 ", "缓存 ", "峰值 ", "压缩 "
	} else {
		lblWall, lblIn, lblOut, lblCache, lblPeak, lblComp = "Wall ", "In ", "Out ", "Cache ", "Peak ", "Cmp "
	}

	var timeKPI string
	if sess.WallDurationMs != nil && bd.activeMs > 0 && *sess.WallDurationMs > bd.activeMs*2 {
		actStr := FormatDuration(&bd.activeMs)
		wallCompact := formatDurationCompact(sess.WallDurationMs)
		if m.isZH() {
			timeKPI = m.theme.KPILabel.Render("活跃 ") + m.theme.KPIValue.Render(actStr) + " " + m.theme.Muted.Render(fmt.Sprintf("(跨度 %s)", wallCompact))
		} else {
			timeKPI = m.theme.KPILabel.Render("Active ") + m.theme.KPIValue.Render(actStr) + " " + m.theme.Muted.Render(fmt.Sprintf("(span %s)", wallCompact))
		}
	} else {
		timeKPI = m.theme.KPILabel.Render(lblWall) + m.theme.KPIValue.Render(wallStr)
	}

	parts := []string{
		timeKPI,
		m.theme.KPILabel.Render(lblIn) + m.theme.KPIValue.Render(inStr),
		m.theme.KPILabel.Render(lblOut) + m.theme.KPIValue.Render(outStr),
		m.theme.KPILabel.Render(lblCache) + hitStyle.Render(hitStr),
		m.theme.KPILabel.Render(lblPeak) + m.theme.KPIValue.Render(peakStr),
		m.theme.KPILabel.Render(lblComp) + compStyle.Render(compVal),
		m.theme.HealthBadgeLocalized(sess.HeadlineHealth, m.isZH()),
	}
	left := " " + strings.Join(parts, gap)

	right := ""
	if m.loadingSessionID != "" {
		right = " " + m.theme.Muted.Render(m.tr("正在解析…", "Loading…")) + " "
	} else if sess.Integrity == ir.IntegrityDegraded {
		right = " " + m.theme.SevWarning.Render(fmt.Sprintf(m.tr("降级 %d", "degraded %d"), len(sess.IntegrityIssues))) + " "
	} else {
		mdl := primaryModelShort(sess.Models)
		rnd := FormatInt(sess.RoundCount) + m.tr("轮", "r")
		cand := " " + m.theme.Muted.Render(mdl+" · "+rnd) + " "
		if visualWidth(left)+visualWidth(cand)+2 <= width {
			right = cand
		}
	}

	if right != "" {
		rightW := visualWidth(right)
		leftBudget := maxInt(1, width-rightW)
		left = padRight(truncateVisual(left, leftBudget), leftBudget)
		return padRight(left+right, width)
	}
	return padRight(left, width)
}

func formatBilledInputKPI(u ir.BilledUsageTotals) string {
	lanes := []ir.LaneSubtotal{u.FreshInput, u.CacheRead, u.CacheCreation}
	var sum int64
	anyMeasured := false
	lowerBound := false
	minReported := -1
	maxObserved := 0

	for _, l := range lanes {
		if l.Observed > maxObserved {
			maxObserved = l.Observed
		}
		if l.Sum == nil {
			if l.Observed > 0 {
				lowerBound = true
			}
			continue
		}
		anyMeasured = true
		sum += *l.Sum
		if l.IsLowerBound {
			lowerBound = true
		}
		if minReported < 0 || l.Reported < minReported {
			minReported = l.Reported
		}
	}
	if !anyMeasured {
		return "—"
	}
	for _, l := range lanes {
		if l.Sum == nil {
			lowerBound = true
		}
	}
	base := FormatTokensQualified(&sum, lowerBound, false)
	if maxObserved > 0 && minReported >= 0 && minReported < maxObserved {
		return fmt.Sprintf("%s (%d/%d)", base, minReported, maxObserved)
	}
	return base
}

func formatBilledOutputKPI(u ir.BilledUsageTotals) string {
	if u.Output.Sum == nil && u.Reasoning.Sum == nil {
		return "—"
	}
	var sum int64
	lowerBound := false
	reported := 0
	observed := 0
	if u.Output.Sum != nil {
		sum += *u.Output.Sum
		lowerBound = lowerBound || u.Output.IsLowerBound
		reported = u.Output.Reported
		observed = u.Output.Observed
	}
	if u.Reasoning.Sum != nil {
		sum += *u.Reasoning.Sum
		lowerBound = lowerBound || u.Reasoning.IsLowerBound
		if u.Reasoning.Observed > observed {
			observed = u.Reasoning.Observed
		}
		if u.Output.Sum == nil {
			reported = u.Reasoning.Reported
		}
	}
	base := FormatTokensQualified(&sum, lowerBound, false)
	if observed > 0 && reported < observed {
		return fmt.Sprintf("%s (%d/%d)", base, reported, observed)
	}
	return base
}

func (m Model) renderBottomBar(width int) string {
	if m.toast != "" {
		glyph := m.theme.Healthy.Render(" ✓ ")
		msgStyle := m.theme.ToastInfo
		if m.toastIsErr {
			glyph = m.theme.SevCritical.Render(" × ")
			msgStyle = m.theme.ToastError
		}
		rightHint := "  " + m.theme.FooterKey.Render("?") + " " + m.theme.FooterDesc.Render(m.tr("键位", "keys")) +
			"  " + m.theme.FooterKey.Render("q") + " " + m.theme.FooterDesc.Render(m.tr("退出", "quit")) + " "
		rightW := visualWidth(rightHint)
		msgBudget := maxInt(8, width-rightW)
		left := padRight(glyph+msgStyle.Render(m.toast), msgBudget)
		return padRight(left+rightHint, width)
	}

	type hintPair struct {
		k string
		d string
	}
	var pairs []hintPair

	if m.viewMode == ViewIndex {
		if m.isZH() {
			pairs = []hintPair{
				{"enter", "打开"},
				{"j/k", "移动"},
				{"/", "搜索"},
				{"f", "筛选"},
				{"a", "代理"},
				{"c", "对比"},
				{"R", "重扫"},
				{"r", "脱敏"},
				{"y", "中英"},
				{"?", "键位"},
				{"q", "退出"},
			}
		} else {
			pairs = []hintPair{
				{"enter", "open"},
				{"j/k", "nav"},
				{"/", "search"},
				{"f", "filter"},
				{"a", "agent"},
				{"c", "diff"},
				{"R", "rescan"},
				{"r", "redact"},
				{"y", "lang"},
				{"?", "keys"},
				{"q", "quit"},
			}
		}
	} else {
		if m.isZH() {
			pairs = []hintPair{
				{"esc", "会话"},
				{"1-4", "视图"},
				{"enter", "详情"},
			}
			switch m.activeTab {
			case TabECG:
				pairs = append(pairs, hintPair{"h/l", "轮次"}, hintPair{"s", "缩放"})
			case TabWaterfall:
				pairs = append(pairs, hintPair{"z", "比例"}, hintPair{"t", "执行树"})
			case TabAudit:
				pairs = append(pairs, hintPair{"m", "耗时/体积"})
			case TabDiff:
				pairs = append(pairs, hintPair{"t", "对齐"})
			}
			pairs = append(pairs,
				hintPair{"x", "交接"},
				hintPair{"e", "导出"},
				hintPair{"w", "追踪"},
				hintPair{"c", "对比"},
				hintPair{"?", "键位"},
			)
			if width >= 122 {
				pairs = append(pairs, hintPair{"r", "脱敏"}, hintPair{"y", "中英"}, hintPair{"q", "退出"})
			}
		} else {
			pairs = []hintPair{
				{"esc", "sessions"},
				{"1-4", "tabs"},
				{"enter", "inspect"},
			}
			switch m.activeTab {
			case TabECG:
				pairs = append(pairs, hintPair{"h/l", "round"}, hintPair{"s", "scale"})
			case TabWaterfall:
				pairs = append(pairs, hintPair{"z", "scale"}, hintPair{"t", "tree"})
			case TabAudit:
				pairs = append(pairs, hintPair{"m", "time/bytes"})
			case TabDiff:
				pairs = append(pairs, hintPair{"t", "align"})
			}
			pairs = append(pairs,
				hintPair{"x", "handoff"},
				hintPair{"e", "export"},
				hintPair{"w", "watch"},
				hintPair{"c", "diff"},
				hintPair{"?", "keys"},
			)
			if width >= 122 {
				pairs = append(pairs, hintPair{"r", "redact"}, hintPair{"y", "lang"}, hintPair{"q", "quit"})
			}
		}
	}

	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		parts = append(parts, m.theme.FooterKey.Render(p.k)+" "+m.theme.FooterDesc.Render(p.d))
	}
	return padRight(" "+strings.Join(parts, "  "), width)
}

func (m Model) renderHelpOverlay(width, height int) string {
	var rawLines []string
	if m.isZH() {
		rawLines = []string{
			m.theme.Primary.Render("agent-xray — 快捷键"),
			"",
			m.theme.FooterKey.Render("两级全屏导航（会话列表 ↔ 诊断视图）"),
			"  Enter / 点击行     从全屏会话列表进入全屏诊断视图",
			"  Esc / Backspace    从诊断视图平滑返回会话列表（保留光标/搜索/滚动）",
			"  j / k (↑ / ↓)      上下移动或滚动（索引 0ms 零延迟浏览）",
			"  Space / b / Ctrl+D 向下 / 向上半页滚动（支持 PgDn / PgUp）",
			"  g / G              快速跳转到顶部 / 底部",
			"  / · f · a · R      搜索 · 精选/全部/长重 · 代理筛选 · 重新扫描",
			"  [                  在宽屏详情页(>=140列)按需折叠/展开快速切换栏",
			"",
			m.theme.FooterKey.Render("四视图诊断工作室"),
			"  1 / 2 / 3 / 4      1 概览(盲文心电图) / 2 时间轴 / 3 热点 / 4 对比",
			"  h / l (← / →)      步进盲文心电图轮次 / 折叠执行树节点",
			"  s / z / m          心电图缩放(1) / 时间轴活跃·Turn·全局(2) / 热点耗时↔体积(3)",
			"  t                  切换时间轴↔执行树 (2) 或对比对齐模式 (4)",
			"  Enter / i          打开详情（热点页 Enter 直接跳时间轴+详情）",
			"  n / p (或 [ / ])   保持详情打开，无缝步进上一/下一项",
			"  L                  按需读取最多 64 KiB 本机原始日志",
			"",
			m.theme.FooterKey.Render("交接、对比、实时、隐私与语言"),
			"  x                  复制脱敏 Handoff / Triage Markdown 交接简报",
			"  c / C              固定基线 [A] / 二次按 c 立即对比 A vs B / 重固定",
			"  w                  开关本机只读实时跟踪（Live Watch）",
			"  r / e              开关脱敏（默认开启）/ 导出零 JS 离线 HTML",
			"  y / F2 / ? / q     中英切换 / 帮助 / 退出",
			"",
			m.theme.Muted.Render("鼠标：滚轮即滚，左键点击会话行 / ← 会话 / 标签 / 条目。按 ? 或 Esc 关闭。"),
		}
	} else {
		rawLines = []string{
			m.theme.Primary.Render("agent-xray — Keyboard Shortcuts"),
			"",
			m.theme.FooterKey.Render("2-Level Full-Screen Navigation (Index <-> Detail)"),
			"  Enter / Click row  Open highlighted session in full-screen Detail Studio",
			"  Esc / Backspace    Return smoothly to Session Index (preserves cursor & search)",
			"  j / k (↑ / ↓)      Navigate or scroll (0ms instant browsing in Index)",
			"  Space / b / Ctrl+D Half-page down / up (also PgDn / PgUp)",
			"  g / G              Jump to top / bottom",
			"  / · f · a · R      Search · Smart/All/Heavy filter · Agent · Rescan",
			"  [                  Toggle optional left quick-switcher rail in Detail (>=140 cols)",
			"",
			m.theme.FooterKey.Render("4-Tab Diagnostic Studio"),
			"  1 / 2 / 3 / 4      1 Overview (Braille ECG) / 2 Timeline / 3 Hotspots / 4 Diff",
			"  h / l (← / →)      Step Braille ECG rounds / fold Execution Tree nodes",
			"  s / z / m          ECG Y-scale (1) / Timeline Active·Turn·Global (2) / Hotspots Time↔Bytes (3)",
			"  t                  Toggle Timeline↔Tree (2) or Diff Alignment (4)",
			"  Enter / i          Open Inspector (Hotspots Enter jumps to Timeline + Inspector)",
			"  n / p (or [ / ])   Step next / prev item while keeping Inspector open",
			"  L                  Lazily load 64 KiB raw source window in Inspector",
			"",
			m.theme.FooterKey.Render("Handoff, Diff, Live Watch, Privacy & Language"),
			"  x                  Copy redacted Handoff / Triage Markdown brief to clipboard",
			"  c / C              Pin Baseline [A] / Compare A vs B immediately / Re-pin",
			"  w                  Toggle local read-only Live Watch",
			"  r / e              Toggle secret redaction (default ON) / Export offline HTML",
			"  y / F2 / ? / q     Toggle 中文↔EN / Help / Quit",
			"",
			m.theme.Muted.Render("Mouse: wheel scrolls, left-click rows / ← Sessions / tabs / items. Press ? or Esc to close."),
		}
	}

	maxContentW := maxInt(10, width-8)
	maxContentH := maxInt(3, height-4)
	if len(rawLines) > maxContentH {
		rawLines = rawLines[:maxContentH]
	}
	for i := range rawLines {
		rawLines[i] = truncateVisual(rawLines[i], maxContentW)
	}
	content := strings.Join(rawLines, "\n")

	modalStyle := m.theme.HelpModal
	if height < 28 || width < 72 {
		modalStyle = modalStyle.Padding(0, 1)
	}
	box := modalStyle.Render(content)
	placed := lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, box)
	lines := strings.Split(placed, "\n")
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, strings.Repeat(" ", width))
	}
	for i := range lines {
		lines[i] = padRight(lines[i], width)
	}
	return strings.Join(lines, "\n")
}
