package tokens

import (
	"math"
	"testing"

	"agent-xray/internal/ir"
)

func assertInt64Ptr(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s: got %d, want %d", name, *got, want)
	}
}

func assertNilInt64(t *testing.T, name string, got *int64) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s: got %d, want nil", name, *got)
	}
}

func TestNormalizeOpenAIInclusive(t *testing.T) {
	lanes, conflicted := NormalizeOpenAIInclusive(
		ir.Int64Ptr(10000),
		ir.Int64Ptr(7500),
		nil,
		ir.Int64Ptr(1200),
		ir.Int64Ptr(400),
	)
	if conflicted {
		t.Fatalf("unexpected conflict")
	}
	if lanes.Basis != ir.UsageProviderExact {
		t.Fatalf("got basis %q, want provider_exact", lanes.Basis)
	}
	assertInt64Ptr(t, "FreshInput", lanes.FreshInputTokens, 2500)
	assertInt64Ptr(t, "CacheRead", lanes.CacheReadTokens, 7500)
	assertNilInt64(t, "CacheCreation", lanes.CacheCreationTokens)
	assertInt64Ptr(t, "MeasuredInput", lanes.MeasuredInputTokens, 10000)
	assertInt64Ptr(t, "Output", lanes.OutputTokens, 800)
	assertInt64Ptr(t, "Reasoning", lanes.ReasoningTokens, 400)

	occ, occBasis := ContextOccupancy(lanes)
	assertInt64Ptr(t, "ContextOccupancy", occ, 10000)
	if occBasis != ir.OccupancyProviderMeasured {
		t.Fatalf("got occBasis %q, want provider_measured", occBasis)
	}

	rate := ComputeCacheHitRate(lanes)
	if rate == nil || math.Abs(*rate-0.75) > 1e-9 {
		t.Fatalf("got cache hit rate %v, want 0.75", rate)
	}
}

func TestNormalizeOpenAIInclusiveConflicts(t *testing.T) {
	cases := []struct {
		name                           string
		in, cached, write, out, reason *int64
	}{
		{"cached > input", ir.Int64Ptr(100), ir.Int64Ptr(101), nil, ir.Int64Ptr(50), nil},
		{"reasoning > output", ir.Int64Ptr(100), ir.Int64Ptr(50), nil, ir.Int64Ptr(40), ir.Int64Ptr(41)},
		{"negative input", ir.Int64Ptr(-1), ir.Int64Ptr(0), nil, ir.Int64Ptr(10), nil},
		{"negative cacheWrite", ir.Int64Ptr(100), ir.Int64Ptr(50), ir.Int64Ptr(-5), ir.Int64Ptr(10), nil},
		{"negative reasoning", ir.Int64Ptr(100), ir.Int64Ptr(50), nil, ir.Int64Ptr(10), ir.Int64Ptr(-2)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lanes, conflicted := NormalizeOpenAIInclusive(tc.in, tc.cached, tc.write, tc.out, tc.reason)
			if !conflicted {
				t.Fatalf("expected conflict=true")
			}
			if lanes.Basis != ir.UsageUnavailable {
				t.Fatalf("expected Basis=unavailable, got %q", lanes.Basis)
			}
			assertNilInt64(t, "FreshInput", lanes.FreshInputTokens)
			assertNilInt64(t, "CacheRead", lanes.CacheReadTokens)
			assertNilInt64(t, "CacheCreation", lanes.CacheCreationTokens)
			assertNilInt64(t, "Output", lanes.OutputTokens)
			assertNilInt64(t, "Reasoning", lanes.ReasoningTokens)
			assertNilInt64(t, "MeasuredInput", lanes.MeasuredInputTokens)
		})
	}
}

func TestNormalizeDisjoint(t *testing.T) {
	in := int64(1000)
	cr := int64(8000)
	cw := int64(1000)
	out := int64(500)
	lanes := NormalizeDisjoint(&in, &cr, &cw, &out, nil, ir.UsageProviderExact)
	in = 99999 // verify defensive copy
	assertInt64Ptr(t, "FreshInput", lanes.FreshInputTokens, 1000)
	occ, basis := ContextOccupancy(lanes)
	assertInt64Ptr(t, "ContextOccupancy", occ, 10000)
	if basis != ir.OccupancyProviderMeasured {
		t.Fatalf("got basis %q", basis)
	}
	rate := ComputeCacheHitRate(lanes)
	if rate == nil || math.Abs(*rate-0.80) > 1e-9 {
		t.Fatalf("got rate %v, want 0.80", rate)
	}

	neg := NormalizeDisjoint(ir.Int64Ptr(-10), &cr, &cw, &out, nil, ir.UsageProviderExact)
	if neg.Basis != ir.UsageUnavailable || neg.FreshInputTokens != nil {
		t.Fatalf("expected negative disjoint input to return unavailable nil lanes, got %+v", neg)
	}
}

func TestNormalizeAntigravityExclusive(t *testing.T) {
	lanes := NormalizeAntigravityExclusive(ir.Int64Ptr(2000), ir.Int64Ptr(18000), ir.Int64Ptr(600))
	if lanes.Basis != ir.UsageProviderPartial {
		t.Fatalf("got basis %q, want provider_partial", lanes.Basis)
	}
	assertInt64Ptr(t, "FreshInput", lanes.FreshInputTokens, 2000)
	assertInt64Ptr(t, "CacheRead", lanes.CacheReadTokens, 18000)
	assertInt64Ptr(t, "MeasuredInput", lanes.MeasuredInputTokens, 20000)
	assertNilInt64(t, "CacheCreation", lanes.CacheCreationTokens)
	assertNilInt64(t, "Reasoning", lanes.ReasoningTokens)
	assertInt64Ptr(t, "Output", lanes.OutputTokens, 600)

	occ, basis := ContextOccupancy(lanes)
	assertInt64Ptr(t, "ContextOccupancy", occ, 20000)
	if basis != ir.OccupancyProviderMeasured {
		t.Fatalf("got basis %q", basis)
	}
	rate := ComputeCacheHitRate(lanes)
	if rate == nil || math.Abs(*rate-0.90) > 1e-9 {
		t.Fatalf("got rate %v, want 0.90", rate)
	}
}

func TestComputeCacheHitRateEpistemicInvariants(t *testing.T) {
	// Measured zero hit over positive inclusive input => 0.0 (not nil!).
	zeroHit := NormalizeDisjoint(ir.Int64Ptr(5000), ir.Int64Ptr(0), ir.Int64Ptr(0), ir.Int64Ptr(100), nil, ir.UsageProviderExact)
	r := ComputeCacheHitRate(zeroHit)
	if r == nil || *r != 0.0 {
		t.Fatalf("expected exact 0.0 on measured zero cache hit over positive input, got %v", r)
	}

	// Zero inclusive input => nil (never 0% or NaN!).
	zeroDenom := NormalizeDisjoint(ir.Int64Ptr(0), ir.Int64Ptr(0), ir.Int64Ptr(0), ir.Int64Ptr(0), nil, ir.UsageProviderExact)
	if got := ComputeCacheHitRate(zeroDenom); got != nil {
		t.Fatalf("expected nil on zero inclusive input, got %v", *got)
	}

	// RuntimeEstimated => nil.
	est := NormalizeDisjoint(ir.Int64Ptr(1000), ir.Int64Ptr(4000), ir.Int64Ptr(0), ir.Int64Ptr(200), nil, ir.UsageRuntimeEstimated)
	if got := ComputeCacheHitRate(est); got != nil {
		t.Fatalf("expected nil for runtime_estimated, got %v", *got)
	}

	// Unavailable => nil.
	unavail := ir.TokenLanes{Basis: ir.UsageUnavailable, CacheReadTokens: ir.Int64Ptr(0)}
	if got := ComputeCacheHitRate(unavail); got != nil {
		t.Fatalf("expected nil for unavailable, got %v", *got)
	}

	// Partial Astra Kimi (only CacheRead known, Fresh & CacheCreation & MeasuredInput nil) => nil.
	kimiPartial := ir.TokenLanes{Basis: ir.UsageProviderPartial, CacheReadTokens: ir.Int64Ptr(12000)}
	if got := ComputeCacheHitRate(kimiPartial); got != nil {
		t.Fatalf("expected nil when denominator missing, got %v", *got)
	}
	if occ, b := ContextOccupancy(kimiPartial); occ != nil || b != ir.OccupancyUnavailable {
		t.Fatalf("expected nil/unavailable occupancy for partial Kimi lanes, got %v/%q", occ, b)
	}
}

func TestComputeTotalsLowerBoundsAndSweepLineOverlap(t *testing.T) {
	rounds := []ir.TraceRound{
		{
			RoundIndex: 0,
			Usage:      NormalizeDisjoint(ir.Int64Ptr(1000), ir.Int64Ptr(9000), ir.Int64Ptr(0), ir.Int64Ptr(500), nil, ir.UsageProviderExact),
		},
		{
			// Partial round: FreshInput missing, CacheRead present, runtime_estimated occupancy preserved.
			RoundIndex:             1,
			Usage:                  ir.TokenLanes{Basis: ir.UsageProviderPartial, CacheReadTokens: ir.Int64Ptr(5000), OutputTokens: ir.Int64Ptr(300)},
			ContextOccupancyTokens: ir.Int64Ptr(45000),
			ContextOccupancyBasis:  ir.OccupancyRuntimeEstimated,
		},
		{
			// RuntimeEstimated usage must NEVER enter billed totals!
			RoundIndex: 2,
			Usage:      NormalizeDisjoint(ir.Int64Ptr(99999), ir.Int64Ptr(99999), ir.Int64Ptr(0), ir.Int64Ptr(99999), nil, ir.UsageRuntimeEstimated),
		},
	}

	spans := []ir.TraceSpan{
		// Container spans (excluded from work ms and overlap).
		{SpanID: "sess", ClockDomainID: "root", Kind: ir.SpanSession, StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(5000), DurationMs: ir.Int64Ptr(5000)},
		{SpanID: "turn1", ParentSpanID: "sess", ClockDomainID: "root", Kind: ir.SpanTurn, StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(4000), DurationMs: ir.Int64Ptr(4000)},
		{SpanID: "batch1", ParentSpanID: "turn1", ClockDomainID: "root", Kind: ir.SpanToolBatch, StartOffsetMs: ir.Int64Ptr(1000), EndOffsetMs: ir.Int64Ptr(3000), DurationMs: ir.Int64Ptr(2000)},
		// Wait span (excluded from work ms and overlap).
		{SpanID: "wait1", ParentSpanID: "turn1", ClockDomainID: "root", Kind: ir.SpanWait, StartOffsetMs: ir.Int64Ptr(1000), EndOffsetMs: ir.Int64Ptr(3000), DurationMs: ir.Int64Ptr(2000)},
		// Model round [0, 1000) + nested thinking [100, 500) (thinking must not inflate overlap to 2!).
		{SpanID: "mr1", ParentSpanID: "turn1", ClockDomainID: "root", Kind: ir.SpanModelRound, StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(1000), DurationMs: ir.Int64Ptr(1000)},
		{SpanID: "th1", ParentSpanID: "mr1", ClockDomainID: "root", Kind: ir.SpanThinking, StartOffsetMs: ir.Int64Ptr(100), EndOffsetMs: ir.Int64Ptr(500), DurationMs: ir.Int64Ptr(400)},
		// Two parallel tool calls starting right at 1000 (back-to-back with mr1: [0,1000) & [1000,2500) must NOT count mr1+tc1+tc2=3; should be 2!).
		{SpanID: "tc1", ParentSpanID: "batch1", ClockDomainID: "root", Kind: ir.SpanToolCall, StartOffsetMs: ir.Int64Ptr(1000), EndOffsetMs: ir.Int64Ptr(2500), DurationMs: ir.Int64Ptr(1500), Tool: &ir.ToolSpanDetail{OutputBytes: ir.Int64Ptr(2048)}},
		{SpanID: "tc2", ParentSpanID: "batch1", ClockDomainID: "root", Kind: ir.SpanToolCall, StartOffsetMs: ir.Int64Ptr(1000), EndOffsetMs: ir.Int64Ptr(2000), DurationMs: ir.Int64Ptr(1000), Tool: &ir.ToolSpanDetail{OutputBytes: ir.Int64Ptr(4096)}},
		// Separate subagent clock domain with unmeasured durations => nil peak overlap.
		{SpanID: "sub1", ClockDomainID: "child:sub1", Kind: ir.SpanToolCall, Tool: &ir.ToolSpanDetail{OutputBytes: ir.Int64Ptr(100)}},
	}

	tot := ComputeTotals(rounds, spans)

	// FreshInput reported on 1/3 rounds => lower bound!
	assertInt64Ptr(t, "FreshInput.Sum", tot.BilledUsage.FreshInput.Sum, 1000)
	if tot.BilledUsage.FreshInput.Reported != 1 || tot.BilledUsage.FreshInput.Observed != 3 || !tot.BilledUsage.FreshInput.IsLowerBound {
		t.Fatalf("unexpected FreshInput subtotal: %+v", tot.BilledUsage.FreshInput)
	}
	// CacheRead reported on 2/3 rounds (9000 + 5000 = 14000), round 2 runtime_estimated excluded!
	assertInt64Ptr(t, "CacheRead.Sum", tot.BilledUsage.CacheRead.Sum, 14000)
	if tot.BilledUsage.CacheRead.Reported != 2 || !tot.BilledUsage.CacheRead.IsLowerBound {
		t.Fatalf("unexpected CacheRead subtotal: %+v", tot.BilledUsage.CacheRead)
	}
	// Reasoning reported on 0/3 => nil, not lower bound.
	assertNilInt64(t, "Reasoning.Sum", tot.BilledUsage.Reasoning.Sum)
	if tot.BilledUsage.Reasoning.IsLowerBound {
		t.Fatalf("unreported lane must not be lower bound")
	}

	// OverallCacheHitRate: only round 0 qualifies (9000 / 10000 = 0.90).
	if tot.OverallCacheHitRate == nil || math.Abs(*tot.OverallCacheHitRate-0.90) > 1e-9 {
		t.Fatalf("got OverallCacheHitRate %v, want 0.90", tot.OverallCacheHitRate)
	}

	// PeakContextTokens: round 2 runtime_estimated has 199,998 occupancy via ContextOccupancy fallback.
	assertInt64Ptr(t, "PeakContextTokens", tot.PeakContextTokens, 199998)
	if tot.PeakContextBasis != ir.OccupancyRuntimeEstimated {
		t.Fatalf("got PeakContextBasis %q, want runtime_estimated", tot.PeakContextBasis)
	}

	// SummedWorkMs = mr1(1000) + tc1(1500) + tc2(1000) = 3500 (excludes containers, wait, nested thinking).
	assertInt64Ptr(t, "SummedWorkMs", tot.SummedWorkMs, 3500)

	// Peak overlap: root=2, child:sub1=nil.
	if tot.PeakOverlapPerDomain["root"] == nil || *tot.PeakOverlapPerDomain["root"] != 2 {
		t.Fatalf("got root overlap %v, want 2", tot.PeakOverlapPerDomain["root"])
	}
	if tot.PeakOverlapPerDomain["child:sub1"] != nil {
		t.Fatalf("expected child:sub1 overlap nil when unmeasured, got %d", *tot.PeakOverlapPerDomain["child:sub1"])
	}

	// Total tool output bytes = 2048 + 4096 + 100 = 6244.
	if tot.TotalToolOutputBytes != 6244 {
		t.Fatalf("got TotalToolOutputBytes %d, want 6244", tot.TotalToolOutputBytes)
	}
}
