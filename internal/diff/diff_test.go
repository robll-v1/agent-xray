package diff

import (
	"math"
	"testing"

	"agent-xray/internal/diagnostics"
	"agent-xray/internal/ir"
	"agent-xray/internal/tokens"
)

func findMetric(t *testing.T, report *ir.SessionDiffReport, key string) ir.DiffMetricRow {
	t.Helper()
	for _, m := range report.Metrics {
		if m.Key == key {
			return m
		}
	}
	t.Fatalf("metric %q not found in diff report", key)
	return ir.DiffMetricRow{}
}

func TestCompareCrossAgentEpistemicComparability(t *testing.T) {
	// Session A: Codex with exact billed tokens.
	codexSess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:             "codex-a",
			Agent:          ir.AgentCodex,
			WallDurationMs: ir.Int64Ptr(20_000),
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex:    0,
				ClockDomainID: "root",
				Usage:         tokens.NormalizeDisjoint(ir.Int64Ptr(2000), ir.Int64Ptr(8000), ir.Int64Ptr(0), ir.Int64Ptr(500), nil, ir.UsageProviderExact),
			},
			{
				RoundIndex:    1,
				ClockDomainID: "root",
				Usage:         tokens.NormalizeDisjoint(ir.Int64Ptr(3000), ir.Int64Ptr(12000), ir.Int64Ptr(0), ir.Int64Ptr(700), nil, ir.UsageProviderExact),
			},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "a1", ClockDomainID: "root", Kind: ir.SpanToolCall, DurationMs: ir.Int64Ptr(500), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/shared.go", OutputBytes: ir.Int64Ptr(4000)}},
			{SpanID: "a2", ClockDomainID: "root", Kind: ir.SpanToolCall, DurationMs: ir.Int64Ptr(600), Tool: &ir.ToolSpanDetail{ToolName: "Edit", ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/shared.go"}},
			{SpanID: "a3", ClockDomainID: "root", Kind: ir.SpanToolCall, DurationMs: ir.Int64Ptr(200), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/only_a.go", OutputBytes: ir.Int64Ptr(1000)}},
		},
	}
	diagnostics.Analyze(codexSess)

	// Session B: Kiro with nil billed tokens, runtime_estimated occupancy, and coverage gaps.
	kiroSess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:             "kiro-b",
			Agent:          ir.AgentKiro,
			WallDurationMs: ir.Int64Ptr(15_000),
		},
		CoverageGaps: []ir.CoverageGap{
			{Code: ir.GapTokenUsageUnreported, Scope: ir.GapScopeSession, Reason: "Kiro Format A 0 tokens"},
			{Code: ir.GapCacheLanesUnreported, Scope: ir.GapScopeSession, Reason: "no cache lanes"},
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex:             0,
				ClockDomainID:          "root",
				Usage:                  ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens: ir.Int64Ptr(18_000),
				ContextOccupancyBasis:  ir.OccupancyRuntimeEstimated,
			},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "b1", ClockDomainID: "root", Kind: ir.SpanToolCall, Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/shared.go", OutputBytes: ir.Int64Ptr(4000)}},
			{SpanID: "b2", ClockDomainID: "root", Kind: ir.SpanToolCall, Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolName: "Shell", ToolCategory: ir.ToolShell, CommandSignature: "go test", IsError: ir.BoolPtr(true), OutputBytes: ir.Int64Ptr(500)}},
		},
	}
	diagnostics.Analyze(kiroSess)

	rep := Compare(codexSess, kiroSess, "progress")

	// Wall duration: both measured => exact (-25%).
	wall := findMetric(t, rep, "wall_duration_ms")
	if wall.Comparability != ir.ComparabilityExact || wall.Delta == nil || *wall.Delta != -5000 {
		t.Fatalf("unexpected wall metric: %+v", wall)
	}
	if wall.DeltaPct == nil || math.Abs(*wall.DeltaPct-(-25.0)) > 1e-6 {
		t.Fatalf("unexpected wall DeltaPct: %v", wall.DeltaPct)
	}

	// Fresh input & cache hit rate: nil on Kiro => MUST be incomparable_gap, NEVER -100% or NaN!
	for _, key := range []string{"fresh_input_tokens", "cache_read_tokens", "cache_hit_rate", "cache_breaks"} {
		m := findMetric(t, rep, key)
		if m.Comparability != ir.ComparabilityIncomparableGap {
			t.Errorf("%s: got comparability %q, want incomparable_gap", key, m.Comparability)
		}
		if m.Delta != nil || m.DeltaPct != nil {
			t.Errorf("%s: expected nil Delta/DeltaPct on gap, got delta=%v pct=%v", key, m.Delta, m.DeltaPct)
		}
	}

	// Peak context: Codex is provider_measured, Kiro is runtime_estimated => lower_bound!
	peak := findMetric(t, rep, "peak_context_tokens")
	if peak.Comparability != ir.ComparabilityLowerBound {
		t.Fatalf("expected lower_bound comparability when comparing measured vs estimated peak context, got %+v", peak)
	}

	// Ensure ZERO NaN / Inf across all metrics.
	for _, m := range rep.Metrics {
		for _, p := range []*float64{m.ValueA, m.ValueB, m.Delta, m.DeltaPct} {
			if p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0)) {
				t.Fatalf("metric %q contains NaN/Inf: %+v", m.Key, m)
			}
		}
	}

	// ECG alignments both populated.
	if len(rep.ECGNormalized) != 2 {
		t.Fatalf("expected 2 normalized ECG points, got %d", len(rep.ECGNormalized))
	}
	if len(rep.ECGByRound) != 2 {
		t.Fatalf("expected 2 by-round ECG points, got %d", len(rep.ECGByRound))
	}
	if rep.ECGByRound[1].OccupancyB != nil || rep.ECGByRound[1].BasisB != ir.OccupancyUnavailable {
		t.Fatalf("expected round 1 OccupancyB nil/unavailable, got %+v", rep.ECGByRound[1])
	}

	// File touches: shared.go must sort first with InBoth=true.
	if len(rep.FileTouches) < 2 || rep.FileTouches[0].Path != "/repo/shared.go" || !rep.FileTouches[0].InBoth {
		t.Fatalf("unexpected FileTouches ordering: %+v", rep.FileTouches)
	}

	// Tool category deltas include read, write_edit, shell.
	if len(rep.ToolCategoryDeltas) != 3 {
		t.Fatalf("expected 3 tool categories, got %+v", rep.ToolCategoryDeltas)
	}

	// Coverage gaps diff.
	if len(rep.OnlyBGaps) == 0 {
		t.Fatalf("expected Kiro-only coverage gaps in OnlyBGaps")
	}
}

func TestCompareZeroBaselineNoInfOrNaN(t *testing.T) {
	a := &ir.TraceSession{TraceSessionSummary: ir.TraceSessionSummary{ID: "a"}}
	b := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "b"},
		Spans: []ir.TraceSpan{
			{SpanID: "s1", Kind: ir.SpanToolCall, Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolShell, OutputBytes: ir.Int64Ptr(1024)}},
		},
	}
	rep := Compare(a, b, "round")
	tc := findMetric(t, rep, "tool_calls")
	if tc.Delta == nil || *tc.Delta != 1 {
		t.Fatalf("expected tool_calls delta 1, got %+v", tc)
	}
	if tc.DeltaPct != nil {
		t.Fatalf("expected nil DeltaPct when baseline is 0 and delta is non-zero (no +Inf), got %v", *tc.DeltaPct)
	}
}
