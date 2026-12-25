// Package diagnostics implements the deterministic Agent X-Ray analysis engine:
// per-round occupancy/cache derivations, explicit + implicit compaction
// detection, cache-break attribution, all 8 waste/loop detectors, rule coverage
// matrix tracking, and headline health classification.
package diagnostics

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"agent-xray/internal/ir"
	"agent-xray/internal/tokens"
)

const (
	kiB = 1024

	// Implicit compaction thresholds (#6).
	implicitCompactionMinPrevOcc = int64(20_000)
	implicitCompactionMinDrop    = int64(15_000)
	implicitCompactionMinRatio   = 0.30
	implicitCompactionHighDrop   = int64(25_000)
	implicitCompactionHighRatio  = 0.40

	// Cache break thresholds (#6).
	cacheBreakMinPrevRead        = int64(10_000)
	cacheBreakMinDrop            = int64(8_000)
	cacheBreakMinDropRatio       = 0.40
	cacheBreakOccupancyGuard     = 0.70
	cacheBreakReplacementGuard   = 0.50
	cacheBreakIdleTTLMs          = int64(300_000)
	cacheBreakInfoMinDrop        = int64(15_000)
	cacheBreakWarnCumReplacement = int64(50_000)
	cacheBreakCritCumReplacement = int64(100_000)

	// Large tool output assassin thresholds (#6).
	assassinWarnBytes        = int64(32 * kiB)
	assassinCritBytes        = int64(128 * kiB) // 131_072 B
	assassinPreCompactBytes  = int64(24 * kiB)  // 24_576 B
	assassinTop3MinTotal     = int64(64 * kiB)
	assassinTop3ShareWarn    = 0.40
	dupReadWarnBytes         = int64(16 * kiB)
	dupReadCritBytes         = int64(128 * kiB) // 131_072 B
	amnesiaPostCompactRounds = 5
)

var (
	reVerifyCmd = regexp.MustCompile(
		`(?i)\b(go\s+(test|vet|build)|golangci-lint|pytest|vitest|jest|cargo\s+(test|check|clippy|build)|(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(test|lint|build|typecheck|check)|make\s+(test|check|lint|build)|tsc\b|eslint\b|ruff\b|mypy\b|flake8\b|phpunit\b|mvn\s+test|gradle\s+test)\b`,
	)
	reMutatingShell = regexp.MustCompile(
		`(?i)(?:^|\s|&&|\|\||;)(git\s+(checkout|reset|apply|merge|rebase|pull|stash\s+(pop|apply)|restore|clean|revert)|sed\s+-i|perl\s+-[a-z]*i|rm\s+|mv\s+|cp\s+|tee\s+|patch\s+|gofmt\s+-w|prettier\s+--write|eslint\s+--fix|chmod\s+|truncate\s+)|[^2]>[^>&]`,
	)
)

// Analyze runs the complete deterministic diagnostic pipeline on session,
// mutating it cleanly and idempotently in place.
func Analyze(session *ir.TraceSession) {
	if session == nil {
		return
	}
	if session.IRVersion == 0 {
		session.IRVersion = ir.IRVersion
	}

	// Build span index and backfill tool byte-estimated tokens (never entering billed totals).
	spanOrder := make(map[string]int, len(session.Spans))
	spanByID := make(map[string]*ir.TraceSpan, len(session.Spans))
	toolCallCount := 0
	for i := range session.Spans {
		s := &session.Spans[i]
		spanOrder[s.SpanID] = i
		spanByID[s.SpanID] = s
		if s.Kind == ir.SpanToolCall {
			toolCallCount++
			if s.Tool != nil && s.Tool.OutputBytes != nil && *s.Tool.OutputBytes >= 0 && s.Tool.OutputEstimatedTokens == nil {
				est := (*s.Tool.OutputBytes + 3) / 4
				s.Tool.OutputEstimatedTokens = &est
			}
		}
	}

	// Build round lookup and map tool span IDs -> round indices.
	roundByIndex := make(map[int]*ir.TraceRound, len(session.Rounds))
	roundByDomainAndIdx := make(map[string]map[int]*ir.TraceRound)
	toolSpanRound := make(map[string]int)
	for i := range session.Rounds {
		r := &session.Rounds[i]
		dom := normDomain(r.ClockDomainID)
		roundByIndex[r.RoundIndex] = r
		if roundByDomainAndIdx[dom] == nil {
			roundByDomainAndIdx[dom] = make(map[int]*ir.TraceRound)
		}
		roundByDomainAndIdx[dom][r.RoundIndex] = r
		for _, sid := range r.ToolCallSpanIDs {
			toolSpanRound[sid] = r.RoundIndex
		}
	}

	// Step 1: Compute per-round ContextOccupancyTokens (preserving adapter runtime_estimated
	// occupancy when billed occupancy is nil!), CacheHitRate, ContextDeltaTokens,
	// PrecedingToolOutputBytes, and reset derived marker links for idempotency.
	lastOccByDomain := make(map[string]int64)
	lastRoundByDomain := make(map[string]*ir.TraceRound)
	for i := range session.Rounds {
		r := &session.Rounds[i]
		dom := normDomain(r.ClockDomainID)

		r.CompactionMarkerID = ""
		r.CacheBreakMarkerID = ""

		occ, basis := tokens.ContextOccupancy(r.Usage)
		if occ != nil {
			r.ContextOccupancyTokens = occ
			r.ContextOccupancyBasis = basis
		} else if r.ContextOccupancyTokens != nil && *r.ContextOccupancyTokens >= 0 &&
			(r.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated || r.ContextOccupancyBasis == "") {
			// Preserve adapter-supplied runtime_estimated occupancy (e.g., Kiro, Astra Kimi).
			r.ContextOccupancyBasis = ir.OccupancyRuntimeEstimated
		} else {
			r.ContextOccupancyTokens = nil
			r.ContextOccupancyBasis = ir.OccupancyUnavailable
		}

		r.CacheHitRate = tokens.ComputeCacheHitRate(r.Usage)

		if r.ContextOccupancyTokens != nil {
			if prevOcc, ok := lastOccByDomain[dom]; ok {
				delta := *r.ContextOccupancyTokens - prevOcc
				r.ContextDeltaTokens = &delta
			} else {
				r.ContextDeltaTokens = nil
			}
			lastOccByDomain[dom] = *r.ContextOccupancyTokens
		} else {
			r.ContextDeltaTokens = nil
		}

		// Compute PrecedingToolOutputBytes from prior round's tool calls if not already populated.
		if r.PrecedingToolOutputBytes == 0 {
			if prev := lastRoundByDomain[dom]; prev != nil {
				var sum int64
				for _, sid := range prev.ToolCallSpanIDs {
					if sp, ok := spanByID[sid]; ok && sp.Tool != nil && sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes > 0 {
						sum += *sp.Tool.OutputBytes
					}
				}
				if sum == 0 {
					for j := range session.Spans {
						sp := &session.Spans[j]
						if sp.Kind == ir.SpanToolCall && sp.Tool != nil && sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes > 0 {
							if sp.RoundIndex != nil && *sp.RoundIndex == prev.RoundIndex && normDomain(sp.ClockDomainID) == dom {
								sum += *sp.Tool.OutputBytes
							}
						}
					}
				}
				r.PrecedingToolOutputBytes = sum
			}
		}
		lastRoundByDomain[dom] = r
	}

	// Step 2: Recompute Totals, RoundCount, ToolCallCount.
	session.Totals = tokens.ComputeTotals(session.Rounds, session.Spans)
	session.RoundCount = ir.IntPtr(len(session.Rounds))
	session.ToolCallCount = ir.IntPtr(toolCallCount)

	// Step 3: Reset derived findings/markers cleanly for idempotency.
	session.CacheBreaks = nil
	session.Findings = nil
	session.RuleStatuses = nil

	// Helper to locate a span's effective round index.
	spanRoundIdx := func(sp *ir.TraceSpan) int {
		if sp.RoundIndex != nil {
			return *sp.RoundIndex
		}
		if rIdx, ok := toolSpanRound[sp.SpanID]; ok {
			return rIdx
		}
		return -1
	}

	// Build rule statuses map and findings accumulator.
	statusByRule := make(map[ir.DiagnosticRuleID]ir.RuleEvaluationStatus, 8)
	var findings []ir.DiagnosticFinding

	// Rule 1: Explicit + implicit compaction detection & compaction_thrashing.
	detectCompactions(session, spanByID)
	cmpInfo := buildCompactionOrderInfo(session, spanOrder, spanRoundIdx)
	r1Findings, r1Status := evalCompactionThrashing(session, cmpInfo, spanRoundIdx, roundByDomainAndIdx)
	findings = append(findings, r1Findings...)
	statusByRule[ir.RuleCompactionThrashing] = r1Status

	// Rule 2: Cache break markers + cache_break_cascade.
	r2Findings, r2Status := evalCacheBreakCascade(session)
	findings = append(findings, r2Findings...)
	statusByRule[ir.RuleCacheBreakCascade] = r2Status

	// Rule 3: Top-10 large_tool_output_assassin.
	r3Findings, r3Status := evalLargeToolOutputAssassin(session, cmpInfo, spanRoundIdx)
	findings = append(findings, r3Findings...)
	statusByRule[ir.RuleLargeToolOutputAssassin] = r3Status

	// Rule 4: duplicate_file_read.
	r4Findings, r4Status := evalDuplicateFileRead(session, spanOrder, spanRoundIdx)
	findings = append(findings, r4Findings...)
	statusByRule[ir.RuleDuplicateFileRead] = r4Status

	// Rule 5: post_compaction_amnesia_reread.
	r5Findings, r5Status := evalPostCompactionAmnesiaReread(session, cmpInfo, spanRoundIdx, r1Status.Status)
	findings = append(findings, r5Findings...)
	statusByRule[ir.RulePostCompactionAmnesiaReread] = r5Status

	// Rule 6: repeated_identical_command.
	r6Findings, r6Status := evalRepeatedIdenticalCommand(session, cmpInfo, spanRoundIdx)
	findings = append(findings, r6Findings...)
	statusByRule[ir.RuleRepeatedIdenticalCommand] = r6Status

	// Rule 7: patch_spiral.
	r7Findings, r7Status := evalPatchSpiral(session, spanRoundIdx)
	findings = append(findings, r7Findings...)
	statusByRule[ir.RulePatchSpiral] = r7Status

	// Rule 8: retry_storm.
	r8Findings, r8Status := evalRetryStorm(session, spanRoundIdx)
	findings = append(findings, r8Findings...)
	statusByRule[ir.RuleRetryStorm] = r8Status

	// Sort findings deterministically by severity, canonical rule order, then ID.
	ruleRank := make(map[ir.DiagnosticRuleID]int)
	for idx, rID := range ir.AllDiagnosticRules() {
		ruleRank[rID] = idx
	}
	sort.SliceStable(findings, func(i, j int) bool {
		si, sj := severityRank(findings[i].Severity), severityRank(findings[j].Severity)
		if si != sj {
			return si < sj
		}
		ri, rj := ruleRank[findings[i].RuleID], ruleRank[findings[j].RuleID]
		if ri != rj {
			return ri < rj
		}
		return findings[i].ID < findings[j].ID
	})
	session.Findings = findings

	// Assemble canonical ordered RuleStatuses.
	statuses := make([]ir.RuleEvaluationStatus, 0, len(ir.AllDiagnosticRules()))
	for _, rID := range ir.AllDiagnosticRules() {
		st, ok := statusByRule[rID]
		if !ok {
			st = ir.RuleEvaluationStatus{RuleID: rID, Status: ir.RuleStatusRan}
		}
		statuses = append(statuses, st)
	}
	session.RuleStatuses = statuses

	// Determine HeadlineHealth.
	session.HeadlineHealth = computeHeadlineHealth(session)
}

func normDomain(dom string) string {
	if dom == "" {
		return "root"
	}
	return dom
}

func severityRank(s ir.Severity) int {
	switch s {
	case ir.SeverityCritical:
		return 0
	case ir.SeverityWarning:
		return 1
	case ir.SeverityInfo:
		return 2
	default:
		return 3
	}
}

func hasGap(session *ir.TraceSession, code ir.CoverageGapCode) bool {
	for _, g := range session.CoverageGaps {
		if g.Code == code {
			return true
		}
	}
	return false
}

func addGapUnique(session *ir.TraceSession, gap ir.CoverageGap) {
	for _, g := range session.CoverageGaps {
		if g.Code == gap.Code && g.Scope == gap.Scope && g.TargetID == gap.TargetID {
			return
		}
	}
	session.CoverageGaps = append(session.CoverageGaps, gap)
}

func computeHeadlineHealth(session *ir.TraceSession) ir.HeadlineHealth {
	hasWarning := false
	for _, f := range session.Findings {
		if f.Severity == ir.SeverityCritical {
			return ir.HealthCritical
		}
		if f.Severity == ir.SeverityWarning {
			hasWarning = true
		}
	}
	if hasWarning {
		return ir.HealthWarning
	}
	if len(session.Rounds) == 0 && len(session.Spans) == 0 {
		return ir.HealthUnknown
	}
	ranAny := false
	for _, st := range session.RuleStatuses {
		if st.Status == ir.RuleStatusRan || st.Status == ir.RuleStatusPartialCoverage {
			ranAny = true
			break
		}
	}
	if !ranAny {
		return ir.HealthUnknown
	}
	return ir.HealthHealthy
}

// -----------------------------------------------------------------------------
// Rule 1: Explicit + Implicit Compaction Detection & compaction_thrashing
// -----------------------------------------------------------------------------

func detectCompactions(session *ir.TraceSession, spanByID map[string]*ir.TraceSpan) {
	// Keep only native compaction markers for idempotency.
	var native []ir.CompactionMarker
	seenSpanID := make(map[string]bool)
	seenDomRound := make(map[string]bool)

	for _, c := range session.Compactions {
		if c.Source != ir.CompactionNative {
			continue
		}
		if c.ClockDomainID == "" {
			if c.SpanID != "" {
				if sp, ok := spanByID[c.SpanID]; ok {
					c.ClockDomainID = sp.ClockDomainID
				}
			}
		}
		if c.Confidence == "" {
			c.Confidence = ir.ConfidenceExact
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("cmp-native-%d", c.RoundIndex)
		}
		native = append(native, c)
		if c.SpanID != "" {
			seenSpanID[c.SpanID] = true
		}
		seenDomRound[fmt.Sprintf("%s#%d", normDomain(c.ClockDomainID), c.RoundIndex)] = true
	}

	// Also synthesize native CompactionMarkers from any SpanCompaction spans not yet represented.
	for i := range session.Spans {
		sp := &session.Spans[i]
		if sp.Kind != ir.SpanCompaction {
			continue
		}
		if seenSpanID[sp.SpanID] {
			continue
		}
		rIdx := 0
		if sp.RoundIndex != nil {
			rIdx = *sp.RoundIndex
		}
		dom := normDomain(sp.ClockDomainID)
		key := fmt.Sprintf("%s#%d", dom, rIdx)
		if seenDomRound[key] {
			continue
		}
		m := ir.CompactionMarker{
			ID:              fmt.Sprintf("cmp-native-%s", sp.SpanID),
			RoundIndex:      rIdx,
			ClockDomainID:   sp.ClockDomainID,
			SpanID:          sp.SpanID,
			Source:          ir.CompactionNative,
			Confidence:      ir.ConfidenceExact,
			TriggerReason:   sp.Label,
			EvidenceSpanIDs: []string{sp.SpanID},
		}
		native = append(native, m)
		seenSpanID[sp.SpanID] = true
		seenDomRound[key] = true
	}

	// Group rounds by clock domain.
	roundsByDom := make(map[string][]*ir.TraceRound)
	for i := range session.Rounds {
		r := &session.Rounds[i]
		dom := normDomain(r.ClockDomainID)
		roundsByDom[dom] = append(roundsByDom[dom], r)
	}
	for dom := range roundsByDom {
		sort.SliceStable(roundsByDom[dom], func(i, j int) bool {
			return roundsByDom[dom][i].RoundIndex < roundsByDom[dom][j].RoundIndex
		})
	}

	// Backfill BeforeTokens / AfterTokens / DropTokens / DropRatio on native markers.
	for i := range native {
		m := &native[i]
		dom := normDomain(m.ClockDomainID)
		domRounds := roundsByDom[dom]
		var prevOcc, atOcc, nextOcc *int64
		for _, r := range domRounds {
			if r.ContextOccupancyTokens == nil {
				continue
			}
			if r.RoundIndex < m.RoundIndex {
				v := *r.ContextOccupancyTokens
				prevOcc = &v
			} else if r.RoundIndex == m.RoundIndex {
				v := *r.ContextOccupancyTokens
				atOcc = &v
			} else if nextOcc == nil {
				v := *r.ContextOccupancyTokens
				nextOcc = &v
			}
		}

		// Determine best before/after pair: normally (prevOcc, atOcc); if atOcc > nextOcc
		// while prevOcc <= atOcc, marker was attached to the pre-compaction round.
		chosenBefore := prevOcc
		chosenAfter := atOcc
		if chosenAfter == nil {
			chosenAfter = nextOcc
		} else if nextOcc != nil && *atOcc > *nextOcc && (prevOcc == nil || *prevOcc <= *atOcc) {
			chosenBefore = atOcc
			chosenAfter = nextOcc
		}

		if m.BeforeTokens == nil && chosenBefore != nil {
			v := *chosenBefore
			m.BeforeTokens = &v
		}
		if m.AfterTokens == nil && chosenAfter != nil {
			v := *chosenAfter
			m.AfterTokens = &v
		}
		if m.DropTokens == nil && m.BeforeTokens != nil && m.AfterTokens != nil {
			d := *m.BeforeTokens - *m.AfterTokens
			m.DropTokens = &d
		}
		if m.DropRatio == nil && m.DropTokens != nil && m.BeforeTokens != nil && *m.BeforeTokens > 0 {
			ratio := float64(*m.DropTokens) / float64(*m.BeforeTokens)
			m.DropRatio = &ratio
		}
	}

	// Implicit (inferred) compaction detection over consecutive rounds with occupancy.
	var inferred []ir.CompactionMarker
	for dom, domRounds := range roundsByDom {
		var prev *ir.TraceRound
		for _, curr := range domRounds {
			if curr.ContextOccupancyTokens == nil {
				continue
			}
			if prev != nil {
				// Skip if a native compaction already falls in (prev.RoundIndex, curr.RoundIndex].
				hasNativeBetween := false
				for _, nm := range native {
					if normDomain(nm.ClockDomainID) == dom && nm.RoundIndex > prev.RoundIndex && nm.RoundIndex <= curr.RoundIndex {
						hasNativeBetween = true
						break
					}
				}
				if !hasNativeBetween {
					prevOcc := *prev.ContextOccupancyTokens
					currOcc := *curr.ContextOccupancyTokens
					drop := prevOcc - currOcc
					if prevOcc >= implicitCompactionMinPrevOcc && drop >= implicitCompactionMinDrop {
						dropRatio := float64(drop) / float64(prevOcc)
						if dropRatio >= implicitCompactionMinRatio {
							conf := ir.ConfidenceMedium
							if dropRatio >= implicitCompactionHighRatio && drop >= implicitCompactionHighDrop && prev.Model == curr.Model {
								conf = ir.ConfidenceHigh
							}
							var evSpans []string
							if prev.SpanID != "" {
								evSpans = append(evSpans, prev.SpanID)
							}
							if curr.SpanID != "" {
								evSpans = append(evSpans, curr.SpanID)
							}
							id := fmt.Sprintf("cmp-inferred-%d", curr.RoundIndex)
							if dom != "root" {
								id = fmt.Sprintf("cmp-inferred-%s-%d", dom, curr.RoundIndex)
							}
							inferred = append(inferred, ir.CompactionMarker{
								ID:              id,
								RoundIndex:      curr.RoundIndex,
								ClockDomainID:   curr.ClockDomainID,
								SpanID:          curr.SpanID,
								Source:          ir.CompactionInferred,
								Confidence:      conf,
								BeforeTokens:    ir.Int64Ptr(prevOcc),
								AfterTokens:     ir.Int64Ptr(currOcc),
								DropTokens:      ir.Int64Ptr(drop),
								DropRatio:       ir.Float64Ptr(dropRatio),
								TriggerReason:   "inferred_occupancy_cliff",
								EvidenceSpanIDs: evSpans,
							})
						}
					}
				}
			}
			prev = curr
		}
	}

	if len(inferred) > 0 && len(native) == 0 {
		addGapUnique(session, ir.CoverageGap{
			Code:   ir.GapCompactionEventsImplicitOnly,
			Scope:  ir.GapScopeSession,
			Reason: "Compaction events inferred from context occupancy cliffs; native compaction events were not observed.",
		})
	}

	all := make([]ir.CompactionMarker, 0, len(native)+len(inferred))
	all = append(all, native...)
	all = append(all, inferred...)
	sort.SliceStable(all, func(i, j int) bool {
		di, dj := normDomain(all[i].ClockDomainID), normDomain(all[j].ClockDomainID)
		if di != dj {
			return di < dj
		}
		if all[i].RoundIndex != all[j].RoundIndex {
			return all[i].RoundIndex < all[j].RoundIndex
		}
		return all[i].ID < all[j].ID
	})
	session.Compactions = all

	// Attach CompactionMarkerID to matching rounds.
	for _, m := range session.Compactions {
		dom := normDomain(m.ClockDomainID)
		for _, r := range roundsByDom[dom] {
			if r.RoundIndex == m.RoundIndex {
				r.CompactionMarkerID = m.ID
				break
			}
		}
	}
}

type compactionOrderInfo struct {
	cmpPos              int
	hasCmpPos           bool
	midRound            bool
	droppedLeavingRound bool
}

// buildCompactionOrderInfo precomputes round-relative positioning metadata for
// every CompactionMarker so tail-appended or sidecar native SpanCompaction
// spans never invert before/after comparisons.
func buildCompactionOrderInfo(
	session *ir.TraceSession,
	spanOrder map[string]int,
	spanRoundIdx func(*ir.TraceSpan) int,
) map[string]compactionOrderInfo {
	roundsByDom := make(map[string][]*ir.TraceRound)
	for i := range session.Rounds {
		r := &session.Rounds[i]
		dom := normDomain(r.ClockDomainID)
		roundsByDom[dom] = append(roundsByDom[dom], r)
	}
	for dom := range roundsByDom {
		sort.SliceStable(roundsByDom[dom], func(i, j int) bool {
			return roundsByDom[dom][i].RoundIndex < roundsByDom[dom][j].RoundIndex
		})
	}

	out := make(map[string]compactionOrderInfo, len(session.Compactions))
	for _, c := range session.Compactions {
		dom := normDomain(c.ClockDomainID)
		info := compactionOrderInfo{}
		if c.SpanID != "" {
			if pos, ok := spanOrder[c.SpanID]; ok {
				info.cmpPos = pos
				info.hasCmpPos = true
			}
		}

		// Detect post-round tagging (occ dropped leaving c.RoundIndex rather than entering it).
		var prevOcc, atOcc, nextOcc *int64
		for _, r := range roundsByDom[dom] {
			if r.ContextOccupancyTokens == nil {
				continue
			}
			if r.RoundIndex < c.RoundIndex {
				v := *r.ContextOccupancyTokens
				prevOcc = &v
			} else if r.RoundIndex == c.RoundIndex {
				v := *r.ContextOccupancyTokens
				atOcc = &v
			} else if nextOcc == nil {
				v := *r.ContextOccupancyTokens
				nextOcc = &v
			}
		}
		if atOcc != nil && nextOcc != nil && *atOcc > *nextOcc && (prevOcc == nil || *prevOcc <= *atOcc) {
			info.droppedLeavingRound = true
		}

		// Check if a native compaction span genuinely sits mid-round in chronological order
		// (no higher-round span precedes cmpPos, AND same-round spans exist both before and after cmpPos).
		if c.Source == ir.CompactionNative && info.hasCmpPos {
			inOrder := true
			sameBefore := false
			sameAfter := false
			for i := range session.Spans {
				if i == info.cmpPos {
					continue
				}
				sp := &session.Spans[i]
				if normDomain(sp.ClockDomainID) != dom {
					continue
				}
				rIdx := spanRoundIdx(sp)
				if i < info.cmpPos {
					if rIdx > c.RoundIndex {
						inOrder = false
						break
					}
					if rIdx == c.RoundIndex {
						sameBefore = true
					}
				} else if rIdx == c.RoundIndex {
					sameAfter = true
				}
			}
			if inOrder && sameBefore && sameAfter {
				info.midRound = true
			}
		}

		out[c.ID] = info
	}
	return out
}

// compareSpanToCompaction determines whether a span/event occurred strictly
// before (-1) or at/after (+1) compaction marker c. Round indices are compared
// first whenever valid so out-of-order/tail-appended SpanCompaction spans never
// blind post-compaction or refill-blame rules; spanOrder is used strictly as a
// same-round tie-breaker when a native compaction genuinely sits mid-round.
func compareSpanToCompaction(
	spOrder, spRound int,
	c ir.CompactionMarker,
	info compactionOrderInfo,
) int {
	if spRound >= 0 {
		if spRound < c.RoundIndex {
			return -1
		}
		if spRound > c.RoundIndex {
			return +1
		}
		if info.droppedLeavingRound {
			return -1
		}
		if info.midRound {
			if spOrder < info.cmpPos {
				return -1
			}
			return +1
		}
		return +1
	}
	if info.hasCmpPos {
		if spOrder < info.cmpPos {
			return -1
		}
		return +1
	}
	return 0
}

func evalCompactionThrashing(
	session *ir.TraceSession,
	cmpInfo map[string]compactionOrderInfo,
	spanRoundIdx func(*ir.TraceSpan) int,
	roundByDomainAndIdx map[string]map[int]*ir.TraceRound,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RuleCompactionThrashing,
		Status: ir.RuleStatusRan,
	}

	hasNative := false
	for _, c := range session.Compactions {
		if c.Source == ir.CompactionNative {
			hasNative = true
			break
		}
	}
	roundsWithOcc := 0
	for _, r := range session.Rounds {
		if r.ContextOccupancyTokens != nil {
			roundsWithOcc++
		}
	}

	if !hasNative && roundsWithOcc < 2 {
		status.Status = ir.RuleStatusSkippedCoverageGap
		status.MissingGaps = []ir.CoverageGapCode{ir.GapTokenUsageUnreported}
		return nil, status
	}
	if hasGap(session, ir.GapCompactionEventsImplicitOnly) || (!hasNative && roundsWithOcc < len(session.Rounds)) {
		status.Status = ir.RuleStatusPartialCoverage
		if hasGap(session, ir.GapCompactionEventsImplicitOnly) {
			status.MissingGaps = append(status.MissingGaps, ir.GapCompactionEventsImplicitOnly)
		}
	}

	byDom := make(map[string][]ir.CompactionMarker)
	for _, c := range session.Compactions {
		dom := normDomain(c.ClockDomainID)
		byDom[dom] = append(byDom[dom], c)
	}

	domains := sortedKeys(byDom)
	var findings []ir.DiagnosticFinding

	for _, dom := range domains {
		markers := byDom[dom]
		if len(markers) < 2 {
			continue
		}

		var severity ir.Severity
		minGap := markers[1].RoundIndex - markers[0].RoundIndex
		shallowCount := 0
		var reasons []string
		refillBlamedSet := make(map[string]int64) // spanID -> outputBytes

		for i := 0; i < len(markers)-1; i++ {
			gap := markers[i+1].RoundIndex - markers[i].RoundIndex
			if gap < minGap {
				minGap = gap
			}
			// Rapid-cycle 2-compaction windows.
			if gap <= 3 {
				severity = maxSeverity(severity, ir.SeverityCritical)
				reasons = appendUniqueStr(reasons, fmt.Sprintf("2 compactions within %d rounds (R%d->R%d)", gap, markers[i].RoundIndex, markers[i+1].RoundIndex))
			} else if gap <= 6 {
				severity = maxSeverity(severity, ir.SeverityWarning)
				reasons = appendUniqueStr(reasons, fmt.Sprintf("2 compactions within %d rounds (R%d->R%d)", gap, markers[i].RoundIndex, markers[i+1].RoundIndex))
			}

			// Shallow / ineffective compaction followed by another compaction within <= 5 rounds.
			c := markers[i]
			isShallow := false
			if c.DropRatio != nil && *c.DropRatio < 0.15 {
				isShallow = true
			}
			if !isShallow && c.AfterTokens != nil {
				if r, ok := roundByDomainAndIdx[dom][c.RoundIndex]; ok && r.ContextWindowLimitTokens != nil && *r.ContextWindowLimitTokens > 0 {
					if float64(*c.AfterTokens)/float64(*r.ContextWindowLimitTokens) >= 0.85 {
						isShallow = true
					}
				}
			}
			if isShallow && gap <= 5 {
				shallowCount++
				severity = maxSeverity(severity, ir.SeverityCritical)
				reasons = appendUniqueStr(reasons, fmt.Sprintf("shallow compaction at R%d followed by re-compaction at R%d", c.RoundIndex, markers[i+1].RoundIndex))
			}

			// Immediate refill blame: tool outputs within <= 2 rounds after c_i refilling >= 70% of dropTokens.
			if c.DropTokens != nil && *c.DropTokens > 0 {
				refillTarget := float64(*c.DropTokens) * 0.70
				upperRound := min(c.RoundIndex+2, markers[i+1].RoundIndex-1)
				if upperRound < c.RoundIndex {
					upperRound = c.RoundIndex
				}
				var windowEstTokens int64
				type toolCand struct {
					spanID string
					bytes  int64
				}
				var cands []toolCand
				cInfo := cmpInfo[c.ID]
				nextInfo := cmpInfo[markers[i+1].ID]

				for j := range session.Spans {
					sp := &session.Spans[j]
					if sp.Kind != ir.SpanToolCall || sp.Tool == nil || sp.Tool.OutputBytes == nil || *sp.Tool.OutputBytes <= 0 {
						continue
					}
					if normDomain(sp.ClockDomainID) != dom {
						continue
					}
					rIdx := spanRoundIdx(sp)
					inWindow := false
					if rIdx >= c.RoundIndex && rIdx <= upperRound {
						inWindow = true
					}
					if inWindow && compareSpanToCompaction(j, rIdx, c, cInfo) < 0 {
						inWindow = false
					}
					if inWindow && compareSpanToCompaction(j, rIdx, markers[i+1], nextInfo) > 0 {
						inWindow = false
					}
					if !inWindow {
						continue
					}
					est := (*sp.Tool.OutputBytes + 3) / 4
					windowEstTokens += est
					cands = append(cands, toolCand{spanID: sp.SpanID, bytes: *sp.Tool.OutputBytes})
				}

				// Also check actual context occupancy refill within <= 2 rounds after c_i.
				occRefilled := false
				if c.AfterTokens != nil {
					for rIdx := c.RoundIndex + 1; rIdx <= min(c.RoundIndex+2, markers[i+1].RoundIndex); rIdx++ {
						if r, ok := roundByDomainAndIdx[dom][rIdx]; ok && r.ContextOccupancyTokens != nil {
							if float64(*r.ContextOccupancyTokens-*c.AfterTokens) >= refillTarget {
								occRefilled = true
								break
							}
						}
					}
				}

				if float64(windowEstTokens) >= refillTarget || (occRefilled && len(cands) > 0) {
					sort.Slice(cands, func(a, b int) bool {
						if cands[a].bytes != cands[b].bytes {
							return cands[a].bytes > cands[b].bytes
						}
						return cands[a].spanID < cands[b].spanID
					})
					for k := 0; k < len(cands) && k < 5; k++ {
						if cands[k].bytes > refillBlamedSet[cands[k].spanID] {
							refillBlamedSet[cands[k].spanID] = cands[k].bytes
						}
					}
				}
			}
		}

		// Rapid-cycle 3-compaction windows.
		for i := 0; i+2 < len(markers); i++ {
			span3 := markers[i+2].RoundIndex - markers[i].RoundIndex
			if span3 <= 10 {
				severity = maxSeverity(severity, ir.SeverityCritical)
				reasons = appendUniqueStr(reasons, fmt.Sprintf("3 compactions within %d rounds (R%d..R%d)", span3, markers[i].RoundIndex, markers[i+2].RoundIndex))
			} else if span3 <= 15 {
				severity = maxSeverity(severity, ir.SeverityWarning)
				reasons = appendUniqueStr(reasons, fmt.Sprintf("3 compactions within %d rounds (R%d..R%d)", span3, markers[i].RoundIndex, markers[i+2].RoundIndex))
			}
		}

		if severity == "" {
			continue
		}

		var evRounds []int
		var evSpans []string
		for _, m := range markers {
			evRounds = appendUniqueInt(evRounds, m.RoundIndex)
			if m.SpanID != "" {
				evSpans = appendUniqueStr(evSpans, m.SpanID)
			}
			for _, sid := range m.EvidenceSpanIDs {
				evSpans = appendUniqueStr(evSpans, sid)
			}
		}

		// Append refill-blamed tool spans sorted by output bytes descending.
		type blamed struct {
			id    string
			bytes int64
		}
		var blamedList []blamed
		var blamedBytes int64
		for id, b := range refillBlamedSet {
			blamedList = append(blamedList, blamed{id: id, bytes: b})
			blamedBytes += b
		}
		sort.Slice(blamedList, func(i, j int) bool {
			if blamedList[i].bytes != blamedList[j].bytes {
				return blamedList[i].bytes > blamedList[j].bytes
			}
			return blamedList[i].id < blamedList[j].id
		})
		blamedIDs := make([]string, 0, len(blamedList))
		for _, b := range blamedList {
			blamedIDs = append(blamedIDs, b.id)
			evSpans = appendUniqueStr(evSpans, b.id)
		}

		var waste *ir.WasteEstimate
		if blamedBytes > 0 {
			estTok := (blamedBytes + 3) / 4
			waste = &ir.WasteEstimate{
				Basis:        ir.WasteByteEstimated,
				WastedBytes:  ir.Int64Ptr(blamedBytes),
				WastedTokens: ir.Int64Ptr(estTok),
			}
		}

		title := fmt.Sprintf("Compaction thrashing: %d compactions (min gap %d rounds)", len(markers), minGap)
		summary := strings.Join(reasons, "; ")
		if len(blamedIDs) > 0 {
			summary += fmt.Sprintf("; %d tool output(s) immediately refilled compacted context", len(blamedIDs))
		}

		findings = append(findings, ir.DiagnosticFinding{
			ID:       fmt.Sprintf("finding-compaction-thrashing-%s", dom),
			RuleID:   ir.RuleCompactionThrashing,
			Severity: severity,
			Title:    title,
			Summary:  summary,
			Metrics: map[string]any{
				"clock_domain_id":     dom,
				"compaction_count":    len(markers),
				"min_gap_rounds":      minGap,
				"shallow_count":       shallowCount,
				"refill_blamed_tools": len(blamedIDs),
				"refill_blamed_bytes": blamedBytes,
				"refill_blamed_spans": strings.Join(blamedIDs, ","),
			},
			EvidenceRoundIndices: evRounds,
			EvidenceSpanIDs:      evSpans,
			WasteEstimate:        waste,
			RemediationHint:      "Trim or summarize large tool outputs before injecting into context, increase compaction headroom, or avoid re-dumping large logs immediately after compaction.",
		})
	}

	status.FindingCount = len(findings)
	return findings, status
}

// -----------------------------------------------------------------------------
// Rule 2: Cache Break Detection & cache_break_cascade
// -----------------------------------------------------------------------------

func evalCacheBreakCascade(session *ir.TraceSession) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RuleCacheBreakCascade,
		Status: ir.RuleStatusRan,
	}

	// Map domain kinds so restarted_epoch boundaries can be attributed accurately
	// without mixing independent subagent domains.
	domKind := make(map[string]ir.ClockDomainKind, len(session.ClockDomains))
	for _, cd := range session.ClockDomains {
		domKind[normDomain(cd.ClockDomainID)] = cd.Kind
	}

	qualifyingByTrack := make(map[string][]*ir.TraceRound)
	totalQualifying := 0
	for i := range session.Rounds {
		r := &session.Rounds[i]
		if (r.Usage.Basis == ir.UsageProviderExact || r.Usage.Basis == ir.UsageProviderPartial) && r.Usage.CacheReadTokens != nil {
			totalQualifying++
			dom := normDomain(r.ClockDomainID)
			track := dom
			kind := domKind[dom]
			if kind == ir.ClockDomainRoot || kind == ir.ClockDomainRestartedEpoch ||
				(kind == "" && (dom == "root" || strings.HasPrefix(dom, "root:") || strings.HasPrefix(dom, "epoch:"))) {
				track = "__main_epochs__"
			}
			qualifyingByTrack[track] = append(qualifyingByTrack[track], r)
		}
	}

	hasTwoInTrack := false
	for _, list := range qualifyingByTrack {
		if len(list) >= 2 {
			hasTwoInTrack = true
			break
		}
	}
	if !hasTwoInTrack {
		status.Status = ir.RuleStatusSkippedCoverageGap
		status.MissingGaps = []ir.CoverageGapCode{ir.GapCacheLanesUnreported}
		return nil, status
	}

	if totalQualifying < len(session.Rounds) || hasGap(session, ir.GapCacheWriteLaneUnreported) {
		status.Status = ir.RuleStatusPartialCoverage
		if hasGap(session, ir.GapCacheWriteLaneUnreported) {
			status.MissingGaps = append(status.MissingGaps, ir.GapCacheWriteLaneUnreported)
		}
	}

	var breaks []ir.CacheBreakMarker
	tracks := sortedKeys(qualifyingByTrack)
	for _, track := range tracks {
		list := qualifyingByTrack[track]
		sort.SliceStable(list, func(i, j int) bool {
			return list[i].RoundIndex < list[j].RoundIndex
		})

		for i := 1; i < len(list); i++ {
			prev := list[i-1]
			curr := list[i]
			prevCache := *prev.Usage.CacheReadTokens
			currCache := *curr.Usage.CacheReadTokens
			if prevCache < cacheBreakMinPrevRead {
				continue
			}
			drop := prevCache - currCache
			if drop < cacheBreakMinDrop {
				continue
			}
			dropRatio := float64(drop) / float64(prevCache)
			if dropRatio < cacheBreakMinDropRatio {
				continue
			}

			// Compute uncached replacement tokens (fresh + cache_creation if either is measured).
			var uncachedRep *int64
			if curr.Usage.FreshInputTokens != nil || curr.Usage.CacheCreationTokens != nil {
				var rep int64
				if curr.Usage.FreshInputTokens != nil {
					rep += *curr.Usage.FreshInputTokens
				}
				if curr.Usage.CacheCreationTokens != nil {
					rep += *curr.Usage.CacheCreationTokens
				}
				uncachedRep = &rep
			}

			// Replacement guard: exclude natural prompt shrinks where context got much smaller
			// without uncached replacement.
			occGuard := prev.ContextOccupancyTokens != nil && curr.ContextOccupancyTokens != nil &&
				*prev.ContextOccupancyTokens > 0 &&
				float64(*curr.ContextOccupancyTokens) >= float64(*prev.ContextOccupancyTokens)*cacheBreakOccupancyGuard
			repGuard := uncachedRep != nil && float64(*uncachedRep) >= float64(drop)*cacheBreakReplacementGuard
			if !occGuard && !repGuard {
				continue
			}

			idleGap := computeIdleGapMs(prev, curr)
			cause := attributeCacheBreak(session, prev, curr, idleGap)

			id := fmt.Sprintf("cb-%d", curr.RoundIndex)
			if dom := normDomain(curr.ClockDomainID); dom != "root" {
				id = fmt.Sprintf("cb-%s-%d", dom, curr.RoundIndex)
			}
			var evSpans []string
			if prev.SpanID != "" {
				evSpans = append(evSpans, prev.SpanID)
			}
			if curr.SpanID != "" {
				evSpans = append(evSpans, curr.SpanID)
			}

			marker := ir.CacheBreakMarker{
				ID:                        id,
				RoundIndex:                curr.RoundIndex,
				ClockDomainID:             curr.ClockDomainID,
				SpanID:                    curr.SpanID,
				PrevRoundIndex:            prev.RoundIndex,
				PrevCacheReadTokens:       prevCache,
				CurrCacheReadTokens:       currCache,
				PrevCacheHitRate:          cloneFloat64(prev.CacheHitRate),
				CurrCacheHitRate:          cloneFloat64(curr.CacheHitRate),
				DropTokens:                drop,
				DropRatio:                 dropRatio,
				UncachedReplacementTokens: uncachedRep,
				AttributedCause:           cause,
				IdleGapMs:                 idleGap,
				EvidenceSpanIDs:           evSpans,
			}
			breaks = append(breaks, marker)
			curr.CacheBreakMarkerID = marker.ID
		}
	}

	sort.SliceStable(breaks, func(i, j int) bool {
		if breaks[i].RoundIndex != breaks[j].RoundIndex {
			return breaks[i].RoundIndex < breaks[j].RoundIndex
		}
		return breaks[i].ID < breaks[j].ID
	})
	session.CacheBreaks = breaks

	// Evaluate cache_break_cascade finding thresholds over non-compaction breaks.
	var nonCompaction []ir.CacheBreakMarker
	var cumReplacement int64
	var cumDrop int64
	var maxSingleDrop int64
	for _, b := range breaks {
		if b.AttributedCause == ir.CacheBreakCompaction {
			continue
		}
		nonCompaction = append(nonCompaction, b)
		if b.UncachedReplacementTokens != nil {
			cumReplacement += *b.UncachedReplacementTokens
		}
		cumDrop += b.DropTokens
		if b.DropTokens > maxSingleDrop {
			maxSingleDrop = b.DropTokens
		}
	}

	if len(nonCompaction) == 0 {
		return nil, status
	}

	hasTwoWithin6 := false
	for i := 0; i+1 < len(nonCompaction); i++ {
		if nonCompaction[i+1].RoundIndex-nonCompaction[i].RoundIndex <= 6 {
			hasTwoWithin6 = true
			break
		}
	}

	var sev ir.Severity
	switch {
	case (len(nonCompaction) >= 3 || hasTwoWithin6) && cumReplacement >= cacheBreakCritCumReplacement:
		sev = ir.SeverityCritical
	case len(nonCompaction) >= 2 || cumReplacement >= cacheBreakWarnCumReplacement:
		sev = ir.SeverityWarning
	case maxSingleDrop >= cacheBreakInfoMinDrop:
		sev = ir.SeverityInfo
	default:
		return nil, status
	}

	var evRounds []int
	var evSpans []string
	causeCounts := make(map[string]int)
	for _, b := range nonCompaction {
		evRounds = appendUniqueInt(evRounds, b.RoundIndex)
		for _, sid := range b.EvidenceSpanIDs {
			evSpans = appendUniqueStr(evSpans, sid)
		}
		causeCounts[string(b.AttributedCause)]++
	}

	wastedTok := cumReplacement
	if wastedTok == 0 {
		wastedTok = cumDrop
	}

	var causeParts []string
	for _, k := range sortedKeys(causeCounts) {
		causeParts = append(causeParts, fmt.Sprintf("%s=%d", k, causeCounts[k]))
	}

	finding := ir.DiagnosticFinding{
		ID:       "finding-cache-break-cascade",
		RuleID:   ir.RuleCacheBreakCascade,
		Severity: sev,
		Title:    fmt.Sprintf("Prompt cache break cascade: %d non-compaction break(s)", len(nonCompaction)),
		Summary:  fmt.Sprintf("%d cache break(s) replaced %d uncached tokens (total drop %d; causes: %s)", len(nonCompaction), cumReplacement, cumDrop, strings.Join(causeParts, ", ")),
		Metrics: map[string]any{
			"break_count":                len(nonCompaction),
			"total_break_markers":        len(breaks),
			"cumulative_replacement_tok": cumReplacement,
			"cumulative_drop_tok":        cumDrop,
			"has_two_within_six_rounds":  hasTwoWithin6,
			"attributed_causes":          strings.Join(causeParts, ", "),
		},
		EvidenceRoundIndices: evRounds,
		EvidenceSpanIDs:      evSpans,
		WasteEstimate: &ir.WasteEstimate{
			Basis:        ir.WasteProviderMeasured,
			WastedTokens: ir.Int64Ptr(wastedTok),
		},
		RemediationHint: "Keep system prompts, tool definitions, and model selection stable across rounds, and avoid >5m idle pauses mid-session to preserve prompt cache prefixes.",
	}

	status.FindingCount = 1
	return []ir.DiagnosticFinding{finding}, status
}

func computeIdleGapMs(prev, curr *ir.TraceRound) *int64 {
	if normDomain(prev.ClockDomainID) == normDomain(curr.ClockDomainID) &&
		prev.StartOffsetMs != nil && curr.StartOffsetMs != nil {
		prevEnd := *prev.StartOffsetMs
		if prev.DurationMs != nil && *prev.DurationMs > 0 {
			prevEnd += *prev.DurationMs
		}
		gap := *curr.StartOffsetMs - prevEnd
		if gap < 0 {
			gap = 0
		}
		return &gap
	}
	if prev.WallStartISO != "" && curr.WallStartISO != "" {
		tPrev, ok1 := parseISO(prev.WallStartISO)
		tCurr, ok2 := parseISO(curr.WallStartISO)
		if ok1 && ok2 {
			gap := tCurr.Sub(tPrev).Milliseconds()
			if prev.DurationMs != nil && *prev.DurationMs > 0 {
				gap -= *prev.DurationMs
			}
			if gap < 0 {
				gap = 0
			}
			return &gap
		}
	}
	return nil
}

func parseISO(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func attributeCacheBreak(session *ir.TraceSession, prev, curr *ir.TraceRound, idleGap *int64) ir.CacheBreakCause {
	currDom := normDomain(curr.ClockDomainID)
	// Priority 1: Compaction marker in (prev.RoundIndex, curr.RoundIndex].
	if curr.CompactionMarkerID != "" {
		return ir.CacheBreakCompaction
	}
	for _, c := range session.Compactions {
		if normDomain(c.ClockDomainID) == currDom && c.RoundIndex > prev.RoundIndex && c.RoundIndex <= curr.RoundIndex {
			return ir.CacheBreakCompaction
		}
	}
	// Priority 2: Model switch.
	if prev.Model != "" && curr.Model != "" && prev.Model != curr.Model {
		return ir.CacheBreakModelSwitch
	}
	// Priority 3: Session restart (clock domain change).
	if normDomain(prev.ClockDomainID) != currDom {
		return ir.CacheBreakSessionRestart
	}
	// Priority 4: Idle TTL gap >= 300,000 ms (5 min).
	if idleGap != nil && *idleGap >= cacheBreakIdleTTLMs {
		return ir.CacheBreakIdleTTLGap
	}
	// Priority 5: Unverified tool/prompt mutation default.
	return ir.CacheBreakToolOrPromptMutation
}

// -----------------------------------------------------------------------------
// Rule 3: large_tool_output_assassin
// -----------------------------------------------------------------------------

func evalLargeToolOutputAssassin(
	session *ir.TraceSession,
	cmpInfo map[string]compactionOrderInfo,
	spanRoundIdx func(*ir.TraceSpan) int,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RuleLargeToolOutputAssassin,
		Status: ir.RuleStatusRan,
	}

	type item struct {
		span        *ir.TraceSpan
		order       int
		roundIdx    int
		bytes       int64
		estTokens   int64
		preCompact  bool
		compactHint int
	}

	var items []item
	totalToolCalls := 0
	var totalBytes int64
	for i := range session.Spans {
		sp := &session.Spans[i]
		if sp.Kind != ir.SpanToolCall {
			continue
		}
		totalToolCalls++
		if sp.Tool == nil || sp.Tool.OutputBytes == nil {
			continue
		}
		b := *sp.Tool.OutputBytes
		if b < 0 {
			continue
		}
		totalBytes += b
		rIdx := spanRoundIdx(sp)
		preCmp, cmpRound := isWithinPreCompactionWindow(session, sp, i, rIdx, cmpInfo)
		items = append(items, item{
			span:        sp,
			order:       i,
			roundIdx:    rIdx,
			bytes:       b,
			estTokens:   (b + 3) / 4,
			preCompact:  preCmp,
			compactHint: cmpRound,
		})
	}

	if totalToolCalls > 0 && len(items) == 0 {
		status.Status = ir.RuleStatusSkippedCoverageGap
		if hasGap(session, ir.GapToolOutputTruncatedInSource) {
			status.MissingGaps = []ir.CoverageGapCode{ir.GapToolOutputTruncatedInSource}
		}
		return nil, status
	}
	if len(items) < totalToolCalls || hasGap(session, ir.GapToolOutputTruncatedInSource) {
		status.Status = ir.RuleStatusPartialCoverage
		if hasGap(session, ir.GapToolOutputTruncatedInSource) {
			status.MissingGaps = []ir.CoverageGapCode{ir.GapToolOutputTruncatedInSource}
		}
	}
	if len(items) == 0 {
		return nil, status
	}

	// Rank Top 10 by outputBytes descending.
	sort.Slice(items, func(i, j int) bool {
		if items[i].bytes != items[j].bytes {
			return items[i].bytes > items[j].bytes
		}
		return items[i].span.SpanID < items[j].span.SpanID
	})
	topN := items
	if len(topN) > 10 {
		topN = topN[:10]
	}

	var top3Bytes int64
	for i := 0; i < len(topN) && i < 3; i++ {
		top3Bytes += topN[i].bytes
	}
	top3Share := 0.0
	if totalBytes > 0 {
		top3Share = float64(top3Bytes) / float64(totalBytes)
	}

	var sev ir.Severity
	preCompactCulprits := 0
	var culpritSpans []string
	var culpritRounds []int
	var offendingBytes int64

	for _, it := range topN {
		isCrit := it.bytes >= assassinCritBytes || (it.bytes >= assassinPreCompactBytes && it.preCompact)
		isWarn := it.bytes >= assassinWarnBytes
		if it.bytes >= assassinPreCompactBytes && it.preCompact {
			preCompactCulprits++
		}
		if isCrit {
			sev = maxSeverity(sev, ir.SeverityCritical)
			culpritSpans = appendUniqueStr(culpritSpans, it.span.SpanID)
			if it.roundIdx >= 0 {
				culpritRounds = appendUniqueInt(culpritRounds, it.roundIdx)
			}
			offendingBytes += it.bytes
		} else if isWarn {
			sev = maxSeverity(sev, ir.SeverityWarning)
			culpritSpans = appendUniqueStr(culpritSpans, it.span.SpanID)
			if it.roundIdx >= 0 {
				culpritRounds = appendUniqueInt(culpritRounds, it.roundIdx)
			}
			offendingBytes += it.bytes
		}
	}

	if totalBytes >= assassinTop3MinTotal && top3Share >= assassinTop3ShareWarn {
		sev = maxSeverity(sev, ir.SeverityWarning)
		if len(culpritSpans) == 0 {
			for i := 0; i < len(topN) && i < 3; i++ {
				culpritSpans = appendUniqueStr(culpritSpans, topN[i].span.SpanID)
				if topN[i].roundIdx >= 0 {
					culpritRounds = appendUniqueInt(culpritRounds, topN[i].roundIdx)
				}
				offendingBytes += topN[i].bytes
			}
		}
	}

	if sev == "" {
		return nil, status
	}

	top1 := topN[0]
	estTok := (offendingBytes + 3) / 4
	title := fmt.Sprintf("Large tool output assassin: %s emitted %.1f KiB", top1.span.Tool.ToolName, float64(top1.bytes)/1024.0)
	summary := fmt.Sprintf("Top output %.1f KiB (~%d est. tokens); top-3 outputs account for %.0f%% of %.1f KiB total tool output",
		float64(top1.bytes)/1024.0, top1.estTokens, top3Share*100, float64(totalBytes)/1024.0)
	if preCompactCulprits > 0 {
		summary += fmt.Sprintf("; %d output(s) >=24 KiB landed within <=2 rounds before compaction", preCompactCulprits)
	}

	finding := ir.DiagnosticFinding{
		ID:       "finding-large-tool-output-assassin",
		RuleID:   ir.RuleLargeToolOutputAssassin,
		Severity: sev,
		Title:    title,
		Summary:  summary,
		Metrics: map[string]any{
			"top_tool_name":           top1.span.Tool.ToolName,
			"top_output_bytes":        top1.bytes,
			"top_output_est_tokens":   top1.estTokens,
			"total_tool_output_bytes": totalBytes,
			"top3_share":              top3Share,
			"pre_compaction_culprits": preCompactCulprits,
			"top_n_evaluated":         len(topN),
		},
		EvidenceRoundIndices: culpritRounds,
		EvidenceSpanIDs:      culpritSpans,
		WasteEstimate: &ir.WasteEstimate{
			Basis:        ir.WasteByteEstimated,
			WastedBytes:  ir.Int64Ptr(offendingBytes),
			WastedTokens: ir.Int64Ptr(estTok),
		},
		RemediationHint: "Filter, paginate, or head/tail verbose command and file outputs before returning them into the model context.",
	}

	status.FindingCount = 1
	return []ir.DiagnosticFinding{finding}, status
}

func isWithinPreCompactionWindow(
	session *ir.TraceSession,
	sp *ir.TraceSpan,
	spIdx int,
	toolRound int,
	cmpInfo map[string]compactionOrderInfo,
) (bool, int) {
	if toolRound < 0 {
		return false, -1
	}
	dom := normDomain(sp.ClockDomainID)
	for _, c := range session.Compactions {
		if normDomain(c.ClockDomainID) != dom {
			continue
		}
		diff := c.RoundIndex - toolRound
		if diff < 0 || diff > 2 {
			continue
		}
		if compareSpanToCompaction(spIdx, toolRound, c, cmpInfo[c.ID]) < 0 {
			return true, c.RoundIndex
		}
	}
	return false, -1
}

// -----------------------------------------------------------------------------
// Rule 4: duplicate_file_read
// -----------------------------------------------------------------------------

type readRecord struct {
	rng      *[2]int
	spanID   string
	roundIdx int
	bytes    int64
	hasBytes bool
}

type fileDupStats struct {
	path             string
	maxSegmentReads  int
	redundantReads   int
	redundantBytes   int64
	hasAnyBytes      bool
	minRedundantPair int64
	evidenceSpans    []string
	evidenceRounds   []int
}

func rangeCovers(outer, inner *[2]int) bool {
	if outer == nil {
		return true
	}
	if inner == nil {
		return false
	}
	return outer[0] <= inner[0] && outer[1] >= inner[1]
}

func canonicalPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

func evalDuplicateFileRead(
	session *ir.TraceSession,
	spanOrder map[string]int,
	spanRoundIdx func(*ir.TraceSpan) int,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RuleDuplicateFileRead,
		Status: ir.RuleStatusRan,
	}

	// Build compaction round checkpoints per domain so reads separated by a
	// compaction are handled by Rule 5 (post_compaction_amnesia_reread) instead.
	compactionRoundsByDom := make(map[string][]int)
	compactionSpanIDs := make(map[string]bool)
	for _, c := range session.Compactions {
		dom := normDomain(c.ClockDomainID)
		compactionRoundsByDom[dom] = append(compactionRoundsByDom[dom], c.RoundIndex)
		if c.SpanID != "" && c.Source == ir.CompactionNative {
			compactionSpanIDs[c.SpanID] = true
		}
	}

	type segmentState struct {
		seen          []readRecord
		lastRound     int
		coveredCounts int
		minPairBytes  int64
		segSpans      []string
		segRounds     []int
	}

	// Keyed by domain + path.
	activeByDom := make(map[string]map[string]*segmentState)
	statsByPath := make(map[string]*fileDupStats)

	resetDom := func(dom string) {
		delete(activeByDom, dom)
	}
	resetPath := func(dom, path string) {
		if m := activeByDom[dom]; m != nil {
			delete(m, path)
		}
	}

	hasCompactionBetween := func(dom string, r1, r2 int) bool {
		if r1 < 0 || r2 < 0 || r2 <= r1 {
			return false
		}
		for _, cr := range compactionRoundsByDom[dom] {
			if cr > r1 && cr <= r2 {
				return true
			}
		}
		return false
	}

	for i := range session.Spans {
		sp := &session.Spans[i]
		dom := normDomain(sp.ClockDomainID)
		if sp.Kind == ir.SpanCompaction || compactionSpanIDs[sp.SpanID] {
			resetDom(dom)
			continue
		}
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}

		switch sp.Tool.ToolCategory {
		case ir.ToolWriteEdit:
			if p := canonicalPath(sp.Tool.TargetPath); p != "" {
				resetPath(dom, p)
			}
		case ir.ToolShell:
			if reMutatingShell.MatchString(sp.Tool.CommandSignature) {
				resetDom(dom)
			}
		case ir.ToolRead:
			p := canonicalPath(sp.Tool.TargetPath)
			if p == "" {
				continue
			}
			rIdx := spanRoundIdx(sp)
			if activeByDom[dom] == nil {
				activeByDom[dom] = make(map[string]*segmentState)
			}
			seg := activeByDom[dom][p]
			if seg != nil && hasCompactionBetween(dom, seg.lastRound, rIdx) {
				seg = nil
				delete(activeByDom[dom], p)
			}
			var b int64
			hasB := false
			if sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes >= 0 {
				b = *sp.Tool.OutputBytes
				hasB = true
			}
			rec := readRecord{
				rng:      sp.Tool.TargetLineRange,
				spanID:   sp.SpanID,
				roundIdx: rIdx,
				bytes:    b,
				hasBytes: hasB,
			}

			if seg == nil {
				activeByDom[dom][p] = &segmentState{
					seen:          []readRecord{rec},
					lastRound:     rIdx,
					coveredCounts: 1,
					segSpans:      []string{sp.SpanID},
					segRounds:     nonNegSlice(rIdx),
				}
				continue
			}

			// Check whether any prior read in this unmodified segment covers rec.rng.
			coveredByIdx := -1
			for idx, prev := range seg.seen {
				if rangeCovers(prev.rng, rec.rng) {
					coveredByIdx = idx
					break
				}
			}

			seg.lastRound = rIdx
			if coveredByIdx >= 0 {
				seg.coveredCounts++
				seg.segSpans = appendUniqueStr(seg.segSpans, sp.SpanID)
				if rIdx >= 0 {
					seg.segRounds = appendUniqueInt(seg.segRounds, rIdx)
				}

				st := statsByPath[p]
				if st == nil {
					st = &fileDupStats{path: p}
					statsByPath[p] = st
				}
				st.redundantReads++
				if seg.coveredCounts > st.maxSegmentReads {
					st.maxSegmentReads = seg.coveredCounts
				}
				if hasB {
					st.hasAnyBytes = true
					st.redundantBytes += b
					prevB := seg.seen[coveredByIdx].bytes
					pairMin := min(prevB, b)
					if pairMin > st.minRedundantPair {
						st.minRedundantPair = pairMin
					}
				}
				st.evidenceSpans = appendUniqueStr(st.evidenceSpans, seg.seen[coveredByIdx].spanID)
				st.evidenceSpans = appendUniqueStr(st.evidenceSpans, sp.SpanID)
				if seg.seen[coveredByIdx].roundIdx >= 0 {
					st.evidenceRounds = appendUniqueInt(st.evidenceRounds, seg.seen[coveredByIdx].roundIdx)
				}
				if rIdx >= 0 {
					st.evidenceRounds = appendUniqueInt(st.evidenceRounds, rIdx)
				}
			} else {
				seg.seen = append(seg.seen, rec)
			}
		}
	}

	var totalRedundantBytes int64
	for _, st := range statsByPath {
		totalRedundantBytes += st.redundantBytes
	}

	paths := sortedKeys(statsByPath)
	var findings []ir.DiagnosticFinding
	for _, p := range paths {
		st := statsByPath[p]
		if st.redundantReads == 0 {
			continue
		}

		var sev ir.Severity
		if st.maxSegmentReads >= 5 || st.redundantBytes >= dupReadCritBytes {
			sev = ir.SeverityCritical
		} else if st.hasAnyBytes {
			if (st.maxSegmentReads >= 3 && st.redundantBytes >= dupReadWarnBytes) ||
				(st.maxSegmentReads >= 2 && st.minRedundantPair >= dupReadWarnBytes && st.redundantBytes >= dupReadWarnBytes) {
				sev = ir.SeverityWarning
			}
		} else if st.maxSegmentReads >= 3 {
			sev = ir.SeverityWarning
		}

		if sev == "" {
			continue
		}
		if totalRedundantBytes >= dupReadCritBytes {
			sev = ir.SeverityCritical
		}

		var waste *ir.WasteEstimate
		if st.hasAnyBytes && st.redundantBytes > 0 {
			est := (st.redundantBytes + 3) / 4
			waste = &ir.WasteEstimate{
				Basis:        ir.WasteByteEstimated,
				WastedBytes:  ir.Int64Ptr(st.redundantBytes),
				WastedTokens: ir.Int64Ptr(est),
			}
		}

		findings = append(findings, ir.DiagnosticFinding{
			ID:       fmt.Sprintf("finding-dup-read-%d", len(findings)+1),
			RuleID:   ir.RuleDuplicateFileRead,
			Severity: sev,
			Title:    fmt.Sprintf("Duplicate unmodified reads of %s (%dx)", filepath.Base(p), st.maxSegmentReads),
			Summary:  fmt.Sprintf("%s was read %d times without intervening edits (%d redundant read(s), %.1f KiB redundant output)", p, st.maxSegmentReads, st.redundantReads, float64(st.redundantBytes)/1024.0),
			Metrics: map[string]any{
				"target_path":             p,
				"max_segment_reads":       st.maxSegmentReads,
				"redundant_reads":         st.redundantReads,
				"redundant_bytes":         st.redundantBytes,
				"session_redundant_bytes": totalRedundantBytes,
			},
			EvidenceRoundIndices: st.evidenceRounds,
			EvidenceSpanIDs:      st.evidenceSpans,
			WasteEstimate:        waste,
			RemediationHint:      "Reuse already-loaded file contents from context or read only targeted line ranges instead of re-reading unmodified files.",
		})
	}

	status.FindingCount = len(findings)
	return findings, status
}

// -----------------------------------------------------------------------------
// Rule 5: post_compaction_amnesia_reread
// -----------------------------------------------------------------------------

func evalPostCompactionAmnesiaReread(
	session *ir.TraceSession,
	cmpInfo map[string]compactionOrderInfo,
	spanRoundIdx func(*ir.TraceSpan) int,
	compactionRuleStatus ir.RuleStatus,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RulePostCompactionAmnesiaReread,
		Status: ir.RuleStatusRan,
	}

	if len(session.Compactions) == 0 {
		if compactionRuleStatus == ir.RuleStatusSkippedCoverageGap {
			status.Status = ir.RuleStatusSkippedCoverageGap
			status.MissingGaps = []ir.CoverageGapCode{ir.GapTokenUsageUnreported}
		}
		return nil, status
	}
	if hasGap(session, ir.GapCompactionEventsImplicitOnly) {
		status.Status = ir.RuleStatusPartialCoverage
		status.MissingGaps = []ir.CoverageGapCode{ir.GapCompactionEventsImplicitOnly}
	}

	// Collect file events (read / edit) in chronological span order.
	type fileEv struct {
		order    int
		spanID   string
		dom      string
		roundIdx int
		isRead   bool
		path     string
		bytes    int64
	}
	var events []fileEv
	for i := range session.Spans {
		sp := &session.Spans[i]
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}
		if sp.Tool.ToolCategory != ir.ToolRead && sp.Tool.ToolCategory != ir.ToolWriteEdit {
			continue
		}
		p := canonicalPath(sp.Tool.TargetPath)
		if p == "" {
			continue
		}
		var b int64
		if sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes > 0 {
			b = *sp.Tool.OutputBytes
		}
		events = append(events, fileEv{
			order:    i,
			spanID:   sp.SpanID,
			dom:      normDomain(sp.ClockDomainID),
			roundIdx: spanRoundIdx(sp),
			isRead:   sp.Tool.ToolCategory == ir.ToolRead,
			path:     p,
			bytes:    b,
		})
	}

	cyclesPerFile := make(map[string]int)
	amnesiaFiles := make(map[string]bool)
	var evSpans []string
	var evRounds []int
	var wastedBytes int64

	// Group compactions by domain so we know the next compaction boundary.
	byDom := make(map[string][]ir.CompactionMarker)
	for _, c := range session.Compactions {
		dom := normDomain(c.ClockDomainID)
		byDom[dom] = append(byDom[dom], c)
	}

	for _, dom := range sortedKeys(byDom) {
		markers := byDom[dom]
		for ci, c := range markers {
			cInfo := cmpInfo[c.ID]
			nextRound := -1
			if ci+1 < len(markers) {
				nextRound = markers[ci+1].RoundIndex
			}

			// Find files read strictly before compaction c (tracking last pre-compaction read order).
			preReadOrder := make(map[string]int)
			for _, ev := range events {
				if ev.dom != dom || !ev.isRead {
					continue
				}
				if compareSpanToCompaction(ev.order, ev.roundIdx, c, cInfo) < 0 {
					preReadOrder[ev.path] = ev.order
				}
			}
			if len(preReadOrder) == 0 {
				continue
			}

			// Check for post-compaction re-reads within <= 5 rounds with no intervening edit.
			editedAfterPreRead := make(map[string]bool)
			countedThisCompaction := make(map[string]bool)
			for _, ev := range events {
				if ev.dom != dom {
					continue
				}
				preOrd, wasReadBefore := preReadOrder[ev.path]
				if !wasReadBefore || ev.order <= preOrd {
					continue
				}
				if !ev.isRead {
					editedAfterPreRead[ev.path] = true
					continue
				}
				// Must occur at/after compaction c.
				if compareSpanToCompaction(ev.order, ev.roundIdx, c, cInfo) <= 0 {
					continue
				}
				if ev.roundIdx >= 0 {
					if ev.roundIdx-c.RoundIndex > amnesiaPostCompactRounds {
						continue
					}
					if nextRound >= 0 && ev.roundIdx >= nextRound {
						continue
					}
				}
				if editedAfterPreRead[ev.path] {
					continue
				}

				if !countedThisCompaction[ev.path] {
					countedThisCompaction[ev.path] = true
					cyclesPerFile[ev.path]++
					amnesiaFiles[ev.path] = true
				}
				evSpans = appendUniqueStr(evSpans, ev.spanID)
				if ev.roundIdx >= 0 {
					evRounds = appendUniqueInt(evRounds, ev.roundIdx)
				}
				wastedBytes += ev.bytes
			}
		}
	}

	maxCycles := 0
	for _, cnt := range cyclesPerFile {
		if cnt > maxCycles {
			maxCycles = cnt
		}
	}

	var sev ir.Severity
	if len(amnesiaFiles) >= 4 || maxCycles >= 2 {
		sev = ir.SeverityCritical
	} else if len(amnesiaFiles) >= 2 {
		sev = ir.SeverityWarning
	}
	if sev == "" {
		return nil, status
	}

	fileList := sortedKeys(amnesiaFiles)
	var waste *ir.WasteEstimate
	if wastedBytes > 0 {
		est := (wastedBytes + 3) / 4
		waste = &ir.WasteEstimate{
			Basis:        ir.WasteByteEstimated,
			WastedBytes:  ir.Int64Ptr(wastedBytes),
			WastedTokens: ir.Int64Ptr(est),
		}
	}

	finding := ir.DiagnosticFinding{
		ID:       "finding-post-compaction-amnesia",
		RuleID:   ir.RulePostCompactionAmnesiaReread,
		Severity: sev,
		Title:    fmt.Sprintf("Post-compaction amnesia: %d file(s) re-read right after compaction", len(fileList)),
		Summary:  fmt.Sprintf("%d unmodified file(s) were re-read within %d rounds after compaction (max %d cycle(s) on one file): %s", len(fileList), amnesiaPostCompactRounds, maxCycles, strings.Join(fileList, ", ")),
		Metrics: map[string]any{
			"reread_file_count":   len(fileList),
			"max_cycles_per_file": maxCycles,
			"wasted_bytes":        wastedBytes,
			"files":               strings.Join(fileList, ", "),
		},
		EvidenceRoundIndices: evRounds,
		EvidenceSpanIDs:      evSpans,
		WasteEstimate:        waste,
		RemediationHint:      "Preserve key file summaries, line anchors, and working notes inside compaction checkpoints so files are not re-read immediately after folding.",
	}

	status.FindingCount = 1
	return []ir.DiagnosticFinding{finding}, status
}

// -----------------------------------------------------------------------------
// Rule 6: repeated_identical_command
// -----------------------------------------------------------------------------

func normalizeCommandSig(sig string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(sig)), " ")
}

func isFailedTool(sp *ir.TraceSpan) bool {
	if sp.Tool != nil {
		if sp.Tool.IsError != nil && *sp.Tool.IsError {
			return true
		}
		if sp.Tool.ExitCode != nil && *sp.Tool.ExitCode != 0 {
			return true
		}
	}
	return sp.Outcome == ir.OutcomeFailed
}

func evalRepeatedIdenticalCommand(
	session *ir.TraceSession,
	cmpInfo map[string]compactionOrderInfo,
	spanRoundIdx func(*ir.TraceSpan) int,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RuleRepeatedIdenticalCommand,
		Status: ir.RuleStatusRan,
	}

	type cmdRun struct {
		order      int
		spanID     string
		dom        string
		roundIdx   int
		failed     bool
		outputHash string
		durMs      *int64
		outBytes   int64
	}
	type cmdEpochKey struct {
		epoch int
		sig   string
	}

	editEpoch := 0
	runsByKey := make(map[cmdEpochKey][]cmdRun)
	allBySig := make(map[string][]cmdRun)
	epochOfRun := make(map[string]int)

	for i := range session.Spans {
		sp := &session.Spans[i]
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}
		if sp.Tool.ToolCategory == ir.ToolWriteEdit {
			editEpoch++
			continue
		}
		if sp.Tool.ToolCategory != ir.ToolShell && sp.Tool.CommandSignature == "" {
			continue
		}
		sig := normalizeCommandSig(sp.Tool.CommandSignature)
		if sig == "" {
			continue
		}
		var outB int64
		if sp.Tool.OutputBytes != nil && *sp.Tool.OutputBytes > 0 {
			outB = *sp.Tool.OutputBytes
		}
		run := cmdRun{
			order:      i,
			spanID:     sp.SpanID,
			dom:        normDomain(sp.ClockDomainID),
			roundIdx:   spanRoundIdx(sp),
			failed:     isFailedTool(sp),
			outputHash: sp.Tool.OutputHash,
			durMs:      sp.DurationMs,
			outBytes:   outB,
		}
		k := cmdEpochKey{epoch: editEpoch, sig: sig}
		runsByKey[k] = append(runsByKey[k], run)
		allBySig[sig] = append(allBySig[sig], run)
		epochOfRun[sp.SpanID] = editEpoch
	}

	type sigFinding struct {
		sig             string
		sev             ir.Severity
		reason          string
		repeatCount     int
		blindFailStreak int
		evSpans         []string
		evRounds        []int
		wastedMs        int64
		hasWastedMs     bool
		wastedBytes     int64
	}
	bestBySig := make(map[string]*sigFinding)

	recordSig := func(sig string, sev ir.Severity, reason string, runs []cmdRun, blindStreak int) {
		sf := bestBySig[sig]
		if sf == nil || severityRank(sev) < severityRank(sf.sev) ||
			(sev == sf.sev && len(runs) > sf.repeatCount) {
			var spans []string
			var rounds []int
			var wMs int64
			hasMs := false
			var wBytes int64
			for idx, r := range runs {
				spans = appendUniqueStr(spans, r.spanID)
				if r.roundIdx >= 0 {
					rounds = appendUniqueInt(rounds, r.roundIdx)
				}
				if idx > 0 {
					if r.durMs != nil && *r.durMs > 0 {
						wMs += *r.durMs
						hasMs = true
					}
					wBytes += r.outBytes
				}
			}
			bestBySig[sig] = &sigFinding{
				sig:             sig,
				sev:             sev,
				reason:          reason,
				repeatCount:     len(runs),
				blindFailStreak: blindStreak,
				evSpans:         spans,
				evRounds:        rounds,
				wastedMs:        wMs,
				hasWastedMs:     hasMs,
				wastedBytes:     wBytes,
			}
		}
	}

	// Evaluate per-editEpoch identical runs.
	for k, runs := range runsByKey {
		if len(runs) < 2 {
			continue
		}
		// Check blind failing retries: >=3 consecutive failing runs with identical non-empty OutputHash.
		maxBlind := 0
		curBlind := 0
		lastHash := ""
		for _, r := range runs {
			if r.failed && r.outputHash != "" {
				if r.outputHash == lastHash {
					curBlind++
				} else {
					curBlind = 1
					lastHash = r.outputHash
				}
				if curBlind > maxBlind {
					maxBlind = curBlind
				}
			} else {
				curBlind = 0
				lastHash = ""
			}
		}

		if maxBlind >= 3 {
			recordSig(k.sig, ir.SeverityCritical, fmt.Sprintf("%d consecutive blind failing retries with identical output hash", maxBlind), runs, maxBlind)
			continue
		}
		if len(runs) >= 5 {
			recordSig(k.sig, ir.SeverityCritical, fmt.Sprintf("%d identical invocations without intervening edits", len(runs)), runs, maxBlind)
			continue
		}
		if len(runs) >= 3 {
			// Warning if >=3 within <=8 rounds (or round indices unavailable).
			within8 := false
			for i := 0; i+2 < len(runs); i++ {
				if runs[i].roundIdx < 0 || runs[i+2].roundIdx < 0 || runs[i+2].roundIdx-runs[i].roundIdx <= 8 {
					within8 = true
					break
				}
			}
			if within8 {
				recordSig(k.sig, ir.SeverityWarning, fmt.Sprintf("%d identical invocations within <=8 rounds without edits", len(runs)), runs, maxBlind)
			}
		}
	}

	// Also check post-compaction identical read-only diagnostic command re-run within <=3 rounds with no edit.
	if len(session.Compactions) > 0 {
		for sig, runs := range allBySig {
			if len(runs) < 2 || reMutatingShell.MatchString(sig) {
				continue
			}
			for _, c := range session.Compactions {
				dom := normDomain(c.ClockDomainID)
				cInfo := cmpInfo[c.ID]
				var beforeRun, afterRun *cmdRun
				for i := range runs {
					r := &runs[i]
					if r.dom != dom {
						continue
					}
					cmp := compareSpanToCompaction(r.order, r.roundIdx, c, cInfo)
					isBefore := cmp < 0
					isAfter := cmp > 0
					if isBefore {
						beforeRun = r
					} else if isAfter && beforeRun != nil && afterRun == nil {
						if epochOfRun[r.spanID] == epochOfRun[beforeRun.spanID] &&
							(r.roundIdx < 0 || r.roundIdx-c.RoundIndex <= 3) {
							afterRun = r
						}
					}
				}
				if beforeRun != nil && afterRun != nil {
					recordSig(sig, ir.SeverityWarning, fmt.Sprintf("read-only command re-run within <=3 rounds after compaction R%d without edits", c.RoundIndex), []cmdRun{*beforeRun, *afterRun}, 0)
					break
				}
			}
		}
	}

	var findings []ir.DiagnosticFinding
	for _, sig := range sortedKeys(bestBySig) {
		sf := bestBySig[sig]
		var waste *ir.WasteEstimate
		if sf.hasWastedMs || sf.wastedBytes > 0 {
			waste = &ir.WasteEstimate{Basis: ir.WasteByteEstimated}
			if sf.hasWastedMs {
				waste.Basis = ir.WasteProviderMeasured
				waste.WastedMs = ir.Int64Ptr(sf.wastedMs)
			}
			if sf.wastedBytes > 0 {
				waste.WastedBytes = ir.Int64Ptr(sf.wastedBytes)
				waste.WastedTokens = ir.Int64Ptr((sf.wastedBytes + 3) / 4)
			}
		}

		shortSig := sig
		if len(shortSig) > 72 {
			shortSig = shortSig[:69] + "..."
		}
		findings = append(findings, ir.DiagnosticFinding{
			ID:       fmt.Sprintf("finding-repeated-cmd-%d", len(findings)+1),
			RuleID:   ir.RuleRepeatedIdenticalCommand,
			Severity: sf.sev,
			Title:    fmt.Sprintf("Repeated identical command (%dx): %s", sf.repeatCount, shortSig),
			Summary:  fmt.Sprintf("Command %q executed %d times (%s)", shortSig, sf.repeatCount, sf.reason),
			Metrics: map[string]any{
				"command_signature": sig,
				"repeat_count":      sf.repeatCount,
				"blind_fail_streak": sf.blindFailStreak,
				"wasted_bytes":      sf.wastedBytes,
			},
			EvidenceRoundIndices: sf.evRounds,
			EvidenceSpanIDs:      sf.evSpans,
			WasteEstimate:        waste,
			RemediationHint:      "Inspect command failure output and modify code or inputs before re-running identical shell commands.",
		})
	}

	status.FindingCount = len(findings)
	return findings, status
}

// -----------------------------------------------------------------------------
// Rule 7: patch_spiral
// -----------------------------------------------------------------------------

func isVerificationCommand(sp *ir.TraceSpan) bool {
	if sp.Tool == nil {
		return false
	}
	if sp.Tool.IsVerificationCmd {
		return true
	}
	if sp.Tool.ToolCategory == ir.ToolShell && sp.Tool.CommandSignature != "" {
		return reVerifyCmd.MatchString(sp.Tool.CommandSignature)
	}
	return false
}

func isGreenVerification(sp *ir.TraceSpan) bool {
	if sp.Tool == nil {
		return false
	}
	if sp.Tool.IsError != nil {
		return !*sp.Tool.IsError && (sp.Tool.ExitCode == nil || *sp.Tool.ExitCode == 0)
	}
	if sp.Tool.ExitCode != nil {
		return *sp.Tool.ExitCode == 0
	}
	return sp.Outcome == ir.OutcomeSucceeded
}

func evalPatchSpiral(
	session *ir.TraceSession,
	spanRoundIdx func(*ir.TraceSpan) int,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RulePatchSpiral,
		Status: ir.RuleStatusRan,
	}

	type fileSpiral struct {
		path                 string
		editsSinceGreen      int
		maxEditsSinceGreen   int
		pendingEditForVerify bool
		editFailCycles       int
		maxEditFailCycles    int
		curSpans             []string
		curRounds            []int
		worstSpans           []string
		worstRounds          []int
	}

	byFile := make(map[string]*fileSpiral)
	totalEdits := 0
	greenVerifications := 0
	var allEditSpans []string
	var allEditRounds []int

	for i := range session.Spans {
		sp := &session.Spans[i]
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}
		rIdx := spanRoundIdx(sp)

		if sp.Tool.ToolCategory == ir.ToolWriteEdit {
			totalEdits++
			allEditSpans = appendUniqueStr(allEditSpans, sp.SpanID)
			if rIdx >= 0 {
				allEditRounds = appendUniqueInt(allEditRounds, rIdx)
			}
			p := canonicalPath(sp.Tool.TargetPath)
			if p == "" {
				continue
			}
			fs := byFile[p]
			if fs == nil {
				fs = &fileSpiral{path: p}
				byFile[p] = fs
			}
			fs.editsSinceGreen++
			fs.pendingEditForVerify = true
			fs.curSpans = appendUniqueStr(fs.curSpans, sp.SpanID)
			if rIdx >= 0 {
				fs.curRounds = appendUniqueInt(fs.curRounds, rIdx)
			}
			if fs.editsSinceGreen > fs.maxEditsSinceGreen {
				fs.maxEditsSinceGreen = fs.editsSinceGreen
				fs.worstSpans = append([]string(nil), fs.curSpans...)
				fs.worstRounds = append([]int(nil), fs.curRounds...)
			}
			continue
		}

		if isVerificationCommand(sp) {
			if isGreenVerification(sp) {
				greenVerifications++
				for _, fs := range byFile {
					fs.editsSinceGreen = 0
					fs.editFailCycles = 0
					fs.pendingEditForVerify = false
					fs.curSpans = nil
					fs.curRounds = nil
				}
			} else if isFailedTool(sp) {
				for _, fs := range byFile {
					if fs.pendingEditForVerify {
						fs.editFailCycles++
						fs.pendingEditForVerify = false
						fs.curSpans = appendUniqueStr(fs.curSpans, sp.SpanID)
						if rIdx >= 0 {
							fs.curRounds = appendUniqueInt(fs.curRounds, rIdx)
						}
						if fs.editFailCycles > fs.maxEditFailCycles {
							fs.maxEditFailCycles = fs.editFailCycles
							if len(fs.curSpans) >= len(fs.worstSpans) {
								fs.worstSpans = append([]string(nil), fs.curSpans...)
								fs.worstRounds = append([]int(nil), fs.curRounds...)
							}
						}
					}
				}
			}
		}
	}

	var findings []ir.DiagnosticFinding
	for _, p := range sortedKeys(byFile) {
		fs := byFile[p]
		var sev ir.Severity
		if fs.maxEditsSinceGreen >= 6 || fs.maxEditFailCycles >= 4 {
			sev = ir.SeverityCritical
		} else if fs.maxEditsSinceGreen >= 4 || fs.maxEditFailCycles >= 3 {
			sev = ir.SeverityWarning
		}
		if sev == "" {
			continue
		}

		findings = append(findings, ir.DiagnosticFinding{
			ID:       fmt.Sprintf("finding-patch-spiral-%d", len(findings)+1),
			RuleID:   ir.RulePatchSpiral,
			Severity: sev,
			Title:    fmt.Sprintf("Patch spiral on %s (%d edits without green verification)", filepath.Base(p), fs.maxEditsSinceGreen),
			Summary:  fmt.Sprintf("%s accumulated %d consecutive edit(s) and %d edit-fail cycle(s) without a passing verification check", p, fs.maxEditsSinceGreen, fs.maxEditFailCycles),
			Metrics: map[string]any{
				"target_path":            p,
				"edits_since_last_green": fs.maxEditsSinceGreen,
				"edit_fail_cycles":       fs.maxEditFailCycles,
				"green_verifications":    greenVerifications,
			},
			EvidenceRoundIndices: fs.worstRounds,
			EvidenceSpanIDs:      fs.worstSpans,
			RemediationHint:      "Pause reactive patching, diagnose root cause from the failing test/compiler output, and run a targeted verification check after each focused fix.",
		})
	}

	// Session-wide fallback warning: >=8 total edits across <=2 files with 0 green verifications.
	if len(findings) == 0 && totalEdits >= 8 && len(byFile) <= 2 && greenVerifications == 0 {
		findings = append(findings, ir.DiagnosticFinding{
			ID:       "finding-patch-spiral-session",
			RuleID:   ir.RulePatchSpiral,
			Severity: ir.SeverityWarning,
			Title:    fmt.Sprintf("Unverified patch churn (%d edits across %d file(s))", totalEdits, len(byFile)),
			Summary:  fmt.Sprintf("%d edits were applied across %d file(s) with zero passing verification runs", totalEdits, len(byFile)),
			Metrics: map[string]any{
				"total_edits":         totalEdits,
				"edited_file_count":   len(byFile),
				"green_verifications": 0,
			},
			EvidenceRoundIndices: allEditRounds,
			EvidenceSpanIDs:      allEditSpans,
			RemediationHint:      "Run unit tests, type checks, or linters between edits to catch regressions early.",
		})
	}

	status.FindingCount = len(findings)
	return findings, status
}

// -----------------------------------------------------------------------------
// Rule 8: retry_storm
// -----------------------------------------------------------------------------

func evalRetryStorm(
	session *ir.TraceSession,
	spanRoundIdx func(*ir.TraceSpan) int,
) ([]ir.DiagnosticFinding, ir.RuleEvaluationStatus) {
	status := ir.RuleEvaluationStatus{
		RuleID: ir.RuleRetryStorm,
		Status: ir.RuleStatusRan,
	}
	if hasGap(session, ir.GapRetryBackoffUnmeasured) {
		status.Status = ir.RuleStatusPartialCoverage
		status.MissingGaps = []ir.CoverageGapCode{ir.GapRetryBackoffUnmeasured}
	}

	var evRounds []int
	var evSpans []string

	// Count round-level retries.
	retryRounds := 0
	curRetryStreak := 0
	maxRetryStreak := 0
	for i := range session.Rounds {
		r := &session.Rounds[i]
		if r.HadRetry {
			retryRounds++
			curRetryStreak++
			if curRetryStreak > maxRetryStreak {
				maxRetryStreak = curRetryStreak
			}
			evRounds = appendUniqueInt(evRounds, r.RoundIndex)
			if r.SpanID != "" {
				evSpans = appendUniqueStr(evSpans, r.SpanID)
			}
		} else {
			curRetryStreak = 0
		}
	}

	// Count provider attempt retries, error events, and consecutive failing tool calls.
	providerRetries := 0
	totalTools := 0
	failedTools := 0
	curFailedToolStreak := 0
	maxFailedToolStreak := 0
	var wastedMs int64
	hasWastedMs := false

	for i := range session.Spans {
		sp := &session.Spans[i]
		rIdx := spanRoundIdx(sp)

		isProviderRetry := false
		switch sp.Kind {
		case ir.SpanProviderAttempt:
			if (sp.AttemptIndex != nil && *sp.AttemptIndex > 1) || sp.Outcome == ir.OutcomeRetried || sp.Outcome == ir.OutcomeFailed {
				isProviderRetry = true
			}
		case ir.SpanErrorEvent:
			isProviderRetry = true
		case ir.SpanModelRound:
			if sp.Outcome == ir.OutcomeRetried || sp.Outcome == ir.OutcomeFailed {
				isProviderRetry = true
			}
		}
		if isProviderRetry {
			providerRetries++
			evSpans = appendUniqueStr(evSpans, sp.SpanID)
			if rIdx >= 0 {
				evRounds = appendUniqueInt(evRounds, rIdx)
			}
			if sp.DurationMs != nil && *sp.DurationMs > 0 {
				wastedMs += *sp.DurationMs
				hasWastedMs = true
			}
		}

		if sp.Kind == ir.SpanToolCall {
			totalTools++
			if isFailedTool(sp) {
				failedTools++
				curFailedToolStreak++
				if curFailedToolStreak > maxFailedToolStreak {
					maxFailedToolStreak = curFailedToolStreak
				}
				evSpans = appendUniqueStr(evSpans, sp.SpanID)
				if rIdx >= 0 {
					evRounds = appendUniqueInt(evRounds, rIdx)
				}
				if sp.DurationMs != nil && *sp.DurationMs > 0 {
					wastedMs += *sp.DurationMs
					hasWastedMs = true
				}
			} else {
				curFailedToolStreak = 0
			}
		}
	}

	totalRounds := len(session.Rounds)
	retryRoundRatio := 0.0
	if totalRounds > 0 {
		retryRoundRatio = float64(retryRounds) / float64(totalRounds)
	}
	failedToolRatio := 0.0
	if totalTools > 0 {
		failedToolRatio = float64(failedTools) / float64(totalTools)
	}

	var sev ir.Severity
	switch {
	case maxRetryStreak >= 4 || providerRetries >= 6 || maxFailedToolStreak >= 6 ||
		(totalRounds >= 5 && retryRoundRatio >= 0.40 && retryRounds >= 3) ||
		(totalTools >= 8 && failedToolRatio >= 0.50 && failedTools >= 5):
		sev = ir.SeverityCritical
	case maxRetryStreak >= 2 || providerRetries >= 3 || maxFailedToolStreak >= 4 ||
		(totalRounds >= 4 && retryRoundRatio >= 0.25 && retryRounds >= 2) ||
		(totalTools >= 6 && failedToolRatio >= 0.35 && failedTools >= 3):
		sev = ir.SeverityWarning
	default:
		return nil, status
	}

	var waste *ir.WasteEstimate
	if hasWastedMs {
		waste = &ir.WasteEstimate{
			Basis:    ir.WasteProviderMeasured,
			WastedMs: ir.Int64Ptr(wastedMs),
		}
	}

	finding := ir.DiagnosticFinding{
		ID:       "finding-retry-storm",
		RuleID:   ir.RuleRetryStorm,
		Severity: sev,
		Title:    fmt.Sprintf("Retry / error storm (%d provider retries, %d/%d failed tools)", providerRetries, failedTools, totalTools),
		Summary:  fmt.Sprintf("Detected %d retry round(s) (max streak %d), %d provider retry/error event(s), and %d/%d failing tool call(s) (max consecutive %d)", retryRounds, maxRetryStreak, providerRetries, failedTools, totalTools, maxFailedToolStreak),
		Metrics: map[string]any{
			"retry_rounds":                 retryRounds,
			"max_consecutive_retry_rounds": maxRetryStreak,
			"retry_round_ratio":            retryRoundRatio,
			"provider_retries":             providerRetries,
			"failed_tools":                 failedTools,
			"total_tools":                  totalTools,
			"max_consecutive_failed_tools": maxFailedToolStreak,
			"failed_tool_ratio":            failedToolRatio,
		},
		EvidenceRoundIndices: evRounds,
		EvidenceSpanIDs:      evSpans,
		WasteEstimate:        waste,
		RemediationHint:      "Inspect rate limits, transient API/tool errors, or broken arguments causing repeated failures before continuing execution.",
	}

	status.FindingCount = 1
	return []ir.DiagnosticFinding{finding}, status
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

func maxSeverity(a, b ir.Severity) ir.Severity {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if severityRank(b) < severityRank(a) {
		return b
	}
	return a
}

func appendUniqueStr(s []string, v string) []string {
	if v == "" {
		return s
	}
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func appendUniqueInt(s []int, v int) []int {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func nonNegSlice(v int) []int {
	if v < 0 {
		return nil
	}
	return []int{v}
}

func cloneFloat64(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
