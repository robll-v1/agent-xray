// Package hotspot implements a go-tool-pprof-style aggregated profiler over
// ir.TraceSession spans, producing exclusive (flat) and inclusive (cum) frame
// profiles for measured execution time and tool-output context bloat, top
// touched file summaries, aligned text tables, and Brendan Gregg folded stacks.
package hotspot

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"agent-xray/internal/ir"
)

// Metric selects which resource dimension Build and FormatFolded aggregate.
type Metric string

const (
	// MetricTime aggregates measured execution durations (milliseconds).
	MetricTime Metric = "time"
	// MetricBytes aggregates tool output payload volume (bytes).
	MetricBytes Metric = "bytes"
)

// FrameRow is one aggregated profiler frame in pprof -top format.
type FrameRow struct {
	Key          string
	Category     string
	Label        string
	Count        int
	Flat         int64
	FlatPct      float64
	SumPct       float64
	Cum          int64
	CumPct       float64
	SampleSpanID string
}

// TouchedFile summarizes read and edit activity on a single file path.
type TouchedFile struct {
	Path        string
	ShortPath   string
	Reads       int
	Edits       int
	OutputBytes int64
}

// Profile holds an aggregated pprof-style hotspot profile for one metric plus
// the session's top touched files.
type Profile struct {
	Metric   Metric
	Total    int64
	Measured bool
	Rows     []FrameRow
	TopFiles []TouchedFile
}

const idleGapThresholdMs int64 = 60_000

// Build computes an aggregated hotspot Profile for session under metric
// (MetricTime or MetricBytes). It is pure and never mutates session.
func Build(session *ir.TraceSession, metric Metric) Profile {
	if metric != MetricBytes {
		metric = MetricTime
	}
	prof := Profile{Metric: metric}
	if session == nil {
		return prof
	}

	prof.TopFiles = extractTopFiles(session.Spans)

	switch metric {
	case MetricBytes:
		buildBytesProfile(session, &prof)
	default:
		buildTimeProfile(session, &prof)
	}
	return prof
}

// ActiveDurationMs estimates active execution duration in milliseconds by
// merging measured work intervals across <=60s gaps (folding long idle pauses).
// When timestamp intervals are unavailable, it falls back to summed measured
// work duration. Returns nil if no execution durations were measured.
func ActiveDurationMs(session *ir.TraceSession) *int64 {
	if session == nil {
		return nil
	}

	type interval struct {
		start int64
		end   int64
	}
	byDomain := make(map[string][]interval)
	parentOf := make(map[string]string, len(session.Spans))
	parentHasMeasuredChild := make(map[string]bool, len(session.Spans))

	for _, sp := range session.Spans {
		parentOf[sp.SpanID] = sp.ParentSpanID
	}

	for _, sp := range session.Spans {
		if isContainerSpan(sp.Kind) || sp.Kind == ir.SpanErrorEvent {
			continue
		}
		s, e, ok := spanMeasuredInterval(sp)
		if !ok {
			continue
		}
		dom := normDomain(sp.ClockDomainID)
		byDomain[dom] = append(byDomain[dom], interval{start: s, end: e})
		cur := sp.ParentSpanID
		for hops := 0; cur != "" && hops < 16; hops++ {
			parentHasMeasuredChild[cur] = true
			cur = parentOf[cur]
		}
	}

	// Include un-subdivided Turn/ToolBatch containers if they had no measured children.
	for _, sp := range session.Spans {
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
		dom := normDomain(sp.ClockDomainID)
		byDomain[dom] = append(byDomain[dom], interval{start: s, end: e})
	}

	if len(byDomain) > 0 {
		// Prefer the root domain if it has measured intervals so parallel subagent
		// clocks do not double-add onto root active time; otherwise sum all domains.
		domains := []string{"root"}
		if len(byDomain["root"]) == 0 {
			domains = make([]string, 0, len(byDomain))
			for dom := range byDomain {
				domains = append(domains, dom)
			}
			sort.Strings(domains)
		}

		var total int64
		for _, dom := range domains {
			ivs := byDomain[dom]
			if len(ivs) == 0 {
				continue
			}
			sort.Slice(ivs, func(i, j int) bool {
				if ivs[i].start != ivs[j].start {
					return ivs[i].start < ivs[j].start
				}
				return ivs[i].end < ivs[j].end
			})
			cur := ivs[0]
			for _, iv := range ivs[1:] {
				if iv.start <= cur.end+idleGapThresholdMs {
					if iv.end > cur.end {
						cur.end = iv.end
					}
				} else {
					total += cur.end - cur.start
					cur = iv
				}
			}
			total += cur.end - cur.start
		}
		return &total
	}

	if session.Totals.SummedWorkMs != nil && *session.Totals.SummedWorkMs >= 0 {
		v := *session.Totals.SummedWorkMs
		return &v
	}

	tp := Build(session, MetricTime)
	if tp.Measured {
		v := tp.Total
		return &v
	}
	return nil
}

// ShortPath returns the concise last 2 path segments of p (using forward
// slashes), or the basename if fewer than 2 segments exist.
func ShortPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	// Normalize both Windows and Unix separators cleanly.
	norm := strings.ReplaceAll(p, "\\", "/")
	norm = strings.TrimRight(norm, "/")
	if norm == "" {
		return "/"
	}
	rawParts := strings.Split(norm, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "/"
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}

// -----------------------------------------------------------------------------
// Internal time & bytes profiling engines
// -----------------------------------------------------------------------------

type spanFrameMeta struct {
	key      string
	category string
	label    string
}

type profiledTimeNode struct {
	spanID     string
	domain     string
	parentID   string // nearest profiled ancestor SpanID (skipping containers / unmeasured)
	origParent string
	dur        int64
	flat       int64
	hasIv      bool
	ivStart    int64
	ivEnd      int64
	meta       spanFrameMeta
}

type frameAccum struct {
	key          string
	category     string
	label        string
	count        int
	flat         int64
	cum          int64
	sampleSpanID string
	sampleScore  int64
}

func buildTimeNodes(session *ir.TraceSession) ([]*profiledTimeNode, map[string]*profiledTimeNode, map[string]ir.TraceSpan, bool) {
	roundBySpanID := make(map[string]ir.TraceRound, len(session.Rounds))
	roundByIndex := make(map[int]ir.TraceRound, len(session.Rounds))
	for _, r := range session.Rounds {
		if r.SpanID != "" {
			roundBySpanID[r.SpanID] = r
		}
		roundByIndex[r.RoundIndex] = r
	}

	compBySpanID := make(map[string]ir.CompactionMarker, len(session.Compactions))
	compByRound := make(map[int]ir.CompactionMarker, len(session.Compactions))
	for _, c := range session.Compactions {
		if c.SpanID != "" {
			compBySpanID[c.SpanID] = c
		}
		compByRound[c.RoundIndex] = c
	}

	spanByID := make(map[string]ir.TraceSpan, len(session.Spans))
	modelRoundHasDur := make(map[string]bool)
	roundHasAttemptChild := make(map[string]bool)

	for _, sp := range session.Spans {
		spanByID[sp.SpanID] = sp
		if sp.Kind == ir.SpanModelRound {
			if _, ok := effectiveSpanDurationMs(sp, roundBySpanID); ok {
				modelRoundHasDur[sp.SpanID] = true
			}
		}
	}
	for _, sp := range session.Spans {
		if sp.Kind == ir.SpanProviderAttempt && sp.ParentSpanID != "" {
			if _, ok := effectiveSpanDurationMs(sp, roundBySpanID); ok {
				roundHasAttemptChild[sp.ParentSpanID] = true
			}
		}
	}

	nodes := make([]*profiledTimeNode, 0, len(session.Spans))
	nodeByID := make(map[string]*profiledTimeNode, len(session.Spans))
	seenRoundSpan := make(map[string]bool, len(session.Rounds))
	measured := false

	for _, sp := range session.Spans {
		if sp.Kind == ir.SpanModelRound && sp.SpanID != "" {
			seenRoundSpan[sp.SpanID] = true
		}
		if isContainerSpan(sp.Kind) || sp.Kind == ir.SpanErrorEvent {
			continue
		}
		// Avoid double-counting thinking blocks that mirror their parent model_round duration.
		if sp.Kind == ir.SpanThinking && sp.ParentSpanID != "" && modelRoundHasDur[sp.ParentSpanID] {
			continue
		}
		// Avoid double-counting model_round when its provider_attempt children carry measured durations.
		if sp.Kind == ir.SpanModelRound && roundHasAttemptChild[sp.SpanID] {
			continue
		}

		dur, ok := effectiveSpanDurationMs(sp, roundBySpanID)
		if !ok {
			continue
		}
		measured = true

		s, e, hasIv := spanMeasuredInterval(sp)
		if !hasIv && sp.StartOffsetMs != nil && dur > 0 {
			s = *sp.StartOffsetMs
			e = s + dur
			hasIv = true
		}

		meta := classifySpanFrame(session, sp, roundBySpanID, roundByIndex, compBySpanID, compByRound)
		node := &profiledTimeNode{
			spanID:     sp.SpanID,
			domain:     normDomain(sp.ClockDomainID),
			origParent: sp.ParentSpanID,
			dur:        dur,
			hasIv:      hasIv,
			ivStart:    s,
			ivEnd:      e,
			meta:       meta,
		}
		nodes = append(nodes, node)
		if sp.SpanID != "" {
			nodeByID[sp.SpanID] = node
		}
	}

	// Synthesize virtual model-round nodes if Rounds have measured durations without matching spans.
	for _, r := range session.Rounds {
		if r.DurationMs == nil || *r.DurationMs < 0 {
			continue
		}
		if r.SpanID != "" && seenRoundSpan[r.SpanID] {
			continue
		}
		measured = true
		id := r.SpanID
		if id == "" {
			id = fmt.Sprintf("round-%d", r.RoundIndex)
		}
		model := sanitizeFrameSegment(r.Model)
		if model == "" {
			model = fallbackSessionModel(session)
		}
		var s, e int64
		hasIv := false
		if r.StartOffsetMs != nil && *r.DurationMs > 0 {
			s = *r.StartOffsetMs
			e = s + *r.DurationMs
			hasIv = true
		}
		node := &profiledTimeNode{
			spanID:  id,
			domain:  normDomain(r.ClockDomainID),
			dur:     *r.DurationMs,
			hasIv:   hasIv,
			ivStart: s,
			ivEnd:   e,
			meta: spanFrameMeta{
				key:      "llm:" + model,
				category: "llm",
				label:    model,
			},
		}
		nodes = append(nodes, node)
		nodeByID[id] = node
	}

	// Resolve nearest profiled ancestor for each node (cycle-safe, skipping containers/unmeasured).
	childrenByParent := make(map[string][]*profiledTimeNode, len(nodes))
	for _, n := range nodes {
		cur := n.origParent
		visited := make(map[string]bool, 8)
		if n.spanID != "" {
			visited[n.spanID] = true
		}
		for hops := 0; cur != "" && hops < 64; hops++ {
			if visited[cur] {
				break
			}
			visited[cur] = true
			if pNode, ok := nodeByID[cur]; ok {
				n.parentID = pNode.spanID
				childrenByParent[pNode.spanID] = append(childrenByParent[pNode.spanID], n)
				break
			}
			sp, ok := spanByID[cur]
			if !ok {
				break
			}
			cur = sp.ParentSpanID
		}
	}

	// Compute exclusive Flat duration per node: subtract direct child overlap, clamped >= 0.
	for _, n := range nodes {
		kids := childrenByParent[n.spanID]
		if len(kids) == 0 {
			n.flat = n.dur
			continue
		}
		overlapMs := computeChildOverlapMs(n, kids)
		flat := n.dur - overlapMs
		if flat < 0 {
			flat = 0
		}
		n.flat = flat
	}

	return nodes, nodeByID, spanByID, measured
}

func computeChildOverlapMs(parent *profiledTimeNode, children []*profiledTimeNode) int64 {
	type iv struct {
		start int64
		end   int64
	}
	var overlappedIvs []iv
	var untimedChildSum int64

	for _, c := range children {
		if parent.hasIv && c.hasIv && parent.domain == c.domain {
			cs := c.ivStart
			ce := c.ivEnd
			if cs < parent.ivStart {
				cs = parent.ivStart
			}
			if ce > parent.ivEnd {
				ce = parent.ivEnd
			}
			if ce > cs {
				overlappedIvs = append(overlappedIvs, iv{start: cs, end: ce})
			}
			// If intervals are disjoint in the same domain (e.g., Claude Code tool call
			// running strictly after the model round finishes), overlap is 0.
			continue
		}
		// Fallback when timestamps are absent or cross-clock-domain: assume containment.
		untimedChildSum += c.dur
	}

	var unionOverlap int64
	if len(overlappedIvs) > 0 {
		sort.Slice(overlappedIvs, func(i, j int) bool {
			if overlappedIvs[i].start != overlappedIvs[j].start {
				return overlappedIvs[i].start < overlappedIvs[j].start
			}
			return overlappedIvs[i].end < overlappedIvs[j].end
		})
		cur := overlappedIvs[0]
		for _, next := range overlappedIvs[1:] {
			if next.start <= cur.end {
				if next.end > cur.end {
					cur.end = next.end
				}
			} else {
				unionOverlap += cur.end - cur.start
				cur = next
			}
		}
		unionOverlap += cur.end - cur.start
	}

	return unionOverlap + untimedChildSum
}

func buildTimeProfile(session *ir.TraceSession, prof *Profile) {
	nodes, nodeByID, _, measured := buildTimeNodes(session)
	prof.Measured = measured
	if !measured || len(nodes) == 0 {
		return
	}

	accums := make(map[string]*frameAccum, len(nodes))
	getAccum := func(meta spanFrameMeta) *frameAccum {
		a, ok := accums[meta.key]
		if !ok {
			a = &frameAccum{
				key:      meta.key,
				category: meta.category,
				label:    meta.label,
			}
			accums[meta.key] = a
		}
		return a
	}

	var total int64
	for _, n := range nodes {
		total += n.flat
		a := getAccum(n.meta)
		a.count++
		a.flat += n.flat
		if a.sampleSpanID == "" || n.dur > a.sampleScore {
			a.sampleSpanID = n.spanID
			a.sampleScore = n.dur
		}

		// Attribute n.flat to Cum of every unique frame key along n's ancestor chain.
		seenKeys := make(map[string]bool, 6)
		seenNodes := make(map[string]bool, 8)
		cur := n
		for hops := 0; cur != nil && hops < 64; hops++ {
			if cur.spanID != "" {
				if seenNodes[cur.spanID] {
					break
				}
				seenNodes[cur.spanID] = true
			}
			if !seenKeys[cur.meta.key] {
				seenKeys[cur.meta.key] = true
				getAccum(cur.meta).cum += n.flat
			}
			if cur.parentID == "" {
				break
			}
			cur = nodeByID[cur.parentID]
		}
	}

	prof.Total = total
	prof.Rows = finalizeFrameRows(accums, total)
}

func buildBytesProfile(session *ir.TraceSession, prof *Profile) {
	roundBySpanID := make(map[string]ir.TraceRound, len(session.Rounds))
	roundByIndex := make(map[int]ir.TraceRound, len(session.Rounds))
	for _, r := range session.Rounds {
		if r.SpanID != "" {
			roundBySpanID[r.SpanID] = r
		}
		roundByIndex[r.RoundIndex] = r
	}
	compBySpanID := make(map[string]ir.CompactionMarker, len(session.Compactions))
	compByRound := make(map[int]ir.CompactionMarker, len(session.Compactions))
	for _, c := range session.Compactions {
		if c.SpanID != "" {
			compBySpanID[c.SpanID] = c
		}
		compByRound[c.RoundIndex] = c
	}

	type byteNode struct {
		spanID     string
		origParent string
		parentID   string
		bytes      int64
		meta       spanFrameMeta
	}

	spanByID := make(map[string]ir.TraceSpan, len(session.Spans))
	for _, sp := range session.Spans {
		spanByID[sp.SpanID] = sp
	}

	nodes := make([]*byteNode, 0, len(session.Spans))
	nodeByID := make(map[string]*byteNode, len(session.Spans))
	measured := false

	for _, sp := range session.Spans {
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil || sp.Tool.OutputBytes == nil || *sp.Tool.OutputBytes < 0 {
			continue
		}
		measured = true
		meta := classifySpanFrame(session, sp, roundBySpanID, roundByIndex, compBySpanID, compByRound)
		bn := &byteNode{
			spanID:     sp.SpanID,
			origParent: sp.ParentSpanID,
			bytes:      *sp.Tool.OutputBytes,
			meta:       meta,
		}
		nodes = append(nodes, bn)
		if sp.SpanID != "" {
			nodeByID[sp.SpanID] = bn
		}
	}

	prof.Measured = measured
	if !measured || len(nodes) == 0 {
		return
	}

	// Resolve any nested tool-call ancestors (cycle-safe).
	for _, n := range nodes {
		cur := n.origParent
		visited := make(map[string]bool, 8)
		if n.spanID != "" {
			visited[n.spanID] = true
		}
		for hops := 0; cur != "" && hops < 64; hops++ {
			if visited[cur] {
				break
			}
			visited[cur] = true
			if pNode, ok := nodeByID[cur]; ok {
				n.parentID = pNode.spanID
				break
			}
			sp, ok := spanByID[cur]
			if !ok {
				break
			}
			cur = sp.ParentSpanID
		}
	}

	accums := make(map[string]*frameAccum, len(nodes))
	getAccum := func(meta spanFrameMeta) *frameAccum {
		a, ok := accums[meta.key]
		if !ok {
			a = &frameAccum{
				key:      meta.key,
				category: meta.category,
				label:    meta.label,
			}
			accums[meta.key] = a
		}
		return a
	}

	var total int64
	for _, n := range nodes {
		total += n.bytes
		a := getAccum(n.meta)
		a.count++
		a.flat += n.bytes
		if a.sampleSpanID == "" || n.bytes > a.sampleScore {
			a.sampleSpanID = n.spanID
			a.sampleScore = n.bytes
		}

		seenKeys := make(map[string]bool, 4)
		seenNodes := make(map[string]bool, 8)
		cur := n
		for hops := 0; cur != nil && hops < 64; hops++ {
			if cur.spanID != "" {
				if seenNodes[cur.spanID] {
					break
				}
				seenNodes[cur.spanID] = true
			}
			if !seenKeys[cur.meta.key] {
				seenKeys[cur.meta.key] = true
				getAccum(cur.meta).cum += n.bytes
			}
			if cur.parentID == "" {
				break
			}
			cur = nodeByID[cur.parentID]
		}
	}

	prof.Total = total
	prof.Rows = finalizeFrameRows(accums, total)
}

func finalizeFrameRows(accums map[string]*frameAccum, total int64) []FrameRow {
	rows := make([]FrameRow, 0, len(accums))
	for _, a := range accums {
		rows = append(rows, FrameRow{
			Key:          a.key,
			Category:     a.category,
			Label:        a.label,
			Count:        a.count,
			Flat:         a.flat,
			Cum:          a.cum,
			SampleSpanID: a.sampleSpanID,
		})
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Flat != rows[j].Flat {
			return rows[i].Flat > rows[j].Flat
		}
		if rows[i].Cum != rows[j].Cum {
			return rows[i].Cum > rows[j].Cum
		}
		return rows[i].Key < rows[j].Key
	})

	var sumPct float64
	for i := range rows {
		if total > 0 {
			rows[i].FlatPct = clampPct(float64(rows[i].Flat) * 100.0 / float64(total))
			sumPct = clampPct(sumPct + rows[i].FlatPct)
			rows[i].SumPct = sumPct
			rows[i].CumPct = clampPct(float64(rows[i].Cum) * 100.0 / float64(total))
		}
	}
	return rows
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// -----------------------------------------------------------------------------
// Top touched file extraction
// -----------------------------------------------------------------------------

func extractTopFiles(spans []ir.TraceSpan) []TouchedFile {
	byPath := make(map[string]*TouchedFile)
	for _, sp := range spans {
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}
		if sp.Tool.ToolCategory != ir.ToolRead && sp.Tool.ToolCategory != ir.ToolWriteEdit {
			continue
		}
		rawPath := strings.TrimSpace(sp.Tool.TargetPath)
		if rawPath == "" {
			continue
		}
		cleanPath := cleanFilePath(rawPath)
		tf, ok := byPath[cleanPath]
		if !ok {
			tf = &TouchedFile{
				Path:      cleanPath,
				ShortPath: ShortPath(cleanPath),
			}
			byPath[cleanPath] = tf
		}
		if sp.Tool.ToolCategory == ir.ToolWriteEdit {
			tf.Edits++
		} else {
			tf.Reads++
		}
		if sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes > 0 {
			tf.OutputBytes += *sp.Tool.OutputBytes
		}
	}

	if len(byPath) == 0 {
		return nil
	}
	out := make([]TouchedFile, 0, len(byPath))
	for _, tf := range byPath {
		out = append(out, *tf)
	}
	sort.Slice(out, func(i, j int) bool {
		scoreI := out[i].Edits*3 + out[i].Reads
		scoreJ := out[j].Edits*3 + out[j].Reads
		if scoreI != scoreJ {
			return scoreI > scoreJ
		}
		if out[i].Edits != out[j].Edits {
			return out[i].Edits > out[j].Edits
		}
		if out[i].OutputBytes != out[j].OutputBytes {
			return out[i].OutputBytes > out[j].OutputBytes
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func cleanFilePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		rest := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(p, "~/")))
		if rest == "." {
			return "~"
		}
		return "~/" + rest
	}
	return filepath.ToSlash(filepath.Clean(p))
}

// -----------------------------------------------------------------------------
// Semantic frame classification & normalization
// -----------------------------------------------------------------------------

func classifySpanFrame(
	session *ir.TraceSession,
	sp ir.TraceSpan,
	roundBySpanID map[string]ir.TraceRound,
	roundByIndex map[int]ir.TraceRound,
	compBySpanID map[string]ir.CompactionMarker,
	compByRound map[int]ir.CompactionMarker,
) spanFrameMeta {
	switch sp.Kind {
	case ir.SpanModelRound, ir.SpanProviderAttempt, ir.SpanThinking:
		model := resolveModelForSpan(session, sp, roundBySpanID, roundByIndex)
		return spanFrameMeta{key: "llm:" + model, category: "llm", label: model}

	case ir.SpanCompaction:
		src := resolveCompactionSource(sp, compBySpanID, compByRound)
		return spanFrameMeta{key: "cmp:" + src, category: "compaction", label: src}

	case ir.SpanWait:
		wt := normalizeWaitLabel(sp.Label)
		return spanFrameMeta{key: "wt:" + wt, category: "wait", label: wt}

	case ir.SpanSubagent:
		lbl := normalizeSubagentLabel(sp)
		return spanFrameMeta{key: "sub:" + lbl, category: "subagent", label: lbl}

	case ir.SpanPreparation:
		lbl := sanitizeFrameSegment(sp.Label)
		if lbl == "" {
			lbl = "prep"
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "prep:" + lbl, category: "prep", label: lbl}

	case ir.SpanAuxiliaryCall:
		lbl := sanitizeFrameSegment(sp.Label)
		if lbl == "" {
			lbl = "aux"
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "aux:" + lbl, category: "aux", label: lbl}

	case ir.SpanToolCall:
		return classifyToolFrame(sp)

	default:
		lbl := sanitizeFrameSegment(sp.Label)
		if lbl == "" {
			lbl = string(sp.Kind)
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "other:" + lbl, category: "other", label: lbl}
	}
}

func classifyToolFrame(sp ir.TraceSpan) spanFrameMeta {
	if sp.Tool == nil {
		lbl := sanitizeFrameSegment(sp.Label)
		if lbl == "" {
			lbl = "tool"
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "tool:" + lbl, category: "other", label: lbl}
	}
	td := sp.Tool
	switch td.ToolCategory {
	case ir.ToolShell:
		cmd := normalizeShellCmd(td.CommandSignature)
		if cmd == "" {
			cmd = normalizeShellCmd(td.ArgsPreview)
		}
		if cmd == "" {
			cmd = sanitizeFrameSegment(strings.ToLower(td.ToolName))
		}
		if cmd == "" {
			cmd = "shell"
		}
		return spanFrameMeta{key: "sh:" + cmd, category: "shell", label: cmd}

	case ir.ToolRead:
		p := sanitizeFrameSegment(ShortPath(td.TargetPath))
		if p == "" {
			p = sanitizeFrameSegment(strings.ToLower(td.ToolName))
		}
		if p == "" {
			p = "read"
		}
		return spanFrameMeta{key: "rd:" + p, category: "read", label: p}

	case ir.ToolWriteEdit:
		p := sanitizeFrameSegment(ShortPath(td.TargetPath))
		if p == "" {
			p = sanitizeFrameSegment(strings.ToLower(td.ToolName))
		}
		if p == "" {
			p = "write"
		}
		return spanFrameMeta{key: "wr:" + p, category: "write", label: p}

	case ir.ToolSearch:
		pat := normalizeSearchTarget(td)
		return spanFrameMeta{key: "sr:" + pat, category: "search", label: pat}

	case ir.ToolSubagent:
		lbl := normalizeSubagentLabel(sp)
		return spanFrameMeta{key: "sub:" + lbl, category: "subagent", label: lbl}

	case ir.ToolWeb:
		lbl := sanitizeFrameSegment(strings.ToLower(td.ToolName))
		if lbl == "" {
			lbl = "web"
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "web:" + lbl, category: "web", label: lbl}

	case ir.ToolMCP:
		lbl := sanitizeFrameSegment(td.ToolName)
		if lbl == "" {
			lbl = "mcp"
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "mcp:" + lbl, category: "mcp", label: lbl}

	default:
		lbl := sanitizeFrameSegment(strings.ToLower(td.ToolName))
		if lbl == "" {
			lbl = sanitizeFrameSegment(sp.Label)
		}
		if lbl == "" {
			lbl = "tool"
		}
		lbl = truncateRunes(lbl, 32)
		return spanFrameMeta{key: "tool:" + lbl, category: "other", label: lbl}
	}
}

func resolveModelForSpan(
	session *ir.TraceSession,
	sp ir.TraceSpan,
	roundBySpanID map[string]ir.TraceRound,
	roundByIndex map[int]ir.TraceRound,
) string {
	if r, ok := roundBySpanID[sp.SpanID]; ok && strings.TrimSpace(r.Model) != "" {
		return sanitizeFrameSegment(r.Model)
	}
	if sp.ParentSpanID != "" {
		if r, ok := roundBySpanID[sp.ParentSpanID]; ok && strings.TrimSpace(r.Model) != "" {
			return sanitizeFrameSegment(r.Model)
		}
	}
	if sp.RoundIndex != nil {
		if r, ok := roundByIndex[*sp.RoundIndex]; ok && strings.TrimSpace(r.Model) != "" {
			return sanitizeFrameSegment(r.Model)
		}
	}
	// Extract "(<model>)" suffix from labels like "Model round 1 (claude-sonnet-4-5)".
	if l := strings.LastIndexByte(sp.Label, '('); l >= 0 {
		if r := strings.LastIndexByte(sp.Label, ')'); r > l+1 {
			cand := sanitizeFrameSegment(sp.Label[l+1 : r])
			if cand != "" {
				return cand
			}
		}
	}
	return fallbackSessionModel(session)
}

func fallbackSessionModel(session *ir.TraceSession) string {
	if session != nil && len(session.Models) > 0 {
		if m := sanitizeFrameSegment(session.Models[0]); m != "" {
			return m
		}
	}
	return "unknown"
}

func resolveCompactionSource(
	sp ir.TraceSpan,
	compBySpanID map[string]ir.CompactionMarker,
	compByRound map[int]ir.CompactionMarker,
) string {
	lower := strings.ToLower(sp.Label)
	switch {
	case strings.Contains(lower, "auto"):
		return "auto"
	case strings.Contains(lower, "manual"):
		return "manual"
	case strings.Contains(lower, "inferred"):
		return "inferred"
	}
	if c, ok := compBySpanID[sp.SpanID]; ok {
		if src := sanitizeFrameSegment(c.TriggerReason); src != "" && len(src) <= 20 && !strings.Contains(src, " ") {
			return strings.ToLower(src)
		}
		if c.Source != "" {
			return string(c.Source)
		}
	}
	if sp.RoundIndex != nil {
		if c, ok := compByRound[*sp.RoundIndex]; ok && c.Source != "" {
			return string(c.Source)
		}
	}
	return "native"
}

func normalizeWaitLabel(label string) string {
	l := strings.ToLower(sanitizeFrameSegment(label))
	switch {
	case l == "":
		return "wait"
	case strings.Contains(l, "approv"):
		return "approval"
	case strings.Contains(l, "retry") || strings.Contains(l, "backoff"):
		return "backoff"
	case strings.Contains(l, "user") || strings.Contains(l, "input") || strings.Contains(l, "question"):
		return "user"
	default:
		return truncateRunes(l, 24)
	}
}

func normalizeSubagentLabel(sp ir.TraceSpan) string {
	if sp.Tool != nil && strings.TrimSpace(sp.Tool.ToolName) != "" {
		lbl := sanitizeFrameSegment(sp.Label)
		if lbl != "" && !strings.EqualFold(lbl, sp.Tool.ToolName) {
			return truncateRunes(lbl, 32)
		}
		return truncateRunes(sanitizeFrameSegment(strings.ToLower(sp.Tool.ToolName)), 32)
	}
	if lbl := sanitizeFrameSegment(sp.Label); lbl != "" {
		return truncateRunes(lbl, 32)
	}
	if sp.SubagentSessionID != "" {
		return truncateRunes(sanitizeFrameSegment(ShortPath(sp.SubagentSessionID)), 32)
	}
	return "subagent"
}

func normalizeSearchTarget(td *ir.ToolSpanDetail) string {
	if sig := sanitizeFrameSegment(td.CommandSignature); sig != "" {
		return truncateRunes(sig, 28)
	}
	tool := sanitizeFrameSegment(strings.ToLower(td.ToolName))
	if td.TargetPath != "" {
		sp := sanitizeFrameSegment(ShortPath(td.TargetPath))
		if tool != "" && sp != "" {
			return truncateRunes(tool+":"+sp, 32)
		}
		if sp != "" {
			return truncateRunes(sp, 32)
		}
	}
	if tool != "" {
		return truncateRunes(tool, 28)
	}
	return "search"
}

var subcommandTools = map[string]bool{
	"go": true, "git": true, "cargo": true, "npm": true, "pnpm": true,
	"yarn": true, "bun": true, "make": true, "docker": true, "kubectl": true,
	"gh": true, "brew": true, "pip": true, "pip3": true, "uv": true,
	"helm": true, "terraform": true, "bazel": true, "nix": true,
}

var wrapperTools = map[string]bool{
	"sudo": true, "env": true, "nohup": true, "time": true, "command": true,
}

var preambleCommands = map[string]bool{
	"cd": true, "export": true, "set": true, "unset": true, "pushd": true,
}

// normalizeShellCmd distills a shell invocation into a compact, deterministic
// command prefix (e.g., `cd "/path" && CGO_ENABLED=0 go test -race ./...` -> `go test`).
func normalizeShellCmd(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}

	// Detect Codex JS-mode exec directives (`// @exec: {...}` / `//@exec:`).
	if isJSExecCommand(s) {
		return "js_exec"
	}

	// Strip leading comment / shebang lines before flattening newlines so
	// `# comment\ngo test ./...` resolves to `go test`.
	s = stripLeadingCommentLines(s)
	if s == "" {
		return ""
	}
	if isJSExecCommand(s) {
		return "js_exec"
	}

	s = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(s)

	// Unwrap simple `bash -lc "..."` / `sh -c "..."` shells.
	s = unwrapShellWrapper(s)

	// Split chained commands on &&, ||, ;, | while respecting quotes.
	segments := splitShellSegments(s)
	if len(segments) == 0 {
		return ""
	}

	var fallback string
	for _, seg := range segments {
		seg = unwrapShellWrapper(seg)
		if isJSExecCommand(seg) {
			return "js_exec"
		}
		tokens := tokenizeShellWords(seg)
		cmd, sub, isPreamble := extractCmdTokens(tokens)
		if cmd == "" {
			continue
		}
		candidate := cmd
		if sub != "" {
			candidate = cmd + " " + sub
		}
		if fallback == "" {
			fallback = candidate
		}
		if !isPreamble {
			return truncateRunes(sanitizeFrameSegment(candidate), 32)
		}
	}
	return truncateRunes(sanitizeFrameSegment(fallback), 32)
}

func isJSExecCommand(s string) bool {
	trimmed := strings.TrimSpace(s)
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "// @exec") ||
		strings.HasPrefix(lower, "//@exec") ||
		strings.HasPrefix(lower, "/* @exec")
}

func stripLeadingCommentLines(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	start := 0
	for start < len(lines) {
		t := strings.TrimSpace(lines[start])
		if t == "" {
			start++
			continue
		}
		if isJSExecCommand(t) {
			break
		}
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
			start++
			continue
		}
		break
	}
	return strings.TrimSpace(strings.Join(lines[start:], "\n"))
}

func hasAlphaNum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func unwrapShellWrapper(s string) string {
	fields := tokenizeShellWords(s)
	if len(fields) < 3 {
		return s
	}
	base := strings.ToLower(filepath.Base(fields[0]))
	if base != "bash" && base != "sh" && base != "zsh" && base != "/bin/bash" && base != "/bin/sh" {
		return s
	}
	if fields[1] == "-c" || fields[1] == "-lc" || fields[1] == "-cl" {
		inner := strings.TrimSpace(fields[2])
		if inner != "" {
			return inner
		}
	}
	return s
}

func splitShellSegments(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		seg := strings.TrimSpace(cur.String())
		if seg != "" {
			out = append(out, seg)
		}
		cur.Reset()
	}

	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			cur.WriteRune(r)
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			cur.WriteRune(r)
			continue
		}
		if r == ';' {
			flush()
			continue
		}
		if (r == '&' || r == '|') && i+1 < len(runes) && runes[i+1] == r {
			flush()
			i++
			continue
		}
		if r == '|' {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return out
}

func tokenizeShellWords(s string) []string {
	var words []string
	var cur strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}

	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if unicode.IsSpace(r) {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return words
}

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		if i == 0 && !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_') {
			return false
		}
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func isCleanSubcommand(tok string) bool {
	if tok == "" || len(tok) > 24 {
		return false
	}
	if strings.HasPrefix(tok, "-") || strings.ContainsAny(tok, "/\\=:@$*?[]{}()") {
		return false
	}
	for _, r := range tok {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func extractCmdTokens(tokens []string) (cmd, sub string, isPreamble bool) {
	i := 0
	for i < len(tokens) {
		tok := strings.TrimLeft(tokens[i], "({!")
		if tok == "" || !hasAlphaNum(tok) {
			i++
			continue
		}
		if isEnvAssign(tok) {
			i++
			continue
		}
		base := strings.ToLower(filepath.Base(tok))
		if !hasAlphaNum(base) {
			i++
			continue
		}
		if wrapperTools[base] {
			i++
			continue
		}
		if base == "timeout" && i+1 < len(tokens) {
			i += 2
			continue
		}
		break
	}
	if i >= len(tokens) {
		return "", "", false
	}

	rawCmd := strings.TrimLeft(tokens[i], "({!")
	cmd = strings.ToLower(filepath.Base(rawCmd))
	if cmd == "." || cmd == "/" {
		cmd = strings.ToLower(rawCmd)
	}
	if !hasAlphaNum(cmd) {
		return "", "", false
	}
	if preambleCommands[cmd] {
		return cmd, "", true
	}

	if subcommandTools[cmd] {
		for j := i + 1; j < len(tokens); j++ {
			tok := tokens[j]
			if strings.HasPrefix(tok, "-") {
				continue
			}
			if isCleanSubcommand(tok) {
				sub = strings.ToLower(tok)
				if (cmd == "npm" || cmd == "pnpm" || cmd == "yarn" || cmd == "bun") && sub == "run" && j+1 < len(tokens) && isCleanSubcommand(tokens[j+1]) {
					sub = "run " + strings.ToLower(tokens[j+1])
				}
			}
			break
		}
	}
	return cmd, sub, false
}

// -----------------------------------------------------------------------------
// Formatting: pprof -top text table & Brendan Gregg folded stacks
// -----------------------------------------------------------------------------

// FormatTopTable renders a razor-sharp go-tool-pprof-style aligned text table
// with columns: flat  flat%  sum%  cum  cum%  times  frame.
func FormatTopTable(p Profile, limit int, lang string) string {
	isZH := normalizeLang(lang) == "zh"

	var b strings.Builder
	if !p.Measured {
		if isZH {
			if p.Metric == MetricBytes {
				return "输出体积热点 · 未采集工具输出体积数据"
			}
			return "耗时热点 · 未采集执行耗时数据"
		}
		if p.Metric == MetricBytes {
			return "Output Bytes Profile · No measured tool output bytes"
		}
		return "Time Profile · No measured duration telemetry"
	}

	if len(p.Rows) == 0 {
		if isZH {
			if p.Metric == MetricBytes {
				return fmt.Sprintf("输出体积热点 · 总计 %s · 无工具帧", formatMetricVal(p.Metric, p.Total))
			}
			return fmt.Sprintf("耗时热点 · 总计 %s · 无执行帧", formatMetricVal(p.Metric, p.Total))
		}
		if p.Metric == MetricBytes {
			return fmt.Sprintf("Output Bytes Profile · Total %s · No tool frames", formatMetricVal(p.Metric, p.Total))
		}
		return fmt.Sprintf("Time Profile · Total %s · No frames", formatMetricVal(p.Metric, p.Total))
	}

	rows := p.Rows
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}

	totalStr := formatMetricVal(p.Metric, p.Total)
	if isZH {
		title := "耗时热点"
		if p.Metric == MetricBytes {
			title = "输出体积热点"
		}
		if len(rows) < len(p.Rows) {
			fmt.Fprintf(&b, "%s · 总计 %s (显示前 %d / 共 %d 项)\n", title, totalStr, len(rows), len(p.Rows))
		} else {
			fmt.Fprintf(&b, "%s · 总计 %s (%d 项)\n", title, totalStr, len(rows))
		}
	} else {
		title := "Time Profile"
		if p.Metric == MetricBytes {
			title = "Output Bytes Profile"
		}
		if len(rows) < len(p.Rows) {
			fmt.Fprintf(&b, "%s · Total %s (showing top %d of %d)\n", title, totalStr, len(rows), len(p.Rows))
		} else {
			fmt.Fprintf(&b, "%s · Total %s (%d frames)\n", title, totalStr, len(rows))
		}
	}

	// Pre-format strings to compute exact right-aligned tabular column widths.
	type renderedRow struct {
		flat    string
		flatPct string
		sumPct  string
		cum     string
		cumPct  string
		times   string
		frame   string
	}
	rRows := make([]renderedRow, len(rows))
	wFlat := len("flat")
	wFlatPct := len("flat%")
	wSumPct := len("sum%")
	wCum := len("cum")
	wCumPct := len("cum%")
	wTimes := len("times")

	for i, r := range rows {
		rr := renderedRow{
			flat:    formatMetricVal(p.Metric, r.Flat),
			flatPct: fmt.Sprintf("%.1f%%", clampPct(r.FlatPct)),
			sumPct:  fmt.Sprintf("%.1f%%", clampPct(r.SumPct)),
			cum:     formatMetricVal(p.Metric, r.Cum),
			cumPct:  fmt.Sprintf("%.1f%%", clampPct(r.CumPct)),
			times:   fmt.Sprintf("%d", r.Count),
			frame:   r.Key,
		}
		rRows[i] = rr
		wFlat = max(wFlat, len(rr.flat))
		wFlatPct = max(wFlatPct, len(rr.flatPct))
		wSumPct = max(wSumPct, len(rr.sumPct))
		wCum = max(wCum, len(rr.cum))
		wCumPct = max(wCumPct, len(rr.cumPct))
		wTimes = max(wTimes, len(rr.times))
	}

	fmt.Fprintf(&b, "%*s  %*s  %*s  %*s  %*s  %*s  %s\n",
		wFlat, "flat",
		wFlatPct, "flat%",
		wSumPct, "sum%",
		wCum, "cum",
		wCumPct, "cum%",
		wTimes, "times",
		"frame",
	)
	for _, rr := range rRows {
		fmt.Fprintf(&b, "%*s  %*s  %*s  %*s  %*s  %*s  %s\n",
			wFlat, rr.flat,
			wFlatPct, rr.flatPct,
			wSumPct, rr.sumPct,
			wCum, rr.cum,
			wCumPct, rr.cumPct,
			wTimes, rr.times,
			rr.frame,
		)
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatFolded exports standard Brendan Gregg folded stacks
// (e.g., "root;turn;llm:model;sh:go test 12400\n") compatible with flamegraph.pl
// and speedscope.
func FormatFolded(session *ir.TraceSession, metric Metric) string {
	if session == nil {
		return ""
	}
	if metric != MetricBytes {
		metric = MetricTime
	}

	roundBySpanID := make(map[string]ir.TraceRound, len(session.Rounds))
	roundByIndex := make(map[int]ir.TraceRound, len(session.Rounds))
	for _, r := range session.Rounds {
		if r.SpanID != "" {
			roundBySpanID[r.SpanID] = r
		}
		roundByIndex[r.RoundIndex] = r
	}
	compBySpanID := make(map[string]ir.CompactionMarker, len(session.Compactions))
	compByRound := make(map[int]ir.CompactionMarker, len(session.Compactions))
	for _, c := range session.Compactions {
		if c.SpanID != "" {
			compBySpanID[c.SpanID] = c
		}
		compByRound[c.RoundIndex] = c
	}

	spanByID := make(map[string]ir.TraceSpan, len(session.Spans))
	for _, sp := range session.Spans {
		spanByID[sp.SpanID] = sp
	}

	buildStack := func(leafSpanID, domain, origParent string, leafKey string) string {
		// Collect ancestors from parent up to root, then reverse.
		var chain []string
		visited := make(map[string]bool, 12)
		if leafSpanID != "" {
			visited[leafSpanID] = true
		}
		cur := origParent
		for hops := 0; cur != "" && hops < 64; hops++ {
			if visited[cur] {
				break
			}
			visited[cur] = true
			sp, ok := spanByID[cur]
			if !ok {
				break
			}
			switch sp.Kind {
			case ir.SpanSession, ir.SpanToolBatch, ir.SpanErrorEvent:
				// Structural wrappers omitted (root domain represents session root).
			case ir.SpanTurn:
				chain = append(chain, "turn")
			default:
				meta := classifySpanFrame(session, sp, roundBySpanID, roundByIndex, compBySpanID, compByRound)
				chain = append(chain, meta.key)
			}
			cur = sp.ParentSpanID
		}

		frames := make([]string, 0, len(chain)+2)
		frames = append(frames, sanitizeFrameSegment(normDomain(domain)))
		for i := len(chain) - 1; i >= 0; i-- {
			seg := sanitizeFrameSegment(chain[i])
			if seg == "" {
				continue
			}
			if len(frames) > 0 && frames[len(frames)-1] == seg {
				continue
			}
			frames = append(frames, seg)
		}
		leaf := sanitizeFrameSegment(leafKey)
		if leaf != "" && (len(frames) == 0 || frames[len(frames)-1] != leaf) {
			frames = append(frames, leaf)
		}
		return strings.Join(frames, ";")
	}

	totals := make(map[string]int64)
	if metric == MetricBytes {
		for _, sp := range session.Spans {
			if sp.Kind != ir.SpanToolCall || sp.Tool == nil || sp.Tool.OutputBytes == nil || *sp.Tool.OutputBytes <= 0 {
				continue
			}
			meta := classifySpanFrame(session, sp, roundBySpanID, roundByIndex, compBySpanID, compByRound)
			stack := buildStack(sp.SpanID, sp.ClockDomainID, sp.ParentSpanID, meta.key)
			if stack != "" {
				totals[stack] += *sp.Tool.OutputBytes
			}
		}
	} else {
		nodes, _, _, measured := buildTimeNodes(session)
		if !measured {
			return ""
		}
		for _, n := range nodes {
			if n.flat <= 0 {
				continue
			}
			stack := buildStack(n.spanID, n.domain, n.origParent, n.meta.key)
			if stack != "" {
				totals[stack] += n.flat
			}
		}
	}

	if len(totals) == 0 {
		return ""
	}
	keys := make([]string, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %d\n", k, totals[k])
	}
	return b.String()
}

// -----------------------------------------------------------------------------
// Low-level helpers
// -----------------------------------------------------------------------------

func isContainerSpan(k ir.SpanKind) bool {
	return k == ir.SpanSession || k == ir.SpanTurn || k == ir.SpanToolBatch
}

func normDomain(dom string) string {
	dom = strings.TrimSpace(dom)
	if dom == "" {
		return "root"
	}
	return dom
}

func effectiveSpanDurationMs(sp ir.TraceSpan, roundBySpanID map[string]ir.TraceRound) (int64, bool) {
	if sp.DurationMs != nil && *sp.DurationMs >= 0 {
		return *sp.DurationMs, true
	}
	if sp.StartOffsetMs != nil && sp.EndOffsetMs != nil && *sp.EndOffsetMs > *sp.StartOffsetMs {
		return *sp.EndOffsetMs - *sp.StartOffsetMs, true
	}
	if sp.Kind == ir.SpanModelRound && sp.SpanID != "" {
		if r, ok := roundBySpanID[sp.SpanID]; ok && r.DurationMs != nil && *r.DurationMs >= 0 {
			return *r.DurationMs, true
		}
	}
	return 0, false
}

func spanMeasuredInterval(sp ir.TraceSpan) (start, end int64, ok bool) {
	if sp.StartOffsetMs == nil {
		return 0, 0, false
	}
	start = *sp.StartOffsetMs
	if sp.EndOffsetMs != nil && *sp.EndOffsetMs > start {
		return start, *sp.EndOffsetMs, true
	}
	if sp.DurationMs != nil && *sp.DurationMs > 0 {
		return start, start + *sp.DurationMs, true
	}
	return 0, 0, false
}

func sanitizeFrameSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		switch {
		case r == ';':
			b.WriteByte('_')
			lastSpace = false
		case r == '\r' || r == '\n' || r == '\t' || unicode.IsSpace(r):
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		case unicode.IsControl(r):
			continue
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSpace(b.String())
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func normalizeLang(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "en" || strings.HasPrefix(l, "en-") || strings.HasPrefix(l, "en_") {
		return "en"
	}
	return "zh"
}

func formatMetricVal(m Metric, v int64) string {
	if m == MetricBytes {
		return formatBytesCompact(v)
	}
	return formatDurationCompact(v)
}

func formatDurationCompact(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	switch {
	case ms < 1_000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.2fs", float64(ms)/1_000.0)
	case ms < 3_600_000:
		mins := ms / 60_000
		secs := (ms % 60_000) / 1_000
		return fmt.Sprintf("%dm%02ds", mins, secs)
	default:
		hrs := ms / 3_600_000
		mins := (ms % 3_600_000) / 60_000
		return fmt.Sprintf("%dh%02dm", hrs, mins)
	}
}

func formatBytesCompact(b int64) string {
	if b < 0 {
		b = 0
	}
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.2fGiB", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.2fMiB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1fKiB", float64(b)/1024)
	default:
		return fmt.Sprintf("%dB", b)
	}
}
