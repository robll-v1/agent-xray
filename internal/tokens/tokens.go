// Package tokens implements epistemic token normalization, prompt-cache hit
// rate derivation, context occupancy computation, and session-wide rollups with
// strict nil-vs-zero and clock-domain concurrency invariants.
package tokens

import (
	"sort"

	"agent-xray/internal/ir"
)

func cloneInt64(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// NormalizeOpenAIInclusive converts OpenAI / Codex inclusive token counters
// (where inputTokens includes cachedInputTokens and outputTokens includes
// reasoningTokens) into strictly disjoint ir.TokenLanes.
//
// If any provided counter is negative, cachedInputTokens > inputTokens, or
// reasoningTokens > outputTokens, it returns conflicted=true with all lanes
// cleared to nil and Basis=ir.UsageUnavailable.
func NormalizeOpenAIInclusive(
	inputTokens, cachedInputTokens, cacheWriteTokens, outputTokens, reasoningTokens *int64,
) (ir.TokenLanes, bool) {
	// Reject negative values immediately.
	for _, p := range []*int64{inputTokens, cachedInputTokens, cacheWriteTokens, outputTokens, reasoningTokens} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
		}
	}

	// Reject impossible inclusive/subset contradictions.
	if inputTokens != nil && cachedInputTokens != nil && *cachedInputTokens > *inputTokens {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
	}
	if outputTokens != nil && reasoningTokens != nil && *reasoningTokens > *outputTokens {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
	}

	if inputTokens == nil && cachedInputTokens == nil && cacheWriteTokens == nil && outputTokens == nil && reasoningTokens == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, false
	}

	lanes := ir.TokenLanes{
		CacheReadTokens:     cloneInt64(cachedInputTokens),
		CacheCreationTokens: cloneInt64(cacheWriteTokens),
		ReasoningTokens:     cloneInt64(reasoningTokens),
	}

	// Disjoint fresh input = inclusive input - cached input.
	if inputTokens != nil && cachedInputTokens != nil {
		fresh := *inputTokens - *cachedInputTokens
		lanes.FreshInputTokens = &fresh
	}

	// Preserve inclusive provider-measured input denominator when cacheWriteTokens
	// is nil or zero so ContextOccupancy and ComputeCacheHitRate remain valid
	// without fabricating an unreported cache_creation lane.
	if inputTokens != nil && (cacheWriteTokens == nil || *cacheWriteTokens == 0) {
		lanes.MeasuredInputTokens = cloneInt64(inputTokens)
	}

	// Disjoint visible output = inclusive output - reasoning output.
	if outputTokens != nil && reasoningTokens != nil {
		visible := *outputTokens - *reasoningTokens
		lanes.OutputTokens = &visible
	} else if outputTokens != nil {
		lanes.OutputTokens = cloneInt64(outputTokens)
	}

	if inputTokens != nil && cachedInputTokens != nil && outputTokens != nil {
		lanes.Basis = ir.UsageProviderExact
	} else {
		lanes.Basis = ir.UsageProviderPartial
	}

	return lanes, false
}

// NormalizeDisjoint constructs disjoint ir.TokenLanes from already-disjoint
// provider counters (e.g., Anthropic / Claude Code / Astra). Any negative value
// invalidates the record to ir.UsageUnavailable with nil lanes.
func NormalizeDisjoint(
	freshInput, cacheRead, cacheCreation, output, reasoning *int64,
	basis ir.UsageBasis,
) ir.TokenLanes {
	for _, p := range []*int64{freshInput, cacheRead, cacheCreation, output, reasoning} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}
		}
	}
	if freshInput == nil && cacheRead == nil && cacheCreation == nil && output == nil && reasoning == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}
	}

	resolvedBasis := basis
	if resolvedBasis == "" {
		if freshInput != nil && cacheRead != nil && cacheCreation != nil && output != nil {
			resolvedBasis = ir.UsageProviderExact
		} else {
			resolvedBasis = ir.UsageProviderPartial
		}
	}

	return ir.TokenLanes{
		Basis:               resolvedBasis,
		FreshInputTokens:    cloneInt64(freshInput),
		CacheReadTokens:     cloneInt64(cacheRead),
		CacheCreationTokens: cloneInt64(cacheCreation),
		OutputTokens:        cloneInt64(output),
		ReasoningTokens:     cloneInt64(reasoning),
	}
}

// NormalizeAntigravityExclusive converts Antigravity's exclusive input counter
// (where inputTokens excludes cacheReadTokens, and cache_creation/reasoning are
// unreported) into partial disjoint ir.TokenLanes with MeasuredInputTokens set
// to input + cacheRead when both are present.
func NormalizeAntigravityExclusive(inputTokens, cacheReadTokens, outputTokens *int64) ir.TokenLanes {
	for _, p := range []*int64{inputTokens, cacheReadTokens, outputTokens} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}
		}
	}
	if inputTokens == nil && cacheReadTokens == nil && outputTokens == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}
	}

	lanes := ir.TokenLanes{
		Basis:               ir.UsageProviderPartial,
		FreshInputTokens:    cloneInt64(inputTokens),
		CacheReadTokens:     cloneInt64(cacheReadTokens),
		CacheCreationTokens: nil,
		OutputTokens:        cloneInt64(outputTokens),
		ReasoningTokens:     nil,
	}
	if inputTokens != nil && cacheReadTokens != nil {
		measured := *inputTokens + *cacheReadTokens
		lanes.MeasuredInputTokens = &measured
	}
	return lanes
}

// inclusiveInput returns the verified inclusive input token count for lanes, or
// (0, false) if the input lanes are incomplete, negative, or contradictory.
func inclusiveInput(lanes ir.TokenLanes) (int64, bool) {
	if lanes.FreshInputTokens != nil && *lanes.FreshInputTokens < 0 {
		return 0, false
	}
	if lanes.CacheReadTokens != nil && *lanes.CacheReadTokens < 0 {
		return 0, false
	}
	if lanes.CacheCreationTokens != nil && *lanes.CacheCreationTokens < 0 {
		return 0, false
	}
	if lanes.MeasuredInputTokens != nil && *lanes.MeasuredInputTokens < 0 {
		return 0, false
	}

	if lanes.FreshInputTokens != nil && lanes.CacheReadTokens != nil && lanes.CacheCreationTokens != nil {
		sum := *lanes.FreshInputTokens + *lanes.CacheReadTokens + *lanes.CacheCreationTokens
		if lanes.MeasuredInputTokens != nil && sum > *lanes.MeasuredInputTokens {
			return 0, false
		}
		return sum, true
	}

	if lanes.MeasuredInputTokens != nil {
		var known int64
		if lanes.FreshInputTokens != nil {
			known += *lanes.FreshInputTokens
		}
		if lanes.CacheReadTokens != nil {
			known += *lanes.CacheReadTokens
		}
		if lanes.CacheCreationTokens != nil {
			known += *lanes.CacheCreationTokens
		}
		if known > *lanes.MeasuredInputTokens {
			return 0, false
		}
		return *lanes.MeasuredInputTokens, true
	}

	return 0, false
}

// ContextOccupancy derives inclusive prompt context occupancy from TokenLanes.
// Returns (nil, OccupancyUnavailable) whenever input lanes are incomplete or
// basis is unavailable.
func ContextOccupancy(lanes ir.TokenLanes) (*int64, ir.ContextOccupancyBasis) {
	if lanes.Basis == ir.UsageUnavailable || lanes.Basis == "" {
		return nil, ir.OccupancyUnavailable
	}
	total, ok := inclusiveInput(lanes)
	if !ok {
		return nil, ir.OccupancyUnavailable
	}
	basis := ir.OccupancyProviderMeasured
	if lanes.Basis == ir.UsageRuntimeEstimated {
		basis = ir.OccupancyRuntimeEstimated
	}
	return &total, basis
}

// ComputeCacheHitRate calculates prompt-cache read share (cacheRead / inclusiveInput)
// strictly on billed provider metrics.
//
// Returns nil when Basis is runtime_estimated or unavailable, CacheReadTokens
// is nil, or the inclusive input denominator is missing or zero. Returns 0.0
// ONLY when CacheReadTokens is explicitly measured as 0 over a positive
// inclusive input denominator.
func ComputeCacheHitRate(lanes ir.TokenLanes) *float64 {
	if lanes.Basis != ir.UsageProviderExact && lanes.Basis != ir.UsageProviderPartial {
		return nil
	}
	if lanes.CacheReadTokens == nil || *lanes.CacheReadTokens < 0 {
		return nil
	}
	denom, ok := inclusiveInput(lanes)
	if !ok || denom <= 0 {
		return nil
	}
	if *lanes.CacheReadTokens > denom {
		return nil
	}
	rate := float64(*lanes.CacheReadTokens) / float64(denom)
	return &rate
}

func isBilledBasis(b ir.UsageBasis) bool {
	return b == ir.UsageProviderExact || b == ir.UsageProviderPartial
}

func addLane(sub *ir.LaneSubtotal, val *int64) {
	if val == nil || *val < 0 {
		return
	}
	if sub.Sum == nil {
		v := *val
		sub.Sum = &v
	} else {
		*sub.Sum += *val
	}
	sub.Reported++
}

func finalizeLane(sub *ir.LaneSubtotal, observed int) {
	sub.Observed = observed
	if sub.Reported == 0 {
		sub.Sum = nil
		sub.IsLowerBound = false
		return
	}
	sub.IsLowerBound = sub.Reported < observed
}

func isContainerOrNonWork(kind ir.SpanKind) bool {
	switch kind {
	case ir.SpanSession, ir.SpanTurn, ir.SpanToolBatch, ir.SpanWait, ir.SpanErrorEvent:
		return true
	default:
		return false
	}
}

func spanInterval(s ir.TraceSpan) (start, end int64, hasInterval bool, dur int64, hasDur bool) {
	if s.DurationMs != nil && *s.DurationMs >= 0 {
		dur = *s.DurationMs
		hasDur = true
	}
	if s.StartOffsetMs != nil && s.EndOffsetMs != nil && *s.EndOffsetMs >= *s.StartOffsetMs {
		start = *s.StartOffsetMs
		end = *s.EndOffsetMs
		if !hasDur {
			dur = end - start
			hasDur = true
		}
		if end > start {
			hasInterval = true
		}
		return start, end, hasInterval, dur, hasDur
	}
	if s.StartOffsetMs != nil && hasDur && dur > 0 {
		start = *s.StartOffsetMs
		end = start + dur
		hasInterval = true
	}
	return start, end, hasInterval, dur, hasDur
}

type sweepEvent struct {
	t     int64
	delta int
}

// ComputeTotals aggregates disjoint billed token totals (with per-lane
// Reported/Observed lower-bound tracking), weighted overall cache hit rate,
// peak context occupancy, summed leaf work duration, per-ClockDomainID
// sweep-line peak parallel overlap, and total tool output bytes.
func ComputeTotals(rounds []ir.TraceRound, spans []ir.TraceSpan) ir.SessionTotals {
	var totals ir.SessionTotals
	observed := len(rounds)

	var totalCacheRead int64
	var totalCacheDenom int64
	var cacheQualifyingRounds int

	for i := range rounds {
		r := rounds[i]
		if isBilledBasis(r.Usage.Basis) {
			addLane(&totals.BilledUsage.FreshInput, r.Usage.FreshInputTokens)
			addLane(&totals.BilledUsage.CacheRead, r.Usage.CacheReadTokens)
			addLane(&totals.BilledUsage.CacheCreation, r.Usage.CacheCreationTokens)
			addLane(&totals.BilledUsage.Output, r.Usage.OutputTokens)
			addLane(&totals.BilledUsage.Reasoning, r.Usage.ReasoningTokens)

			if ComputeCacheHitRate(r.Usage) != nil {
				denom, ok := inclusiveInput(r.Usage)
				if ok && denom > 0 && r.Usage.CacheReadTokens != nil {
					totalCacheRead += *r.Usage.CacheReadTokens
					totalCacheDenom += denom
					cacheQualifyingRounds++
				}
			}
		}

		// Peak context occupancy (honors adapter-supplied runtime_estimated when billed is nil).
		occ := r.ContextOccupancyTokens
		occBasis := r.ContextOccupancyBasis
		if occ == nil {
			occ, occBasis = ContextOccupancy(r.Usage)
		}
		if occ != nil && *occ >= 0 {
			if totals.PeakContextTokens == nil || *occ > *totals.PeakContextTokens ||
				(*occ == *totals.PeakContextTokens && occBasis == ir.OccupancyProviderMeasured && totals.PeakContextBasis != ir.OccupancyProviderMeasured) {
				v := *occ
				totals.PeakContextTokens = &v
				if occBasis == "" {
					occBasis = ir.OccupancyProviderMeasured
				}
				totals.PeakContextBasis = occBasis
			}
		}
	}

	finalizeLane(&totals.BilledUsage.FreshInput, observed)
	finalizeLane(&totals.BilledUsage.CacheRead, observed)
	finalizeLane(&totals.BilledUsage.CacheCreation, observed)
	finalizeLane(&totals.BilledUsage.Output, observed)
	finalizeLane(&totals.BilledUsage.Reasoning, observed)

	if cacheQualifyingRounds > 0 && totalCacheDenom > 0 {
		rate := float64(totalCacheRead) / float64(totalCacheDenom)
		totals.OverallCacheHitRate = &rate
	}
	if totals.PeakContextTokens == nil {
		totals.PeakContextBasis = ir.OccupancyUnavailable
	}

	// Build parent-child relationships so nested attempt/thinking spans are not
	// double-counted alongside their enclosing model_round.
	roundHasAttemptChild := make(map[string]bool)
	modelRoundHasDur := make(map[string]bool)
	subagentHasSameDomainChild := make(map[string]bool)
	spanDomain := make(map[string]string, len(spans))
	for _, s := range spans {
		dom := s.ClockDomainID
		if dom == "" {
			dom = "root"
		}
		spanDomain[s.SpanID] = dom
		if s.Kind == ir.SpanModelRound {
			_, _, _, _, hasDur := spanInterval(s)
			if hasDur {
				modelRoundHasDur[s.SpanID] = true
			}
		}
	}
	for _, s := range spans {
		if s.ParentSpanID == "" {
			continue
		}
		if s.Kind == ir.SpanProviderAttempt {
			_, _, _, _, hasDur := spanInterval(s)
			if hasDur {
				roundHasAttemptChild[s.ParentSpanID] = true
			}
		}
		if !isContainerOrNonWork(s.Kind) {
			dom := s.ClockDomainID
			if dom == "" {
				dom = "root"
			}
			if parentDom, ok := spanDomain[s.ParentSpanID]; ok && parentDom == dom {
				subagentHasSameDomainChild[s.ParentSpanID] = true
			}
		}
	}

	var summedWork int64
	var workMeasured bool
	eventsByDomain := make(map[string][]sweepEvent)
	domainsSeen := make(map[string]bool)

	for _, s := range spans {
		if s.Kind == ir.SpanToolCall && s.Tool != nil && s.Tool.OutputBytes != nil && *s.Tool.OutputBytes > 0 {
			totals.TotalToolOutputBytes += *s.Tool.OutputBytes
		}

		dom := s.ClockDomainID
		if dom == "" {
			dom = "root"
		}
		domainsSeen[dom] = true

		if isContainerOrNonWork(s.Kind) {
			continue
		}
		// Avoid double counting model_round with its own provider_attempt children.
		if s.Kind == ir.SpanModelRound && roundHasAttemptChild[s.SpanID] {
			continue
		}
		// Avoid double counting thinking nested inside a measured model_round.
		if s.Kind == ir.SpanThinking && s.ParentSpanID != "" && modelRoundHasDur[s.ParentSpanID] {
			continue
		}
		// Avoid double counting subagent wrapper if its leaf spans share the same domain.
		if s.Kind == ir.SpanSubagent && subagentHasSameDomainChild[s.SpanID] {
			continue
		}

		start, end, hasInterval, dur, hasDur := spanInterval(s)
		if hasDur {
			summedWork += dur
			workMeasured = true
		}
		if hasInterval {
			eventsByDomain[dom] = append(eventsByDomain[dom],
				sweepEvent{t: start, delta: +1},
				sweepEvent{t: end, delta: -1},
			)
		}
	}

	if workMeasured {
		totals.SummedWorkMs = &summedWork
	}

	if len(domainsSeen) > 0 {
		totals.PeakOverlapPerDomain = make(map[string]*int, len(domainsSeen))
		for dom := range domainsSeen {
			evs := eventsByDomain[dom]
			if len(evs) == 0 {
				totals.PeakOverlapPerDomain[dom] = nil
				continue
			}
			// Sort by timestamp ascending; process ends (-1) BEFORE starts (+1) at equal timestamps
			// so strictly sequential intervals [a,b) and [b,c) yield overlap 1.
			sort.Slice(evs, func(i, j int) bool {
				if evs[i].t != evs[j].t {
					return evs[i].t < evs[j].t
				}
				return evs[i].delta < evs[j].delta
			})
			cur := 0
			peak := 0
			for _, ev := range evs {
				cur += ev.delta
				if cur > peak {
					peak = cur
				}
			}
			p := peak
			totals.PeakOverlapPerDomain[dom] = &p
		}
	}

	return totals
}
