package tui

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

type fakeBackend struct {
	mu               sync.Mutex
	sessions         []ir.TraceSessionSummary
	fullByID         map[string]*ir.TraceSession
	loadCalls        []adapters.ParseOptions
	loadIDs          []string
	loadHook         func(ctx context.Context, id string)
	payloadCalls     []adapters.ParseOptions
	exportCalls      int
	exportPath       string
	watchCh          chan WatchEvent
	watchCtxCanceled bool
	watchCancelDone  chan struct{}
	compareAligns    []string
}

func newFakeBackend() *fakeBackend {
	s1 := makeCodex1790Session(true)
	s2 := makeKiroNilSession()
	s3 := makeClaudeCleanSession()
	s4 := makeChineseAstraSession()

	return &fakeBackend{
		sessions: []ir.TraceSessionSummary{
			s1.TraceSessionSummary,
			s2.TraceSessionSummary,
			s3.TraceSessionSummary,
			s4.TraceSessionSummary,
		},
		fullByID: map[string]*ir.TraceSession{
			s1.ID: s1,
			s2.ID: s2,
			s3.ID: s3,
			s4.ID: s4,
		},
		exportPath:      "/tmp/agent-xray-codex-1790.html",
		watchCh:         make(chan WatchEvent, 8),
		watchCancelDone: make(chan struct{}),
	}
}

func (f *fakeBackend) ListSessions(_ context.Context) ([]ir.TraceSessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ir.TraceSessionSummary, len(f.sessions))
	copy(out, f.sessions)
	return out, nil
}

func (f *fakeBackend) LoadSession(ctx context.Context, summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	f.mu.Lock()
	hook := f.loadHook
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, summary.ID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadCalls = append(f.loadCalls, opts)
	f.loadIDs = append(f.loadIDs, summary.ID)
	if summary.ID == "codex-1790" {
		return makeCodex1790Session(opts.Redact), nil
	}
	sess, ok := f.fullByID[summary.ID]
	if !ok {
		return nil, fmt.Errorf("session %s not found", summary.ID)
	}
	return sess, nil
}

func (f *fakeBackend) ReadPayload(_ context.Context, ref ir.SourceByteRef, opts adapters.ParseOptions, maxBytes int64) (*adapters.SourceWindow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.payloadCalls = append(f.payloadCalls, opts)
	if opts.Redact {
		return &adapters.SourceWindow{
			Content:         `{"type":"tool_call","note":"中文日志测试：排查锁服务死锁与上下文压缩抖动问题","auth":"[REDACTED:api_key]","path":"pkg/lockservice/lock_table.go"}`,
			ByteOffset:      ref.ByteOffset,
			ByteLength:      132,
			TotalBytes:      4096,
			NextOffset:      ref.ByteOffset + 132,
			Redacted:        true,
			RedactionCounts: map[string]int{"api_key": 2, "bearer": 1},
		}, nil
	}
	return &adapters.SourceWindow{
		Content:    `{"type":"tool_call","note":"中文未脱敏测试内容","auth":"sk-proj-UNREDACTED-LOCAL-TEST","path":"pkg/lockservice/lock_table.go"}`,
		ByteOffset: ref.ByteOffset,
		ByteLength: 118,
		TotalBytes: 4096,
		NextOffset: ref.ByteOffset + 118,
		Redacted:   false,
	}, nil
}

func (f *fakeBackend) CompareSessions(a, b *ir.TraceSession, alignMode string) *ir.SessionDiffReport {
	f.mu.Lock()
	f.compareAligns = append(f.compareAligns, alignMode)
	f.mu.Unlock()

	metrics := []ir.DiffMetricRow{
		{
			Key:           "wall_duration_ms",
			Label:         "Wall Duration",
			Unit:          "ms",
			ValueA:        ir.Float64Ptr(420000),
			ValueB:        ir.Float64Ptr(180000),
			Delta:         ir.Float64Ptr(-240000),
			DeltaPct:      ir.Float64Ptr(-57.1),
			Comparability: ir.ComparabilityExact,
			HigherIsWorse: true,
		},
		{
			Key:           "billed_input_tokens",
			Label:         "Billed Input",
			Unit:          "tok",
			ValueA:        ir.Float64Ptr(840000),
			ValueB:        ir.Float64Ptr(210000),
			Delta:         ir.Float64Ptr(-630000),
			DeltaPct:      ir.Float64Ptr(-75.0),
			Comparability: ir.ComparabilityLowerBound,
			NoteA:         "partial 6/8",
			HigherIsWorse: true,
		},
		{
			Key:           "tool_output_bytes",
			Label:         "Tool Output Bytes",
			Unit:          "B",
			ValueA:        ir.Float64Ptr(212992),
			ValueB:        ir.Float64Ptr(8192),
			Delta:         ir.Float64Ptr(-204800),
			DeltaPct:      ir.Float64Ptr(-96.2),
			Comparability: ir.ComparabilityExact,
			HigherIsWorse: true,
		},
		{
			Key:           "peak_overlap",
			Label:         "Peak Parallel Overlap",
			Unit:          "x",
			ValueA:        ir.Float64Ptr(3),
			ValueB:        ir.Float64Ptr(1),
			Delta:         ir.Float64Ptr(-2),
			DeltaPct:      ir.Float64Ptr(-66.7),
			Comparability: ir.ComparabilityExact,
			HigherIsWorse: false,
		},
		{
			Key:           "cache_hit_rate",
			Label:         "Cache Hit Rate",
			Unit:          "%",
			ValueA:        ir.Float64Ptr(78.0),
			ValueB:        nil,
			Delta:         nil,
			DeltaPct:      nil,
			Comparability: ir.ComparabilityIncomparableGap,
			NoteB:         "token_usage_unreported",
			HigherIsWorse: false,
		},
	}

	return &ir.SessionDiffReport{
		SessionA: a.TraceSessionSummary,
		SessionB: b.TraceSessionSummary,
		Metrics:  metrics,
		ECGNormalized: []ir.DiffECGPoint{
			{ProgressPct: 0.0, RoundIndexA: ir.IntPtr(0), RoundIndexB: ir.IntPtr(0), OccupancyA: ir.Int64Ptr(60000), OccupancyB: ir.Int64Ptr(40000), BasisA: ir.OccupancyProviderMeasured, BasisB: ir.OccupancyProviderMeasured},
			{ProgressPct: 0.5, RoundIndexA: ir.IntPtr(3), RoundIndexB: ir.IntPtr(1), OccupancyA: ir.Int64Ptr(185000), OccupancyB: ir.Int64Ptr(90000), BasisA: ir.OccupancyProviderMeasured, BasisB: ir.OccupancyRuntimeEstimated},
			{ProgressPct: 1.0, RoundIndexA: ir.IntPtr(5), RoundIndexB: ir.IntPtr(2), OccupancyA: ir.Int64Ptr(110000), OccupancyB: nil, BasisA: ir.OccupancyProviderMeasured, BasisB: ir.OccupancyUnavailable},
		},
		ECGByRound: []ir.DiffECGPoint{
			{ProgressPct: 0.0, RoundIndexA: ir.IntPtr(0), RoundIndexB: ir.IntPtr(0), OccupancyA: ir.Int64Ptr(60000), OccupancyB: ir.Int64Ptr(40000), BasisA: ir.OccupancyProviderMeasured, BasisB: ir.OccupancyProviderMeasured},
			{ProgressPct: 1.0, RoundIndexA: ir.IntPtr(1), RoundIndexB: ir.IntPtr(1), OccupancyA: ir.Int64Ptr(185000), OccupancyB: ir.Int64Ptr(90000), BasisA: ir.OccupancyProviderMeasured, BasisB: ir.OccupancyProviderMeasured},
		},
		ToolCategoryDeltas: []ir.DiffToolCategoryDelta{
			{Category: ir.ToolRead, CallsA: 14, CallsB: 4, DeltaCalls: -10, BytesA: 320000, BytesB: 48000, DeltaBytes: -272000, ErrorsA: 0, ErrorsB: 0},
			{Category: ir.ToolShell, CallsA: 8, CallsB: 3, DeltaCalls: -5, BytesA: 180000, BytesB: 12000, DeltaBytes: -168000, ErrorsA: 3, ErrorsB: 0},
		},
		FileTouches: []ir.DiffFileTouch{
			{Path: "pkg/lockservice/lock_table.go", ReadsA: 6, EditsA: 4, ReadBytesA: 245760, ReadsB: 2, EditsB: 1, ReadBytesB: 40960, InBoth: true},
			{Path: "pkg/txn/client/operator.go", ReadsA: 3, EditsA: 0, ReadBytesA: 65536, ReadsB: 0, EditsB: 0, ReadBytesB: 0, InBoth: false},
		},
		SharedCoverageGaps: []ir.CoverageGapCode{ir.GapCoarseTimestamps1s},
		OnlyAGaps:          []ir.CoverageGapCode{ir.GapCacheWriteLaneUnreported},
		OnlyBGaps:          []ir.CoverageGapCode{ir.GapTokenUsageUnreported},
	}
}

func (f *fakeBackend) ExportHTML(_ *ir.TraceSession, _ adapters.ParseOptions) (string, error) {
	f.mu.Lock()
	f.exportCalls++
	p := f.exportPath
	f.mu.Unlock()
	return p, nil
}

func (f *fakeBackend) WatchSession(ctx context.Context, _ ir.TraceSessionSummary, _ adapters.ParseOptions) (<-chan WatchEvent, error) {
	go func() {
		<-ctx.Done()
		f.mu.Lock()
		f.watchCtxCanceled = true
		f.mu.Unlock()
		select {
		case <-f.watchCancelDone:
		default:
			close(f.watchCancelDone)
		}
	}()
	return f.watchCh, nil
}

func makeCodex1790Session(redact bool) *ir.TraceSession {
	preview := "Bearer [REDACTED:bearer] 正在读取 lock_table.go 排查锁表死锁"
	if !redact {
		preview = "Bearer sk-proj-UNREDACTED-LOCAL-TEST 正在读取 lock_table.go"
	}
	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "codex-1790",
			Agent:           ir.AgentCodex,
			NativeSessionID: "rollout-1790",
			Title:           "修复锁服务死锁与上下文压缩抖动 (#1790)",
			CWD:             "/repo/matrixone",
			Models:          []string{"gpt-5.4"},
			SourcePath:      "/tmp/codex/rollout-1790.jsonl",
			SourceFormat:    ir.FormatJSONL,
			WallDurationMs:  ir.Int64Ptr(420000),
			RoundCount:      ir.IntPtr(6),
			ToolCallCount:   ir.IntPtr(4),
			Integrity:       ir.IntegrityConsistent,
			HeadlineHealth:  ir.HealthCritical,
		},
		IRVersion: ir.IRVersion,
		ClockDomains: []ir.ClockDomain{
			{ClockDomainID: "root", Kind: ir.ClockDomainRoot, Label: "Main Session", ExtentMs: ir.Int64Ptr(420000)},
			{ClockDomainID: "sub-1", Kind: ir.ClockDomainSubagent, Label: "Subagent Worker", ExtentMs: ir.Int64Ptr(60000)},
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex: 0, ClockDomainID: "root", SpanID: "sp-r1", Model: "gpt-5.4",
				StartOffsetMs: ir.Int64Ptr(0), DurationMs: ir.Int64Ptr(4500),
				Usage:                  ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(12000), CacheReadTokens: ir.Int64Ptr(48000), CacheCreationTokens: ir.Int64Ptr(5000), OutputTokens: ir.Int64Ptr(1800)},
				ContextOccupancyTokens: ir.Int64Ptr(65000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate: ir.Float64Ptr(0.738), ContextDeltaTokens: ir.Int64Ptr(65000), ToolCallSpanIDs: []string{"sp-tool-1"},
			},
			{
				RoundIndex: 1, ClockDomainID: "root", SpanID: "sp-r2", Model: "gpt-5.4",
				StartOffsetMs: ir.Int64Ptr(10000), DurationMs: ir.Int64Ptr(5200),
				Usage:                  ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(18000), CacheReadTokens: ir.Int64Ptr(145000), CacheCreationTokens: ir.Int64Ptr(12000), OutputTokens: ir.Int64Ptr(2200)},
				ContextOccupancyTokens: ir.Int64Ptr(175000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate: ir.Float64Ptr(0.828), ContextDeltaTokens: ir.Int64Ptr(110000), ToolCallSpanIDs: []string{"sp-tool-2"},
			},
			{
				RoundIndex: 2, ClockDomainID: "root", SpanID: "sp-r3", Model: "gpt-5.4",
				StartOffsetMs: ir.Int64Ptr(22000), DurationMs: ir.Int64Ptr(6100),
				Usage:                  ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(42000), CacheReadTokens: ir.Int64Ptr(18000), CacheCreationTokens: ir.Int64Ptr(10000), OutputTokens: ir.Int64Ptr(2100)},
				ContextOccupancyTokens: ir.Int64Ptr(70000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate: ir.Float64Ptr(0.257), ContextDeltaTokens: ir.Int64Ptr(-105000), CompactionMarkerID: "cmp-1", CacheBreakMarkerID: "brk-1",
			},
			{
				RoundIndex: 3, ClockDomainID: "root", SpanID: "sp-r4", Model: "gpt-5.4",
				StartOffsetMs: ir.Int64Ptr(35000), DurationMs: ir.Int64Ptr(4900),
				Usage:                  ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(25000), CacheReadTokens: ir.Int64Ptr(155000), CacheCreationTokens: ir.Int64Ptr(8000), OutputTokens: ir.Int64Ptr(2400)},
				ContextOccupancyTokens: ir.Int64Ptr(188000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate: ir.Float64Ptr(0.824), ContextDeltaTokens: ir.Int64Ptr(118000),
			},
			{
				RoundIndex: 4, ClockDomainID: "root", SpanID: "sp-r5", Model: "gpt-5.4",
				StartOffsetMs: ir.Int64Ptr(50000), DurationMs: ir.Int64Ptr(5500),
				Usage:                  ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(36000), CacheReadTokens: ir.Int64Ptr(24000), CacheCreationTokens: ir.Int64Ptr(6000), OutputTokens: ir.Int64Ptr(1900)},
				ContextOccupancyTokens: ir.Int64Ptr(66000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate: ir.Float64Ptr(0.363), ContextDeltaTokens: ir.Int64Ptr(-122000), CompactionMarkerID: "cmp-2",
			},
			{
				RoundIndex: 5, ClockDomainID: "root", SpanID: "sp-r6", Model: "gpt-5.4",
				StartOffsetMs: ir.Int64Ptr(65000), DurationMs: ir.Int64Ptr(3200),
				Usage:                  ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens: nil, ContextOccupancyBasis: ir.OccupancyUnavailable, ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate: nil,
			},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "sp-r1", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "Round 1 (gpt-5.4)", RoundIndex: ir.IntPtr(0), StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(4500), DurationMs: ir.Int64Ptr(4500), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{
				SpanID: "sp-tool-1", ParentSpanID: "sp-r1", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "shell: go test ./pkg/lockservice",
				RoundIndex: ir.IntPtr(0), StartOffsetMs: ir.Int64Ptr(4600), EndOffsetMs: ir.Int64Ptr(9800), DurationMs: ir.Int64Ptr(5200),
				Outcome: ir.OutcomeFailed, StartObserved: true, TerminalObserved: true,
				SourceRef: &ir.SourceByteRef{FilePath: "/tmp/codex/rollout-1790.jsonl", LineStart: 42, ByteOffset: 1024, ByteLength: 256},
				Tool: &ir.ToolSpanDetail{
					ToolName: "shell", ToolCategory: ir.ToolShell, CallID: "call-1",
					CommandSignature: "go test ./pkg/lockservice", IsVerificationCmd: true,
					ExitCode: ir.IntPtr(1), ArgsBytes: ir.Int64Ptr(120), OutputBytes: ir.Int64Ptr(163840),
					OutputEstimatedTokens: ir.Int64Ptr(40960), ArgsPreview: preview, OutputPreview: "FAIL TestDeadlock timeout 锁等待超时",
					IsError: ir.BoolPtr(true), ErrorKind: "exit_1",
					ResultSourceRef: &ir.SourceByteRef{FilePath: "/tmp/codex/rollout-1790.jsonl", LineStart: 43, ByteOffset: 1280, ByteLength: 512},
				},
			},
			{SpanID: "sp-wait-1", ParentSpanID: "sp-r1", ClockDomainID: "root", Kind: ir.SpanWait, Label: "approval_wait", RoundIndex: ir.IntPtr(0), StartOffsetMs: ir.Int64Ptr(9800), EndOffsetMs: ir.Int64Ptr(14800), DurationMs: ir.Int64Ptr(5000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{
				SpanID: "sp-tool-2", ParentSpanID: "sp-r2", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "read: pkg/lockservice/lock_table.go",
				RoundIndex: ir.IntPtr(1), StartOffsetMs: ir.Int64Ptr(15200), EndOffsetMs: ir.Int64Ptr(16000), DurationMs: ir.Int64Ptr(800),
				Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true,
				SourceRef: &ir.SourceByteRef{FilePath: "/tmp/codex/rollout-1790.jsonl", LineStart: 88, ByteOffset: 4096, ByteLength: 320},
				Tool: &ir.ToolSpanDetail{
					ToolName: "read_file", ToolCategory: ir.ToolRead, CallID: "call-2",
					TargetPath: "pkg/lockservice/lock_table.go", TargetLineRange: &[2]int{1, 450},
					ArgsBytes: ir.Int64Ptr(90), OutputBytes: ir.Int64Ptr(49152), OutputEstimatedTokens: ir.Int64Ptr(12288),
					ArgsPreview: preview, OutputPreview: "package lockservice // 中文注释测试",
				},
			},
			{SpanID: "sp-open-hist", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "unresolved_tail_span", RoundIndex: ir.IntPtr(5), StartOffsetMs: ir.Int64Ptr(70000), DurationMs: nil, Outcome: ir.OutcomeUnknown, StartObserved: true, TerminalObserved: false},
			{SpanID: "sp-sub-1", ClockDomainID: "sub-1", Kind: ir.SpanSubagent, Label: "subagent: 验证锁等待队列", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(45000), DurationMs: ir.Int64Ptr(45000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
		},
		Compactions: []ir.CompactionMarker{
			{ID: "cmp-1", RoundIndex: 2, SpanID: "sp-r3", Source: ir.CompactionNative, Confidence: ir.ConfidenceExact, BeforeTokens: ir.Int64Ptr(175000), AfterTokens: ir.Int64Ptr(70000), DropTokens: ir.Int64Ptr(105000), DropRatio: ir.Float64Ptr(0.60), TriggerReason: "auto_compact"},
			{ID: "cmp-2", RoundIndex: 4, SpanID: "sp-r5", Source: ir.CompactionNative, Confidence: ir.ConfidenceExact, BeforeTokens: ir.Int64Ptr(188000), AfterTokens: ir.Int64Ptr(66000), DropTokens: ir.Int64Ptr(122000), DropRatio: ir.Float64Ptr(0.649), TriggerReason: "auto_compact"},
		},
		CacheBreaks: []ir.CacheBreakMarker{
			{ID: "brk-1", RoundIndex: 2, SpanID: "sp-r3", PrevRoundIndex: 1, PrevCacheReadTokens: 145000, CurrCacheReadTokens: 18000, DropTokens: 127000, DropRatio: 0.875, AttributedCause: ir.CacheBreakCompaction},
		},
		Findings: []ir.DiagnosticFinding{
			{
				ID: "f-info", RuleID: ir.RuleDuplicateFileRead, Severity: ir.SeverityInfo,
				Title: "重复读取 lock_table.go", Summary: "连续 3 次未修改重复读取同一大文件",
				EvidenceRoundIndices: []int{1}, EvidenceSpanIDs: []string{"sp-tool-2"},
				RemediationHint: "在笔记中保留关键行号摘要，避免重复整文件读取。",
			},
			{
				ID: "f-crit", RuleID: ir.RuleCompactionThrashing, Severity: ir.SeverityCritical,
				Title: "检测到上下文压缩抖动 (#1790)", Summary: "3 轮内触发 2 次压缩，期间被 160 KiB 命令输出迅速填满",
				EvidenceRoundIndices: []int{2, 4}, EvidenceSpanIDs: []string{"sp-tool-1", "sp-r3"},
				WasteEstimate:   &ir.WasteEstimate{Basis: ir.WasteProviderMeasured, WastedTokens: ir.Int64Ptr(227000)},
				RemediationHint: "对冗长的 go test 日志先用 tail/grep 过滤后再返回上下文。",
			},
			{
				ID: "f-warn", RuleID: ir.RuleLargeToolOutputAssassin, Severity: ir.SeverityWarning,
				Title: "单次大输出工具调用 (160 KiB)", Summary: "单条 shell 输出灌入约 ~40.9K 估算 Token",
				EvidenceRoundIndices: []int{0}, EvidenceSpanIDs: []string{"sp-tool-1"},
				WasteEstimate:   &ir.WasteEstimate{Basis: ir.WasteByteEstimated, WastedTokens: ir.Int64Ptr(40960), WastedBytes: ir.Int64Ptr(163840)},
				RemediationHint: "限制单次命令输出行数。",
			},
		},
		RuleStatuses: []ir.RuleEvaluationStatus{
			{RuleID: ir.RuleCompactionThrashing, Status: ir.RuleStatusRan, FindingCount: 1},
			{RuleID: ir.RuleCacheBreakCascade, Status: ir.RuleStatusRan, FindingCount: 0},
			{RuleID: ir.RuleLargeToolOutputAssassin, Status: ir.RuleStatusRan, FindingCount: 1},
			{RuleID: ir.RuleDuplicateFileRead, Status: ir.RuleStatusRan, FindingCount: 1},
			{RuleID: ir.RulePostCompactionAmnesiaReread, Status: ir.RuleStatusRan, FindingCount: 0},
			{RuleID: ir.RuleRepeatedIdenticalCommand, Status: ir.RuleStatusRan, FindingCount: 0},
			{RuleID: ir.RulePatchSpiral, Status: ir.RuleStatusRan, FindingCount: 0},
			{RuleID: ir.RuleRetryStorm, Status: ir.RuleStatusSkippedCoverageGap, MissingGaps: []ir.CoverageGapCode{ir.GapRetryBackoffUnmeasured}},
		},
		CoverageGaps: []ir.CoverageGap{
			{Code: ir.GapCacheWriteLaneUnreported, Scope: ir.GapScopeRound, TargetID: "r6", Reason: "trailing round missing usage"},
		},
		Totals: ir.SessionTotals{
			BilledUsage: ir.BilledUsageTotals{
				FreshInput:    ir.LaneSubtotal{Sum: ir.Int64Ptr(133000), Reported: 5, Observed: 6, IsLowerBound: true},
				CacheRead:     ir.LaneSubtotal{Sum: ir.Int64Ptr(390000), Reported: 5, Observed: 6, IsLowerBound: true},
				CacheCreation: ir.LaneSubtotal{Sum: ir.Int64Ptr(41000), Reported: 5, Observed: 6, IsLowerBound: true},
				Output:        ir.LaneSubtotal{Sum: ir.Int64Ptr(10400), Reported: 5, Observed: 6, IsLowerBound: true},
			},
			OverallCacheHitRate:  ir.Float64Ptr(0.691),
			PeakContextTokens:    ir.Int64Ptr(188000),
			PeakContextBasis:     ir.OccupancyProviderMeasured,
			PeakOverlapPerDomain: map[string]*int{"root": ir.IntPtr(2)},
			TotalToolOutputBytes: 212992,
		},
		Redacted: redact,
	}
}

func makeKiroNilSession() *ir.TraceSession {
	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "kiro-nil",
			Agent:           ir.AgentKiro,
			NativeSessionID: "kiro-cli-001",
			Title:           "Kiro Format A nil-token trace",
			Models:          []string{"claude-sonnet-4"},
			SourcePath:      "/tmp/kiro/cli-001.json",
			SourceFormat:    ir.FormatJSONPair,
			WallDurationMs:  nil,
			RoundCount:      ir.IntPtr(2),
			ToolCallCount:   ir.IntPtr(1),
			Integrity:       ir.IntegrityConsistent,
			HeadlineHealth:  ir.HealthUnknown,
		},
		IRVersion: ir.IRVersion,
		ClockDomains: []ir.ClockDomain{
			{ClockDomainID: "root", Kind: ir.ClockDomainRoot, Label: "Kiro CLI", ExtentMs: nil},
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex: 0, ClockDomainID: "root", SpanID: "k-r1", Model: "claude-sonnet-4",
				Usage:                    ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens:   ir.Int64Ptr(90000),
				ContextOccupancyBasis:    ir.OccupancyRuntimeEstimated,
				ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate:             nil,
			},
			{
				RoundIndex: 1, ClockDomainID: "root", SpanID: "k-r2", Model: "claude-sonnet-4",
				Usage:                  ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens: nil,
				ContextOccupancyBasis:  ir.OccupancyUnavailable,
				CacheHitRate:           nil,
			},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "k-tool-1", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "fs_read: README.md", RoundIndex: ir.IntPtr(0), DurationMs: nil, Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "fs_read", ToolCategory: ir.ToolRead, TargetPath: "README.md", OutputBytes: ir.Int64Ptr(8192)}},
		},
		RuleStatuses: []ir.RuleEvaluationStatus{
			{RuleID: ir.RuleCacheBreakCascade, Status: ir.RuleStatusSkippedCoverageGap, MissingGaps: []ir.CoverageGapCode{ir.GapTokenUsageUnreported, ir.GapCacheLanesUnreported}},
			{RuleID: ir.RuleCompactionThrashing, Status: ir.RuleStatusPartialCoverage, MissingGaps: []ir.CoverageGapCode{ir.GapCompactionEventsImplicitOnly}, FindingCount: 0},
		},
		CoverageGaps: []ir.CoverageGap{
			{Code: ir.GapTokenUsageUnreported, Scope: ir.GapScopeSession, Reason: "Format A hardcodes 0"},
			{Code: ir.GapToolDurationUnmeasured, Scope: ir.GapScopeSession, Reason: "No per-tool timestamps"},
			{Code: ir.GapCompactionEventsImplicitOnly, Scope: ir.GapScopeSession, Reason: "No explicit compaction marker"},
		},
		Totals: ir.SessionTotals{
			BilledUsage:         ir.BilledUsageTotals{},
			OverallCacheHitRate: nil,
			PeakContextTokens:   ir.Int64Ptr(90000),
			PeakContextBasis:    ir.OccupancyRuntimeEstimated,
		},
		Redacted: true,
	}
}

func makeClaudeCleanSession() *ir.TraceSession {
	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "claude-clean",
			Agent:           ir.AgentClaudeCode,
			NativeSessionID: "cld-uuid-99",
			Title:           "Clean refactor session",
			Models:          []string{"claude-opus-4"},
			SourcePath:      "/tmp/claude/cld-uuid-99.jsonl",
			SourceFormat:    ir.FormatJSONL,
			WallDurationMs:  ir.Int64Ptr(180000),
			RoundCount:      ir.IntPtr(2),
			ToolCallCount:   ir.IntPtr(1),
			Integrity:       ir.IntegrityConsistent,
			HeadlineHealth:  ir.HealthHealthy,
		},
		IRVersion: ir.IRVersion,
		Rounds: []ir.TraceRound{
			{
				RoundIndex: 0, ClockDomainID: "root", SpanID: "c-r1", Model: "claude-opus-4",
				Usage:                    ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(5000), CacheReadTokens: ir.Int64Ptr(35000), OutputTokens: ir.Int64Ptr(900)},
				ContextOccupancyTokens:   ir.Int64Ptr(40000),
				ContextOccupancyBasis:    ir.OccupancyProviderMeasured,
				ContextWindowLimitTokens: ir.Int64Ptr(200000),
				CacheHitRate:             ir.Float64Ptr(0.875),
			},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "c-r1", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "Round 1", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(2100), DurationMs: ir.Int64Ptr(2100), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
		},
		Totals: ir.SessionTotals{
			BilledUsage: ir.BilledUsageTotals{
				FreshInput: ir.LaneSubtotal{Sum: ir.Int64Ptr(5000), Reported: 1, Observed: 1},
				CacheRead:  ir.LaneSubtotal{Sum: ir.Int64Ptr(35000), Reported: 1, Observed: 1},
				Output:     ir.LaneSubtotal{Sum: ir.Int64Ptr(900), Reported: 1, Observed: 1},
			},
			OverallCacheHitRate: ir.Float64Ptr(0.875),
			PeakContextTokens:   ir.Int64Ptr(40000),
			PeakContextBasis:    ir.OccupancyProviderMeasured,
		},
		Redacted: true,
	}
}

func makeChineseAstraSession() *ir.TraceSession {
	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "astra-zh",
			Agent:           ir.AgentAstra,
			NativeSessionID: "astra-zh-001",
			Title:           "中文巡检：每日构建日志汇总与异常定位分析报告",
			Models:          []string{"kimi-k3.1-pro"},
			SourcePath:      "/tmp/astra/zh-001.jsonl",
			SourceFormat:    ir.FormatJSONL,
			WallDurationMs:  ir.Int64Ptr(95000),
			RoundCount:      ir.IntPtr(1),
			ToolCallCount:   ir.IntPtr(1),
			Integrity:       ir.IntegrityConsistent,
			HeadlineHealth:  ir.HealthWarning,
		},
		IRVersion: ir.IRVersion,
		Rounds: []ir.TraceRound{
			{
				RoundIndex: 0, ClockDomainID: "root", SpanID: "a-r1", Model: "kimi-k3.1-pro",
				Usage:                    ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(8000), CacheReadTokens: ir.Int64Ptr(22000), OutputTokens: ir.Int64Ptr(1200)},
				ContextOccupancyTokens:   ir.Int64Ptr(30000),
				ContextOccupancyBasis:    ir.OccupancyProviderMeasured,
				ContextWindowLimitTokens: ir.Int64Ptr(128000),
				CacheHitRate:             ir.Float64Ptr(0.733),
			},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "a-r1", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "第 1 轮推理（巡检日志）", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(1800), DurationMs: ir.Int64Ptr(1800), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
		},
		Totals: ir.SessionTotals{
			BilledUsage: ir.BilledUsageTotals{
				FreshInput: ir.LaneSubtotal{Sum: ir.Int64Ptr(8000), Reported: 1, Observed: 1},
				CacheRead:  ir.LaneSubtotal{Sum: ir.Int64Ptr(22000), Reported: 1, Observed: 1},
				Output:     ir.LaneSubtotal{Sum: ir.Int64Ptr(1200), Reported: 1, Observed: 1},
			},
			OverallCacheHitRate: ir.Float64Ptr(0.733),
			PeakContextTokens:   ir.Int64Ptr(30000),
			PeakContextBasis:    ir.OccupancyProviderMeasured,
		},
		Redacted: true,
	}
}

// execCmd runs synchronous or batched tea.Cmds deterministically inside unit tests.
func applyCmd(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	msg := cmd()
	if msg == nil {
		return m
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, sub := range batch {
			m = applyCmd(t, m, sub)
		}
		return m
	}
	next, follow := m.Update(msg)
	nm := next.(Model)
	if _, isStarted := msg.(watchStartedMsg); isStarted {
		return nm
	}
	if _, isWatchEv := msg.(watchEventMsg); isWatchEv {
		return nm
	}
	return applyCmd(t, nm, follow)
}

func sendKey(t *testing.T, m Model, key string) (Model, tea.Cmd) {
	t.Helper()
	var msg tea.KeyMsg
	switch key {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	case "tab":
		msg = tea.KeyMsg{Type: tea.KeyTab}
	case "shift+tab":
		msg = tea.KeyMsg{Type: tea.KeyShiftTab}
	case "up":
		msg = tea.KeyMsg{Type: tea.KeyUp}
	case "down":
		msg = tea.KeyMsg{Type: tea.KeyDown}
	case "left":
		msg = tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		msg = tea.KeyMsg{Type: tea.KeyRight}
	case "pgdown":
		msg = tea.KeyMsg{Type: tea.KeyPgDown}
	case "pgup":
		msg = tea.KeyMsg{Type: tea.KeyPgUp}
	case "ctrl+d":
		msg = tea.KeyMsg{Type: tea.KeyCtrlD}
	case "ctrl+u":
		msg = tea.KeyMsg{Type: tea.KeyCtrlU}
	case "ctrl+c":
		msg = tea.KeyMsg{Type: tea.KeyCtrlC}
	case "f2":
		msg = tea.KeyMsg{Type: tea.KeyF2}
	case " ":
		msg = tea.KeyMsg{Type: tea.KeySpace}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	}
	next, cmd := m.Update(msg)
	return next.(Model), cmd
}

func sendMouse(m Model, x, y int, btn tea.MouseButton, action tea.MouseAction) (Model, tea.Cmd) {
	next, cmd := m.Update(tea.MouseMsg{X: x, Y: y, Button: btn, Action: action})
	return next.(Model), cmd
}

func bootTestModel(t *testing.T, fb *fakeBackend, w, h int) Model {
	t.Helper()
	return bootTestModelWithOptions(t, fb, Options{Redact: true}, w, h)
}

func bootTestModelWithOptions(t *testing.T, fb *fakeBackend, opts Options, w, h int) Model {
	t.Helper()
	m := NewModelWithOptions(fb, opts)
	nm, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	m = nm.(Model)
	m = applyCmd(t, m, m.Init())
	return m
}

func TestFormattersEpistemicHonesty(t *testing.T) {
	if got := FormatTokens(nil); got != "—" {
		t.Fatalf("FormatTokens(nil) = %q, want —", got)
	}
	if got := FormatTokens(ir.Int64Ptr(0)); got != "0" {
		t.Fatalf("FormatTokens(0) = %q, want 0", got)
	}
	if got := FormatTokensQualified(ir.Int64Ptr(152300), true, false); got != "≥152.3K" {
		t.Fatalf("FormatTokensQualified lower bound = %q, want ≥152.3K", got)
	}
	if got := FormatTokensQualified(ir.Int64Ptr(90000), false, true); got != "~90.0K" {
		t.Fatalf("FormatTokensQualified estimated = %q, want ~90.0K", got)
	}
	if got := FormatBytes(nil); got != "—" {
		t.Fatalf("FormatBytes(nil) = %q, want —", got)
	}
	if got := FormatBytes(ir.Int64Ptr(163840)); got != "160.0 KiB" {
		t.Fatalf("FormatBytes(163840) = %q, want 160.0 KiB", got)
	}
	if got := FormatDuration(nil); got != "—" {
		t.Fatalf("FormatDuration(nil) = %q, want —", got)
	}
	if got := FormatDuration(ir.Int64Ptr(125000)); got != "2m05s" {
		t.Fatalf("FormatDuration(125000) = %q, want 2m05s", got)
	}
	if got := FormatPercent(nil); got != "—" {
		t.Fatalf("FormatPercent(nil) = %q, want —", got)
	}
	nanVal := math.NaN()
	if got := FormatPercent(&nanVal); got != "—" {
		t.Fatalf("FormatPercent(NaN) = %q, want —", got)
	}
	infVal := math.Inf(1)
	if got := FormatPercent(&infVal); got != "—" {
		t.Fatalf("FormatPercent(+Inf) = %q, want —", got)
	}
	if got := FormatPercent(ir.Float64Ptr(0.0)); got != "0.0%" {
		t.Fatalf("FormatPercent(0.0) = %q, want 0.0%%", got)
	}
	if got := FormatPercent(ir.Float64Ptr(0.782)); got != "78.2%" {
		t.Fatalf("FormatPercent(0.782) = %q, want 78.2%%", got)
	}
}

func TestCJKDisplayWidthSafetyMatrix(t *testing.T) {
	sizes := [][2]int{
		{80, 24},
		{100, 30},
		{120, 36},
		{140, 40},
		{200, 50},
		{40, 12},
	}

	for _, lang := range []string{LangZH, LangEN} {
		for _, sz := range sizes {
			w, h := sz[0], sz[1]
			fb := newFakeBackend()
			m := bootTestModelWithOptions(t, fb, Options{Redact: true, Lang: lang}, w, h)

			// Pin session A (codex-1790 with heavy CJK text) and load session B (kiro-nil) so Diff renders full matrix.
			m, _ = sendKey(t, m, "c")
			m, cmd := sendKey(t, m, "j")
			// Flush debounced load synchronously via Enter (0ms) so this matrix test stays blazingly fast!
			_ = cmd
			m, cmd = sendKey(t, m, "enter")
			m = applyCmd(t, m, cmd)

			// Return to codex-1790 for rich ECG/Waterfall/Audit/Inspector rendering while keeping Diff ready via re-checking Tab 4 below.
			checkFrame := func(name string, view string) {
				t.Helper()
				if strings.Contains(view, "NaN") {
					t.Fatalf("[%s] %dx%d %s rendered NaN", lang, w, h, name)
				}
				lines := strings.Split(view, "\n")
				if len(lines) > h {
					t.Fatalf("[%s] %dx%d %s line count = %d > %d", lang, w, h, name, len(lines), h)
				}
				if len(lines) != h {
					t.Fatalf("[%s] %dx%d %s line count = %d, want exact %d", lang, w, h, name, len(lines), h)
				}
				for i, line := range lines {
					lw := lipgloss.Width(line)
					aw := ansi.StringWidth(line)
					if lw > w || aw > w {
						t.Fatalf("[%s] %dx%d %s line %d overflowed: lipgloss.Width=%d ansi.StringWidth=%d > %d\nline: %q",
							lang, w, h, name, i, lw, aw, w, ansi.Strip(line))
					}
				}
			}

			// Tab 4 Diff (A=codex-1790 vs B=kiro-nil).
			m, _ = sendKey(t, m, "4")
			checkFrame("tab-diff", m.View())

			// Switch back to codex-1790 immediately via click/Enter.
			m.focus = FocusExplorer
			m.explorerCursor = 0
			m, cmd = sendKey(t, m, "enter")
			m = applyCmd(t, m, cmd)

			for _, tc := range []struct {
				key  string
				name string
			}{
				{"1", "tab-ecg"},
				{"2", "tab-waterfall"},
				{"3", "tab-audit"},
			} {
				m, _ = sendKey(t, m, tc.key)
				checkFrame(tc.name, m.View())
			}

			// Waterfall tree mode.
			m, _ = sendKey(t, m, "2")
			m, _ = sendKey(t, m, "t")
			checkFrame("waterfall-tree", m.View())

			// Inspector open + raw CJK payload loaded.
			m, _ = sendKey(t, m, "i")
			checkFrame("inspector-open", m.View())
			m, cmd = sendKey(t, m, "L")
			m = applyCmd(t, m, cmd)
			checkFrame("inspector-raw-cjk", m.View())

			// Help modal open.
			m, _ = sendKey(t, m, "?")
			checkFrame("help-open", m.View())
		}
	}
}

func TestDefaultChineseAndRuntimeLanguageToggle(t *testing.T) {
	fb := newFakeBackend()

	// Before sessionsLoadedMsg arrives, startup must show scanning state instead of empty state.
	raw := NewModelWithOptions(fb, Options{Redact: true})
	if !raw.loadingSessions {
		t.Fatalf("expected loadingSessions=true initially in NewModelWithOptions")
	}
	if !raw.isZH() {
		t.Fatalf("expected default language to be Chinese ('zh'), got %q", raw.lang)
	}
	nm, _ := raw.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	raw = nm.(Model)
	bootPlain := ansi.Strip(raw.View())
	if !strings.Contains(bootPlain, "正在扫描本机日志") {
		t.Fatalf("expected initial scanning banner in Chinese:\n%s", bootPlain)
	}
	if strings.Contains(bootPlain, "没有匹配会话") {
		t.Fatalf("must not flash empty state while loadingSessions=true")
	}

	// Complete boot and verify Chinese tabs, KPI strip, pane titles, and status indicators.
	m := applyCmd(t, raw, raw.Init())
	zhPlain := ansi.Strip(m.View())
	for _, want := range []string{
		"agent-xray", "● 心电图", "瀑布图", "体检(3)", "对比",
		"脱敏", "快照", "缺口 1",
		"● 会话", "上下文心电图",
		"耗时", "输入", "输出", "缓存", "峰值", "压缩", "严重",
		"cdx", "kir", "cld", "ast",
	} {
		if !strings.Contains(zhPlain, want) {
			t.Fatalf("default Chinese UI missing %q:\n%s", want, zhPlain)
		}
	}

	// Toggle language to English with 'y'.
	m, _ = sendKey(t, m, "y")
	if m.lang != LangEN {
		t.Fatalf("expected lang=en after 'y', got %q", m.lang)
	}
	enPlain := ansi.Strip(m.View())
	for _, want := range []string{"● ECG", "Waterfall", "Audit(3)", "Diff", "redact", "snap", "Sessions", "Context ECG"} {
		if !strings.Contains(enPlain, want) {
			t.Fatalf("English UI after 'y' toggle missing %q:\n%s", want, enPlain)
		}
	}

	// Toggle back to Chinese with F2.
	m, _ = sendKey(t, m, "f2")
	if m.lang != LangZH {
		t.Fatalf("expected lang=zh after F2, got %q", m.lang)
	}
	if !strings.Contains(ansi.Strip(m.View()), "已切换界面语言：中文") {
		t.Fatalf("expected Chinese toast after F2 toggle")
	}
}

func TestLayoutDeCrowdAndResponsiveInspector(t *testing.T) {
	fb := newFakeBackend()

	// 1. At 120x36 (< 136 cols): Inspector auto-hides Explorer temporarily, restoring on close!
	m := bootTestModel(t, fb, 120, 36)
	l0 := m.computeLayout()
	if l0.bodyY != 3 {
		t.Fatalf("Header must be strictly 3 lines (TopBar + KPI + Hairline), got bodyY=%d", l0.bodyY)
	}
	if !l0.explorer.visible || !l0.main.visible || l0.inspector.visible {
		t.Fatalf("unexpected initial 120x36 layout: %+v", l0)
	}
	if len(l0.dividers) != 1 || l0.dividers[0] != l0.explorer.x1 {
		t.Fatalf("expected single vertical hairline divider at explorer.x1=%d, got %v", l0.explorer.x1, l0.dividers)
	}

	m, _ = sendKey(t, m, "2")
	m, _ = sendKey(t, m, "i")
	lOpen := m.computeLayout()
	if lOpen.explorer.visible {
		t.Fatalf("expected Explorer auto-hidden when Inspector opens at 120 cols (< 136)")
	}
	if !lOpen.main.visible || !lOpen.inspector.visible || lOpen.inspectorOverlay {
		t.Fatalf("expected Main + Inspector split at 120 cols, got %+v", lOpen)
	}
	if lOpen.main.width() < 50 || lOpen.inspector.width() < 38 {
		t.Fatalf("expected generous pane widths at 120 cols, got main=%d insp=%d", lOpen.main.width(), lOpen.inspector.width())
	}

	// Closing Inspector automatically restores Explorer!
	m, _ = sendKey(t, m, "esc")
	lClosed := m.computeLayout()
	if !lClosed.explorer.visible || lClosed.inspector.visible {
		t.Fatalf("expected Explorer restored after closing Inspector, got %+v", lClosed)
	}

	// 2. At 80x24 (< 96 cols): Inspector overlays Main with clear Esc 返回 header!
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = nm.(Model)
	m, _ = sendKey(t, m, "i")
	lNarrow := m.computeLayout()
	if !lNarrow.inspectorOverlay || lNarrow.main.visible || lNarrow.explorer.visible {
		t.Fatalf("expected Inspector overlay at 80x24 (< 96), got %+v", lNarrow)
	}
	narrowPlain := ansi.Strip(m.View())
	if !strings.Contains(narrowPlain, "Esc 返回") {
		t.Fatalf("expected Esc 返回 header in narrow overlay Inspector:\n%s", narrowPlain)
	}

	// 3. At 140x40 (>= 136 cols): Explorer + Main + Inspector all coexist cleanly!
	nm, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = nm.(Model)
	lWide := m.computeLayout()
	if !lWide.explorer.visible || !lWide.main.visible || !lWide.inspector.visible {
		t.Fatalf("expected 3-pane layout at 140x40, got %+v", lWide)
	}
}

func TestDebouncedExplorerLoadAndCancellation(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	fb.mu.Lock()
	initialLoads := len(fb.loadIDs)
	fb.mu.Unlock()
	if initialLoads != 1 {
		t.Fatalf("expected 1 initial auto-load, got %d", initialLoads)
	}

	// Rapid j, j in Explorer: cursor updates at 0ms, inline loading indicator appears,
	// currentSession is NOT blanked, and stale debounce message is dropped!
	m, cmd1 := sendKey(t, m, "j")
	if m.explorerCursor != 1 {
		t.Fatalf("expected immediate cursor=1, got %d", m.explorerCursor)
	}
	if m.currentSession == nil || m.currentSession.ID != "codex-1790" {
		t.Fatalf("UI must not blank currentSession while debouncing")
	}
	if !strings.Contains(ansi.Strip(m.View()), "正在解析…") {
		t.Fatalf("expected subtle inline loading indicator while switching sessions")
	}

	// Move again immediately before cmd1 fires!
	m, cmd2 := sendKey(t, m, "j")
	if m.explorerCursor != 2 {
		t.Fatalf("expected immediate cursor=2, got %d", m.explorerCursor)
	}

	// Even if stale debounce msg from cmd1 arrives, it MUST be ignored!
	staleMsg := loadDebounceMsg{seq: m.debounceSeq - 1, summary: m.filtered[1]}
	next, staleFollow := m.Update(staleMsg)
	m = next.(Model)
	if staleFollow != nil {
		t.Fatalf("stale loadDebounceMsg must be ignored without firing LoadSession")
	}
	_ = cmd1

	// Fire latest debounce (cmd2) -> loads ONLY session 2 (claude-clean)!
	m = applyCmd(t, m, cmd2)
	if m.currentSession == nil || m.currentSession.ID != "claude-clean" {
		t.Fatalf("expected claude-clean loaded after final debounce, got %#v", m.currentSession)
	}
	fb.mu.Lock()
	loadIDs := append([]string(nil), fb.loadIDs...)
	fb.mu.Unlock()
	if len(loadIDs) != 2 || loadIDs[1] != "claude-clean" {
		t.Fatalf("expected exactly 1 debounced LoadSession for claude-clean, got %v", loadIDs)
	}

	// Test in-flight LoadSession context cancellation when moving cursor again!
	started := make(chan struct{})
	canceled := make(chan struct{})
	fb.mu.Lock()
	fb.loadHook = func(ctx context.Context, id string) {
		if id == "astra-zh" {
			close(started)
			<-ctx.Done()
			close(canceled)
		}
	}
	fb.mu.Unlock()

	// Dispatch immediate load of session 3 (astra-zh) in a goroutine via Enter.
	m.explorerCursor = 3
	m, immCmd := sendKey(t, m, "enter")
	go func() {
		_ = immCmd()
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for in-flight LoadSession to start")
	}

	// Moving cursor in Explorer must immediately cancel the in-flight LoadSession context!
	m.focus = FocusExplorer
	m, _ = sendKey(t, m, "k")
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected moving Explorer cursor to cancel in-flight LoadSession context")
	}
}

func TestHoverAwareMouseWheelAndLeftClickHitTesting(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)
	layout := m.computeLayout()

	// 1. Click Top Bar Tab 2 (Waterfall) using exact measured tab rect -> switches tab & focuses Main!
	tab2 := layout.tabs[1]
	m, _ = sendMouse(m, (tab2.x0+tab2.x1)/2, 0, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.activeTab != TabWaterfall || m.focus != FocusMain {
		t.Fatalf("clicking Tab 2 failed: tab=%v focus=%v", m.activeTab, m.focus)
	}

	// 2. Hover-aware wheel over Explorer while focus is still FocusMain -> scrolls Explorer by 3 items!
	m, _ = sendMouse(m, layout.explorer.x0+4, layout.explorer.y0+4, tea.MouseButtonWheelDown, tea.MouseActionPress)
	if m.explorerCursor != 3 {
		t.Fatalf("hover wheel down over Explorer should jump 3 items (0->3), got %d", m.explorerCursor)
	}
	if m.focus != FocusMain {
		t.Fatalf("hover wheel must not hijack keyboard focus, got %v", m.focus)
	}

	// 3. Left-click Explorer item 1 (kiro-nil) -> focuses Explorer, selects row 1, loads IMMEDIATELY (0ms)!
	m.explorerScroll = 0
	item1Y := layout.explorer.y0 + explorerHeaderLines + 1*explorerItemHeight
	m, cmd := sendMouse(m, layout.explorer.x0+4, item1Y, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.focus != FocusExplorer || m.explorerCursor != 1 {
		t.Fatalf("clicking Explorer row 1 failed: focus=%v cursor=%d", m.focus, m.explorerCursor)
	}
	if cmd == nil {
		t.Fatalf("clicking unloaded Explorer row must return immediate LoadSession cmd")
	}
	// Verify it's immediate (returns sessionLoadedMsg directly, NOT loadDebounceMsg!).
	msg := cmd()
	if _, ok := msg.(sessionLoadedMsg); !ok {
		t.Fatalf("clicking Explorer row must load immediately (0ms), got %T", msg)
	}
	next, _ := m.Update(msg)
	m = next.(Model)
	if m.currentSession == nil || m.currentSession.ID != "kiro-nil" {
		t.Fatalf("expected kiro-nil loaded after click, got %#v", m.currentSession)
	}

	// Switch back to codex-1790 by clicking row 0.
	item0Y := layout.explorer.y0 + explorerHeaderLines
	m, cmd = sendMouse(m, layout.explorer.x0+4, item0Y, tea.MouseButtonLeft, tea.MouseActionPress)
	m = applyCmd(t, m, cmd)

	// 4. Click Waterfall span row -> first click selects, second click opens Inspector!
	layout = m.computeLayout()
	// Row 0 is ClockDomain header, Row 1 is sp-r1, Row 2 is sp-tool-1.
	span2Y := layout.main.y0 + waterfallHeaderLines + 2
	m, _ = sendMouse(m, layout.main.x0+6, span2Y, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.focus != FocusMain || m.selectedSpanID != "sp-tool-1" || m.inspectorOpen {
		t.Fatalf("first click on Waterfall span should select sp-tool-1 without opening Inspector: focus=%v span=%q open=%v",
			m.focus, m.selectedSpanID, m.inspectorOpen)
	}
	m, _ = sendMouse(m, layout.main.x0+6, span2Y, tea.MouseButtonLeft, tea.MouseActionPress)
	if !m.inspectorOpen || m.inspectorSpanID != "sp-tool-1" {
		t.Fatalf("second click on already-selected Waterfall span should open Inspector on sp-tool-1, got open=%v span=%q",
			m.inspectorOpen, m.inspectorSpanID)
	}

	// 5. Hover-aware wheel over Inspector while focus is Main -> scrolls Inspector by 3 lines!
	// Use a 26-row viewport so Inspector content exceeds viewport height and can scroll cleanly.
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 26})
	m = nm.(Model)
	m.focus = FocusMain
	layout = m.computeLayout()
	m, _ = sendMouse(m, layout.inspector.x0+5, layout.inspector.y0+5, tea.MouseButtonWheelDown, tea.MouseActionPress)
	if m.inspectorScroll != mouseWheelStep {
		t.Fatalf("hover wheel down over Inspector should scroll Inspector by %d even when focus is Main, got %d", mouseWheelStep, m.inspectorScroll)
	}
	nm, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = nm.(Model)

	// 6. Click Inspector -> focuses Inspector; close and test ECG bar click!
	m, _ = sendMouse(m, layout.inspector.x0+5, layout.inspector.y0+5, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.focus != FocusInspector {
		t.Fatalf("clicking Inspector should focus Inspector, got %v", m.focus)
	}
	m, _ = sendKey(t, m, "esc")

	// Click Tab 1 (ECG) and click Round 3 column!
	layout = m.computeLayout()
	tab1 := layout.tabs[0]
	m, _ = sendMouse(m, (tab1.x0+tab1.x1)/2, 0, tea.MouseButtonLeft, tea.MouseActionPress)
	layout = m.computeLayout()
	geom := m.computeECGPlotGeom(m.currentSession, paneContentWidth(layout.main.width()), layout.bodyH)
	clickRound2X := layout.main.x0 + panePadH(layout.main.width()) + geom.yAxisW + 2*geom.colW
	clickChartY := layout.main.y0 + geom.chartStartY
	m, _ = sendMouse(m, clickRound2X, clickChartY, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.ecgSelectedRoundIdx != 2 {
		t.Fatalf("clicking ECG round 3 bar expected ecgSelectedRoundIdx=2, got %d", m.ecgSelectedRoundIdx)
	}
}

func TestAuditFullScrollingUnblocked(t *testing.T) {
	fb := newFakeBackend()
	// Use compact 80x24 viewport so Findings, Assassins, and Rule Coverage definitely exceed screen height!
	m := bootTestModel(t, fb, 80, 24)
	m, _ = sendKey(t, m, "3")

	initialPlain := ansi.Strip(m.View())
	if !strings.Contains(initialPlain, "诊断发现") || !strings.Contains(initialPlain, "compaction_thrashing") {
		t.Fatalf("Audit initial view should show Findings:\n%s", initialPlain)
	}

	// Press 'j' repeatedly: navigates through all 3 findings AND smoothly continues scrolling down
	// through Top Tool Outputs and all the way to Rule Coverage!
	sawAssassins := false
	sawRuleCoverage := false
	sawRetryStorm := false
	for step := 0; step < 40; step++ {
		m, _ = sendKey(t, m, "j")
		plain := ansi.Strip(m.View())
		if strings.Contains(plain, "大输出排行") {
			sawAssassins = true
		}
		if strings.Contains(plain, "规则覆盖") {
			sawRuleCoverage = true
		}
		if strings.Contains(plain, "retry_storm") {
			sawRetryStorm = true
		}
	}
	if !sawAssassins || !sawRuleCoverage || !sawRetryStorm {
		t.Fatalf("Audit j scrolling must reach Assassins (%v), Rule Coverage (%v), and bottom rule retry_storm (%v)",
			sawAssassins, sawRuleCoverage, sawRetryStorm)
	}

	// 'g' jumps back to top; 'G' jumps straight to bottom!
	m, _ = sendKey(t, m, "g")
	if m.auditScroll != 0 || m.auditCursor != 0 {
		t.Fatalf("Audit 'g' expected scroll=0 cursor=0, got scroll=%d cursor=%d", m.auditScroll, m.auditCursor)
	}
	m, _ = sendKey(t, m, "G")
	if !strings.Contains(ansi.Strip(m.View()), "retry_storm") {
		t.Fatalf("Audit 'G' should reach bottom Rule Coverage Matrix:\n%s", ansi.Strip(m.View()))
	}

	// 'b' / 'Space' page up and down smoothly.
	bottomScroll := m.auditScroll
	m, _ = sendKey(t, m, "b")
	if m.auditScroll >= bottomScroll {
		t.Fatalf("Audit 'b' should page up from %d, got %d", bottomScroll, m.auditScroll)
	}
	midScroll := m.auditScroll
	m, _ = sendKey(t, m, " ")
	if m.auditScroll <= midScroll {
		t.Fatalf("Audit Space should page down from %d, got %d", midScroll, m.auditScroll)
	}
}

func TestKeyboardFlowLayeredEscHorizontalAndInspectorStepping(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	// Start in FocusExplorer -> 'l' moves to FocusMain!
	if m.focus != FocusExplorer {
		t.Fatalf("expected initial FocusExplorer, got %v", m.focus)
	}
	m, _ = sendKey(t, m, "l")
	if m.focus != FocusMain {
		t.Fatalf("expected 'l' from Explorer to move to FocusMain, got %v", m.focus)
	}

	// In ECG round 0, 'h' smoothly returns to FocusExplorer!
	m, _ = sendKey(t, m, "h")
	if m.focus != FocusExplorer {
		t.Fatalf("expected 'h' at ECG round 0 to return to FocusExplorer, got %v", m.focus)
	}

	// Shift+Tab cycles backward cleanly!
	m, _ = sendKey(t, m, "tab")
	if m.focus != FocusMain {
		t.Fatalf("expected Tab Explorer->Main, got %v", m.focus)
	}
	m, _ = sendKey(t, m, "shift+tab")
	if m.focus != FocusExplorer {
		t.Fatalf("expected Shift+Tab Main->Explorer, got %v", m.focus)
	}

	// Layered Esc from FocusMain returns to FocusExplorer!
	m, _ = sendKey(t, m, "1")
	if m.focus != FocusMain {
		t.Fatalf("expected Tab 1 to focus Main")
	}
	m, _ = sendKey(t, m, "esc")
	if m.focus != FocusExplorer {
		t.Fatalf("expected Esc from FocusMain to return to FocusExplorer, got %v", m.focus)
	}

	// Seamless Inspector stepping on Waterfall with n/p and ]/[ without closing Inspector!
	m, _ = sendKey(t, m, "2")
	m, _ = sendKey(t, m, "i")
	if !m.inspectorOpen || m.focus != FocusInspector {
		t.Fatalf("expected Inspector open & focused")
	}
	firstSpan := m.inspectorSpanID
	m, _ = sendKey(t, m, "n")
	if !m.inspectorOpen || m.inspectorSpanID == firstSpan {
		t.Fatalf("expected 'n' to step to next span while keeping Inspector open: open=%v first=%q cur=%q",
			m.inspectorOpen, firstSpan, m.inspectorSpanID)
	}
	secondSpan := m.inspectorSpanID
	m, _ = sendKey(t, m, "]")
	if !m.inspectorOpen || m.inspectorSpanID == secondSpan {
		t.Fatalf("expected ']' while Inspector focused to step forward without closing")
	}
	m, _ = sendKey(t, m, "[")
	if !m.inspectorOpen || m.inspectorSpanID != secondSpan {
		t.Fatalf("expected '[' while Inspector focused to step backward to %q, got %q", secondSpan, m.inspectorSpanID)
	}
	m, _ = sendKey(t, m, "p")
	if !m.inspectorOpen || m.inspectorSpanID != firstSpan {
		t.Fatalf("expected 'p' to step back to %q, got %q", firstSpan, m.inspectorSpanID)
	}

	// Seamless Inspector stepping on ECG rounds with n/p!
	m, _ = sendKey(t, m, "esc")
	m, _ = sendKey(t, m, "1")
	m.ecgSelectedRoundIdx = 0
	m, _ = sendKey(t, m, "i")
	m, _ = sendKey(t, m, "n")
	if !m.inspectorOpen || m.ecgSelectedRoundIdx != 1 {
		t.Fatalf("expected 'n' in ECG Inspector to step to round 1, got open=%v round=%d", m.inspectorOpen, m.ecgSelectedRoundIdx)
	}
	m, _ = sendKey(t, m, "p")
	if !m.inspectorOpen || m.ecgSelectedRoundIdx != 0 {
		t.Fatalf("expected 'p' in ECG Inspector to step back to round 0, got open=%v round=%d", m.inspectorOpen, m.ecgSelectedRoundIdx)
	}
}

func TestNavigationSearchAndAgentFilter(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	if m.currentSession == nil || m.currentSession.ID != "codex-1790" {
		t.Fatalf("expected auto-loaded codex-1790 session, got %#v", m.currentSession)
	}

	// Step ECG rounds via h/l.
	m, _ = sendKey(t, m, "1")
	m, _ = sendKey(t, m, "l")
	m, _ = sendKey(t, m, "l")
	if m.ecgSelectedRoundIdx != 2 {
		t.Fatalf("ecgSelectedRoundIdx = %d, want 2", m.ecgSelectedRoundIdx)
	}
	m, _ = sendKey(t, m, "h")
	if m.ecgSelectedRoundIdx != 1 {
		t.Fatalf("ecgSelectedRoundIdx after h = %d, want 1", m.ecgSelectedRoundIdx)
	}

	// Collapse and restore explorer via '['.
	m, _ = sendKey(t, m, "[")
	if !m.explorerCollapsed {
		t.Fatalf("expected explorerCollapsed=true after '['")
	}
	m, _ = sendKey(t, m, "[")
	if m.explorerCollapsed {
		t.Fatalf("expected explorerCollapsed=false after second '['")
	}

	// Fuzzy search '/' -> type "kiro" -> Enter -> Esc clears.
	m, _ = sendKey(t, m, "/")
	for _, ch := range "kiro" {
		m, _ = sendKey(t, m, string(ch))
	}
	if len(m.filtered) != 1 || m.filtered[0].ID != "kiro-nil" {
		t.Fatalf("expected fuzzy search 'kiro' to filter to kiro-nil, got %+v", m.filtered)
	}
	m, cmd := sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	if m.currentSession == nil || m.currentSession.ID != "kiro-nil" {
		t.Fatalf("expected kiro-nil loaded after search enter, got %+v", m.currentSession)
	}
	m, cmd = sendKey(t, m, "esc")
	m = applyCmd(t, m, cmd)
	if len(m.filtered) != 4 {
		t.Fatalf("expected Esc to clear search filter back to 4 sessions, got %d", len(m.filtered))
	}

	// Cycle agent filter 'a' -> Codex only.
	m, cmd = sendKey(t, m, "a")
	m = applyCmd(t, m, cmd)
	if m.agentFilter != ir.AgentCodex || len(m.filtered) != 1 || m.filtered[0].Agent != ir.AgentCodex {
		t.Fatalf("expected agent filter Codex with 1 session, got filter=%s count=%d", m.agentFilter, len(m.filtered))
	}
}

func TestAuditJumpInspectorLazyPayloadAndRedactToggle(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	// Switch to Tab 3 (Audit) -> highest severity finding (compaction_thrashing) must be first.
	m, _ = sendKey(t, m, "3")
	auditPlain := ansi.Strip(m.View())
	if !strings.Contains(auditPlain, "压缩抖动 (compaction_thrashing)") {
		t.Fatalf("Audit view should render localized + canonical compaction_thrashing in parens:\n%s", auditPlain)
	}
	if !strings.Contains(auditPlain, "160.0 KiB") {
		t.Fatalf("Audit view should render Top-10 tool output assassin 160.0 KiB")
	}

	// Press Enter on top finding -> jumps to Waterfall + opens Inspector on offending span sp-tool-1.
	m, _ = sendKey(t, m, "enter")
	if m.activeTab != TabWaterfall || !m.inspectorOpen || m.inspectorSpanID != "sp-tool-1" {
		t.Fatalf("Audit Enter jump failed: tab=%v inspectorOpen=%v spanID=%q", m.activeTab, m.inspectorOpen, m.inspectorSpanID)
	}

	inspPlain := ansi.Strip(m.View())
	if strings.Contains(inspPlain, "sk-proj-UNREDACTED") {
		t.Fatalf("default redact=ON must never show unredacted secret")
	}
	if !strings.Contains(inspPlain, "[REDACTED:bearer]") {
		t.Fatalf("expected redacted preview in Inspector:\n%s", inspPlain)
	}

	// Press L -> async ReadPayload 64 KiB raw window with redaction count summary.
	m, cmd := sendKey(t, m, "L")
	m = applyCmd(t, m, cmd)
	if m.payloadWindow == nil || !m.payloadWindow.Redacted {
		t.Fatalf("expected redacted payload window after L")
	}
	rawPlain := ansi.Strip(m.View())
	if !strings.Contains(rawPlain, "已脱敏 3") {
		t.Fatalf("expected 已脱敏 3 summary in Inspector raw window:\n%s", rawPlain)
	}
	if strings.Contains(rawPlain, "sk-proj-UNREDACTED") {
		t.Fatalf("raw window leaked secret when redact=ON")
	}

	// Toggle redact OFF with 'r' -> reloads session AND refreshes open payload window!
	m, cmd = sendKey(t, m, "r")
	m = applyCmd(t, m, cmd)
	if m.redact {
		t.Fatalf("expected redact=false after 'r'")
	}
	unredactedPlain := ansi.Strip(m.View())
	if !strings.Contains(unredactedPlain, "未脱敏") {
		t.Fatalf("expected 未脱敏 status after toggling r")
	}
	if !strings.Contains(unredactedPlain, "sk-proj-UNREDACTED-LOCAL-TEST") {
		t.Fatalf("expected unredacted content after toggling redact OFF")
	}

	// Esc closes Inspector cleanly.
	m, _ = sendKey(t, m, "esc")
	if m.inspectorOpen {
		t.Fatalf("expected Esc to close Inspector")
	}
}

func TestDiffPinAndEpistemicComparability(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	// Press c to pin codex-1790 as Baseline [A] -> focuses Explorer automatically.
	m, _ = sendKey(t, m, "c")
	if m.pinnedSessionA == nil || m.pinnedSessionA.ID != "codex-1790" {
		t.Fatalf("expected codex-1790 pinned as Baseline A")
	}
	if m.focus != FocusExplorer {
		t.Fatalf("expected pinning A to focus Explorer for picking B")
	}

	// Move j to kiro-nil, load via debounce (or Enter), and press 4 to open Diff view.
	m, cmd := sendKey(t, m, "j")
	m = applyCmd(t, m, cmd)
	m, _ = sendKey(t, m, "4")

	diffPlain := ansi.Strip(m.View())
	for _, want := range []string{"(exact)", "(lower_bound)", "(incomparable_gap)", "840.0K", "208.0 KiB", "3x", "78.0%", "pkg/lockservice/lock_table.go", "双侧"} {
		if !strings.Contains(diffPlain, want) {
			t.Fatalf("Diff view missing %q:\n%s", want, diffPlain)
		}
	}
	if strings.Contains(diffPlain, "NaN") {
		t.Fatalf("Diff view must never render NaN")
	}

	// Toggle align mode with 't' (progress -> round).
	m, _ = sendKey(t, m, "t")
	if m.diffAlignMode != "round" {
		t.Fatalf("expected diffAlignMode=round after 't', got %q", m.diffAlignMode)
	}
}

func TestExportHTMLToast(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	m, cmd := sendKey(t, m, "e")
	m = applyCmd(t, m, cmd)

	if fb.exportCalls != 1 {
		t.Fatalf("expected 1 ExportHTML call, got %d", fb.exportCalls)
	}
	viewPlain := ansi.Strip(m.View())
	if !strings.Contains(viewPlain, "/tmp/agent-xray-codex-1790.html") {
		t.Fatalf("expected export toast containing output path:\n%s", viewPlain)
	}
}

func TestLiveWatchPreservesUIStateAndCancelsCleanly(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	// Set search query, move to Tab 2 (Waterfall), pick sp-tool-2, open Inspector.
	m.searchQuery = "lock"
	m, _ = sendKey(t, m, "2")
	m.syncWaterfallCursorBySpanID("sp-tool-2")
	m, _ = sendKey(t, m, "i")
	if !m.inspectorOpen || m.inspectorSpanID != "sp-tool-2" {
		t.Fatalf("setup failed: inspectorOpen=%v spanID=%q", m.inspectorOpen, m.inspectorSpanID)
	}

	// Start Live Watch with 'w'.
	m, cmd := sendKey(t, m, "w")
	m = applyCmd(t, m, cmd)
	if !m.watchActive || m.watchState != "active" {
		t.Fatalf("expected active live watch, got active=%v state=%q", m.watchActive, m.watchState)
	}
	if !strings.Contains(ansi.Strip(m.View()), "实时 ●") {
		t.Fatalf("expected 实时 ● pill in top bar")
	}

	// Simulate an incoming WatchEvent that appends a new round & span.
	updated := makeCodex1790Session(true)
	updated.Rounds = append(updated.Rounds, ir.TraceRound{
		RoundIndex: 6, ClockDomainID: "root", SpanID: "sp-r7", Model: "gpt-5.4",
		Usage:                  ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(9000), CacheReadTokens: ir.Int64Ptr(50000), OutputTokens: ir.Int64Ptr(1200)},
		ContextOccupancyTokens: ir.Int64Ptr(59000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200000),
		CacheHitRate: ir.Float64Ptr(0.847),
	})
	updated.Spans = append(updated.Spans, ir.TraceSpan{
		SpanID: "sp-r7", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "Round 7 (live)",
		StartOffsetMs: ir.Int64Ptr(80000), EndOffsetMs: ir.Int64Ptr(83000), DurationMs: ir.Int64Ptr(3000),
		Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true,
	})
	updated.RoundCount = ir.IntPtr(len(updated.Rounds))

	next, _ := m.Update(watchEventMsg{
		seq: m.watchSeq,
		event: WatchEvent{
			LiveState: "active",
			Session:   updated,
		},
	})
	m = next.(Model)

	if m.activeTab != TabWaterfall {
		t.Fatalf("Live Watch reset activeTab to %v", m.activeTab)
	}
	if !m.inspectorOpen {
		t.Fatalf("Live Watch closed Inspector")
	}
	if m.inspectorSpanID != "sp-tool-2" || m.selectedSpanID != "sp-tool-2" {
		t.Fatalf("Live Watch lost selected span: insp=%q sel=%q", m.inspectorSpanID, m.selectedSpanID)
	}
	if m.searchQuery != "lock" {
		t.Fatalf("Live Watch cleared searchQuery: %q", m.searchQuery)
	}
	if len(m.currentSession.Rounds) != 7 {
		t.Fatalf("Live Watch did not update session rounds in place: got %d", len(m.currentSession.Rounds))
	}

	// Idle transition updates pill cleanly.
	next, _ = m.Update(watchEventMsg{
		seq:   m.watchSeq,
		event: WatchEvent{LiveState: "idle"},
	})
	m = next.(Model)
	if !strings.Contains(ansi.Strip(m.View()), "待机") {
		t.Fatalf("expected 待机 pill after idle WatchEvent")
	}

	// Quit cancels watch context cleanly with zero goroutine leak.
	m, quitCmd := sendKey(t, m, "q")
	if quitCmd == nil {
		t.Fatalf("expected tea.Quit command on q")
	}
	<-fb.watchCancelDone
	fb.mu.Lock()
	canceled := fb.watchCtxCanceled
	fb.mu.Unlock()
	if !canceled {
		t.Fatalf("expected watch context canceled on q")
	}
}

func TestKiroNilVsZeroEpistemicRendering(t *testing.T) {
	fb := newFakeBackend()
	m := bootTestModel(t, fb, 140, 40)

	// Navigate to kiro-nil (index 1).
	m, cmd := sendKey(t, m, "j")
	m = applyCmd(t, m, cmd)
	if m.currentSession == nil || m.currentSession.ID != "kiro-nil" {
		t.Fatalf("expected kiro-nil loaded, got %#v", m.currentSession)
	}

	ecgPlain := ansi.Strip(m.View())
	if !strings.Contains(ecgPlain, "缺口 3") {
		t.Fatalf("expected 缺口 3 indicator for Kiro session:\n%s", ecgPlain)
	}
	if !strings.Contains(ecgPlain, "~90.0K") {
		t.Fatalf("expected runtime-estimated ~90.0K peak context:\n%s", ecgPlain)
	}
	if !strings.Contains(ecgPlain, "缓存 —") {
		t.Fatalf("expected 缓存 — (not 0%%) for nil cache hit rate:\n%s", ecgPlain)
	}
	if strings.Contains(ecgPlain, "0.0%") || strings.Contains(ecgPlain, "NaN") {
		t.Fatalf("Kiro nil session must never render fake 0.0%% or NaN:\n%s", ecgPlain)
	}
	if !strings.Contains(ecgPlain, "▒") {
		t.Fatalf("Kiro runtime_estimated ECG must render ▒ estimated bars")
	}
	if !strings.Contains(ecgPlain, "注：缺口 token_usage_unreported") {
		t.Fatalf("expected quiet coverage gap footnote below ECG chart:\n%s", ecgPlain)
	}

	// Waterfall unmeasured tool duration must render ◆ diamond marker.
	m, _ = sendKey(t, m, "2")
	wfPlain := ansi.Strip(m.View())
	if !strings.Contains(wfPlain, "◆") {
		t.Fatalf("expected ◆ unmeasured duration marker in Waterfall:\n%s", wfPlain)
	}

	// Audit Rule Coverage Matrix must mark skipped rule as 已跳过, never 0 findings.
	m, _ = sendKey(t, m, "3")
	auditPlain := ansi.Strip(m.View())
	if !strings.Contains(auditPlain, "已跳过") || !strings.Contains(auditPlain, "token_usage_unreported") {
		t.Fatalf("expected 已跳过 rule with missing gap in Audit view:\n%s", auditPlain)
	}
}

func TestNewProgramConstructors(t *testing.T) {
	fb := newFakeBackend()
	if p := NewProgram(fb, ir.AgentCodex); p == nil {
		t.Fatalf("NewProgram returned nil")
	}
	if p := NewProgramWithRedact(fb, ir.AgentCodex, false); p == nil {
		t.Fatalf("NewProgramWithRedact returned nil")
	}
	if p := NewProgramWithOptions(fb, Options{InitialAgent: ir.AgentCodex, Redact: true, Lang: "en"}); p == nil {
		t.Fatalf("NewProgramWithOptions returned nil")
	}
}

func TestECGYAxisTickNoTruncationAndNewModelWithRedact(t *testing.T) {
	fb := newFakeBackend()
	m := NewModelWithRedact(fb, "", false)
	if m.redact {
		t.Fatalf("NewModelWithRedact(..., false) should initialize redact=false")
	}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = nm.(Model)
	m = applyCmd(t, m, m.Init())

	plain := ansi.Strip(m.View())
	if !strings.Contains(plain, "未脱敏") {
		t.Fatalf("expected 未脱敏 status when initialized with redact=false:\n%s", plain)
	}
	if !strings.Contains(plain, "200.0K  ") {
		t.Fatalf("expected full 6-char quiet Y-axis tick '200.0K  ' without truncation:\n%s", plain)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.loadCalls) == 0 || fb.loadCalls[0].Redact {
		t.Fatalf("expected LoadSession called with Redact=false, got %+v", fb.loadCalls)
	}
}

func TestMinimalistVisualPurityZeroEmojisAndZeroBoxCages(t *testing.T) {
	forbiddenEmojis := []string{"⏳", "⚠", "♻", "⚡", "✖", "📋", "🔍"}
	forbiddenBoxes := []string{"┌", "┐", "└", "┘"}

	for _, lang := range []string{LangZH, LangEN} {
		fb := newFakeBackend()
		m := bootTestModelWithOptions(t, fb, Options{Redact: true, Lang: lang}, 120, 34)

		// Pin session A and load session B briefly to populate Diff, then inspect all views.
		m, _ = sendKey(t, m, "c")
		m, cmd := sendKey(t, m, "j")
		m = applyCmd(t, m, cmd)
		m, _ = sendKey(t, m, "4")
		diffView := ansi.Strip(m.View())

		// Return to rich codex-1790 session.
		m.focus = FocusExplorer
		m.explorerCursor = 0
		m, cmd = sendKey(t, m, "enter")
		m = applyCmd(t, m, cmd)

		m, _ = sendKey(t, m, "1")
		ecgView := ansi.Strip(m.View())

		m, _ = sendKey(t, m, "2")
		wfView := ansi.Strip(m.View())
		if strings.Contains(wfView, "····") {
			t.Fatalf("[%s] Waterfall must float bars in clean whitespace without dot-matrix filler:\n%s", lang, wfView)
		}
		if !strings.Contains(wfView, "━━") {
			t.Fatalf("[%s] Waterfall should render crisp ━━ horizontal bars:\n%s", lang, wfView)
		}
		if strings.Contains(wfView, "[RND]") || strings.Contains(wfView, "[SH ]") {
			t.Fatalf("[%s] Waterfall should use compact lowercase kind tags without brackets:\n%s", lang, wfView)
		}

		m, _ = sendKey(t, m, "3")
		auditView := ansi.Strip(m.View())

		m, _ = sendKey(t, m, "2")
		m, _ = sendKey(t, m, "i")
		inspView := ansi.Strip(m.View())

		for name, view := range map[string]string{
			"ecg":       ecgView,
			"waterfall": wfView,
			"audit":     auditView,
			"diff":      diffView,
			"inspector": inspView,
		} {
			for _, emo := range forbiddenEmojis {
				if strings.Contains(view, emo) {
					t.Fatalf("[%s] %s contained forbidden emoji %q:\n%s", lang, name, emo, view)
				}
			}
			for _, box := range forbiddenBoxes {
				if strings.Contains(view, box) {
					t.Fatalf("[%s] %s contained forbidden outer box border %q:\n%s", lang, name, box, view)
				}
			}
			for _, bracketTag := range []string{"[CDX]", "[AST]", "[CLD]", "[KIR]", "[AGY]"} {
				if strings.Contains(view, bracketTag) {
					t.Fatalf("[%s] %s contained legacy bracketed agent tag %q:\n%s", lang, name, bracketTag, view)
				}
			}
		}

		// Help modal must also have zero forbidden emojis.
		m, _ = sendKey(t, m, "?")
		helpView := ansi.Strip(m.View())
		for _, emo := range forbiddenEmojis {
			if strings.Contains(helpView, emo) {
				t.Fatalf("[%s] help modal contained forbidden emoji %q:\n%s", lang, emo, helpView)
			}
		}

		// Verify 3-pane 140x40 ECG+Inspector split ledger produces zero double-ellipses ("……")
		// and preserves full "native (exact)" without an orphaned "…" header column.
		m, _ = sendKey(t, m, "esc")
		nm, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
		m = nm.(Model)
		m, _ = sendKey(t, m, "1")
		m, _ = sendKey(t, m, "i")
		splitECG := ansi.Strip(m.View())
		if strings.Contains(splitECG, "……") {
			t.Fatalf("[%s] 140x40 3-pane ECG ledger produced double-ellipsis '……':\n%s", lang, splitECG)
		}
		if !strings.Contains(splitECG, "native (exact)") {
			t.Fatalf("[%s] 140x40 3-pane ECG ledger should render unclipped 'native (exact)':\n%s", lang, splitECG)
		}
	}
}
