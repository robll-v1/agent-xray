package tui

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

const (
	waterfallHeaderLines       = 3      // row 0: pane title, row 1: scale/mode hint & legend, row 2: blank breathing line
	idleGapThresholdMs   int64 = 60_000 // gaps > 60s are folded in ScaleActive mode
)

// waterfallScaleMode controls the horizontal time axis scaling cycled via 'z'.
type waterfallScaleMode int

const (
	ScaleActive waterfallScaleMode = iota // 活跃时间 (default: folds idle gaps > 60s)
	ScaleTurn                             // 当前Turn (zooms axis to enclosing Turn)
	ScaleGlobal                           // 全局时间 (raw wall-clock timeline)
)

func nextWaterfallScaleMode(cur waterfallScaleMode) waterfallScaleMode {
	switch cur {
	case ScaleActive:
		return ScaleTurn
	case ScaleTurn:
		return ScaleGlobal
	default:
		return ScaleActive
	}
}

func (s waterfallScaleMode) label(zh bool) string {
	if zh {
		switch s {
		case ScaleTurn:
			return "当前Turn"
		case ScaleGlobal:
			return "全局时间"
		default:
			return "活跃时间"
		}
	}
	switch s {
	case ScaleTurn:
		return "Current Turn"
	case ScaleGlobal:
		return "Global Wall"
	default:
		return "Active Time"
	}
}

type timeInterval struct {
	start int64
	end   int64
}

type activeAxisSegment struct {
	rawStart int64
	rawEnd   int64
	vStart   int64
	vEnd     int64
}

// activeTimeAxis maps raw domain timestamps monotonically onto a compressed virtual timeline
// whenever dead idle gaps > 60s separate consecutive active work segments.
type activeTimeAxis struct {
	compressed     bool
	segments       []activeAxisSegment
	gapDurationsMs []int64 // gapDurationsMs[i] is idle gap between segments[i] and segments[i+1]
	activeTotalMs  int64
	totalVirtualMs int64
	rawExtentMs    int64
}

func spanMeasuredInterval(sp ir.TraceSpan) (start, end int64, ok bool) {
	if sp.StartOffsetMs == nil {
		return 0, 0, false
	}
	start = *sp.StartOffsetMs
	if sp.EndOffsetMs != nil && *sp.EndOffsetMs >= start {
		return start, *sp.EndOffsetMs, true
	}
	if sp.DurationMs != nil && *sp.DurationMs >= 0 {
		return start, start + *sp.DurationMs, true
	}
	return 0, 0, false
}

func buildActiveTimeAxis(spans []ir.TraceSpan, domainExtent *int64) activeTimeAxis {
	rawExtent := int64(0)
	if domainExtent != nil && *domainExtent > 0 {
		rawExtent = *domainExtent
	} else {
		rawExtent = computeDomainExtentMs(spans)
	}

	// Track which Turn/ToolBatch containers already have measured non-container descendants
	// so an interrupted container left open overnight cannot mask an internal >60s idle gap.
	parentHasMeasuredChild := make(map[string]bool, len(spans))
	parentOf := make(map[string]string, len(spans))
	for _, sp := range spans {
		parentOf[sp.SpanID] = sp.ParentSpanID
	}

	leafIntervals := make([]timeInterval, 0, len(spans))
	for _, sp := range spans {
		if sp.Kind == ir.SpanSession || sp.Kind == ir.SpanTurn || sp.Kind == ir.SpanToolBatch {
			continue
		}
		s, e, ok := spanMeasuredInterval(sp)
		if !ok {
			continue
		}
		if e < s {
			e = s
		}
		leafIntervals = append(leafIntervals, timeInterval{start: s, end: e})
		// Mark ancestor containers as covered by measured work.
		cur := sp.ParentSpanID
		for hops := 0; cur != "" && hops < 12; hops++ {
			parentHasMeasuredChild[cur] = true
			cur = parentOf[cur]
		}
	}

	intervals := leafIntervals
	for _, sp := range spans {
		if sp.Kind != ir.SpanTurn && sp.Kind != ir.SpanToolBatch {
			continue
		}
		if parentHasMeasuredChild[sp.SpanID] {
			continue
		}
		s, e, ok := spanMeasuredInterval(sp)
		if !ok {
			continue
		}
		if e < s {
			e = s
		}
		intervals = append(intervals, timeInterval{start: s, end: e})
	}
	if len(intervals) == 0 {
		return activeTimeAxis{rawExtentMs: rawExtent}
	}

	sort.Slice(intervals, func(i, j int) bool {
		if intervals[i].start != intervals[j].start {
			return intervals[i].start < intervals[j].start
		}
		return intervals[i].end < intervals[j].end
	})

	// Merge intervals whose gap is <= idleGapThresholdMs (60s) into continuous active segments.
	merged := make([]timeInterval, 0, len(intervals))
	cur := intervals[0]
	for _, iv := range intervals[1:] {
		if iv.start <= cur.end+idleGapThresholdMs {
			if iv.end > cur.end {
				cur.end = iv.end
			}
		} else {
			merged = append(merged, cur)
			cur = iv
		}
	}
	merged = append(merged, cur)

	hasLeadingGap := merged[0].start > idleGapThresholdMs
	hasInternalGaps := len(merged) > 1
	if !hasInternalGaps && !hasLeadingGap {
		return activeTimeAxis{
			compressed:    false,
			activeTotalMs: merged[0].end - merged[0].start,
			rawExtentMs:   rawExtent,
		}
	}

	var activeTotal int64
	for _, seg := range merged {
		d := seg.end - seg.start
		if d < 1 {
			d = 1
		}
		activeTotal += d
	}
	if activeTotal <= 0 {
		activeTotal = 1
	}

	gapCount := len(merged) - 1
	if hasLeadingGap {
		gapCount++
	}
	// Each compressed idle gap gets a crisp fixed visual slot (~4% of active axis, capped at 25% total).
	slotMs := activeTotal / 25
	if slotMs < 1 {
		slotMs = 1
	}
	if gapCount > 0 && int64(gapCount)*slotMs > activeTotal/4 {
		slotMs = maxInt64(1, activeTotal/(4*int64(gapCount)))
	}

	segs := make([]activeAxisSegment, len(merged))
	gaps := make([]int64, 0, maxInt(0, len(merged)-1))
	vCur := int64(0)
	if hasLeadingGap {
		vCur += slotMs
	}
	for i, iv := range merged {
		dur := iv.end - iv.start
		if dur < 1 {
			dur = 1
		}
		segs[i] = activeAxisSegment{
			rawStart: iv.start,
			rawEnd:   iv.end,
			vStart:   vCur,
			vEnd:     vCur + dur,
		}
		vCur += dur
		if i+1 < len(merged) {
			gaps = append(gaps, merged[i+1].start-iv.end)
			vCur += slotMs
		}
	}

	return activeTimeAxis{
		compressed:     true,
		segments:       segs,
		gapDurationsMs: gaps,
		activeTotalMs:  activeTotal,
		totalVirtualMs: vCur,
		rawExtentMs:    rawExtent,
	}
}

func (a activeTimeAxis) mapTime(rawMs int64) int64 {
	if !a.compressed || len(a.segments) == 0 {
		return rawMs
	}
	first := a.segments[0]
	if rawMs <= first.rawStart {
		if first.rawStart <= 0 || first.vStart <= 0 {
			return 0
		}
		if rawMs <= 0 {
			return 0
		}
		return int64(math.Round(float64(rawMs) / float64(first.rawStart) * float64(first.vStart)))
	}
	for i, seg := range a.segments {
		if rawMs <= seg.rawEnd {
			span := seg.rawEnd - seg.rawStart
			if span <= 0 {
				return seg.vStart
			}
			return seg.vStart + int64(math.Round(float64(rawMs-seg.rawStart)/float64(span)*float64(seg.vEnd-seg.vStart)))
		}
		if i+1 < len(a.segments) {
			next := a.segments[i+1]
			if rawMs < next.rawStart {
				gapRaw := next.rawStart - seg.rawEnd
				gapV := next.vStart - seg.vEnd
				if gapRaw <= 0 {
					return seg.vEnd
				}
				return seg.vEnd + int64(math.Round(float64(rawMs-seg.rawEnd)/float64(gapRaw)*float64(gapV)))
			}
		}
	}
	return a.totalVirtualMs
}

func (a activeTimeAxis) segmentIndexForStart(rawStart int64) int {
	if !a.compressed || len(a.segments) == 0 {
		return 0
	}
	for i, seg := range a.segments {
		if rawStart <= seg.rawEnd {
			return i
		}
		if i+1 < len(a.segments) && rawStart < a.segments[i+1].rawStart {
			return i + 1
		}
	}
	return len(a.segments) - 1
}

type turnFocusWindow struct {
	valid    bool
	domainID string
	label    string
	startMs  int64
	endMs    int64
}

type waterfallRow struct {
	isHeader       bool
	isIdleGap      bool
	idleGapMs      int64
	hasAnchorStart bool
	anchorStartMs  int64
	domainID       string
	domainLabel    string
	domainKind     ir.ClockDomainKind
	domainExtent   *int64
	domainAxis     activeTimeAxis
	peakOverlap    *int
	span           ir.TraceSpan
	depth          int
	hasChildren    bool
	collapsed      bool
	isLastSibling  bool
	treePrefix     string
}

func (r waterfallRow) isSelectable() bool {
	return !r.isHeader && !r.isIdleGap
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

	rows := make([]waterfallRow, 0, len(sess.Spans)+len(domainOrder)*2)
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
		axis := buildActiveTimeAxis(dSpans, extent)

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
			domainAxis:   axis,
			peakOverlap:  overlap,
		})

		if m.waterfallTreeMode {
			rows = append(rows, m.buildTreeRowsForDomain(dID, extent, axis, dSpans)...)
		} else {
			domainRows := buildTimelineRowsForDomain(dID, extent, dSpans)
			for i := range domainRows {
				domainRows[i].domainAxis = axis
			}
			if m.waterfallScaleMode == ScaleActive && axis.compressed {
				domainRows = insertIdleGapDividers(domainRows, axis)
			}
			rows = append(rows, domainRows...)
		}
	}

	return rows
}

func insertIdleGapDividers(rows []waterfallRow, axis activeTimeAxis) []waterfallRow {
	if !axis.compressed || len(axis.gapDurationsMs) == 0 {
		return rows
	}
	out := make([]waterfallRow, 0, len(rows)+len(axis.gapDurationsMs))
	curSeg := -1
	for _, r := range rows {
		if r.isSelectable() && r.span.Kind != ir.SpanSession && (r.span.StartOffsetMs != nil || r.hasAnchorStart) {
			startMs := r.anchorStartMs
			if r.span.StartOffsetMs != nil {
				startMs = *r.span.StartOffsetMs
			}
			seg := axis.segmentIndexForStart(startMs)
			if curSeg >= 0 && seg > curSeg {
				// Compute total idle duration skipped between curSeg and seg.
				var totalGap int64
				for g := curSeg; g < seg && g < len(axis.gapDurationsMs); g++ {
					totalGap += axis.gapDurationsMs[g]
				}
				if totalGap > idleGapThresholdMs {
					out = append(out, waterfallRow{
						isIdleGap:    true,
						idleGapMs:    totalGap,
						domainID:     r.domainID,
						domainExtent: r.domainExtent,
						domainAxis:   axis,
					})
				}
			}
			if seg > curSeg {
				curSeg = seg
			}
		}
		out = append(out, r)
	}
	return out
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

// buildDomainHierarchy constructs a parent->children adjacency graph and chronologically
// sorted root/child lists (by StartOffsetMs, falling back cleanly to original slice order).
func buildDomainHierarchy(spans []ir.TraceSpan) (roots []int, children map[string][]int, anchorStart []int64, hasAnchor []bool) {
	byID := make(map[string]int, len(spans))
	for i, sp := range spans {
		if _, exists := byID[sp.SpanID]; !exists {
			byID[sp.SpanID] = i
		}
	}

	children = make(map[string][]int, len(spans))
	roots = make([]int, 0, len(spans))
	for i, sp := range spans {
		if sp.ParentSpanID != "" && sp.ParentSpanID != sp.SpanID {
			if _, ok := byID[sp.ParentSpanID]; ok {
				children[sp.ParentSpanID] = append(children[sp.ParentSpanID], i)
				continue
			}
		}
		roots = append(roots, i)
	}

	// Compute a strictly transitive sort key per span:
	// explicit StartOffsetMs > inferred from End-Duration > min descendant StartOffsetMs > preceding anchor.
	hasKey := make([]bool, len(spans))
	sortKey := make([]int64, len(spans))
	for i, sp := range spans {
		if sp.StartOffsetMs != nil {
			sortKey[i] = *sp.StartOffsetMs
			hasKey[i] = true
		} else if sp.EndOffsetMs != nil && sp.DurationMs != nil {
			sortKey[i] = *sp.EndOffsetMs - *sp.DurationMs
			hasKey[i] = true
		} else if sp.EndOffsetMs != nil {
			sortKey[i] = *sp.EndOffsetMs
			hasKey[i] = true
		}
	}

	// Propagate min child start key upward to timestamp-less parent containers (cycle-safe).
	visiting := make([]bool, len(spans))
	var resolveKey func(idx int) (int64, bool)
	resolveKey = func(idx int) (int64, bool) {
		if hasKey[idx] {
			return sortKey[idx], true
		}
		if visiting[idx] {
			return 0, false
		}
		visiting[idx] = true
		best := int64(0)
		found := false
		for _, cIdx := range children[spans[idx].SpanID] {
			if ck, ok := resolveKey(cIdx); ok {
				if !found || ck < best {
					best = ck
					found = true
				}
			}
		}
		visiting[idx] = false
		if found {
			sortKey[idx] = best
			hasKey[idx] = true
			return best, true
		}
		return 0, false
	}
	for i := range spans {
		_, _ = resolveKey(i)
	}

	anchorStart = make([]int64, len(spans))
	hasAnchor = make([]bool, len(spans))
	copy(anchorStart, sortKey)
	copy(hasAnchor, hasKey)

	// Anchor any remaining timestamp-less spans to the last seen key in original order so
	// they stay adjacent to their original neighbors while preserving strict weak ordering.
	lastKey := int64(0)
	for i := range spans {
		if hasKey[i] {
			lastKey = sortKey[i]
		} else {
			sortKey[i] = lastKey
			hasKey[i] = true
		}
	}

	sortIndices := func(idxs []int) {
		sort.SliceStable(idxs, func(a, b int) bool {
			ia, ib := idxs[a], idxs[b]
			if sortKey[ia] != sortKey[ib] {
				return sortKey[ia] < sortKey[ib]
			}
			return ia < ib
		})
	}

	sortIndices(roots)
	for pid, kids := range children {
		sortIndices(kids)
		children[pid] = kids
	}
	return roots, children, anchorStart, hasAnchor
}

// buildTimelineRowsForDomain guarantees parent-child hierarchical chronological ordering:
// Session -> Turn 1 -> Turn 1's children (ModelRound/Thinking/ToolCall/Wait) -> Turn 2 -> ...
func buildTimelineRowsForDomain(domainID string, extent *int64, spans []ir.TraceSpan) []waterfallRow {
	roots, children, anchorStart, hasAnchor := buildDomainHierarchy(spans)

	visited := make([]bool, len(spans))
	rows := make([]waterfallRow, 0, len(spans))

	var walk func(idxs []int, depth int)
	walk = func(idxs []int, depth int) {
		for _, idx := range idxs {
			if visited[idx] {
				continue
			}
			visited[idx] = true
			sp := spans[idx]
			kids := children[sp.SpanID]
			rows = append(rows, waterfallRow{
				domainID:       domainID,
				domainExtent:   extent,
				span:           sp,
				depth:          depth,
				hasChildren:    len(kids) > 0,
				hasAnchorStart: hasAnchor[idx],
				anchorStartMs:  anchorStart[idx],
			})
			if len(kids) > 0 {
				walk(kids, depth+1)
			}
		}
	}

	walk(roots, 0)
	for i := range spans {
		if !visited[i] {
			walk([]int{i}, 0)
		}
	}
	return rows
}

func (m *Model) buildTreeRowsForDomain(domainID string, extent *int64, axis activeTimeAxis, spans []ir.TraceSpan) []waterfallRow {
	roots, children, anchorStart, hasAnchor := buildDomainHierarchy(spans)

	visited := make([]bool, len(spans))
	rows := make([]waterfallRow, 0, len(spans))

	var walk func(idxs []int, depth int, prefix string)
	walk = func(idxs []int, depth int, prefix string) {
		for i, idx := range idxs {
			if visited[idx] {
				continue
			}
			visited[idx] = true
			sp := spans[idx]
			kids := children[sp.SpanID]
			isLast := i == len(idxs)-1
			collapsed := m.waterfallCollapsed[sp.SpanID]

			branch := ""
			nextPrefix := ""
			if depth > 0 {
				if isLast {
					branch = prefix + "╰─"
					nextPrefix = prefix + "  "
				} else {
					branch = prefix + "├─"
					nextPrefix = prefix + "│ "
				}
			}

			rows = append(rows, waterfallRow{
				domainID:       domainID,
				domainExtent:   extent,
				domainAxis:     axis,
				span:           sp,
				depth:          depth,
				hasChildren:    len(kids) > 0,
				collapsed:      collapsed,
				isLastSibling:  isLast,
				treePrefix:     branch,
				hasAnchorStart: hasAnchor[idx],
				anchorStartMs:  anchorStart[idx],
			})
			if len(kids) > 0 && !collapsed {
				walk(kids, depth+1, nextPrefix)
			}
		}
	}

	walk(roots, 0, "")
	for i := range spans {
		if !visited[i] {
			walk([]int{i}, 0, "")
		}
	}
	return rows
}

// resolveTurnFocusWindow finds the enclosing Turn's [start, end] for ScaleTurn zoom mode.
// Falls back cleanly to the first Turn in the domain (when on SpanSession), or to the enclosing
// ModelRound / selected span itself if the session has no SpanTurn records.
func (m *Model) resolveTurnFocusWindow(sess *ir.TraceSession, rows []waterfallRow) turnFocusWindow {
	if sess == nil || len(rows) == 0 {
		return turnFocusWindow{}
	}
	idx := clampInt(m.waterfallCursor, 0, len(rows)-1)
	if !rows[idx].isSelectable() {
		idx = firstSelectableWaterfallRow(rows)
	}
	if idx >= len(rows) || !rows[idx].isSelectable() {
		return turnFocusWindow{}
	}
	selRow := rows[idx]
	domainID := selRow.domainID

	byID := make(map[string]ir.TraceSpan, len(sess.Spans))
	children := make(map[string][]ir.TraceSpan, len(sess.Spans))
	var firstDomainTurn *ir.TraceSpan
	for i := range sess.Spans {
		sp := sess.Spans[i]
		dID := sp.ClockDomainID
		if dID == "" {
			dID = "root"
		}
		if dID != domainID {
			continue
		}
		byID[sp.SpanID] = sp
		if sp.ParentSpanID != "" && sp.ParentSpanID != sp.SpanID {
			children[sp.ParentSpanID] = append(children[sp.ParentSpanID], sp)
		}
		if sp.Kind == ir.SpanTurn && firstDomainTurn == nil {
			cp := sp
			firstDomainTurn = &cp
		}
	}

	// Walk up ParentSpanID chain looking for enclosing SpanTurn (or fallback SpanModelRound).
	var target *ir.TraceSpan
	var fallbackRound *ir.TraceSpan
	cur := selRow.span
	seen := make(map[string]bool, 8)
	for !seen[cur.SpanID] {
		seen[cur.SpanID] = true
		if cur.Kind == ir.SpanTurn {
			cp := cur
			target = &cp
			break
		}
		if cur.Kind == ir.SpanModelRound && fallbackRound == nil {
			cp := cur
			fallbackRound = &cp
		}
		if cur.ParentSpanID == "" {
			break
		}
		parent, ok := byID[cur.ParentSpanID]
		if !ok {
			break
		}
		cur = parent
	}

	if target == nil && selRow.span.Kind == ir.SpanSession && firstDomainTurn != nil {
		target = firstDomainTurn
	}
	if target == nil && fallbackRound != nil {
		target = fallbackRound
	}
	if target == nil {
		cp := selRow.span
		target = &cp
	}

	// Determine bounding [start, end] of target (including descendants if target itself is unmeasured or narrower).
	minStart := int64(math.MaxInt64)
	maxEnd := int64(math.MinInt64)
	if s, e, ok := spanMeasuredInterval(*target); ok {
		minStart = s
		maxEnd = e
	}
	visitDesc := make(map[string]bool)
	var collectBounds func(id string)
	collectBounds = func(id string) {
		if visitDesc[id] {
			return
		}
		visitDesc[id] = true
		for _, ch := range children[id] {
			if s, e, ok := spanMeasuredInterval(ch); ok {
				if s < minStart {
					minStart = s
				}
				if e > maxEnd {
					maxEnd = e
				}
			}
			collectBounds(ch.SpanID)
		}
	}
	collectBounds(target.SpanID)

	if minStart == math.MaxInt64 || maxEnd <= minStart {
		return turnFocusWindow{}
	}

	lbl := cleanSingleLine(target.Label)
	if lbl == "" {
		lbl = target.SpanID
	}
	lbl = truncateVisual(lbl, 24)
	return turnFocusWindow{
		valid:    true,
		domainID: domainID,
		label:    lbl,
		startMs:  minStart,
		endMs:    maxEnd,
	}
}

func firstSelectableWaterfallRow(rows []waterfallRow) int {
	for i, r := range rows {
		if r.isSelectable() {
			return i
		}
	}
	return 0
}

func lastSelectableWaterfallRow(rows []waterfallRow) int {
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].isSelectable() {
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
		if !rows[cur].isSelectable() {
			cur = firstSelectableWaterfallRow(rows)
		}
		m.waterfallCursor = cur
		if rows[cur].isSelectable() {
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
		for next >= 0 && next < len(rows) && !rows[next].isSelectable() {
			next += step
		}
		if next < 0 || next >= len(rows) {
			break
		}
		pos = next
	}
	if pos >= 0 && pos < len(rows) && rows[pos].isSelectable() {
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
	if rows[m.waterfallCursor].isSelectable() {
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
	if m.waterfallCursor > 0 && m.waterfallCursor < len(rows) && !rows[m.waterfallCursor-1].isSelectable() && m.waterfallScroll == m.waterfallCursor {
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
			if r.isSelectable() && r.span.SpanID == spanID {
				m.waterfallCursor = i
				m.selectedSpanID = spanID
				return
			}
		}
	}
	m.waterfallCursor = clampInt(m.waterfallCursor, 0, len(rows)-1)
	if !rows[m.waterfallCursor].isSelectable() {
		m.waterfallCursor = firstSelectableWaterfallRow(rows)
	}
	if m.waterfallCursor < len(rows) && rows[m.waterfallCursor].isSelectable() {
		m.selectedSpanID = rows[m.waterfallCursor].span.SpanID
	}
}

func (m *Model) selectedWaterfallRow() *waterfallRow {
	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		return nil
	}
	idx := clampInt(m.waterfallCursor, 0, len(rows)-1)
	if !rows[idx].isSelectable() {
		idx = firstSelectableWaterfallRow(rows)
	}
	if idx < len(rows) && rows[idx].isSelectable() {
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

	title := m.tr("时间轴", "Timeline")
	if m.waterfallTreeMode {
		title = m.tr("执行树", "Execution Tree")
	}

	if m.currentSession == nil {
		msg := m.tr("按 Esc 返回会话列表，选择一个会话查看时间轴与执行树。", "Press Esc to return to Sessions and inspect timeline spans.")
		if m.loadingSessions {
			msg = m.tr("正在扫描本机日志…", "Scanning local agent logs…")
		} else if m.loadingSessionID != "" {
			msg = m.tr("正在解析…", "Loading session…")
		}
		return m.theme.renderFramelessPane(title, "", []string{m.theme.Muted.Render(msg)}, width, height, padH, m.focus == FocusMain)
	}

	rows := m.buildWaterfallRows(m.currentSession)
	if len(rows) == 0 {
		return m.theme.renderFramelessPane(title, m.theme.Muted.Render(m.tr("0 条", "0 spans")), []string{m.theme.Muted.Render(m.tr("当前会话无执行区间记录。", "No execution spans recorded in this session."))}, width, height, padH, m.focus == FocusMain)
	}

	m.waterfallCursor = clampInt(m.waterfallCursor, 0, len(rows)-1)
	if !rows[m.waterfallCursor].isSelectable() {
		m.waterfallCursor = firstSelectableWaterfallRow(rows)
	}

	anyCompressed := false
	for _, r := range rows {
		if r.isHeader && r.domainAxis.compressed {
			anyCompressed = true
			break
		}
	}

	var turnWin turnFocusWindow
	if !m.waterfallTreeMode && m.waterfallScaleMode == ScaleTurn {
		turnWin = m.resolveTurnFocusWindow(m.currentSession, rows)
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

	// Row 1: quiet scale mode hint & legend (zero background bars or brackets).
	lines = append(lines, padRight(m.renderWaterfallSubHeader(anyCompressed, turnWin, contentW), contentW))

	// Row 2: blank breathing line.
	lines = append(lines, "")

	avail := height - len(lines)
	if avail <= 0 {
		return renderFramelessLines(lines, width, height, padH)
	}

	m.clampWaterfallScroll(rows, height)

	end := minInt(len(rows), m.waterfallScroll+avail)
	durW := 8
	labelW := clampInt(contentW*50/100, 22, 74)
	barW := contentW - labelW - durW - 4
	if m.waterfallTreeMode || barW < 10 {
		barW = 0
	}

	for i := m.waterfallScroll; i < end; i++ {
		r := rows[i]
		if r.isHeader {
			var parts []string
			parts = append(parts, string(r.domainKind))
			if !m.waterfallTreeMode && m.waterfallScaleMode == ScaleActive && r.domainAxis.compressed {
				act := r.domainAxis.activeTotalMs
				if m.isZH() {
					parts = append(parts, fmt.Sprintf("活跃 %s (跨度 %s)", FormatDuration(&act), FormatDuration(r.domainExtent)))
				} else {
					parts = append(parts, fmt.Sprintf("active %s (span %s)", FormatDuration(&act), FormatDuration(r.domainExtent)))
				}
			} else {
				parts = append(parts, FormatDuration(r.domainExtent))
			}
			if r.peakOverlap != nil {
				parts = append(parts, fmt.Sprintf("%s %d", m.tr("并发", "parallel"), *r.peakOverlap))
			}
			hdr := m.theme.FooterKey.Render("▾ "+r.domainLabel) + "  " +
				m.theme.Muted.Render(strings.Join(parts, " · "))
			lines = append(lines, padRight(hdr, contentW))
			continue
		}

		if r.isIdleGap {
			gapMs := r.idleGapMs
			var divText string
			if m.isZH() {
				divText = fmt.Sprintf("· 闲置 %s ·", FormatDuration(&gapMs))
			} else {
				divText = fmt.Sprintf("· idle %s ·", FormatDuration(&gapMs))
			}
			indent := "  "
			if barW > 0 && labelW+2 < contentW {
				indent = strings.Repeat(" ", minInt(labelW+1, maxInt(2, contentW-visualWidth(divText))))
			}
			lines = append(lines, padRight(indent+m.theme.Dim.Render(divText), contentW))
			continue
		}

		selected := i == m.waterfallCursor
		if m.waterfallTreeMode {
			lines = append(lines, m.renderTreeRow(r, contentW, selected))
		} else {
			lines = append(lines, m.renderWaterfallRow(r, labelW, barW, durW, contentW, selected, turnWin))
		}
	}

	return renderFramelessLines(lines, width, height, padH)
}

func (m *Model) renderWaterfallSubHeader(anyCompressed bool, turnWin turnFocusWindow, contentW int) string {
	if m.waterfallTreeMode {
		if m.isZH() {
			return m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" 瀑布图  ") +
				m.theme.FooterKey.Render("h/l") + m.theme.FooterDesc.Render(" 折叠   ") +
				m.theme.LaneFresh.Render("━━") + m.theme.Muted.Render(" 耗时  ") +
				m.theme.LaneWait.Render("░░") + m.theme.Muted.Render(" 等待  ") +
				m.theme.Muted.Render("◆ 未测  ") +
				m.theme.LaneError.Render("×") + m.theme.Muted.Render(" 错误")
		}
		return m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" waterfall  ") +
			m.theme.FooterKey.Render("h/l") + m.theme.FooterDesc.Render(" fold   ") +
			m.theme.LaneFresh.Render("━━") + m.theme.Muted.Render(" span  ") +
			m.theme.LaneWait.Render("░░") + m.theme.Muted.Render(" wait  ") +
			m.theme.Muted.Render("◆ unmeasured  ") +
			m.theme.LaneError.Render("×") + m.theme.Muted.Render(" err")
	}

	var modeHint string
	if m.isZH() {
		switch m.waterfallScaleMode {
		case ScaleTurn:
			focusDesc := "当前Turn"
			if turnWin.valid {
				d := turnWin.endMs - turnWin.startMs
				focusDesc = fmt.Sprintf("聚焦 %s (%s)", turnWin.label, FormatDuration(&d))
			}
			modeHint = m.theme.LaneFresh.Render(focusDesc) + "  " +
				m.theme.FooterKey.Render("z") + m.theme.FooterDesc.Render(" 全局/活跃  ") +
				m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" 执行树")
		case ScaleGlobal:
			modeHint = m.theme.FooterKey.Render("全局时间") + "  " +
				m.theme.FooterKey.Render("z") + m.theme.FooterDesc.Render(" 活跃/Turn  ") +
				m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" 执行树")
		default:
			scaleTitle := "活跃比例"
			if anyCompressed {
				scaleTitle = "活跃比例 (已折闲置)"
			}
			modeHint = m.theme.FooterKey.Render(scaleTitle) + "  " +
				m.theme.FooterKey.Render("z") + m.theme.FooterDesc.Render(" 聚焦Turn/全局  ") +
				m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" 执行树")
		}
		legend := m.theme.LaneFresh.Render("━━") + m.theme.Muted.Render(" 耗时  ") +
			m.theme.LaneWait.Render("░░") + m.theme.Muted.Render(" 等待  ") +
			m.theme.Muted.Render("◆ 未测  ") +
			m.theme.LaneCacheBreak.Render("┄") + m.theme.Muted.Render(" 未闭合  ") +
			m.theme.LaneError.Render("×") + m.theme.Muted.Render(" 错误")
		if visualWidth(modeHint)+3+visualWidth(legend) <= contentW {
			return modeHint + "   " + legend
		}
		return modeHint
	}

	switch m.waterfallScaleMode {
	case ScaleTurn:
		focusDesc := "Current Turn"
		if turnWin.valid {
			d := turnWin.endMs - turnWin.startMs
			focusDesc = fmt.Sprintf("Focus %s (%s)", turnWin.label, FormatDuration(&d))
		}
		modeHint = m.theme.LaneFresh.Render(focusDesc) + "  " +
			m.theme.FooterKey.Render("z") + m.theme.FooterDesc.Render(" global/active  ") +
			m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" tree")
	case ScaleGlobal:
		modeHint = m.theme.FooterKey.Render("Global wall") + "  " +
			m.theme.FooterKey.Render("z") + m.theme.FooterDesc.Render(" active/turn  ") +
			m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" tree")
	default:
		scaleTitle := "Active scale"
		if anyCompressed {
			scaleTitle = "Active scale (idle folded)"
		}
		modeHint = m.theme.FooterKey.Render(scaleTitle) + "  " +
			m.theme.FooterKey.Render("z") + m.theme.FooterDesc.Render(" turn/global  ") +
			m.theme.FooterKey.Render("t") + m.theme.FooterDesc.Render(" tree")
	}
	legend := m.theme.LaneFresh.Render("━━") + m.theme.Muted.Render(" span  ") +
		m.theme.LaneWait.Render("░░") + m.theme.Muted.Render(" wait  ") +
		m.theme.Muted.Render("◆ unmeasured  ") +
		m.theme.LaneCacheBreak.Render("┄") + m.theme.Muted.Render(" open  ") +
		m.theme.LaneError.Render("×") + m.theme.Muted.Render(" err")
	if visualWidth(modeHint)+3+visualWidth(legend) <= contentW {
		return modeHint + "   " + legend
	}
	return modeHint
}

func (m *Model) renderWaterfallRow(r waterfallRow, labelW, barW, durW, contentW int, selected bool, turnWin turnFocusWindow) string {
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
		bar := renderScaledSpanBarWithBg(sp, r.domainExtent, r.domainAxis, m.waterfallScaleMode, turnWin, r.domainID, barW, m.watchActive && m.watchState == "active", m.theme, bg, selected)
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

func renderScaledSpanBarWithBg(
	sp ir.TraceSpan,
	domainExtent *int64,
	axis activeTimeAxis,
	mode waterfallScaleMode,
	turnWin turnFocusWindow,
	domainID string,
	width int,
	isLive bool,
	t Theme,
	bg lipgloss.Color,
	useBg bool,
) string {
	if width <= 0 {
		return ""
	}
	// ScaleTurn: zoom horizontal bar strictly to enclosing Turn's [startMs, endMs].
	if mode == ScaleTurn && turnWin.valid && turnWin.domainID == domainID && turnWin.endMs > turnWin.startMs {
		return renderWindowedSpanBarWithBg(sp, turnWin.startMs, turnWin.endMs, width, isLive, t, bg, useBg)
	}
	// ScaleActive with compressed idle gaps > 60s: project [start, end] through activeTimeAxis.
	if mode == ScaleActive && axis.compressed && axis.totalVirtualMs > 0 {
		mapped := sp
		if sp.StartOffsetMs != nil {
			ms := axis.mapTime(*sp.StartOffsetMs)
			mapped.StartOffsetMs = &ms
			if sp.DurationMs != nil {
				rawEnd := *sp.StartOffsetMs + *sp.DurationMs
				if sp.EndOffsetMs != nil && *sp.EndOffsetMs > rawEnd {
					rawEnd = *sp.EndOffsetMs
				}
				me := axis.mapTime(rawEnd)
				md := me - ms
				if md < 0 {
					md = 0
				}
				mapped.EndOffsetMs = &me
				mapped.DurationMs = &md
			}
		}
		vExt := axis.totalVirtualMs
		return renderSpanBarWithBg(mapped, &vExt, width, isLive, t, bg, useBg)
	}
	// ScaleGlobal or ScaleActive with no idle gaps > 60s: natural wall timeline.
	return renderSpanBarWithBg(sp, domainExtent, width, isLive, t, bg, useBg)
}

func renderWindowedSpanBarWithBg(
	sp ir.TraceSpan,
	winStart, winEnd int64,
	width int,
	isLive bool,
	t Theme,
	bg lipgloss.Color,
	useBg bool,
) string {
	if width <= 0 || winEnd <= winStart {
		return strings.Repeat(" ", maxInt(0, width))
	}
	winSpan := winEnd - winStart
	blankStyle := withRowBg(lipgloss.NewStyle(), bg, useBg)
	dimStyle := withRowBg(t.Dim, bg, useBg)

	if sp.StartOffsetMs == nil {
		return renderSpanBarWithBg(sp, &winSpan, width, isLive, t, bg, useBg)
	}
	s := *sp.StartOffsetMs
	if sp.DurationMs == nil {
		if s < winStart {
			return dimStyle.Render("◂") + blankStyle.Render(strings.Repeat(" ", width-1))
		}
		if s > winEnd {
			return blankStyle.Render(strings.Repeat(" ", width-1)) + dimStyle.Render("▸")
		}
		rel := s - winStart
		mapped := sp
		mapped.StartOffsetMs = &rel
		return renderSpanBarWithBg(mapped, &winSpan, width, isLive, t, bg, useBg)
	}

	e := s + *sp.DurationMs
	if sp.EndOffsetMs != nil && *sp.EndOffsetMs > e {
		e = *sp.EndOffsetMs
	}
	if e < winStart {
		return dimStyle.Render("◂") + blankStyle.Render(strings.Repeat(" ", width-1))
	}
	if s > winEnd {
		return blankStyle.Render(strings.Repeat(" ", width-1)) + dimStyle.Render("▸")
	}

	clampedS := maxInt64(s, winStart)
	clampedE := minInt64(e, winEnd)
	relStart := clampedS - winStart
	relDur := maxInt64(0, clampedE-clampedS)
	mapped := sp
	mapped.StartOffsetMs = &relStart
	mapped.DurationMs = &relDur
	return renderSpanBarWithBg(mapped, &winSpan, width, isLive, t, bg, useBg)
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
		return withRowBg(t.LaneWait, bg, useBg).Render("~")
	case ir.OutcomeRetried:
		return withRowBg(t.SevWarning, bg, useBg).Render("↻")
	case ir.OutcomeCancelled, ir.OutcomeInterrupted:
		return withRowBg(t.LaneCompaction, bg, useBg).Render("—")
	default:
		return withRowBg(t.LaneUnknown, bg, useBg).Render("·")
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
