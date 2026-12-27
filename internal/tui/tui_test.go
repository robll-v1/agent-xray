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

type fakeHandoffBackend struct {
	*fakeBackend
	handoffCalls []struct {
		sessionID string
		opts      adapters.ParseOptions
		lang      string
	}
	handoffLines int
	handoffErr   error
}

var _ HandoffExporter = (*fakeHandoffBackend)(nil)

func (h *fakeHandoffBackend) CopyHandoff(session *ir.TraceSession, opts adapters.ParseOptions, lang string) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := ""
	if session != nil {
		id = session.ID
	}
	h.handoffCalls = append(h.handoffCalls, struct {
		sessionID string
		opts      adapters.ParseOptions
		lang      string
	}{sessionID: id, opts: opts, lang: lang})
	if h.handoffErr != nil {
		return 0, h.handoffErr
	}
	if h.handoffLines <= 0 {
		return 22, nil
	}
	return h.handoffLines, nil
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
	now := time.Now().Format(time.RFC3339)
	preview := "Bearer [REDACTED:bearer] 正在读取 lock_table.go 排查锁表死锁"
	if !redact {
		preview = "Bearer sk-proj-UNREDACTED-LOCAL-TEST 正在读取 lock_table.go"
	}
	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "codex-1790",
			Agent:           ir.AgentCodex,
			NativeSessionID: "rollout-1790",
			Title:           "Implement, verify, and ship PR #34934 lockservice fix (#1790)",
			CWD:             "/repo/matrixone",
			Models:          []string{"gpt-5.4"},
			SourcePath:      "/tmp/codex/rollout-1790.jsonl",
			SourceFormat:    ir.FormatJSONL,
			SourceSizeBytes: 5_350_000,
			UpdatedAtISO:    now,
			WallDurationMs:  ir.Int64Ptr(420000),
			RoundCount:      ir.IntPtr(6),
			ToolCallCount:   ir.IntPtr(5),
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
			{
				SpanID: "sp-edit-1", ParentSpanID: "sp-r2", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "edit: pkg/lockservice/worker.go",
				RoundIndex: ir.IntPtr(1), StartOffsetMs: ir.Int64Ptr(16100), EndOffsetMs: ir.Int64Ptr(16500), DurationMs: ir.Int64Ptr(400),
				Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true,
				Tool: &ir.ToolSpanDetail{
					ToolName: "edit_file", ToolCategory: ir.ToolWriteEdit, CallID: "call-3",
					TargetPath: "pkg/lockservice/worker.go", OutputBytes: ir.Int64Ptr(2048),
				},
			},
			{
				SpanID: "sp-edit-2", ParentSpanID: "sp-r3", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "edit: pkg/lockservice/worker.go",
				RoundIndex: ir.IntPtr(2), StartOffsetMs: ir.Int64Ptr(28200), EndOffsetMs: ir.Int64Ptr(28500), DurationMs: ir.Int64Ptr(300),
				Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true,
				Tool: &ir.ToolSpanDetail{
					ToolName: "edit_file", ToolCategory: ir.ToolWriteEdit, CallID: "call-4",
					TargetPath: "pkg/lockservice/worker.go", OutputBytes: ir.Int64Ptr(1024),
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
			TotalToolOutputBytes: 216064,
		},
		Redacted: redact,
	}
}

func makeKiroNilSession() *ir.TraceSession {
	yesterday := time.Now().Add(-30 * time.Hour).Format(time.RFC3339)
	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "kiro-nil",
			Agent:           ir.AgentKiro,
			NativeSessionID: "kiro-cli-001",
			Title:           "Kiro Format A nil-token trace",
			Models:          []string{"claude-sonnet-4"},
			SourcePath:      "/tmp/kiro/cli-001.json",
			SourceFormat:    ir.FormatJSONPair,
			SourceSizeBytes: 3_040_000,
			UpdatedAtISO:    yesterday,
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
			SourceSizeBytes: 640_000,
			UpdatedAtISO:    time.Now().Add(-3 * 24 * time.Hour).Format(time.RFC3339),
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
			SourceSizeBytes: 220_000,
			UpdatedAtISO:    time.Now().Add(-10 * 24 * time.Hour).Format(time.RFC3339),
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

// applyCmd runs synchronous or batched tea.Cmds deterministically inside unit tests.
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
	case "backspace":
		msg = tea.KeyMsg{Type: tea.KeyBackspace}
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

// bootIndexModel initializes the model in its default ViewIndex state with sessions loaded.
func bootIndexModel(t *testing.T, b Backend, opts Options, w, h int) Model {
	t.Helper()
	m := NewModelWithOptions(b, opts)
	nm, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	m = nm.(Model)
	m = applyCmd(t, m, m.Init())
	return m
}

// bootDetailModel boots in ViewIndex and presses Enter on row 0 to enter full-screen ViewDetail.
func bootDetailModel(t *testing.T, b Backend, opts Options, w, h int) Model {
	t.Helper()
	m := bootIndexModel(t, b, opts, w, h)
	m, cmd := sendKey(t, m, "enter")
	return applyCmd(t, m, cmd)
}

func containsBrailleInk(s string) bool {
	for _, r := range s {
		if r >= 0x2801 && r <= 0x28FF {
			return true
		}
	}
	return false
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

func TestMasterDetailFlowIndexToDetailAndBackPreservesState(t *testing.T) {
	fb := newFakeBackend()
	m := bootIndexModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// 1. Default startup lands in 100% full-width ViewIndex with ZERO background LoadSession calls!
	if m.viewMode != ViewIndex {
		t.Fatalf("expected startup viewMode=ViewIndex, got %v", m.viewMode)
	}
	fb.mu.Lock()
	bootLoads := len(fb.loadIDs)
	fb.mu.Unlock()
	if bootLoads != 0 {
		t.Fatalf("ViewIndex boot must perform 0 background LoadSession calls, got %d", bootLoads)
	}

	idxPlain := ansi.Strip(m.View())
	if strings.Contains(idxPlain, "代…") {
		t.Fatalf("ViewIndex truncated CJK column header '代理' to '代…':\n%s", idxPlain)
	}
	for _, want := range []string{
		"agent-xray", "今日 1", "近7天 3", "脱敏",
		"● 会话", "a:全部", "/ 搜索",
		"时间", "代理", "任务标题 / 仓库", "模型", "规模", "状态",
		"matrixone · Implement, verify, and ship PR #34934 lockservice fix (#1790)",
		"gpt-5.4", "5.1M · 6r",
		"路径 /repo/matrixone",
	} {
		if !strings.Contains(idxPlain, want) {
			t.Fatalf("ViewIndex missing %q:\n%s", want, idxPlain)
		}
	}

	// 2. Rapid scrolling in ViewIndex (j/k/G/g/Space/b/wheel) stays 0ms instant with ZERO LoadSession storms!
	m, cmd := sendKey(t, m, "j")
	if cmd != nil || m.explorerCursor != 1 {
		t.Fatalf("ViewIndex 'j' expected nil cmd & cursor=1, got cmd=%v cursor=%d", cmd != nil, m.explorerCursor)
	}
	m, cmd = sendKey(t, m, "G")
	if cmd != nil || m.explorerCursor != 3 {
		t.Fatalf("ViewIndex 'G' expected nil cmd & cursor=3, got cmd=%v cursor=%d", cmd != nil, m.explorerCursor)
	}
	m, cmd = sendKey(t, m, "g")
	if cmd != nil || m.explorerCursor != 0 {
		t.Fatalf("ViewIndex 'g' expected nil cmd & cursor=0, got cmd=%v cursor=%d", cmd != nil, m.explorerCursor)
	}
	m, cmd = sendMouse(m, 40, 10, tea.MouseButtonWheelDown, tea.MouseActionPress)
	if cmd != nil || m.explorerCursor != 3 {
		t.Fatalf("ViewIndex wheel down expected nil cmd & cursor=3, got cmd=%v cursor=%d", cmd != nil, m.explorerCursor)
	}
	m, _ = sendKey(t, m, "k") // cursor=2 (claude-clean)
	fb.mu.Lock()
	browseLoads := len(fb.loadIDs)
	fb.mu.Unlock()
	if browseLoads != 0 {
		t.Fatalf("scrolling ViewIndex must NEVER trigger LoadSession, got %d calls", browseLoads)
	}

	// 3. Press Enter on row 2 -> immediately loads claude-clean and enters 100% full-screen ViewDetail!
	m, cmd = sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	if m.viewMode != ViewDetail || m.currentSession == nil || m.currentSession.ID != "claude-clean" {
		t.Fatalf("Enter on ViewIndex row 2 failed: mode=%v sess=%v", m.viewMode, m.currentSession)
	}
	layout := m.computeLayout()
	if layout.explorer.visible || layout.main.width() != 140 {
		t.Fatalf("ViewDetail default must be pure 100%% full-screen (140 cols), got explorer=%v mainW=%d",
			layout.explorer.visible, layout.main.width())
	}

	// 4. Press Esc (when Help & Inspector are closed) -> pops smoothly back to ViewIndex preserving exact cursor=2!
	m, _ = sendKey(t, m, "esc")
	if m.viewMode != ViewIndex || m.explorerCursor != 2 {
		t.Fatalf("Esc from ViewDetail must restore ViewIndex with cursor=2, got mode=%v cursor=%d", m.viewMode, m.explorerCursor)
	}

	// 5. Press '2' directly on ViewIndex -> loads highlighted session and enters ViewDetail on Tab 2 (时间轴)!
	m, cmd = sendKey(t, m, "2")
	m = applyCmd(t, m, cmd)
	if m.viewMode != ViewDetail || m.activeTab != TabWaterfall {
		t.Fatalf("pressing '2' from ViewIndex expected ViewDetail+TabWaterfall, got mode=%v tab=%v", m.viewMode, m.activeTab)
	}

	// 6. Press Backspace -> pops back to ViewIndex preserving cursor=2!
	m, _ = sendKey(t, m, "backspace")
	if m.viewMode != ViewIndex || m.explorerCursor != 2 {
		t.Fatalf("Backspace from ViewDetail expected ViewIndex cursor=2, got mode=%v cursor=%d", m.viewMode, m.explorerCursor)
	}

	// 7. Search '/' in ViewIndex, enter Detail, press Esc -> search query is preserved!
	m, _ = sendKey(t, m, "/")
	for _, ch := range "kiro" {
		m, _ = sendKey(t, m, string(ch))
	}
	m, _ = sendKey(t, m, "enter")
	if m.searchActive || m.searchQuery != "kiro" || len(m.filtered) != 1 {
		t.Fatalf("ViewIndex search failed: active=%v query=%q len=%d", m.searchActive, m.searchQuery, len(m.filtered))
	}
	m, cmd = sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	if m.viewMode != ViewDetail || m.currentSession.ID != "kiro-nil" {
		t.Fatalf("opening filtered kiro session failed")
	}
	m, _ = sendKey(t, m, "esc")
	if m.viewMode != ViewIndex || m.searchQuery != "kiro" || len(m.filtered) != 1 {
		t.Fatalf("returning to ViewIndex must preserve searchQuery='kiro', got mode=%v q=%q len=%d", m.viewMode, m.searchQuery, len(m.filtered))
	}
	// Esc on ViewIndex clears search query back to all 4 sessions.
	m, _ = sendKey(t, m, "esc")
	if m.searchQuery != "" || len(m.filtered) != 4 {
		t.Fatalf("Esc on ViewIndex should clear search back to 4 sessions, got q=%q len=%d", m.searchQuery, len(m.filtered))
	}

	// 8. Toast auto-clears across view/tab transitions & navigation, and opening a DIFFERENT session defaults to Tab 1 (概览)!
	m, _ = sendKey(t, m, "a") // sets filter toast in ViewIndex
	if m.toast == "" {
		t.Fatalf("expected agent filter toast in ViewIndex")
	}
	m, _ = sendKey(t, m, "a") // back to codex? cycle back to ALL
	for m.agentFilter != "" {
		m, _ = sendKey(t, m, "a")
	}
	// Open session 0 (codex-1790) while toast is active -> toast MUST clear and footer shows ViewDetail shortcuts!
	m.explorerCursor = 0
	m, cmd = sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	if m.toast != "" {
		t.Fatalf("entering ViewDetail must clear stale ViewIndex toast, got %q", m.toast)
	}
	if !strings.Contains(ansi.Strip(m.View()), "x 交接") {
		t.Fatalf("ViewDetail footer should show contextual shortcuts after toast cleared:\n%s", ansi.Strip(m.View()))
	}
	// Press '2', press 'z' (sets Timeline scale toast), then press '3' -> toast MUST clear and show Tab 3 shortcuts!
	m, _ = sendKey(t, m, "2")
	m, _ = sendKey(t, m, "z")
	if m.toast == "" {
		t.Fatalf("expected Timeline scale toast after 'z'")
	}
	m, _ = sendKey(t, m, "3")
	if m.toast != "" {
		t.Fatalf("switching tabs must clear stale toast, got %q", m.toast)
	}
	if !strings.Contains(ansi.Strip(m.View()), "m 耗时/体积") {
		t.Fatalf("Tab 3 footer should show 'm 耗时/体积' after toast cleared")
	}
	// While on Tab 3, Esc back to ViewIndex, select DIFFERENT session (row 2 claude-clean), Enter -> MUST land on TabECG (1 概览)!
	m, _ = sendKey(t, m, "esc")
	if m.viewMode != ViewIndex || m.toast != "" {
		t.Fatalf("Esc to ViewIndex must clear toast, got mode=%v toast=%q", m.viewMode, m.toast)
	}
	m.explorerCursor = 2
	m, cmd = sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	if m.viewMode != ViewDetail || m.activeTab != TabECG || m.currentSession.ID != "claude-clean" {
		t.Fatalf("opening a different session via Enter must default to TabECG (1 概览), got mode=%v tab=%v sess=%v",
			m.viewMode, m.activeTab, m.currentSession)
	}
	// Set a toast via 's' and verify cursor/scroll navigation ('l', 'j') clears it cleanly.
	m, _ = sendKey(t, m, "s")
	if m.toast == "" {
		t.Fatalf("expected ECG scale toast after 's'")
	}
	m, _ = sendKey(t, m, "j")
	if m.toast != "" {
		t.Fatalf("navigation key 'j' must clear stale toast, got %q", m.toast)
	}
	m, _ = sendKey(t, m, "esc")

	// 9. Pin [A] via 'c' on row 0 directly from ViewIndex, move to row 1, press 'c' -> jumps straight into full-screen 4 对比!
	m.explorerCursor = 0
	m, cmd = sendKey(t, m, "c")
	m = applyCmd(t, m, cmd)
	if m.viewMode != ViewIndex || m.pinnedSummaryA == nil || m.pinnedSummaryA.ID != "codex-1790" {
		t.Fatalf("first 'c' on ViewIndex should pin codex-1790 as [A] while staying in ViewIndex")
	}
	if !strings.Contains(ansi.Strip(m.View()), "[A]") {
		t.Fatalf("ViewIndex filter bar should show pinned [A] indicator")
	}
	m, _ = sendKey(t, m, "j")
	m, cmd = sendKey(t, m, "c")
	m = applyCmd(t, m, cmd)
	if m.viewMode != ViewDetail || m.activeTab != TabDiff || m.diffReport == nil {
		t.Fatalf("second 'c' on ViewIndex expected immediate full-screen TabDiff with diffReport, got mode=%v tab=%v report=%v",
			m.viewMode, m.activeTab, m.diffReport != nil)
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
			m := bootIndexModel(t, fb, Options{Redact: true, Lang: lang}, w, h)

			checkFrame := func(name string, view string) {
				t.Helper()
				if strings.Contains(view, "NaN") {
					t.Fatalf("[%s] %dx%d %s rendered NaN", lang, w, h, name)
				}
				lines := strings.Split(view, "\n")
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

			// 1. ViewIndex full-screen check.
			checkFrame("view-index", m.View())

			// 2. Pin A (codex-1790) + c on B (kiro-nil) -> Tab 4 Diff.
			m, cmd := sendKey(t, m, "c")
			m = applyCmd(t, m, cmd)
			m, _ = sendKey(t, m, "j")
			m, cmd = sendKey(t, m, "c")
			m = applyCmd(t, m, cmd)
			checkFrame("tab-diff", m.View())

			// 3. Return to ViewIndex and open codex-1790 in ViewDetail.
			m, _ = sendKey(t, m, "esc")
			m.explorerCursor = 0
			m, cmd = sendKey(t, m, "enter")
			m = applyCmd(t, m, cmd)

			// Tab 1: Overview (Braille ECG + Human Story).
			m, _ = sendKey(t, m, "1")
			checkFrame("tab-overview-ecg", m.View())

			// Tab 2: Timeline + Tree.
			m, _ = sendKey(t, m, "2")
			checkFrame("tab-timeline", m.View())
			m, _ = sendKey(t, m, "t")
			checkFrame("tab-tree", m.View())
			m, _ = sendKey(t, m, "t")

			// Tab 3: Hotspots (Time & Bytes).
			m, _ = sendKey(t, m, "3")
			checkFrame("tab-hotspots-time", m.View())
			m, _ = sendKey(t, m, "m")
			checkFrame("tab-hotspots-bytes", m.View())

			// Inspector open + raw CJK payload loaded.
			m, _ = sendKey(t, m, "2")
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
		t.Fatalf("expected loadingSessions=true initially")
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

	// Complete boot in ViewIndex, then enter ViewDetail on codex-1790.
	m := applyCmd(t, raw, raw.Init())
	m, cmd := sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)

	zhPlain := ansi.Strip(m.View())
	for _, want := range []string{
		"← 会话", "● 1 概览", "2 时间轴", "3 热点(3)", "4 对比",
		"脱敏", "快照", "缺口 1",
		"概览 · 上下文心电图",
		"活跃", "跨度", "输入", "输出", "缓存", "峰值", "压缩", "严重",
	} {
		if !strings.Contains(zhPlain, want) {
			t.Fatalf("default Chinese ViewDetail missing %q:\n%s", want, zhPlain)
		}
	}

	// Toggle language to English with 'y'.
	m, _ = sendKey(t, m, "y")
	if m.lang != LangEN {
		t.Fatalf("expected lang=en after 'y', got %q", m.lang)
	}
	enPlain := ansi.Strip(m.View())
	for _, want := range []string{"← Sessions", "● 1 Overview", "2 Timeline", "3 Hotspots(3)", "4 Diff", "redact", "snap"} {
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

func TestResponsiveInspectorAndOptionalQuickSwitcherRail(t *testing.T) {
	fb := newFakeBackend()

	// 1. At 120x36: ViewDetail is 100% full-screen (no permanent sidebar!).
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 120, 36)
	l0 := m.computeLayout()
	if l0.bodyY != 3 {
		t.Fatalf("Header must be strictly 3 lines (TopBar + KPI + Hairline), got bodyY=%d", l0.bodyY)
	}
	if l0.explorer.visible || !l0.main.visible || l0.inspector.visible || l0.main.width() != 120 {
		t.Fatalf("expected pure 120-col full-screen ViewDetail, got %+v", l0)
	}

	// Opening Inspector at 120x36 gives generous side-by-side Main + Inspector!
	m, _ = sendKey(t, m, "2")
	m, _ = sendKey(t, m, "i")
	lOpen := m.computeLayout()
	if !lOpen.main.visible || !lOpen.inspector.visible || lOpen.inspectorOverlay {
		t.Fatalf("expected Main + Inspector split at 120 cols, got %+v", lOpen)
	}
	if lOpen.main.width() < 60 || lOpen.inspector.width() < 38 {
		t.Fatalf("expected generous pane widths at 120 cols, got main=%d insp=%d", lOpen.main.width(), lOpen.inspector.width())
	}

	// 2. At 80x24 (< 96 cols): Inspector overlays Main with clear Esc 返回 header!
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = nm.(Model)
	lNarrow := m.computeLayout()
	if !lNarrow.inspectorOverlay || lNarrow.main.visible {
		t.Fatalf("expected Inspector overlay at 80x24 (< 96), got %+v", lNarrow)
	}
	if !strings.Contains(ansi.Strip(m.View()), "Esc 返回") {
		t.Fatalf("expected Esc 返回 header in narrow overlay Inspector")
	}

	// 3. At 140x40 (>= 140 cols): pressing '[' toggles optional collapsible quick-switcher rail!
	nm, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = nm.(Model)
	m, _ = sendKey(t, m, "esc") // close Inspector
	if m.computeLayout().explorer.visible {
		t.Fatalf("expected quick-switcher rail hidden by default at 140x40")
	}
	m, _ = sendKey(t, m, "[")
	lRail := m.computeLayout()
	if !lRail.explorer.visible || !lRail.main.visible {
		t.Fatalf("expected '[' at 140x40 to toggle optional quick-switcher rail, got %+v", lRail)
	}
	m, _ = sendKey(t, m, "[")
	if m.computeLayout().explorer.visible {
		t.Fatalf("expected second '[' to collapse quick-switcher rail back to 100%% full-screen")
	}
}

func TestDebouncedQuickSwitcherLoadAndCancellation(t *testing.T) {
	fb := newFakeBackend()
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// Open optional quick-switcher rail on 140x40 and focus it.
	m, _ = sendKey(t, m, "[")
	m.focus = FocusExplorer

	// Rapid j, j in rail: cursor updates at 0ms, stale debounce ignored, only final target loaded!
	m, cmd1 := sendKey(t, m, "j")
	if m.explorerCursor != 1 || m.currentSession.ID != "codex-1790" {
		t.Fatalf("rail debounce must update cursor immediately without blanking currentSession")
	}
	m, cmd2 := sendKey(t, m, "j")
	if m.explorerCursor != 2 {
		t.Fatalf("expected immediate cursor=2, got %d", m.explorerCursor)
	}
	_ = cmd1

	staleMsg := loadDebounceMsg{seq: m.debounceSeq - 1, summary: m.filtered[1]}
	next, staleFollow := m.Update(staleMsg)
	m = next.(Model)
	if staleFollow != nil {
		t.Fatalf("stale loadDebounceMsg must be ignored without firing LoadSession")
	}

	m = applyCmd(t, m, cmd2)
	if m.currentSession == nil || m.currentSession.ID != "claude-clean" {
		t.Fatalf("expected claude-clean loaded after final debounce, got %#v", m.currentSession)
	}

	// Test in-flight LoadSession cancellation when moving cursor again.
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

	m.explorerCursor = 3
	m, immCmd := sendKey(t, m, "enter")
	go func() { _ = immCmd() }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for in-flight LoadSession to start")
	}

	m.focus = FocusExplorer
	m, _ = sendKey(t, m, "k")
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected moving rail cursor to cancel in-flight LoadSession context")
	}
}

func TestHoverAwareMouseWheelAndLeftClickHitTesting(t *testing.T) {
	fb := newFakeBackend()
	m := bootIndexModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// 1. Left-click row 0 in ViewIndex -> opens codex-1790 in ViewDetail immediately (0ms)!
	geomIdx := m.computeIndexLayout()
	m, cmd := sendMouse(m, 30, geomIdx.tableStartY, tea.MouseButtonLeft, tea.MouseActionPress)
	if cmd == nil {
		t.Fatalf("left-clicking row in ViewIndex must dispatch immediate LoadSession cmd")
	}
	msg := cmd()
	if _, ok := msg.(sessionLoadedMsg); !ok {
		t.Fatalf("clicking ViewIndex row must load immediately (0ms), got %T", msg)
	}
	next, _ := m.Update(msg)
	m = next.(Model)
	if m.viewMode != ViewDetail || m.currentSession == nil || m.currentSession.ID != "codex-1790" {
		t.Fatalf("expected ViewDetail on codex-1790 after row click, got mode=%v sess=%v", m.viewMode, m.currentSession)
	}

	// 2. Click Top Bar Tab 2 (Timeline) -> switches tab!
	layout := m.computeLayout()
	tab2 := layout.tabs[1]
	m, _ = sendMouse(m, (tab2.x0+tab2.x1)/2, 0, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.activeTab != TabWaterfall {
		t.Fatalf("clicking Tab 2 failed: tab=%v", m.activeTab)
	}

	// 3. Click Waterfall span row -> first click selects, second click opens Inspector!
	layout = m.computeLayout()
	span2Y := layout.main.y0 + waterfallHeaderLines + 2
	m, _ = sendMouse(m, layout.main.x0+6, span2Y, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.selectedSpanID != "sp-tool-1" || m.inspectorOpen {
		t.Fatalf("first click on Waterfall span should select sp-tool-1 without opening Inspector: span=%q open=%v", m.selectedSpanID, m.inspectorOpen)
	}
	m, _ = sendMouse(m, layout.main.x0+6, span2Y, tea.MouseButtonLeft, tea.MouseActionPress)
	if !m.inspectorOpen || m.inspectorSpanID != "sp-tool-1" {
		t.Fatalf("second click should open Inspector on sp-tool-1, got open=%v span=%q", m.inspectorOpen, m.inspectorSpanID)
	}

	// 4. Hover-aware wheel over Inspector while focus is Main -> scrolls Inspector!
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 24})
	m = nm.(Model)
	m.focus = FocusMain
	layout = m.computeLayout()
	m, _ = sendMouse(m, layout.inspector.x0+5, layout.inspector.y0+5, tea.MouseButtonWheelDown, tea.MouseActionPress)
	if m.inspectorScroll != mouseWheelStep {
		t.Fatalf("hover wheel down over Inspector should scroll by %d, got %d", mouseWheelStep, m.inspectorScroll)
	}
	nm, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = nm.(Model)
	m, _ = sendKey(t, m, "esc") // close Inspector

	// 5. Click Tab 1 (Overview) and click Round 3 column on the Braille ECG!
	layout = m.computeLayout()
	tab1 := layout.tabs[0]
	m, _ = sendMouse(m, (tab1.x0+tab1.x1)/2, 0, tea.MouseButtonLeft, tea.MouseActionPress)
	layout = m.computeLayout()
	ecgGeom := m.computeECGPlotGeom(m.currentSession, paneContentWidth(layout.main.width()), layout.bodyH)
	clickX := layout.main.x0 + panePadH(layout.main.width()) + ecgGeom.yAxisW + ecgGeom.roundCellCol(2)
	clickY := layout.main.y0 + ecgGeom.chartStartY
	m, _ = sendMouse(m, clickX, clickY, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.ecgSelectedRoundIdx != 2 {
		t.Fatalf("clicking Braille ECG round 3 column expected ecgSelectedRoundIdx=2, got %d", m.ecgSelectedRoundIdx)
	}

	// 6. Click "← 会话" back button in Top Bar -> pops back to ViewIndex!
	layout = m.computeLayout()
	m, _ = sendMouse(m, (layout.backRect.x0+layout.backRect.x1)/2, 0, tea.MouseButtonLeft, tea.MouseActionPress)
	if m.viewMode != ViewIndex {
		t.Fatalf("clicking '← 会话' should return to ViewIndex, got %v", m.viewMode)
	}
}

func TestBrailleECG189RoundsSmoothCurveAndScaleToggle(t *testing.T) {
	const totalRounds = 189
	rounds := make([]ir.TraceRound, totalRounds)
	spans := make([]ir.TraceSpan, 0, totalRounds)
	for i := 0; i < totalRounds; i++ {
		var occ int64
		switch {
		case i < 60:
			occ = 80_000 + int64(i)*7_500
		case i == 60:
			occ = 140_000
		default:
			occ = 140_000 + int64(i-60)*3_000
		}
		if i == 175 {
			occ = 525_000
		}
		cacheRead := occ * 72 / 100
		fresh := occ - cacheRead
		hit := 0.72
		if i == 120 {
			cacheRead = occ * 15 / 100
			fresh = occ - cacheRead
			hit = 0.15
		}
		spID := fmt.Sprintf("r-%d", i+1)
		r := ir.TraceRound{
			RoundIndex:               i,
			ClockDomainID:            "root",
			SpanID:                   spID,
			Model:                    "claude-opus-4",
			StartOffsetMs:            ir.Int64Ptr(int64(i) * 5000),
			DurationMs:               ir.Int64Ptr(3000),
			Usage:                    ir.TokenLanes{Basis: ir.UsageProviderExact, FreshInputTokens: ir.Int64Ptr(fresh), CacheReadTokens: ir.Int64Ptr(cacheRead), OutputTokens: ir.Int64Ptr(800)},
			ContextOccupancyTokens:   ir.Int64Ptr(occ),
			ContextOccupancyBasis:    ir.OccupancyProviderMeasured,
			ContextWindowLimitTokens: ir.Int64Ptr(1_000_000),
			CacheHitRate:             ir.Float64Ptr(hit),
		}
		if i == 60 {
			r.CompactionMarkerID = "cmp-60"
		}
		if i == 120 {
			r.CacheBreakMarkerID = "brk-120"
		}
		rounds[i] = r
		spans = append(spans, ir.TraceSpan{
			SpanID: spID, ClockDomainID: "root", Kind: ir.SpanModelRound, Label: fmt.Sprintf("Round %d", i+1),
			RoundIndex: ir.IntPtr(i), StartOffsetMs: ir.Int64Ptr(int64(i) * 5000), EndOffsetMs: ir.Int64Ptr(int64(i)*5000 + 3000), DurationMs: ir.Int64Ptr(3000),
			Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true,
		})
	}

	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "long-189r",
			Agent:           ir.AgentClaudeCode,
			NativeSessionID: "cld-189r",
			Title:           "189-round 1M-window session",
			CWD:             "/repo/matrixone",
			Models:          []string{"claude-opus-4"},
			WallDurationMs:  ir.Int64Ptr(950_000),
			RoundCount:      ir.IntPtr(totalRounds),
			Integrity:       ir.IntegrityConsistent,
			HeadlineHealth:  ir.HealthWarning,
		},
		IRVersion: ir.IRVersion,
		Rounds:    rounds,
		Spans:     spans,
		Compactions: []ir.CompactionMarker{
			{ID: "cmp-60", RoundIndex: 60, SpanID: "r-61", Source: ir.CompactionNative, Confidence: ir.ConfidenceExact, BeforeTokens: ir.Int64Ptr(522_500), AfterTokens: ir.Int64Ptr(140_000), DropTokens: ir.Int64Ptr(382_500), DropRatio: ir.Float64Ptr(0.732)},
		},
		CacheBreaks: []ir.CacheBreakMarker{
			{ID: "brk-120", RoundIndex: 120, SpanID: "r-121", PrevRoundIndex: 119, PrevCacheReadTokens: 240_000, CurrCacheReadTokens: 40_000, DropTokens: 200_000, DropRatio: 0.833, AttributedCause: ir.CacheBreakIdleTTLGap},
		},
		Totals: ir.SessionTotals{
			PeakContextTokens:   ir.Int64Ptr(525_000),
			PeakContextBasis:    ir.OccupancyProviderMeasured,
			OverallCacheHitRate: ir.Float64Ptr(0.72),
		},
		Redacted: true,
	}

	fb := &fakeBackend{
		sessions: []ir.TraceSessionSummary{sess.TraceSessionSummary},
		fullByID: map[string]*ir.TraceSession{sess.ID: sess},
	}

	assertNoRightEdgeOrphans := func(t *testing.T, label string, view string, w int) {
		t.Helper()
		for i, rawLine := range strings.Split(view, "\n") {
			if lipgloss.Width(rawLine) > w || ansi.StringWidth(rawLine) > w {
				t.Fatalf("%s line %d overflowed width %d: %q", label, i, w, ansi.Strip(rawLine))
			}
			plain := strings.TrimRight(ansi.Strip(rawLine), " ")
			if plain == "" {
				continue
			}
			fields := strings.Fields(plain)
			if len(fields) > 0 {
				last := fields[len(fields)-1]
				if last == "1" || last == "7" || last == "R" {
					t.Fatalf("%s line %d ended with orphaned clipped token %q:\n%s", label, i, last, plain)
				}
			}
		}
	}

	for _, sz := range [][2]int{{80, 24}, {100, 30}, {120, 36}, {140, 40}, {200, 50}} {
		w, h := sz[0], sz[1]
		m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, w, h)
		m, _ = sendKey(t, m, "1")

		layout := m.computeLayout()
		contentW := paneContentWidth(layout.main.width())
		geom := m.computeECGPlotGeom(sess, contentW, layout.bodyH)
		if geom.row100 != -1 || geom.row75 != -1 {
			t.Fatalf("%dx%d adaptive scale (yMax=%d) must not falsely place 100%%/75%% of 1M inside chart", w, h, geom.yMax)
		}

		view := m.View()
		plain := ansi.Strip(view)
		assertNoRightEdgeOrphans(t, fmt.Sprintf("adaptive-%dx%d", w, h), view, w)

		if strings.Contains(plain, "▒▒▒") {
			t.Fatalf("%dx%d Braille ECG must have ZERO chunky '▒▒▒' staircase blocks:\n%s", w, h, plain)
		}
		if !strings.Contains(plain, "R1–R189") {
			t.Fatalf("%dx%d adaptive Braille ECG clipped or omitted R1–R189:\n%s", w, h, plain)
		}
		if !strings.Contains(plain, "上限 1.00M") {
			t.Fatalf("%dx%d adaptive Braille ECG missing '上限 1.00M':\n%s", w, h, plain)
		}

		// Verify genuine Unicode Braille runes span >70% of chart rows vertically.
		allLines := strings.Split(plain, "\n")
		filledChartRows := 0
		for r := geom.chartStartY; r < geom.chartEndY; r++ {
			rowY := layout.main.y0 + r
			if rowY >= 0 && rowY < len(allLines) && containsBrailleInk(allLines[rowY]) {
				filledChartRows++
			}
		}
		util := float64(filledChartRows) / float64(geom.chartRows)
		if util <= 0.70 {
			t.Fatalf("%dx%d adaptive Braille ECG vertical utilization = %.2f (%d/%d), want > 0.70:\n%s",
				w, h, util, filledChartRows, geom.chartRows, plain)
		}

		// Verify BOTH compaction ↓ and cache-break × pins survived whole-session resampling!
		pinLineY := layout.main.y0 + geom.pinRowY
		if pinLineY < len(allLines) {
			pinLine := allLines[pinLineY]
			if !strings.Contains(pinLine, "↓") || !strings.Contains(pinLine, "×") {
				t.Fatalf("%dx%d Braille pin row lost ↓ or × marker: %q", w, h, pinLine)
			}
		}

		// Press 's' -> switches to window limit scale (1.00M) with unclipped 100% and 75% and R1–R189!
		m, _ = sendKey(t, m, "s")
		if !m.ecgScaleWindow {
			t.Fatalf("%dx%d expected ecgScaleWindow=true after 's'", w, h)
		}
		winView := m.View()
		winPlain := ansi.Strip(winView)
		assertNoRightEdgeOrphans(t, fmt.Sprintf("window-%dx%d", w, h), winView, w)
		if !strings.Contains(winPlain, "100%") || !strings.Contains(winPlain, "75%") || !strings.Contains(winPlain, "R1–R189") {
			t.Fatalf("%dx%d window-scale Braille ECG missing unclipped 100%%/75%%/R1–R189:\n%s", w, h, winPlain)
		}
	}
}

func TestTab1HumanStoryAndTopTouchedFiles(t *testing.T) {
	const (
		hourMs = int64(3_600_000)
		minMs  = int64(60_000)
	)
	wall52h := 52 * hourMs
	turn2Base := 50 * hourMs

	richSess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:             "active-48m",
			Agent:          ir.AgentCodex,
			Title:          "Multi-day 52h session with 48m active work",
			CWD:            "/repo/matrixone",
			Models:         []string{"gpt-5.4"},
			WallDurationMs: ir.Int64Ptr(wall52h),
			RoundCount:     ir.IntPtr(2),
			Integrity:      ir.IntegrityConsistent,
			HeadlineHealth: ir.HealthHealthy,
		},
		IRVersion: ir.IRVersion,
		Rounds: []ir.TraceRound{
			{RoundIndex: 0, ClockDomainID: "root", SpanID: "sp-m1", Model: "gpt-5.4", StartOffsetMs: ir.Int64Ptr(0), DurationMs: ir.Int64Ptr(1680_000), ContextOccupancyTokens: ir.Int64Ptr(120_000), ContextOccupancyBasis: ir.OccupancyProviderMeasured, ContextWindowLimitTokens: ir.Int64Ptr(200_000)},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanSession, Label: "Session", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(wall52h), DurationMs: ir.Int64Ptr(wall52h), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-t1", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanTurn, Label: "Turn 1", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(2580_000), DurationMs: ir.Int64Ptr(2580_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-m1", ParentSpanID: "sp-t1", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "Round 1", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(1680_000), DurationMs: ir.Int64Ptr(1680_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-thk", ParentSpanID: "sp-m1", ClockDomainID: "root", Kind: ir.SpanThinking, Label: "Thinking", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(600_000), DurationMs: ir.Int64Ptr(600_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-sh", ParentSpanID: "sp-t1", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "shell: go test", StartOffsetMs: ir.Int64Ptr(1680_000), EndOffsetMs: ir.Int64Ptr(2580_000), DurationMs: ir.Int64Ptr(900_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "shell", ToolCategory: ir.ToolShell}},
			{SpanID: "sp-rd-1", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "read: config.go", StartOffsetMs: ir.Int64Ptr(turn2Base), EndOffsetMs: ir.Int64Ptr(turn2Base + 120_000), DurationMs: ir.Int64Ptr(120_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "read", ToolCategory: ir.ToolRead, TargetPath: "pkg/config.go"}},
			{SpanID: "sp-rd-2", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "read: config.go", StartOffsetMs: ir.Int64Ptr(turn2Base + 120_000), EndOffsetMs: ir.Int64Ptr(turn2Base + 240_000), DurationMs: ir.Int64Ptr(120_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "read", ToolCategory: ir.ToolRead, TargetPath: "pkg/config.go"}},
			{SpanID: "sp-wr-1", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "edit: worker.go", StartOffsetMs: ir.Int64Ptr(turn2Base + 240_000), EndOffsetMs: ir.Int64Ptr(turn2Base + 276_000), DurationMs: ir.Int64Ptr(36_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "edit", ToolCategory: ir.ToolWriteEdit, TargetPath: "pkg/worker.go"}},
			{SpanID: "sp-wr-2", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "edit: worker.go", StartOffsetMs: ir.Int64Ptr(turn2Base + 276_000), EndOffsetMs: ir.Int64Ptr(turn2Base + 312_000), DurationMs: ir.Int64Ptr(36_000), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "edit", ToolCategory: ir.ToolWriteEdit, TargetPath: "pkg/worker.go"}},
		},
		Redacted: true,
	}

	noFileSess := makeClaudeCleanSession()
	noFileSess.WallDurationMs = ir.Int64Ptr(10 * minMs)
	noFileSess.Spans[0].EndOffsetMs = ir.Int64Ptr(8 * minMs)
	noFileSess.Spans[0].DurationMs = ir.Int64Ptr(8 * minMs)
	unmeasuredSess := makeKiroNilSession()

	fb := &fakeBackend{
		sessions: []ir.TraceSessionSummary{
			richSess.TraceSessionSummary,
			noFileSess.TraceSessionSummary,
			unmeasuredSess.TraceSessionSummary,
		},
		fullByID: map[string]*ir.TraceSession{
			richSess.ID:       richSess,
			noFileSess.ID:     noFileSess,
			unmeasuredSess.ID: unmeasuredSess,
		},
	}

	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 38)
	richPlain := ansi.Strip(m.View())
	for _, want := range []string{
		"Multi-day 52h session with 48m active work",
		"✓ 正常",
		"活跃 48m12s (跨度 52h)",
		"━━━",
		"模型 58%",
		"Shell 31%",
		"读搜 8%",
		"编辑 2%",
		"改: worker.go×2",
		"读: config.go×2",
	} {
		if !strings.Contains(richPlain, want) {
			t.Fatalf("Tab 1 Human Story missing %q:\n%s", want, richPlain)
		}
	}

	// Session with NO file tools must cleanly omit the "改:" / "读:" line.
	m, _ = sendKey(t, m, "esc")
	m.explorerCursor = 1
	m, cmd := sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	noFilePlain := ansi.Strip(m.View())
	if strings.Contains(noFilePlain, "改:") || strings.Contains(noFilePlain, "读:") {
		t.Fatalf("session with no file tools must cleanly omit Top Touched Files line:\n%s", noFilePlain)
	}
	if !strings.Contains(noFilePlain, "耗时 10m00s") {
		t.Fatalf("focused session expected normal '耗时 10m00s' in KPI strip:\n%s", noFilePlain)
	}

	// Unmeasured session (Kiro) shows honest count fallback with ZERO NaN / 0.0%.
	m, _ = sendKey(t, m, "esc")
	m.explorerCursor = 2
	m, cmd = sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	unmPlain := ansi.Strip(m.View())
	if strings.Contains(unmPlain, "NaN") || strings.Contains(unmPlain, "0.0%") {
		t.Fatalf("unmeasured session must never render NaN or 0.0%%:\n%s", unmPlain)
	}
	if !strings.Contains(unmPlain, "耗时未测") || !strings.Contains(unmPlain, "模型 2") || !strings.Contains(unmPlain, "读搜 1") {
		t.Fatalf("unmeasured session missing honest count fallback:\n%s", unmPlain)
	}
	_ = minMs
}

func TestTab3PprofHotspotsMetricToggleJumpAndFullScroll(t *testing.T) {
	fb := newFakeBackend()
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// Switch to Tab 3 (热点).
	m, _ = sendKey(t, m, "3")
	if m.hotspotMetric != HotspotTime {
		t.Fatalf("expected default hotspotMetric=HotspotTime, got %v", m.hotspotMetric)
	}
	timePlain := ansi.Strip(m.View())
	for _, want := range []string{
		"热点排行", "按耗时 (Time)", "独占(flat)", "占比", "累计", "含子(cum)", "次数", "调用帧",
		"go test", "gpt-5.4", "approval",
		"诊断发现 (3)", "压缩抖动 (compaction_thrashing)",
	} {
		if !strings.Contains(timePlain, want) {
			t.Fatalf("Tab 3 Hotspots (Time) missing %q:\n%s", want, timePlain)
		}
	}

	// Verify delegation to internal/hotspot.Build strips shell `cd /tmp/... &&` preamble cleanly!
	cdSess := makeCodex1790Session(true)
	cdSess.Spans = append(cdSess.Spans, ir.TraceSpan{
		SpanID: "sp-cd-py", ClockDomainID: "root", Kind: ir.SpanToolCall,
		Label: "shell: cd /tmp/robll-mo && python3 analyze.py", DurationMs: ir.Int64Ptr(9000),
		Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true,
		Tool: &ir.ToolSpanDetail{
			ToolName: "shell", ToolCategory: ir.ToolShell,
			CommandSignature: "cd /tmp/robll-mo && python3 analyze.py --strict",
			OutputBytes:      ir.Int64Ptr(300000),
		},
	})
	cdProf := buildHotspotProfile(cdSess, HotspotBytes, 12)
	if !cdProf.measured || len(cdProf.rows) == 0 || cdProf.rows[0].frameLabel != "python3" {
		t.Fatalf("expected delegated hotspot.Build to strip 'cd /tmp/... &&' to 'python3', got %+v", cdProf.rows)
	}
	for _, r := range cdProf.rows {
		if strings.Contains(r.frameLabel, "cd /tmp") {
			t.Fatalf("hotspot row leaked raw cd preamble: %+v", r)
		}
	}

	// Verify partial-coverage rule with empty MissingGaps omits dangling trailing " · ".
	partialLines := m.renderRuleCoverageSection([]ir.RuleEvaluationStatus{
		{RuleID: ir.RuleLargeToolOutputAssassin, Status: ir.RuleStatusPartialCoverage, FindingCount: 0},
	}, 90)
	partialJoined := strings.TrimRight(ansi.Strip(strings.Join(partialLines, "\n")), " ")
	if strings.HasSuffix(partialJoined, "·") {
		t.Fatalf("RuleStatusPartialCoverage with empty MissingGaps must not leave trailing '·':\n%s", partialJoined)
	}

	// Press 'm' -> switches to Output Bytes hotspots!
	m, _ = sendKey(t, m, "m")
	if m.hotspotMetric != HotspotBytes {
		t.Fatalf("expected hotspotMetric=HotspotBytes after 'm', got %v", m.hotspotMetric)
	}
	bytesPlain := ansi.Strip(m.View())
	for _, want := range []string{"按输出体积 (Bytes)", "160.0 KiB", "48.0 KiB", "go test", "lockservice/lock_table.go"} {
		if !strings.Contains(bytesPlain, want) {
			t.Fatalf("Tab 3 Hotspots (Bytes) missing %q:\n%s", want, bytesPlain)
		}
	}

	// Press Enter on top Bytes hotspot (sh:go test ./pkg/lockservice) -> jumps straight to Tab 2 Timeline + opens Inspector on sp-tool-1!
	m, _ = sendKey(t, m, "enter")
	if m.activeTab != TabWaterfall || !m.inspectorOpen || m.inspectorSpanID != "sp-tool-1" {
		t.Fatalf("Hotspot Enter jump failed: tab=%v open=%v span=%q", m.activeTab, m.inspectorOpen, m.inspectorSpanID)
	}

	// Close Inspector, return to Tab 3 on compact 80x24 viewport and verify full scrolling reaches Findings + Rule Coverage!
	m, _ = sendKey(t, m, "esc")
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = nm.(Model)
	m, _ = sendKey(t, m, "3")

	sawFindings := false
	sawRuleCoverage := false
	sawRetryStorm := false
	for step := 0; step < 50; step++ {
		m, _ = sendKey(t, m, "j")
		plain := ansi.Strip(m.View())
		if strings.Contains(plain, "compaction_thrashing") {
			sawFindings = true
		}
		if strings.Contains(plain, "规则覆盖") {
			sawRuleCoverage = true
		}
		if strings.Contains(plain, "retry_storm") {
			sawRetryStorm = true
		}
	}
	if !sawFindings || !sawRuleCoverage || !sawRetryStorm {
		t.Fatalf("Tab 3 'j' scrolling must reach Findings (%v), Rule Coverage (%v), and retry_storm (%v)",
			sawFindings, sawRuleCoverage, sawRetryStorm)
	}

	// 'g' jumps back to top; 'G' jumps to bottom; 'b' / 'Space' page cleanly.
	m, _ = sendKey(t, m, "g")
	if m.auditScroll != 0 || m.auditCursor != 0 {
		t.Fatalf("Tab 3 'g' expected scroll=0 cursor=0, got scroll=%d cursor=%d", m.auditScroll, m.auditCursor)
	}
	m, _ = sendKey(t, m, "G")
	bottomScroll := m.auditScroll
	if !strings.Contains(ansi.Strip(m.View()), "retry_storm") {
		t.Fatalf("Tab 3 'G' should reach bottom Rule Coverage")
	}
	m, _ = sendKey(t, m, "b")
	if m.auditScroll >= bottomScroll {
		t.Fatalf("Tab 3 'b' should page up from %d, got %d", bottomScroll, m.auditScroll)
	}
	midScroll := m.auditScroll
	m, _ = sendKey(t, m, " ")
	if m.auditScroll <= midScroll {
		t.Fatalf("Tab 3 Space should page down from %d, got %d", midScroll, m.auditScroll)
	}
}

func TestHandoffExporterShortcutAndFallback(t *testing.T) {
	// 1. Backend implementing HandoffExporter: 'x' copies redacted brief & shows clean toast!
	hb := &fakeHandoffBackend{fakeBackend: newFakeBackend(), handoffLines: 19}
	m := bootDetailModel(t, hb, Options{Redact: true, Lang: LangZH}, 140, 40)

	m, cmd := sendKey(t, m, "x")
	m = applyCmd(t, m, cmd)

	hb.mu.Lock()
	calls := len(hb.handoffCalls)
	firstCall := hb.handoffCalls[0]
	hb.mu.Unlock()
	if calls != 1 || firstCall.sessionID != "codex-1790" || !firstCall.opts.Redact || firstCall.lang != LangZH {
		t.Fatalf("unexpected CopyHandoff call: count=%d first=%+v", calls, firstCall)
	}
	if !strings.Contains(ansi.Strip(m.View()), "已复制脱敏交接简报到剪贴板 (19 行)") {
		t.Fatalf("expected Handoff toast in View:\n%s", ansi.Strip(m.View()))
	}

	// Toggle redact OFF -> 'x' passes Redact=false and marks unredacted in toast.
	m, cmd = sendKey(t, m, "r")
	m = applyCmd(t, m, cmd)
	m, cmd = sendKey(t, m, "x")
	m = applyCmd(t, m, cmd)
	hb.mu.Lock()
	secondCall := hb.handoffCalls[1]
	hb.mu.Unlock()
	if secondCall.opts.Redact {
		t.Fatalf("expected CopyHandoff with Redact=false after toggling 'r'")
	}

	// 2. Plain Backend WITHOUT HandoffExporter: 'x' shows clear hint toast and never crashes!
	plainFB := newFakeBackend()
	m2 := bootDetailModel(t, plainFB, Options{Redact: true, Lang: LangEN}, 140, 40)
	m2, cmd2 := sendKey(t, m2, "x")
	if cmd2 != nil {
		t.Fatalf("plain backend without HandoffExporter should not return async cmd")
	}
	if !strings.Contains(ansi.Strip(m2.View()), "Clipboard Handoff export not enabled") {
		t.Fatalf("expected clear fallback hint toast:\n%s", ansi.Strip(m2.View()))
	}
}

func TestAuditFindingJumpInspectorLazyPayloadAndRedactToggle(t *testing.T) {
	fb := newFakeBackend()
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// Switch to Tab 3 (Hotspots & Audit), move cursor onto first Finding (after hotspot rows), press Enter!
	m, _ = sendKey(t, m, "3")
	doc := m.buildAuditDoc(m.currentSession, m.mainContentWidth())
	m.auditCursor = doc.hotspotCount // first DiagnosticFinding (compaction_thrashing)
	m, _ = sendKey(t, m, "enter")
	if m.activeTab != TabWaterfall || !m.inspectorOpen || m.inspectorSpanID != "sp-tool-1" {
		t.Fatalf("Finding Enter jump failed: tab=%v open=%v span=%q", m.activeTab, m.inspectorOpen, m.inspectorSpanID)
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
	if !strings.Contains(unredactedPlain, "未脱敏") || !strings.Contains(unredactedPlain, "sk-proj-UNREDACTED-LOCAL-TEST") {
		t.Fatalf("expected unredacted content after toggling redact OFF:\n%s", unredactedPlain)
	}

	// Seamless n/p stepping inside Inspector without closing it!
	firstSpan := m.inspectorSpanID
	m, _ = sendKey(t, m, "n")
	if !m.inspectorOpen || m.inspectorSpanID == firstSpan {
		t.Fatalf("expected 'n' to step Inspector forward without closing")
	}
	m, _ = sendKey(t, m, "p")
	if !m.inspectorOpen || m.inspectorSpanID != firstSpan {
		t.Fatalf("expected 'p' to step Inspector back to %q, got %q", firstSpan, m.inspectorSpanID)
	}

	// Esc closes Inspector (staying in ViewDetail), second Esc returns to ViewIndex!
	m, _ = sendKey(t, m, "esc")
	if m.inspectorOpen || m.viewMode != ViewDetail {
		t.Fatalf("first Esc should close Inspector while remaining in ViewDetail")
	}
	m, _ = sendKey(t, m, "esc")
	if m.viewMode != ViewIndex {
		t.Fatalf("second Esc should return to ViewIndex")
	}
}

func TestDiffPinAndBrailleSparklinesEpistemicComparability(t *testing.T) {
	fb := newFakeBackend()
	m := bootIndexModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// Pin A (codex-1790), move to B (kiro-nil), press 'c' -> full-screen Tab 4 Diff!
	m, cmd := sendKey(t, m, "c")
	m = applyCmd(t, m, cmd)
	m, _ = sendKey(t, m, "j")
	m, cmd = sendKey(t, m, "c")
	m = applyCmd(t, m, cmd)

	diffPlain := ansi.Strip(m.View())
	for _, want := range []string{
		"(exact)", "(lower_bound)", "(incomparable_gap)",
		"840.0K", "208.0 KiB", "3x", "78.0%",
		"pkg/lockservice/lock_table.go", "双侧",
	} {
		if !strings.Contains(diffPlain, want) {
			t.Fatalf("Diff view missing %q:\n%s", want, diffPlain)
		}
	}
	if !containsBrailleInk(diffPlain) {
		t.Fatalf("Diff view should render high-res Unicode Braille sparklines:\n%s", diffPlain)
	}
	if strings.Contains(diffPlain, "▒") || strings.Contains(diffPlain, "NaN") {
		t.Fatalf("Diff view must not render chunky ▒ blocks or NaN:\n%s", diffPlain)
	}

	// Toggle align mode with 't' (progress -> round).
	m, _ = sendKey(t, m, "t")
	if m.diffAlignMode != "round" {
		t.Fatalf("expected diffAlignMode=round after 't', got %q", m.diffAlignMode)
	}
}

func TestExportHTMLToast(t *testing.T) {
	fb := newFakeBackend()
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	m, cmd := sendKey(t, m, "e")
	m = applyCmd(t, m, cmd)

	if fb.exportCalls != 1 {
		t.Fatalf("expected 1 ExportHTML call, got %d", fb.exportCalls)
	}
	if !strings.Contains(ansi.Strip(m.View()), "/tmp/agent-xray-codex-1790.html") {
		t.Fatalf("expected export toast containing output path")
	}
}

func TestLiveWatchPreservesUIStateAndCancelsCleanly(t *testing.T) {
	fb := newFakeBackend()
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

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
		t.Fatalf("expected 实时 ● status in top bar")
	}

	// Incoming WatchEvent updates session in-place WITHOUT resetting viewMode/tab/inspector/span/search!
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
		seq:   m.watchSeq,
		event: WatchEvent{LiveState: "active", Session: updated},
	})
	m = next.(Model)

	if m.viewMode != ViewDetail || m.activeTab != TabWaterfall || !m.inspectorOpen {
		t.Fatalf("Live Watch disrupted view state: mode=%v tab=%v open=%v", m.viewMode, m.activeTab, m.inspectorOpen)
	}
	if m.inspectorSpanID != "sp-tool-2" || m.selectedSpanID != "sp-tool-2" || m.searchQuery != "lock" {
		t.Fatalf("Live Watch lost selection/search: insp=%q sel=%q q=%q", m.inspectorSpanID, m.selectedSpanID, m.searchQuery)
	}
	if len(m.currentSession.Rounds) != 7 {
		t.Fatalf("Live Watch did not update rounds in place: got %d", len(m.currentSession.Rounds))
	}

	next, _ = m.Update(watchEventMsg{seq: m.watchSeq, event: WatchEvent{LiveState: "idle"}})
	m = next.(Model)
	if !strings.Contains(ansi.Strip(m.View()), "待机") {
		t.Fatalf("expected 待机 after idle WatchEvent")
	}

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
	m := bootIndexModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 40)

	// Open kiro-nil (index 1).
	m, _ = sendKey(t, m, "j")
	m, cmd := sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	if m.currentSession == nil || m.currentSession.ID != "kiro-nil" {
		t.Fatalf("expected kiro-nil loaded")
	}

	ecgPlain := ansi.Strip(m.View())
	for _, want := range []string{"缺口 3", "~90.0K", "缓存 —", "注：缺口 token_usage_unreported"} {
		if !strings.Contains(ecgPlain, want) {
			t.Fatalf("Kiro Overview missing %q:\n%s", want, ecgPlain)
		}
	}
	if strings.Contains(ecgPlain, "0.0%") || strings.Contains(ecgPlain, "NaN") || strings.Contains(ecgPlain, "▒") {
		t.Fatalf("Kiro nil session must render Braille curve (no ▒, no 0.0%%, no NaN):\n%s", ecgPlain)
	}
	if !containsBrailleInk(ecgPlain) {
		t.Fatalf("Kiro runtime_estimated ECG must render Unicode Braille curve:\n%s", ecgPlain)
	}

	// Timeline unmeasured tool duration must render ◆ diamond marker.
	m, _ = sendKey(t, m, "2")
	if !strings.Contains(ansi.Strip(m.View()), "◆") {
		t.Fatalf("expected ◆ unmeasured duration marker in Timeline")
	}

	// Hotspots & Audit: Time metric shows honest unmeasured notice; Rule Coverage marks skipped!
	m, _ = sendKey(t, m, "3")
	auditPlain := ansi.Strip(m.View())
	if !strings.Contains(auditPlain, "未记录有效耗时遥测") || !strings.Contains(auditPlain, "已跳过") || !strings.Contains(auditPlain, "token_usage_unreported") {
		t.Fatalf("expected honest unmeasured hotspot + 已跳过 rule in Tab 3:\n%s", auditPlain)
	}
}

func TestActiveTimeWaterfallCompressesOvernightGapsAndTurnZoom(t *testing.T) {
	const (
		hourMs = int64(3_600_000)
		minMs  = int64(60_000)
	)
	wallMs := 52 * hourMs
	t2Start := 51*hourMs + 5*minMs

	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "overnight-52h",
			Agent:           ir.AgentCodex,
			NativeSessionID: "rollout-52h",
			Title:           "Overnight 52h debugging session",
			CWD:             "/repo/matrixone",
			Models:          []string{"gpt-5.4"},
			WallDurationMs:  ir.Int64Ptr(wallMs),
			RoundCount:      ir.IntPtr(2),
			ToolCallCount:   ir.IntPtr(2),
			Integrity:       ir.IntegrityConsistent,
			HeadlineHealth:  ir.HealthHealthy,
		},
		IRVersion: ir.IRVersion,
		ClockDomains: []ir.ClockDomain{
			{ClockDomainID: "root", Kind: ir.ClockDomainRoot, Label: "Main Session", ExtentMs: ir.Int64Ptr(wallMs)},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanSession, Label: "Session", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(wallMs), DurationMs: ir.Int64Ptr(wallMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-t2", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanTurn, Label: "Turn 2", StartOffsetMs: ir.Int64Ptr(t2Start), EndOffsetMs: ir.Int64Ptr(t2Start + 5*minMs), DurationMs: ir.Int64Ptr(5 * minMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-t1", ParentSpanID: "sp-ses", ClockDomainID: "root", Kind: ir.SpanTurn, Label: "Turn 1", StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(5 * minMs), DurationMs: ir.Int64Ptr(5 * minMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-r2", ParentSpanID: "sp-t2", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "Round 2", RoundIndex: ir.IntPtr(1), StartOffsetMs: ir.Int64Ptr(t2Start), EndOffsetMs: ir.Int64Ptr(t2Start + 2*minMs), DurationMs: ir.Int64Ptr(2 * minMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-tool-2", ParentSpanID: "sp-r2", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "shell: go test -race ./pkg/lockservice -run TestDeadlock", RoundIndex: ir.IntPtr(1), StartOffsetMs: ir.Int64Ptr(t2Start + 2*minMs), EndOffsetMs: ir.Int64Ptr(t2Start + 5*minMs), DurationMs: ir.Int64Ptr(3 * minMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "shell", ToolCategory: ir.ToolShell}},
			{SpanID: "sp-r1", ParentSpanID: "sp-t1", ClockDomainID: "root", Kind: ir.SpanModelRound, Label: "Round 1", RoundIndex: ir.IntPtr(0), StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(2 * minMs), DurationMs: ir.Int64Ptr(2 * minMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true},
			{SpanID: "sp-tool-1", ParentSpanID: "sp-r1", ClockDomainID: "root", Kind: ir.SpanToolCall, Label: "shell: make build", RoundIndex: ir.IntPtr(0), StartOffsetMs: ir.Int64Ptr(2 * minMs), EndOffsetMs: ir.Int64Ptr(5 * minMs), DurationMs: ir.Int64Ptr(3 * minMs), Outcome: ir.OutcomeSucceeded, StartObserved: true, TerminalObserved: true, Tool: &ir.ToolSpanDetail{ToolName: "shell", ToolCategory: ir.ToolShell}},
		},
		Redacted: true,
	}

	fb := &fakeBackend{
		sessions: []ir.TraceSessionSummary{sess.TraceSessionSummary},
		fullByID: map[string]*ir.TraceSession{sess.ID: sess},
	}
	m := bootDetailModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 36)
	m, _ = sendKey(t, m, "2")

	if m.waterfallScaleMode != ScaleActive {
		t.Fatalf("expected default ScaleActive, got %v", m.waterfallScaleMode)
	}
	activePlain := ansi.Strip(m.View())
	// Full 140-col width renders long shell command completely without cramped 36-col sidebar truncation!
	if !strings.Contains(activePlain, "go test -race ./pkg/lockservice -run TestDeadlock") {
		t.Fatalf("140-col full-width Timeline should display long tool command untruncated:\n%s", activePlain)
	}
	if !strings.Contains(activePlain, "活跃比例 (已折闲置)") || !strings.Contains(activePlain, "闲置 51h00m") {
		t.Fatalf("expected Active scale idle-folded divider:\n%s", activePlain)
	}

	// Verify chronological parent-child order.
	idxT1 := strings.Index(activePlain, "Turn 1")
	idxR1 := strings.Index(activePlain, "Round 1")
	idxTool1 := strings.Index(activePlain, "shell: make build")
	idxIdle := strings.Index(activePlain, "闲置 51h00m")
	idxT2 := strings.Index(activePlain, "Turn 2")
	idxR2 := strings.Index(activePlain, "Round 2")
	if !(idxT1 > 0 && idxT1 < idxR1 && idxR1 < idxTool1 && idxTool1 < idxIdle && idxIdle < idxT2 && idxT2 < idxR2) {
		t.Fatalf("hierarchical ordering broken: T1=%d R1=%d Tool1=%d Idle=%d T2=%d R2=%d",
			idxT1, idxR1, idxTool1, idxIdle, idxT2, idxR2)
	}

	// Cursor skips non-selectable idle divider.
	m.syncWaterfallCursorBySpanID("sp-tool-1")
	m, _ = sendKey(t, m, "j")
	if m.selectedSpanID != "sp-t2" {
		t.Fatalf("expected j to skip idle divider to sp-t2, got %q", m.selectedSpanID)
	}

	// 'z' cycles ScaleActive -> ScaleTurn -> ScaleGlobal -> ScaleActive.
	m, _ = sendKey(t, m, "z")
	if m.waterfallScaleMode != ScaleTurn || !strings.Contains(ansi.Strip(m.View()), "聚焦 Turn 2 (5m00s)") {
		t.Fatalf("expected ScaleTurn focused on Turn 2")
	}
	m, _ = sendKey(t, m, "z")
	if m.waterfallScaleMode != ScaleGlobal || strings.Contains(ansi.Strip(m.View()), "闲置 51h00m") {
		t.Fatalf("expected ScaleGlobal without folded idle divider")
	}
	m, _ = sendKey(t, m, "z")
	if m.waterfallScaleMode != ScaleActive {
		t.Fatalf("expected cycle back to ScaleActive")
	}
}

func TestExplorerSmartNoiseFilterAndNoHollowDotsSpam(t *testing.T) {
	now := time.Now()
	todayISO := now.Format(time.RFC3339)
	olderISO := now.Add(-48 * time.Hour).Format(time.RFC3339)
	olderLabel := now.Add(-48 * time.Hour).In(now.Location()).Format("01-02")

	noisePrompts := []string{
		"Strictly READ-ONLY audit of PR #1234",
		"You are a thorough code reviewer",
		"You are analyzing nightly logs",
		"You are Wave 2 verifier",
		"You are investigating lock timeout",
		"You are this swarm patrol worker",
		"You are the Wave 3 coordinator",
		"interruption: check CI run status",
		"Perform an independent preflight check",
	}

	sessions := make([]ir.TraceSessionSummary, 0, 80)
	fullByID := make(map[string]*ir.TraceSession, 80)

	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("real-%02d", i)
		title := fmt.Sprintf("Fix txn engine conflict #%d", i)
		sizeBytes := int64(250_000)
		tsISO := olderISO
		health := ir.HealthUnknown
		roundCnt := 4
		if i == 0 {
			title = "continue"
			sizeBytes = 42 * 1024 * 1024 / 10
			tsISO = todayISO
			roundCnt = 18
		} else if i == 1 {
			sizeBytes = int64(69 * 1024 * 1024)
			health = ir.HealthWarning
			roundCnt = 120
		}
		sum := ir.TraceSessionSummary{
			ID:              id,
			Agent:           ir.AgentCodex,
			NativeSessionID: id,
			Title:           title,
			CWD:             "/repo/matrixone",
			SourceSizeBytes: sizeBytes,
			UpdatedAtISO:    tsISO,
			RoundCount:      ir.IntPtr(roundCnt),
			HeadlineHealth:  health,
		}
		sessions = append(sessions, sum)
		fullByID[id] = &ir.TraceSession{TraceSessionSummary: sum, IRVersion: ir.IRVersion}
	}

	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("noise-%02d", i)
		sum := ir.TraceSessionSummary{
			ID:              id,
			Agent:           ir.AgentCodex,
			NativeSessionID: id,
			SourceSizeBytes: 24_000,
			UpdatedAtISO:    olderISO,
			HeadlineHealth:  ir.HealthUnknown,
		}
		switch i % 3 {
		case 0:
			sum.ParentSessionID = "real-00"
			sum.Title = "subagent helper slice"
		case 1:
			sum.Title = noisePrompts[(i/3)%len(noisePrompts)]
		case 2:
			sum.Agent = ir.AgentAstra
			sum.CWD = ""
			sum.SourceSizeBytes = 40_000
			sum.Title = "quick patrol status check"
		}
		sessions = append(sessions, sum)
		fullByID[id] = &ir.TraceSession{TraceSessionSummary: sum, IRVersion: ir.IRVersion}
	}

	fb := &fakeBackend{sessions: sessions, fullByID: fullByID}
	m := bootIndexModel(t, fb, Options{Redact: true, Lang: LangZH}, 140, 36)

	if m.noiseFilter != FilterSmart || len(m.filtered) != 20 {
		t.Fatalf("FilterSmart on 80-session corpus expected 20 real sessions, got mode=%v len=%d", m.noiseFilter, len(m.filtered))
	}

	plain := ansi.Strip(m.View())
	for _, want := range []string{"精选 20/80", "f:精选", "4.2M · 18r", "69M · 120r", "matrixone · continue", olderLabel} {
		if !strings.Contains(plain, want) {
			t.Fatalf("ViewIndex missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "◌") {
		t.Fatalf("ViewIndex must NEVER spam hollow '◌' dots:\n%s", plain)
	}

	// 'f' cycles FilterSmart -> FilterAll (80) -> FilterHeavy (2) -> FilterSmart (20).
	m, _ = sendKey(t, m, "f")
	if m.noiseFilter != FilterAll || len(m.filtered) != 80 {
		t.Fatalf("first 'f' expected FilterAll(80), got %v(%d)", m.noiseFilter, len(m.filtered))
	}
	m, _ = sendKey(t, m, "f")
	if m.noiseFilter != FilterHeavy || len(m.filtered) != 2 {
		t.Fatalf("second 'f' expected FilterHeavy(2), got %v(%d)", m.noiseFilter, len(m.filtered))
	}
	if !strings.Contains(ansi.Strip(m.View()), "长/重 2/80") {
		t.Fatalf("expected '长/重 2/80' in macro stats")
	}
	m, _ = sendKey(t, m, "f")
	if m.noiseFilter != FilterSmart || len(m.filtered) != 20 {
		t.Fatalf("third 'f' expected FilterSmart(20), got %v(%d)", m.noiseFilter, len(m.filtered))
	}

	// Small <= 50 corpus must NEVER hide any session under default FilterSmart.
	smallSessions := make([]ir.TraceSessionSummary, 0, 50)
	smallFull := make(map[string]*ir.TraceSession, 50)
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("fix-%02d", i)
		sum := ir.TraceSessionSummary{
			ID: id, Agent: ir.AgentAstra, NativeSessionID: id,
			ParentSessionID: "parent-0", Title: "Strictly READ-ONLY fixture",
			SourceSizeBytes: 1024, HeadlineHealth: ir.HealthUnknown,
		}
		smallSessions = append(smallSessions, sum)
		smallFull[id] = &ir.TraceSession{TraceSessionSummary: sum, IRVersion: ir.IRVersion}
	}
	sm := bootIndexModel(t, &fakeBackend{sessions: smallSessions, fullByID: smallFull}, Options{Redact: true, Lang: LangZH}, 120, 30)
	if len(sm.filtered) != 50 {
		t.Fatalf("FilterSmart must NEVER hide sessions when len <= 50, got %d/50", len(sm.filtered))
	}
}

func TestMinimalistVisualPurityZeroEmojisZeroBoxCagesZeroHollowDots(t *testing.T) {
	forbiddenEmojis := []string{"⏳", "⚠", "♻", "⚡", "✖", "📋", "🔍"}
	forbiddenBoxes := []string{"┌", "┐", "└", "┘"}

	for _, lang := range []string{LangZH, LangEN} {
		fb := newFakeBackend()
		m := bootIndexModel(t, fb, Options{Redact: true, Lang: lang}, 140, 40)

		assertChromeNoBg := func(name, raw string) {
			t.Helper()
			lines := strings.Split(raw, "\n")
			if len(lines) < 4 {
				return
			}
			for _, idx := range []int{0, 1, len(lines) - 2, len(lines) - 1} {
				if strings.Contains(lines[idx], ";48;") || strings.Contains(lines[idx], "[48;") {
					t.Fatalf("[%s] %s chrome line %d emitted forbidden background fill ANSI: %q", lang, name, idx, lines[idx])
				}
			}
		}

		indexRaw := m.View()
		assertChromeNoBg("index", indexRaw)
		indexView := ansi.Strip(indexRaw)

		// Pin A & open Diff on B.
		m, cmd := sendKey(t, m, "c")
		m = applyCmd(t, m, cmd)
		m, _ = sendKey(t, m, "j")
		m, cmd = sendKey(t, m, "c")
		m = applyCmd(t, m, cmd)
		diffRaw := m.View()
		assertChromeNoBg("diff", diffRaw)
		diffView := ansi.Strip(diffRaw)

		// Return to Index and open rich codex-1790.
		m, _ = sendKey(t, m, "esc")
		m.explorerCursor = 0
		m, cmd = sendKey(t, m, "enter")
		m = applyCmd(t, m, cmd)

		m, _ = sendKey(t, m, "1")
		ecgRaw := m.View()
		assertChromeNoBg("overview-ecg", ecgRaw)
		ecgView := ansi.Strip(ecgRaw)

		m, _ = sendKey(t, m, "2")
		wfRaw := m.View()
		assertChromeNoBg("timeline", wfRaw)
		wfView := ansi.Strip(wfRaw)
		if strings.Contains(wfView, "····") {
			t.Fatalf("[%s] Timeline must float bars in pure negative space without dot-matrix filler", lang)
		}
		if !strings.Contains(wfView, "━━") {
			t.Fatalf("[%s] Timeline should render crisp ━━ horizontal bars", lang)
		}

		// Execution Tree ('t') must use rounded '╰─' branches (zero box-corner '└')!
		m, _ = sendKey(t, m, "t")
		treeRaw := m.View()
		assertChromeNoBg("timeline-tree", treeRaw)
		treeView := ansi.Strip(treeRaw)
		if !strings.Contains(treeView, "╰─") {
			t.Fatalf("[%s] Execution Tree should render rounded '╰─' branch:\n%s", lang, treeView)
		}
		m, _ = sendKey(t, m, "t")

		m, _ = sendKey(t, m, "3")
		hotTimeRaw := m.View()
		assertChromeNoBg("hotspots-time", hotTimeRaw)
		hotTimeView := ansi.Strip(hotTimeRaw)
		m, _ = sendKey(t, m, "m")
		hotBytesRaw := m.View()
		assertChromeNoBg("hotspots-bytes", hotBytesRaw)
		hotBytesView := ansi.Strip(hotBytesRaw)

		m, _ = sendKey(t, m, "2")
		m, _ = sendKey(t, m, "i")
		inspRaw := m.View()
		assertChromeNoBg("inspector", inspRaw)
		inspView := ansi.Strip(inspRaw)

		for name, view := range map[string]string{
			"index":          indexView,
			"overview-ecg":   ecgView,
			"timeline":       wfView,
			"timeline-tree":  treeView,
			"hotspots-time":  hotTimeView,
			"hotspots-bytes": hotBytesView,
			"diff":           diffView,
			"inspector":      inspView,
		} {
			for _, emo := range forbiddenEmojis {
				if strings.Contains(view, emo) {
					t.Fatalf("[%s] %s contained forbidden emoji %q:\n%s", lang, name, emo, view)
				}
			}
			for _, box := range forbiddenBoxes {
				if strings.Contains(view, box) {
					t.Fatalf("[%s] %s contained forbidden box border %q:\n%s", lang, name, box, view)
				}
			}
			if strings.Contains(view, "◌") {
				t.Fatalf("[%s] %s contained forbidden hollow '◌' spam:\n%s", lang, name, view)
			}
			if strings.Contains(view, "……") {
				t.Fatalf("[%s] %s contained forbidden double-ellipsis '……':\n%s", lang, name, view)
			}
			for _, bracketTag := range []string{"[CDX]", "[AST]", "[CLD]", "[KIR]", "[AGY]", "[RND]", "[SH ]"} {
				if strings.Contains(view, bracketTag) {
					t.Fatalf("[%s] %s contained legacy bracketed tag %q:\n%s", lang, name, bracketTag, view)
				}
			}
		}

		// Help modal must also have zero forbidden emojis and zero box-cage corners.
		m, _ = sendKey(t, m, "?")
		helpView := ansi.Strip(m.View())
		for _, emo := range forbiddenEmojis {
			if strings.Contains(helpView, emo) {
				t.Fatalf("[%s] help modal contained forbidden emoji %q", lang, emo)
			}
		}
		for _, box := range forbiddenBoxes {
			if strings.Contains(helpView, box) {
				t.Fatalf("[%s] help modal contained forbidden square corner %q", lang, box)
			}
		}
	}
}

func TestNewModelWithRedactAndProgramConstructors(t *testing.T) {
	fb := newFakeBackend()
	m := NewModelWithRedact(fb, "", false)
	if m.redact {
		t.Fatalf("NewModelWithRedact(..., false) should initialize redact=false")
	}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m = nm.(Model)
	m = applyCmd(t, m, m.Init())
	if !strings.Contains(ansi.Strip(m.View()), "未脱敏") {
		t.Fatalf("expected 未脱敏 status on ViewIndex when redact=false")
	}

	m, cmd := sendKey(t, m, "enter")
	m = applyCmd(t, m, cmd)
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.loadCalls) == 0 || fb.loadCalls[0].Redact {
		t.Fatalf("expected LoadSession called with Redact=false, got %+v", fb.loadCalls)
	}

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
