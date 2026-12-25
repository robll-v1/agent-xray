package diagnostics

import (
	"reflect"
	"slices"
	"testing"

	"agent-xray/internal/ir"
	"agent-xray/internal/tokens"
)

func findRuleStatus(t *testing.T, s *ir.TraceSession, id ir.DiagnosticRuleID) ir.RuleEvaluationStatus {
	t.Helper()
	for _, st := range s.RuleStatuses {
		if st.RuleID == id {
			return st
		}
	}
	t.Fatalf("missing RuleEvaluationStatus for %q", id)
	return ir.RuleEvaluationStatus{}
}

func findFindingsByRule(s *ir.TraceSession, id ir.DiagnosticRuleID) []ir.DiagnosticFinding {
	var out []ir.DiagnosticFinding
	for _, f := range s.Findings {
		if f.RuleID == id {
			out = append(out, f)
		}
	}
	return out
}

func makeMeasuredRound(idx int, dom, model string, fresh, cacheRead, cacheWrite, out int64, startMs, durMs int64) ir.TraceRound {
	return ir.TraceRound{
		RoundIndex:               idx,
		ClockDomainID:            dom,
		SpanID:                   "mr-" + string(rune('a'+idx%26)) + "-" + string(rune('0'+idx%10)),
		Model:                    model,
		StartOffsetMs:            ir.Int64Ptr(startMs),
		DurationMs:               ir.Int64Ptr(durMs),
		Usage:                    tokens.NormalizeDisjoint(ir.Int64Ptr(fresh), ir.Int64Ptr(cacheRead), ir.Int64Ptr(cacheWrite), ir.Int64Ptr(out), nil, ir.UsageProviderExact),
		ContextWindowLimitTokens: ir.Int64Ptr(200_000),
	}
}

func TestAnalyzeIdempotentAndKiroRuntimeEstimatedPreserved(t *testing.T) {
	// Kiro Format A: billed token lanes are nil (unavailable), runtime_estimated occupancy present.
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:        "kiro-1",
			Agent:     ir.AgentKiro,
			Integrity: ir.IntegrityConsistent,
		},
		CoverageGaps: []ir.CoverageGap{
			{Code: ir.GapTokenUsageUnreported, Scope: ir.GapScopeSession, Reason: "Kiro Format A hardcodes 0"},
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex:             0,
				ClockDomainID:          "root",
				SpanID:                 "r0",
				Usage:                  ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens: ir.Int64Ptr(90_000),
				ContextOccupancyBasis:  ir.OccupancyRuntimeEstimated,
			},
			{
				RoundIndex:             1,
				ClockDomainID:          "root",
				SpanID:                 "r1",
				Usage:                  ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens: ir.Int64Ptr(40_000), // 50K drop (55.6%) -> implicit compaction!
				ContextOccupancyBasis:  ir.OccupancyRuntimeEstimated,
			},
		},
	}

	Analyze(sess)

	// Runtime-estimated occupancy MUST be preserved and NEVER added to billed totals.
	if sess.Rounds[0].ContextOccupancyTokens == nil || *sess.Rounds[0].ContextOccupancyTokens != 90_000 {
		t.Fatalf("expected Kiro runtime_estimated occupancy preserved, got %v", sess.Rounds[0].ContextOccupancyTokens)
	}
	if sess.Rounds[0].ContextOccupancyBasis != ir.OccupancyRuntimeEstimated {
		t.Fatalf("expected OccupancyRuntimeEstimated, got %q", sess.Rounds[0].ContextOccupancyBasis)
	}
	if sess.Totals.BilledUsage.FreshInput.Sum != nil || sess.Totals.BilledUsage.CacheRead.Sum != nil {
		t.Fatalf("billed totals must remain nil for Kiro unavailable usage: %+v", sess.Totals.BilledUsage)
	}
	if sess.Totals.OverallCacheHitRate != nil {
		t.Fatalf("expected nil cache hit rate for Kiro, got %v", *sess.Totals.OverallCacheHitRate)
	}
	if len(sess.Compactions) != 1 || sess.Compactions[0].Source != ir.CompactionInferred {
		t.Fatalf("expected 1 inferred compaction on Kiro occupancy cliff, got %+v", sess.Compactions)
	}
	// Cache break rule MUST be skipped_coverage_gap (not ran with 0 issues).
	cbStatus := findRuleStatus(t, sess, ir.RuleCacheBreakCascade)
	if cbStatus.Status != ir.RuleStatusSkippedCoverageGap {
		t.Fatalf("expected cache_break_cascade skipped_coverage_gap, got %+v", cbStatus)
	}

	// Snapshot and re-run Analyze to prove strict idempotency.
	snapCompactions := append([]ir.CompactionMarker(nil), sess.Compactions...)
	snapFindings := append([]ir.DiagnosticFinding(nil), sess.Findings...)
	snapStatuses := append([]ir.RuleEvaluationStatus(nil), sess.RuleStatuses...)
	snapGaps := append([]ir.CoverageGap(nil), sess.CoverageGaps...)

	Analyze(sess)

	if !reflect.DeepEqual(sess.Compactions, snapCompactions) {
		t.Fatalf("compactions not idempotent:\n1: %+v\n2: %+v", snapCompactions, sess.Compactions)
	}
	if !reflect.DeepEqual(sess.Findings, snapFindings) {
		t.Fatalf("findings not idempotent")
	}
	if !reflect.DeepEqual(sess.RuleStatuses, snapStatuses) {
		t.Fatalf("rule statuses not idempotent")
	}
	if !reflect.DeepEqual(sess.CoverageGaps, snapGaps) {
		t.Fatalf("coverage gaps duplicated on re-run: %+v", sess.CoverageGaps)
	}
}

func TestRule1CompactionThrashing1790AndRefillBlame(t *testing.T) {
	// Simulate #1790 compaction thrash:
	// R0: 150K -> R1: 90K (inferred drop 60K) -> tool dumps 200 KiB (~51.2K est tok >= 70% of 60K!) ->
	// R2: 145K -> R3: 130K (native shallow compaction: 15K drop = 10.3% < 15%) -> R4: 80K (inferred drop 50K).
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "thrash-1790", Agent: ir.AgentCodex},
		Rounds: []ir.TraceRound{
			makeMeasuredRound(0, "root", "gpt-5", 10_000, 140_000, 0, 500, 0, 1000),
			makeMeasuredRound(1, "root", "gpt-5", 10_000, 80_000, 0, 500, 2000, 1000),
			makeMeasuredRound(2, "root", "gpt-5", 65_000, 80_000, 0, 500, 4000, 1000),
			makeMeasuredRound(3, "root", "gpt-5", 10_000, 120_000, 0, 500, 6000, 1000),
			makeMeasuredRound(4, "root", "gpt-5", 10_000, 70_000, 0, 500, 8000, 1000),
		},
		Compactions: []ir.CompactionMarker{
			{
				ID:            "cmp-native-3",
				RoundIndex:    3,
				ClockDomainID: "root",
				SpanID:        "sp-cmp-3",
				Source:        ir.CompactionNative,
				Confidence:    ir.ConfidenceExact,
				TriggerReason: "context_limit",
			},
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:        "tc-refill-culprit",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				RoundIndex:    ir.IntPtr(1),
				Tool: &ir.ToolSpanDetail{
					ToolName:     "bash",
					ToolCategory: ir.ToolShell,
					OutputBytes:  ir.Int64Ptr(200 * 1024), // ~51.2K est tok >= 70% of 60K drop
				},
			},
			{
				SpanID:        "sp-cmp-3",
				ClockDomainID: "root",
				Kind:          ir.SpanCompaction,
				RoundIndex:    ir.IntPtr(3),
			},
		},
	}

	Analyze(sess)

	if len(sess.Compactions) != 3 {
		t.Fatalf("expected 3 compactions (R1 inferred, R3 native shallow, R4 inferred), got %d: %+v", len(sess.Compactions), sess.Compactions)
	}
	fList := findFindingsByRule(sess, ir.RuleCompactionThrashing)
	if len(fList) != 1 {
		t.Fatalf("expected 1 compaction_thrashing finding, got %d", len(fList))
	}
	f := fList[0]
	if f.Severity != ir.SeverityCritical {
		t.Fatalf("expected critical severity, got %q", f.Severity)
	}
	if !slices.Contains(f.EvidenceSpanIDs, "tc-refill-culprit") {
		t.Fatalf("expected refill-blamed tool span in EvidenceSpanIDs, got %v", f.EvidenceSpanIDs)
	}
	if sess.HeadlineHealth != ir.HealthCritical {
		t.Fatalf("expected HeadlineHealth critical, got %q", sess.HeadlineHealth)
	}
}

func TestRule2CacheBreakAttributionAndReplacementGuard(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "cb-test", Agent: ir.AgentClaudeCode},
		ClockDomains: []ir.ClockDomain{
			{ClockDomainID: "root", Kind: ir.ClockDomainRoot},
			{ClockDomainID: "epoch:2", Kind: ir.ClockDomainRestartedEpoch},
		},
		Rounds: []ir.TraceRound{
			// R0: baseline 60K cache read, 65K total occupancy.
			makeMeasuredRound(0, "root", "claude-sonnet", 5_000, 60_000, 0, 300, 0, 1000),
			// R1: NATURAL PROMPT SHRINK (cache read 60K -> 10K, fresh=2K, total=12K < 70% of 65K and uncached 2K < 50% of 50K drop).
			// MUST NOT trigger a cache break!
			makeMeasuredRound(1, "root", "claude-sonnet", 2_000, 10_000, 0, 300, 5000, 1000),
			// R2: rebuild cache to 60K.
			makeMeasuredRound(2, "root", "claude-sonnet", 5_000, 60_000, 0, 300, 10_000, 1000),
			// R3: MODEL SWITCH drops cache read 60K -> 5K with 60K cache_creation replacement.
			makeMeasuredRound(3, "root", "claude-opus", 5_000, 5_000, 55_000, 300, 15_000, 1000),
			// R4: rebuild cache to 65K.
			makeMeasuredRound(4, "root", "claude-opus", 2_000, 65_000, 0, 300, 20_000, 1000),
			// R5: IDLE TTL GAP (gap = 400_000ms >= 300_000ms) drops cache 65K -> 5K with 62K replacement.
			makeMeasuredRound(5, "root", "claude-opus", 12_000, 5_000, 50_000, 300, 425_000, 1000),
			// R6: rebuild cache to 65K.
			makeMeasuredRound(6, "root", "claude-opus", 2_000, 65_000, 0, 300, 430_000, 1000),
			// R7: SESSION RESTART (restarted_epoch domain change).
			makeMeasuredRound(7, "epoch:2", "claude-opus", 60_000, 5_000, 0, 300, 0, 1000),
			// R8: rebuild cache to 65K in epoch:2.
			makeMeasuredRound(8, "epoch:2", "claude-opus", 2_000, 65_000, 0, 300, 5_000, 1000),
			// R9: UNVERIFIED MUTATION (same model, same domain, short gap, no compaction).
			makeMeasuredRound(9, "epoch:2", "claude-opus", 55_000, 10_000, 0, 300, 10_000, 1000),
		},
	}

	Analyze(sess)

	// Should have 4 breaks (R3, R5, R7, R9) and NO break at R1 (natural shrink excluded!).
	if len(sess.CacheBreaks) != 4 {
		t.Fatalf("expected 4 cache breaks (excluding R1 shrink), got %d: %+v", len(sess.CacheBreaks), sess.CacheBreaks)
	}
	wantCauses := map[int]ir.CacheBreakCause{
		3: ir.CacheBreakModelSwitch,
		5: ir.CacheBreakIdleTTLGap,
		7: ir.CacheBreakSessionRestart,
		9: ir.CacheBreakToolOrPromptMutation,
	}
	for _, cb := range sess.CacheBreaks {
		if want, ok := wantCauses[cb.RoundIndex]; !ok || cb.AttributedCause != want {
			t.Errorf("round %d: got cause %q, want %q", cb.RoundIndex, cb.AttributedCause, want)
		}
	}

	fList := findFindingsByRule(sess, ir.RuleCacheBreakCascade)
	if len(fList) != 1 || fList[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical cache_break_cascade finding, got %+v", fList)
	}
}

func TestRule3LargeToolOutputAssassin(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "assassin-1", Agent: ir.AgentAstra},
		Rounds: []ir.TraceRound{
			makeMeasuredRound(0, "root", "m", 10_000, 40_000, 0, 200, 0, 500),
			makeMeasuredRound(1, "root", "m", 10_000, 40_000, 0, 200, 1000, 500),
			makeMeasuredRound(2, "root", "m", 5_000, 10_000, 0, 200, 2000, 500), // compaction!
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:        "tc-pre-cmp",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				RoundIndex:    ir.IntPtr(1),
				Tool: &ir.ToolSpanDetail{
					ToolName:     "run_command",
					ToolCategory: ir.ToolShell,
					OutputBytes:  ir.Int64Ptr(26 * 1024), // >= 24 KiB within <=2 rounds before compaction => critical!
				},
			},
			{
				SpanID:        "tc-small",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				RoundIndex:    ir.IntPtr(0),
				Tool: &ir.ToolSpanDetail{
					ToolName:     "read_file",
					ToolCategory: ir.ToolRead,
					OutputBytes:  ir.Int64Ptr(2048),
				},
			},
		},
	}

	Analyze(sess)

	fList := findFindingsByRule(sess, ir.RuleLargeToolOutputAssassin)
	if len(fList) != 1 || fList[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical large_tool_output_assassin finding, got %+v", fList)
	}
	if fList[0].WasteEstimate == nil || fList[0].WasteEstimate.Basis != ir.WasteByteEstimated {
		t.Fatalf("expected byte_estimated waste basis, got %+v", fList[0].WasteEstimate)
	}
	// Verify byte-estimated tokens did NOT enter billed totals (billed fresh = 10K+10K+5K = 25K).
	if sess.Totals.BilledUsage.FreshInput.Sum == nil || *sess.Totals.BilledUsage.FreshInput.Sum != 25_000 {
		t.Fatalf("billed FreshInput polluted: %+v", sess.Totals.BilledUsage.FreshInput)
	}
}

func TestRule4DuplicateFileReadSubsetRangeAware(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "dup-read", Agent: ir.AgentClaudeCode},
		Spans: []ir.TraceSpan{
			// Paginated non-overlapping reads of paginated.go -> MUST NOT trigger!
			{SpanID: "p1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/paginated.go", TargetLineRange: &[2]int{1, 100}, OutputBytes: ir.Int64Ptr(10_000)}},
			{SpanID: "p2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/paginated.go", TargetLineRange: &[2]int{101, 200}, OutputBytes: ir.Int64Ptr(10_000)}},
			{SpanID: "p3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/paginated.go", TargetLineRange: &[2]int{201, 300}, OutputBytes: ir.Int64Ptr(10_000)}},

			// Full read then subset reads of hot.go without edit -> MUST trigger warning (>=3 reads, >=16 KiB redundant)!
			{SpanID: "h1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/hot.go", OutputBytes: ir.Int64Ptr(20_000)}},
			{SpanID: "h2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/hot.go", TargetLineRange: &[2]int{10, 50}, OutputBytes: ir.Int64Ptr(10_000)}},
			{SpanID: "h3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/hot.go", TargetLineRange: &[2]int{20, 40}, OutputBytes: ir.Int64Ptr(10_000)}},

			// Edited file: read -> edit -> read -> MUST NOT trigger!
			{SpanID: "e1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/edited.go", OutputBytes: ir.Int64Ptr(30_000)}},
			{SpanID: "e2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Edit", ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/edited.go"}},
			{SpanID: "e3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/edited.go", OutputBytes: ir.Int64Ptr(30_000)}},
		},
	}

	Analyze(sess)

	fList := findFindingsByRule(sess, ir.RuleDuplicateFileRead)
	if len(fList) != 1 {
		t.Fatalf("expected exactly 1 duplicate_file_read finding (for hot.go only), got %d: %+v", len(fList), fList)
	}
	if fList[0].Metrics["target_path"] != "/repo/hot.go" || fList[0].Severity != ir.SeverityWarning {
		t.Fatalf("unexpected finding: %+v", fList[0])
	}
}

func TestRule5PostCompactionAmnesiaReread(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "amnesia", Agent: ir.AgentClaudeCode},
		Rounds: []ir.TraceRound{
			makeMeasuredRound(0, "root", "m", 10_000, 50_000, 0, 200, 0, 500),
			makeMeasuredRound(1, "root", "m", 10_000, 55_000, 0, 200, 1000, 500),
			makeMeasuredRound(2, "root", "m", 5_000, 15_000, 0, 200, 2000, 500), // inferred compaction at R2
			makeMeasuredRound(3, "root", "m", 8_000, 20_000, 0, 200, 3000, 500),
		},
		Spans: []ir.TraceSpan{
			{SpanID: "r-a1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/a.go", OutputBytes: ir.Int64Ptr(8000)}},
			{SpanID: "r-b1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/b.go", OutputBytes: ir.Int64Ptr(8000)}},
			{SpanID: "r-c1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/c.go", OutputBytes: ir.Int64Ptr(8000)}},
			{SpanID: "e-c", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Edit", ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/c.go"}},
			// Post-compaction re-reads within 5 rounds: a.go and b.go unmodified (2 files -> warning), c.go was edited (excluded!).
			{SpanID: "r-a2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/a.go", OutputBytes: ir.Int64Ptr(8000)}},
			{SpanID: "r-b2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/b.go", OutputBytes: ir.Int64Ptr(8000)}},
			{SpanID: "r-c2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/c.go", OutputBytes: ir.Int64Ptr(8000)}},
		},
	}

	Analyze(sess)

	fList := findFindingsByRule(sess, ir.RulePostCompactionAmnesiaReread)
	if len(fList) != 1 || fList[0].Severity != ir.SeverityWarning {
		t.Fatalf("expected 1 warning amnesia finding, got %+v", fList)
	}
	if fList[0].Metrics["reread_file_count"] != 2 {
		t.Fatalf("expected 2 amnesia files (excluding edited c.go), got %+v", fList[0].Metrics)
	}
}

func TestRule6RepeatedIdenticalCommandBlindRetry(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "cmd-loop", Agent: ir.AgentCodex},
		Spans: []ir.TraceSpan{
			{SpanID: "c1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), DurationMs: ir.Int64Ptr(1000), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolName: "shell", ToolCategory: ir.ToolShell, CommandSignature: "go test ./pkg/foo", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true), OutputHash: "deadbeef01"}},
			{SpanID: "c2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), DurationMs: ir.Int64Ptr(1000), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolName: "shell", ToolCategory: ir.ToolShell, CommandSignature: "go   test   ./pkg/foo", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true), OutputHash: "deadbeef01"}},
			{SpanID: "c3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), DurationMs: ir.Int64Ptr(1000), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolName: "shell", ToolCategory: ir.ToolShell, CommandSignature: "go test ./pkg/foo", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true), OutputHash: "deadbeef01"}},
		},
	}

	Analyze(sess)

	fList := findFindingsByRule(sess, ir.RuleRepeatedIdenticalCommand)
	if len(fList) != 1 || fList[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical blind failing retry finding, got %+v", fList)
	}
	if fList[0].Metrics["blind_fail_streak"] != 3 {
		t.Fatalf("expected blind_fail_streak=3, got %v", fList[0].Metrics["blind_fail_streak"])
	}
}

func TestRule7PatchSpiralAndGreenReset(t *testing.T) {
	// 3 edits -> green go test (resets!) -> 3 edits -> NO finding!
	clean := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "clean-edits", Agent: ir.AgentClaudeCode},
		Spans: []ir.TraceSpan{
			{SpanID: "e1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/x.go"}},
			{SpanID: "e2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/x.go"}},
			{SpanID: "e3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/x.go"}},
			{SpanID: "v1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Outcome: ir.OutcomeSucceeded, Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolShell, CommandSignature: "go test ./...", ExitCode: ir.IntPtr(0), IsError: ir.BoolPtr(false)}},
			{SpanID: "e4", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(4), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/x.go"}},
			{SpanID: "e5", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(5), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/x.go"}},
			{SpanID: "e6", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(6), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/x.go"}},
		},
	}
	Analyze(clean)
	if got := findFindingsByRule(clean, ir.RulePatchSpiral); len(got) != 0 {
		t.Fatalf("expected green verify to reset patch spiral, got %+v", got)
	}

	// 6 consecutive edits without green verify -> critical patch_spiral!
	spiral := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "spiral-edits", Agent: ir.AgentClaudeCode},
		Spans: []ir.TraceSpan{
			{SpanID: "e1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/y.go"}},
			{SpanID: "e2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/y.go"}},
			{SpanID: "e3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/y.go"}},
			{SpanID: "e4", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/y.go"}},
			{SpanID: "e5", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(4), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/y.go"}},
			{SpanID: "e6", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(5), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/y.go"}},
		},
	}
	Analyze(spiral)
	got := findFindingsByRule(spiral, ir.RulePatchSpiral)
	if len(got) != 1 || got[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical patch_spiral on 6 unverified edits, got %+v", got)
	}
}

func TestRule8RetryStormAndEmptyUnknownHealth(t *testing.T) {
	storm := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "storm", Agent: ir.AgentAntigravity},
		Rounds: []ir.TraceRound{
			{RoundIndex: 0, ClockDomainID: "root", SpanID: "r0", HadRetry: true},
			{RoundIndex: 1, ClockDomainID: "root", SpanID: "r1", HadRetry: true},
			{RoundIndex: 2, ClockDomainID: "root", SpanID: "r2", HadRetry: true},
			{RoundIndex: 3, ClockDomainID: "root", SpanID: "r3", HadRetry: true},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "att2", ClockDomainID: "root", Kind: ir.SpanProviderAttempt, AttemptIndex: ir.IntPtr(2), DurationMs: ir.Int64Ptr(1200), Outcome: ir.OutcomeRetried},
			{SpanID: "att3", ClockDomainID: "root", Kind: ir.SpanProviderAttempt, AttemptIndex: ir.IntPtr(3), DurationMs: ir.Int64Ptr(1500), Outcome: ir.OutcomeFailed},
		},
	}
	Analyze(storm)
	got := findFindingsByRule(storm, ir.RuleRetryStorm)
	if len(got) != 1 || got[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical retry_storm finding, got %+v", got)
	}

	empty := &ir.TraceSession{TraceSessionSummary: ir.TraceSessionSummary{ID: "empty"}}
	Analyze(empty)
	if empty.HeadlineHealth != ir.HealthUnknown {
		t.Fatalf("expected HealthUnknown for empty session, got %q", empty.HeadlineHealth)
	}
	if len(empty.RuleStatuses) != len(ir.AllDiagnosticRules()) {
		t.Fatalf("expected all %d rule statuses present, got %d", len(ir.AllDiagnosticRules()), len(empty.RuleStatuses))
	}
}

func TestRule5TwoCycleSameFileCriticalAndRule7EditFailCycles(t *testing.T) {
	// Single file read -> compact -> re-read -> compact -> re-read (2 cycles on same file => critical!).
	amnesia2 := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "amnesia-2cyc", Agent: ir.AgentCodex},
		Rounds: []ir.TraceRound{
			makeMeasuredRound(0, "root", "m", 10_000, 60_000, 0, 200, 0, 500),
			makeMeasuredRound(1, "root", "m", 5_000, 20_000, 0, 200, 1000, 500), // compact 1 at R1
			makeMeasuredRound(2, "root", "m", 10_000, 60_000, 0, 200, 2000, 500),
			makeMeasuredRound(3, "root", "m", 5_000, 20_000, 0, 200, 3000, 500), // compact 2 at R3
			makeMeasuredRound(4, "root", "m", 8_000, 25_000, 0, 200, 4000, 500),
		},
		Spans: []ir.TraceSpan{
			{SpanID: "r0", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolRead, TargetPath: "/repo/core.go", OutputBytes: ir.Int64Ptr(4000)}},
			{SpanID: "r1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolRead, TargetPath: "/repo/core.go", OutputBytes: ir.Int64Ptr(4000)}},
			{SpanID: "r2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(4), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolRead, TargetPath: "/repo/core.go", OutputBytes: ir.Int64Ptr(4000)}},
		},
	}
	Analyze(amnesia2)
	af := findFindingsByRule(amnesia2, ir.RulePostCompactionAmnesiaReread)
	if len(af) != 1 || af[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical 2-cycle amnesia finding on single file, got %+v", af)
	}

	// 4 edit-fail cycles on one file => critical patch_spiral even with only 4 edits!
	cycles := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "edit-fail-4", Agent: ir.AgentClaudeCode},
		Spans: []ir.TraceSpan{
			{SpanID: "e1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/z.go"}},
			{SpanID: "t1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolShell, CommandSignature: "pytest", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true)}},
			{SpanID: "e2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/z.go"}},
			{SpanID: "t2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolShell, CommandSignature: "pytest", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true)}},
			{SpanID: "e3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/z.go"}},
			{SpanID: "t3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolShell, CommandSignature: "pytest", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true)}},
			{SpanID: "e4", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolWriteEdit, TargetPath: "/repo/z.go"}},
			{SpanID: "t4", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Outcome: ir.OutcomeFailed, Tool: &ir.ToolSpanDetail{ToolCategory: ir.ToolShell, CommandSignature: "pytest", ExitCode: ir.IntPtr(1), IsError: ir.BoolPtr(true)}},
		},
	}
	Analyze(cycles)
	pf := findFindingsByRule(cycles, ir.RulePatchSpiral)
	if len(pf) != 1 || pf[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical patch_spiral on 4 edit-fail cycles, got %+v", pf)
	}
}

func TestTailAppendedNativeCompactionsRoundFirstOrdering(t *testing.T) {
	// Reproduces adapters that append native SpanCompaction spans at the tail of
	// session.Spans after all tool spans: round-first ordering must still detect
	// post-compaction amnesia, refill blame, pre-compaction assassin, and post-compaction command repeat.
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{ID: "tail-native-cmp", Agent: ir.AgentClaudeCode},
		Rounds: []ir.TraceRound{
			makeMeasuredRound(0, "root", "claude-sonnet", 10_000, 120_000, 0, 400, 0, 1000),
			makeMeasuredRound(1, "root", "claude-sonnet", 10_000, 140_000, 0, 400, 2000, 1000),
			makeMeasuredRound(2, "root", "claude-sonnet", 10_000, 80_000, 0, 400, 4000, 1000), // native compaction c1 (drop 60K)
			makeMeasuredRound(3, "root", "claude-sonnet", 60_000, 85_000, 0, 400, 6000, 1000),
			makeMeasuredRound(4, "root", "claude-sonnet", 10_000, 75_000, 0, 400, 8000, 1000), // native compaction c2 (drop 60K)
			makeMeasuredRound(5, "root", "claude-sonnet", 12_000, 80_000, 0, 400, 10000, 1000),
		},
		Compactions: []ir.CompactionMarker{
			{ID: "cmp-native-2", RoundIndex: 2, ClockDomainID: "root", SpanID: "sp-cmp-2", Source: ir.CompactionNative, Confidence: ir.ConfidenceExact},
			{ID: "cmp-native-4", RoundIndex: 4, ClockDomainID: "root", SpanID: "sp-cmp-4", Source: ir.CompactionNative, Confidence: ir.ConfidenceExact},
		},
		Spans: []ir.TraceSpan{
			// Pre-compaction reads & commands in R0/R1.
			{SpanID: "rd-state-0", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/state.go", OutputBytes: ir.Int64Ptr(6000)}},
			{SpanID: "rd-cfg-1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/config.go", OutputBytes: ir.Int64Ptr(6000)}},
			{SpanID: "cmd-git-1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Bash", ToolCategory: ir.ToolShell, CommandSignature: "git status", OutputBytes: ir.Int64Ptr(512)}},
			{SpanID: "tc-precmp-1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1), Tool: &ir.ToolSpanDetail{ToolName: "Bash", ToolCategory: ir.ToolShell, OutputBytes: ir.Int64Ptr(28 * 1024)}},
			// Post-c1 re-reads + immediate refill tool in R2/R3.
			{SpanID: "rd-state-2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/state.go", OutputBytes: ir.Int64Ptr(6000)}},
			{SpanID: "rd-cfg-2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/config.go", OutputBytes: ir.Int64Ptr(6000)}},
			{SpanID: "tc-refill-2", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(2), Tool: &ir.ToolSpanDetail{ToolName: "Bash", ToolCategory: ir.ToolShell, OutputBytes: ir.Int64Ptr(200 * 1024)}},
			{SpanID: "cmd-git-3", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(3), Tool: &ir.ToolSpanDetail{ToolName: "Bash", ToolCategory: ir.ToolShell, CommandSignature: "git status", OutputBytes: ir.Int64Ptr(512)}},
			// Post-c2 re-reads in R4 (2nd amnesia cycle on same files => critical!).
			{SpanID: "rd-state-4", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(4), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/state.go", OutputBytes: ir.Int64Ptr(6000)}},
			{SpanID: "rd-cfg-4", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(4), Tool: &ir.ToolSpanDetail{ToolName: "Read", ToolCategory: ir.ToolRead, TargetPath: "/repo/config.go", OutputBytes: ir.Int64Ptr(6000)}},
			// Native SpanCompaction spans intentionally appended at the TAIL of session.Spans!
			{SpanID: "sp-cmp-2", ClockDomainID: "root", Kind: ir.SpanCompaction, RoundIndex: ir.IntPtr(2)},
			{SpanID: "sp-cmp-4", ClockDomainID: "root", Kind: ir.SpanCompaction, RoundIndex: ir.IntPtr(4)},
		},
	}

	Analyze(sess)

	// 1. Post-compaction amnesia must fire CRITICAL (not 0 findings!).
	amnesia := findFindingsByRule(sess, ir.RulePostCompactionAmnesiaReread)
	if len(amnesia) != 1 || amnesia[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical post_compaction_amnesia_reread with tail-appended native compactions, got %+v", amnesia)
	}

	// 2. Compaction thrashing must fire CRITICAL and blame tc-refill-2!
	thrash := findFindingsByRule(sess, ir.RuleCompactionThrashing)
	if len(thrash) != 1 || thrash[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical compaction_thrashing, got %+v", thrash)
	}
	if !slices.Contains(thrash[0].EvidenceSpanIDs, "tc-refill-2") {
		t.Fatalf("expected tc-refill-2 in EvidenceSpanIDs despite tail-appended SpanCompaction, got %v", thrash[0].EvidenceSpanIDs)
	}

	// 3. Pre-compaction assassin must flag tc-precmp-1 (28 KiB within <=2 rounds before c1).
	assassin := findFindingsByRule(sess, ir.RuleLargeToolOutputAssassin)
	if len(assassin) != 1 || assassin[0].Severity != ir.SeverityCritical {
		t.Fatalf("expected critical large_tool_output_assassin, got %+v", assassin)
	}
	if !slices.Contains(assassin[0].EvidenceSpanIDs, "tc-precmp-1") {
		t.Fatalf("expected tc-precmp-1 in EvidenceSpanIDs, got %v", assassin[0].EvidenceSpanIDs)
	}

	// 4. Post-compaction read-only command repeat must flag git status.
	cmds := findFindingsByRule(sess, ir.RuleRepeatedIdenticalCommand)
	if len(cmds) != 1 || cmds[0].Severity != ir.SeverityWarning {
		t.Fatalf("expected warning repeated_identical_command for post-compaction git status, got %+v", cmds)
	}
}
