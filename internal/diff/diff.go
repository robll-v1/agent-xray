// Package diff provides cross-session and cross-agent comparison with strict
// epistemic comparability tags (exact, lower_bound, incomparable_gap) so
// missing telemetry on either side never renders as -100% or NaN.
package diff

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"agent-xray/internal/ir"
	"agent-xray/internal/tokens"
)

// Compare produces a side-by-side comparison report between baseline session a
// and target session b. alignMode accepts "progress" (default) or "round";
// both ECGNormalized and ECGByRound are always populated so callers can toggle
// alignment without recomputation.
func Compare(a, b *ir.TraceSession, alignMode string) *ir.SessionDiffReport {
	_ = alignMode // Both ECGNormalized and ECGByRound are populated deterministically.

	sa := emptyIfNil(a)
	sb := emptyIfNil(b)

	totA := effectiveTotals(sa)
	totB := effectiveTotals(sb)

	report := &ir.SessionDiffReport{
		SessionA: sa.TraceSessionSummary,
		SessionB: sb.TraceSessionSummary,
	}

	report.Metrics = buildMetrics(sa, sb, totA, totB)
	report.ECGNormalized = buildNormalizedECG(sa.Rounds, sb.Rounds)
	report.ECGByRound = buildByRoundECG(sa.Rounds, sb.Rounds)
	report.ToolCategoryDeltas = buildToolCategoryDeltas(sa.Spans, sb.Spans)
	report.FileTouches = buildFileTouches(sa.Spans, sb.Spans)
	report.SharedCoverageGaps, report.OnlyAGaps, report.OnlyBGaps = compareGaps(sa.CoverageGaps, sb.CoverageGaps)

	return report
}

func emptyIfNil(s *ir.TraceSession) *ir.TraceSession {
	if s == nil {
		return &ir.TraceSession{}
	}
	return s
}

func effectiveTotals(s *ir.TraceSession) ir.SessionTotals {
	// If rounds/spans exist but Totals was not populated by diagnostics.Analyze,
	// compute locally without mutating caller's session.
	if len(s.Rounds) > 0 && s.Totals.BilledUsage.FreshInput.Observed == 0 &&
		s.Totals.BilledUsage.Output.Observed == 0 && s.Totals.PeakContextTokens == nil {
		return tokens.ComputeTotals(s.Rounds, s.Spans)
	}
	if len(s.Spans) > 0 && s.Totals.TotalToolOutputBytes == 0 && s.Totals.SummedWorkMs == nil && len(s.Totals.PeakOverlapPerDomain) == 0 {
		return tokens.ComputeTotals(s.Rounds, s.Spans)
	}
	return s.Totals
}

func buildMetrics(a, b *ir.TraceSession, totA, totB ir.SessionTotals) []ir.DiffMetricRow {
	var rows []ir.DiffMetricRow

	rows = append(rows, metricRow(
		"wall_duration_ms", "Wall Duration", "ms",
		int64ToFloatPtr(a.WallDurationMs), int64ToFloatPtr(b.WallDurationMs),
		false, false, "", "", true,
	))

	rows = append(rows, metricRow(
		"summed_work_ms", "Summed Work Time", "ms",
		int64ToFloatPtr(totA.SummedWorkMs), int64ToFloatPtr(totB.SummedWorkMs),
		hasGap(a, ir.GapToolDurationUnmeasured), hasGap(b, ir.GapToolDurationUnmeasured),
		gapNote(a, ir.GapToolDurationUnmeasured), gapNote(b, ir.GapToolDurationUnmeasured),
		true,
	))

	ovA, ovLB_A := maxOverlap(totA.PeakOverlapPerDomain, hasGap(a, ir.GapToolDurationUnmeasured))
	ovB, ovLB_B := maxOverlap(totB.PeakOverlapPerDomain, hasGap(b, ir.GapToolDurationUnmeasured))
	rows = append(rows, metricRow(
		"peak_overlap", "Peak Parallel Overlap", "x",
		ovA, ovB, ovLB_A, ovLB_B, "", "", false,
	))

	rows = append(rows, metricRow(
		"round_count", "Rounds", "",
		roundCountPtr(a), roundCountPtr(b),
		false, false, "", "", true,
	))

	rows = append(rows, metricRow(
		"retry_rounds", "Retry Rounds", "",
		ir.Float64Ptr(float64(countRetryRounds(a))), ir.Float64Ptr(float64(countRetryRounds(b))),
		false, false, "", "", true,
	))

	// Disjoint billed token lanes.
	rows = append(rows, laneMetricRow("fresh_input_tokens", "Fresh Input Tokens", totA.BilledUsage.FreshInput, totB.BilledUsage.FreshInput, true))
	rows = append(rows, laneMetricRow("cache_read_tokens", "Cache Read Tokens", totA.BilledUsage.CacheRead, totB.BilledUsage.CacheRead, false))
	rows = append(rows, laneMetricRow("cache_creation_tokens", "Cache Creation Tokens", totA.BilledUsage.CacheCreation, totB.BilledUsage.CacheCreation, true))
	rows = append(rows, laneMetricRow("output_tokens", "Output Tokens", totA.BilledUsage.Output, totB.BilledUsage.Output, true))
	rows = append(rows, laneMetricRow("reasoning_tokens", "Reasoning Tokens", totA.BilledUsage.Reasoning, totB.BilledUsage.Reasoning, true))

	// Cache hit rate (stored as 0..100 percentage points).
	rows = append(rows, metricRow(
		"cache_hit_rate", "Cache Hit Rate", "%",
		pctPtr(totA.OverallCacheHitRate), pctPtr(totB.OverallCacheHitRate),
		hasGap(a, ir.GapCacheWriteLaneUnreported), hasGap(b, ir.GapCacheWriteLaneUnreported),
		gapNote(a, ir.GapCacheWriteLaneUnreported), gapNote(b, ir.GapCacheWriteLaneUnreported),
		false,
	))

	// Peak context occupancy (flag lower_bound if either side is runtime_estimated).
	peakEstA := totA.PeakContextBasis == ir.OccupancyRuntimeEstimated
	peakEstB := totB.PeakContextBasis == ir.OccupancyRuntimeEstimated
	rows = append(rows, metricRow(
		"peak_context_tokens", "Peak Context", "tok",
		int64ToFloatPtr(totA.PeakContextTokens), int64ToFloatPtr(totB.PeakContextTokens),
		peakEstA, peakEstB,
		basisNote(totA.PeakContextBasis), basisNote(totB.PeakContextBasis),
		true,
	))

	// Compactions (incomparable if compaction rule skipped on either side).
	cmpA := ruleCountOrNil(a, ir.RuleCompactionThrashing, len(a.Compactions))
	cmpB := ruleCountOrNil(b, ir.RuleCompactionThrashing, len(b.Compactions))
	rows = append(rows, metricRow(
		"compactions", "Compactions", "",
		cmpA, cmpB,
		hasGap(a, ir.GapCompactionEventsImplicitOnly), hasGap(b, ir.GapCompactionEventsImplicitOnly),
		gapNote(a, ir.GapCompactionEventsImplicitOnly), gapNote(b, ir.GapCompactionEventsImplicitOnly),
		true,
	))

	// Cache breaks (incomparable if cache break rule skipped on either side).
	cbA := ruleCountOrNil(a, ir.RuleCacheBreakCascade, len(a.CacheBreaks))
	cbB := ruleCountOrNil(b, ir.RuleCacheBreakCascade, len(b.CacheBreaks))
	rows = append(rows, metricRow(
		"cache_breaks", "Cache Breaks", "",
		cbA, cbB,
		false, false, "", "", true,
	))

	// Tool calls, error rate, output bytes.
	tcA, errRateA := toolStats(a)
	tcB, errRateB := toolStats(b)
	rows = append(rows, metricRow(
		"tool_calls", "Tool Calls", "",
		ir.Float64Ptr(float64(tcA)), ir.Float64Ptr(float64(tcB)),
		false, false, "", "", true,
	))
	rows = append(rows, metricRow(
		"tool_error_rate", "Tool Error Rate", "%",
		errRateA, errRateB,
		false, false, "", "", true,
	))
	rows = append(rows, metricRow(
		"tool_output_bytes", "Tool Output Bytes", "B",
		ir.Float64Ptr(float64(totA.TotalToolOutputBytes)), ir.Float64Ptr(float64(totB.TotalToolOutputBytes)),
		hasGap(a, ir.GapToolOutputTruncatedInSource), hasGap(b, ir.GapToolOutputTruncatedInSource),
		gapNote(a, ir.GapToolOutputTruncatedInSource), gapNote(b, ir.GapToolOutputTruncatedInSource),
		true,
	))

	// Findings by severity.
	critA, warnA := findingSeverityCounts(a.Findings)
	critB, warnB := findingSeverityCounts(b.Findings)
	rows = append(rows, metricRow(
		"critical_findings", "Critical Findings", "",
		ir.Float64Ptr(float64(critA)), ir.Float64Ptr(float64(critB)),
		false, false, "", "", true,
	))
	rows = append(rows, metricRow(
		"warning_findings", "Warning Findings", "",
		ir.Float64Ptr(float64(warnA)), ir.Float64Ptr(float64(warnB)),
		false, false, "", "", true,
	))

	return rows
}

func laneMetricRow(key, label string, a, b ir.LaneSubtotal, higherIsWorse bool) ir.DiffMetricRow {
	noteA := laneNote(a)
	noteB := laneNote(b)
	return metricRow(
		key, label, "tok",
		int64ToFloatPtr(a.Sum), int64ToFloatPtr(b.Sum),
		a.IsLowerBound, b.IsLowerBound,
		noteA, noteB, higherIsWorse,
	)
}

func laneNote(sub ir.LaneSubtotal) string {
	if sub.Sum == nil {
		return "unreported"
	}
	if sub.IsLowerBound {
		return fmt.Sprintf(">=%d/%d rounds", sub.Reported, sub.Observed)
	}
	return ""
}

func metricRow(
	key, label, unit string,
	valA, valB *float64,
	lbA, lbB bool,
	noteA, noteB string,
	higherIsWorse bool,
) ir.DiffMetricRow {
	row := ir.DiffMetricRow{
		Key:           key,
		Label:         label,
		Unit:          unit,
		ValueA:        cloneFloatPtr(valA),
		ValueB:        cloneFloatPtr(valB),
		NoteA:         noteA,
		NoteB:         noteB,
		HigherIsWorse: higherIsWorse,
	}

	if valA == nil || valB == nil || math.IsNaN(*valA) || math.IsNaN(*valB) || math.IsInf(*valA, 0) || math.IsInf(*valB, 0) {
		row.Comparability = ir.ComparabilityIncomparableGap
		row.Delta = nil
		row.DeltaPct = nil
		if valA == nil && row.NoteA == "" {
			row.NoteA = "unmeasured"
		}
		if valB == nil && row.NoteB == "" {
			row.NoteB = "unmeasured"
		}
		return row
	}

	d := *valB - *valA
	if !math.IsNaN(d) && !math.IsInf(d, 0) {
		row.Delta = &d
	}

	if math.Abs(*valA) > 1e-12 {
		pct := (d / *valA) * 100.0
		if !math.IsNaN(pct) && !math.IsInf(pct, 0) {
			row.DeltaPct = &pct
		}
	} else if d == 0 {
		z := 0.0
		row.DeltaPct = &z
	}

	if lbA || lbB {
		row.Comparability = ir.ComparabilityLowerBound
	} else {
		row.Comparability = ir.ComparabilityExact
	}
	return row
}

func buildByRoundECG(roundsA, roundsB []ir.TraceRound) []ir.DiffECGPoint {
	n := max(len(roundsA), len(roundsB))
	if n == 0 {
		return nil
	}
	pts := make([]ir.DiffECGPoint, 0, n)
	for i := 0; i < n; i++ {
		pct := 0.0
		if n > 1 {
			pct = (float64(i) / float64(n-1)) * 100.0
		}
		pt := ir.DiffECGPoint{
			ProgressPct: pct,
			BasisA:      ir.OccupancyUnavailable,
			BasisB:      ir.OccupancyUnavailable,
		}
		if i < len(roundsA) {
			r := roundsA[i]
			pt.RoundIndexA = ir.IntPtr(r.RoundIndex)
			pt.OccupancyA = cloneInt64Ptr(r.ContextOccupancyTokens)
			pt.BasisA = effectiveBasis(r)
		}
		if i < len(roundsB) {
			r := roundsB[i]
			pt.RoundIndexB = ir.IntPtr(r.RoundIndex)
			pt.OccupancyB = cloneInt64Ptr(r.ContextOccupancyTokens)
			pt.BasisB = effectiveBasis(r)
		}
		pts = append(pts, pt)
	}
	return pts
}

func buildNormalizedECG(roundsA, roundsB []ir.TraceRound) []ir.DiffECGPoint {
	maxLen := max(len(roundsA), len(roundsB))
	if maxLen == 0 {
		return nil
	}
	samples := min(maxLen, 100)
	pts := make([]ir.DiffECGPoint, 0, samples)
	for k := 0; k < samples; k++ {
		frac := 0.0
		if samples > 1 {
			frac = float64(k) / float64(samples-1)
		}
		pt := ir.DiffECGPoint{
			ProgressPct: frac * 100.0,
			BasisA:      ir.OccupancyUnavailable,
			BasisB:      ir.OccupancyUnavailable,
		}
		if len(roundsA) > 0 {
			idx := int(math.Round(frac * float64(len(roundsA)-1)))
			r := roundsA[idx]
			pt.RoundIndexA = ir.IntPtr(r.RoundIndex)
			pt.OccupancyA = cloneInt64Ptr(r.ContextOccupancyTokens)
			pt.BasisA = effectiveBasis(r)
		}
		if len(roundsB) > 0 {
			idx := int(math.Round(frac * float64(len(roundsB)-1)))
			r := roundsB[idx]
			pt.RoundIndexB = ir.IntPtr(r.RoundIndex)
			pt.OccupancyB = cloneInt64Ptr(r.ContextOccupancyTokens)
			pt.BasisB = effectiveBasis(r)
		}
		pts = append(pts, pt)
	}
	return pts
}

func effectiveBasis(r ir.TraceRound) ir.ContextOccupancyBasis {
	if r.ContextOccupancyTokens == nil {
		return ir.OccupancyUnavailable
	}
	if r.ContextOccupancyBasis == "" {
		return ir.OccupancyProviderMeasured
	}
	return r.ContextOccupancyBasis
}

var canonicalToolCategories = []ir.ToolCategory{
	ir.ToolRead,
	ir.ToolWriteEdit,
	ir.ToolShell,
	ir.ToolSearch,
	ir.ToolWeb,
	ir.ToolSubagent,
	ir.ToolMCP,
	ir.ToolOther,
}

func buildToolCategoryDeltas(spansA, spansB []ir.TraceSpan) []ir.DiffToolCategoryDelta {
	type agg struct {
		calls  int
		bytes  int64
		errors int
	}
	collect := func(spans []ir.TraceSpan) map[ir.ToolCategory]*agg {
		m := make(map[ir.ToolCategory]*agg)
		for _, s := range spans {
			if s.Kind != ir.SpanToolCall || s.Tool == nil {
				continue
			}
			cat := s.Tool.ToolCategory
			if cat == "" {
				cat = ir.ToolOther
			}
			a := m[cat]
			if a == nil {
				a = &agg{}
				m[cat] = a
			}
			a.calls++
			if s.Tool.OutputBytes != nil && *s.Tool.OutputBytes > 0 {
				a.bytes += *s.Tool.OutputBytes
			}
			if (s.Tool.IsError != nil && *s.Tool.IsError) || s.Outcome == ir.OutcomeFailed {
				a.errors++
			}
		}
		return m
	}

	mA := collect(spansA)
	mB := collect(spansB)
	var out []ir.DiffToolCategoryDelta
	for _, cat := range canonicalToolCategories {
		a := mA[cat]
		b := mB[cat]
		if a == nil && b == nil {
			continue
		}
		var callsA, callsB, errA, errB int
		var bytesA, bytesB int64
		if a != nil {
			callsA, bytesA, errA = a.calls, a.bytes, a.errors
		}
		if b != nil {
			callsB, bytesB, errB = b.calls, b.bytes, b.errors
		}
		out = append(out, ir.DiffToolCategoryDelta{
			Category:   cat,
			CallsA:     callsA,
			CallsB:     callsB,
			DeltaCalls: callsB - callsA,
			BytesA:     bytesA,
			BytesB:     bytesB,
			DeltaBytes: bytesB - bytesA,
			ErrorsA:    errA,
			ErrorsB:    errB,
		})
	}
	return out
}

func buildFileTouches(spansA, spansB []ir.TraceSpan) []ir.DiffFileTouch {
	byPath := make(map[string]*ir.DiffFileTouch)

	accumulate := func(spans []ir.TraceSpan, isB bool) {
		for _, s := range spans {
			if s.Kind != ir.SpanToolCall || s.Tool == nil {
				continue
			}
			if s.Tool.ToolCategory != ir.ToolRead && s.Tool.ToolCategory != ir.ToolWriteEdit {
				continue
			}
			p := strings.TrimSpace(s.Tool.TargetPath)
			if p == "" {
				continue
			}
			p = filepath.Clean(p)
			ft := byPath[p]
			if ft == nil {
				ft = &ir.DiffFileTouch{Path: p}
				byPath[p] = ft
			}
			var outB int64
			if s.Tool.OutputBytes != nil && *s.Tool.OutputBytes > 0 {
				outB = *s.Tool.OutputBytes
			}
			if !isB {
				if s.Tool.ToolCategory == ir.ToolRead {
					ft.ReadsA++
					ft.ReadBytesA += outB
				} else {
					ft.EditsA++
				}
			} else {
				if s.Tool.ToolCategory == ir.ToolRead {
					ft.ReadsB++
					ft.ReadBytesB += outB
				} else {
					ft.EditsB++
				}
			}
		}
	}

	accumulate(spansA, false)
	accumulate(spansB, true)

	out := make([]ir.DiffFileTouch, 0, len(byPath))
	for _, ft := range byPath {
		ft.InBoth = (ft.ReadsA+ft.EditsA > 0) && (ft.ReadsB+ft.EditsB > 0)
		out = append(out, *ft)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].InBoth != out[j].InBoth {
			return out[i].InBoth
		}
		actI := out[i].ReadsA + out[i].EditsA + out[i].ReadsB + out[i].EditsB
		actJ := out[j].ReadsA + out[j].EditsA + out[j].ReadsB + out[j].EditsB
		if actI != actJ {
			return actI > actJ
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func compareGaps(gapsA, gapsB []ir.CoverageGap) (shared, onlyA, onlyB []ir.CoverageGapCode) {
	setA := make(map[ir.CoverageGapCode]bool)
	setB := make(map[ir.CoverageGapCode]bool)
	for _, g := range gapsA {
		setA[g.Code] = true
	}
	for _, g := range gapsB {
		setB[g.Code] = true
	}
	for code := range setA {
		if setB[code] {
			shared = append(shared, code)
		} else {
			onlyA = append(onlyA, code)
		}
	}
	for code := range setB {
		if !setA[code] {
			onlyB = append(onlyB, code)
		}
	}
	sort.Slice(shared, func(i, j int) bool { return shared[i] < shared[j] })
	sort.Slice(onlyA, func(i, j int) bool { return onlyA[i] < onlyA[j] })
	sort.Slice(onlyB, func(i, j int) bool { return onlyB[i] < onlyB[j] })
	return shared, onlyA, onlyB
}

// -----------------------------------------------------------------------------
// Helper functions
// -----------------------------------------------------------------------------

func int64ToFloatPtr(p *int64) *float64 {
	if p == nil {
		return nil
	}
	v := float64(*p)
	return &v
}

func pctPtr(rate *float64) *float64 {
	if rate == nil || math.IsNaN(*rate) || math.IsInf(*rate, 0) {
		return nil
	}
	v := *rate * 100.0
	return &v
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func maxOverlap(m map[string]*int, hasDurGap bool) (*float64, bool) {
	best := 0
	found := false
	for _, p := range m {
		if p != nil {
			if !found || *p > best {
				best = *p
				found = true
			}
		}
	}
	if !found {
		return nil, false
	}
	v := float64(best)
	return &v, hasDurGap
}

func roundCountPtr(s *ir.TraceSession) *float64 {
	if s.RoundCount != nil {
		v := float64(*s.RoundCount)
		return &v
	}
	v := float64(len(s.Rounds))
	return &v
}

func countRetryRounds(s *ir.TraceSession) int {
	n := 0
	for _, r := range s.Rounds {
		if r.HadRetry {
			n++
		}
	}
	return n
}

func ruleCountOrNil(s *ir.TraceSession, ruleID ir.DiagnosticRuleID, count int) *float64 {
	for _, st := range s.RuleStatuses {
		if st.RuleID == ruleID && st.Status == ir.RuleStatusSkippedCoverageGap {
			return nil
		}
	}
	// If RuleStatuses wasn't populated, check obvious gaps directly.
	if len(s.RuleStatuses) == 0 {
		if ruleID == ir.RuleCacheBreakCascade && hasGap(s, ir.GapCacheLanesUnreported) {
			return nil
		}
		if ruleID == ir.RuleCompactionThrashing && hasGap(s, ir.GapTokenUsageUnreported) && count == 0 {
			return nil
		}
	}
	v := float64(count)
	return &v
}

func toolStats(s *ir.TraceSession) (int, *float64) {
	total := 0
	errs := 0
	for _, sp := range s.Spans {
		if sp.Kind != ir.SpanToolCall {
			continue
		}
		total++
		if (sp.Tool != nil && sp.Tool.IsError != nil && *sp.Tool.IsError) || sp.Outcome == ir.OutcomeFailed {
			errs++
		}
	}
	if total == 0 {
		return 0, nil
	}
	rate := (float64(errs) / float64(total)) * 100.0
	return total, &rate
}

func findingSeverityCounts(findings []ir.DiagnosticFinding) (crit, warn int) {
	for _, f := range findings {
		switch f.Severity {
		case ir.SeverityCritical:
			crit++
		case ir.SeverityWarning:
			warn++
		}
	}
	return crit, warn
}

func hasGap(s *ir.TraceSession, code ir.CoverageGapCode) bool {
	for _, g := range s.CoverageGaps {
		if g.Code == code {
			return true
		}
	}
	return false
}

func gapNote(s *ir.TraceSession, code ir.CoverageGapCode) string {
	if hasGap(s, code) {
		return string(code)
	}
	return ""
}

func basisNote(b ir.ContextOccupancyBasis) string {
	switch b {
	case ir.OccupancyRuntimeEstimated:
		return "runtime_estimated"
	case ir.OccupancyUnavailable, "":
		return "unavailable"
	default:
		return ""
	}
}
