package handoff

import (
	"strings"
	"testing"

	"agent-xray/internal/diagnostics"
	"agent-xray/internal/ir"
	"agent-xray/internal/redact"
	"agent-xray/internal/tokens"
)

func buildTestHandoffSession() (*ir.TraceSession, string) {
	secret := "sk-proj-FAKE9876543210abcdef9876543210"
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:             "handoff-sess-1",
			Agent:          ir.AgentClaudeCode,
			Title:          "Fix compaction thrashing in worker.go token=" + secret,
			CWD:            "/Users/alice/work/repo",
			Models:         []string{"claude-sonnet-4-5"},
			WallDurationMs: ir.Int64Ptr(420_000),
			Integrity:      ir.IntegrityConsistent,
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex:               0,
				ClockDomainID:            "root",
				SpanID:                   "r0",
				Model:                    "claude-sonnet-4-5",
				Usage:                    tokens.NormalizeDisjoint(ir.Int64Ptr(20_000), ir.Int64Ptr(80_000), ir.Int64Ptr(10_000), ir.Int64Ptr(900), nil, ir.UsageProviderExact),
				ContextWindowLimitTokens: ir.Int64Ptr(200_000),
			},
			{
				RoundIndex:               1,
				ClockDomainID:            "root",
				SpanID:                   "r1",
				Model:                    "claude-sonnet-4-5",
				Usage:                    tokens.NormalizeDisjoint(ir.Int64Ptr(15_000), ir.Int64Ptr(25_000), ir.Int64Ptr(5_000), ir.Int64Ptr(700), nil, ir.UsageProviderExact),
				ContextWindowLimitTokens: ir.Int64Ptr(200_000),
			},
		},
		Spans: []ir.TraceSpan{
			{
				SpanID: "r0", ClockDomainID: "root", Kind: ir.SpanModelRound, RoundIndex: ir.IntPtr(0),
				StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(4_500), DurationMs: ir.Int64Ptr(4_500),
				Outcome: ir.OutcomeSucceeded,
			},
			{
				SpanID: "t1", ParentSpanID: "r0", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0),
				StartOffsetMs: ir.Int64Ptr(4_500), EndOffsetMs: ir.Int64Ptr(5_000), DurationMs: ir.Int64Ptr(500),
				Outcome: ir.OutcomeSucceeded,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Read",
					ToolCategory: ir.ToolRead,
					TargetPath:   "/Users/alice/work/repo/pkg/engine/state.go",
					OutputBytes:  ir.Int64Ptr(24 * 1024),
				},
			},
			{
				SpanID: "t2", ParentSpanID: "r0", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(0),
				StartOffsetMs: ir.Int64Ptr(5_000), EndOffsetMs: ir.Int64Ptr(6_200), DurationMs: ir.Int64Ptr(1_200),
				Outcome: ir.OutcomeSucceeded,
				Tool: &ir.ToolSpanDetail{
					ToolName:         "Bash",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "cat /Users/alice/secret.env && echo Bearer secret_tok_1234567890",
					OutputBytes:      ir.Int64Ptr(140 * 1024),
				},
			},
			{
				SpanID: "r1", ClockDomainID: "root", Kind: ir.SpanModelRound, RoundIndex: ir.IntPtr(1),
				StartOffsetMs: ir.Int64Ptr(380_000), EndOffsetMs: ir.Int64Ptr(383_000), DurationMs: ir.Int64Ptr(3_000),
				Outcome: ir.OutcomeSucceeded,
			},
			{
				SpanID: "t3", ParentSpanID: "r1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1),
				StartOffsetMs: ir.Int64Ptr(383_000), EndOffsetMs: ir.Int64Ptr(383_200), DurationMs: ir.Int64Ptr(200),
				Outcome: ir.OutcomeSucceeded,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Edit",
					ToolCategory: ir.ToolWriteEdit,
					TargetPath:   "/Users/alice/work/repo/pkg/engine/worker.go",
					OutputBytes:  ir.Int64Ptr(64),
				},
			},
			{
				SpanID: "t4", ParentSpanID: "r1", ClockDomainID: "root", Kind: ir.SpanToolCall, RoundIndex: ir.IntPtr(1),
				StartOffsetMs: ir.Int64Ptr(383_200), EndOffsetMs: ir.Int64Ptr(385_000), DurationMs: ir.Int64Ptr(1_800),
				Outcome: ir.OutcomeFailed,
				Tool: &ir.ToolSpanDetail{
					ToolName:         "Bash",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "go test ./pkg/engine",
					OutputBytes:      ir.Int64Ptr(512),
					IsError:          ir.BoolPtr(true),
				},
			},
		},
	}
	diagnostics.Analyze(sess)
	return sess, secret
}

func TestGenerateHandoffChineseDefaultRedactionAndConciseness(t *testing.T) {
	sess, secret := buildTestHandoffSession()
	opts := Options{
		Redact: redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"},
		Lang:   "", // default zh
	}

	md := Generate(sess, opts)
	if md == "" {
		t.Fatalf("expected non-empty handoff markdown")
	}

	// Zero secret or home-dir leaks anywhere in output!
	for _, leak := range []string{secret, "secret_tok_1234567890", "/Users/alice"} {
		if strings.Contains(md, leak) {
			t.Fatalf("leaked sensitive value %q in handoff brief:\n%s", leak, md)
		}
	}

	// Verify all required Chinese sections & content.
	for _, want := range []string{
		"## 会话交接摘要 · Claude Code (`claude-sonnet-4-5`)",
		"活跃 `11.2s` / 跨度 `7m00s`",
		"`~/work/repo`",
		"### 任务目标",
		"### 关键文件",
		"`engine/worker.go` (×1)",
		"`engine/state.go` (×1, 24.0 KiB)",
		"### 性能与体积热点",
		"llm:claude-sonnet-4-5",
		"sh:cat",
		"### 发现的问题与阻塞",
		"large_tool_output_assassin",
		"### 最近 3 步操作",
		"sh:go test ./pkg/engine",
		"失败",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("expected ZH handoff brief to contain %q:\n%s", want, md)
		}
	}

	// Concise line count check (~15-28 lines for rich session).
	lineCount := len(strings.Split(strings.TrimRight(md, "\n"), "\n"))
	if lineCount < 14 || lineCount > 30 {
		t.Errorf("expected concise handoff brief (~15-25 lines), got %d lines:\n%s", lineCount, md)
	}
}

func TestGenerateHandoffEnglishAndUnmeasuredHonesty(t *testing.T) {
	sess, secret := buildTestHandoffSession()
	opts := Options{
		Redact: redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"},
		Lang:   "en",
	}

	md := Generate(sess, opts)
	for _, leak := range []string{secret, "secret_tok_1234567890", "/Users/alice"} {
		if strings.Contains(md, leak) {
			t.Fatalf("leaked sensitive value %q in EN handoff brief", leak)
		}
	}
	for _, want := range []string{
		"## Session Handoff Brief · Claude Code (`claude-sonnet-4-5`)",
		"### Task Goal",
		"### Key Files Touched",
		"**Edited**:",
		"**Read**:",
		"### Top Hotspots",
		"**Time Top 3**:",
		"**Output Bloat Top 3**:",
		"### Detected Issues & Blockers",
		"### Last 3 Actions",
		"failed",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("expected EN handoff brief to contain %q:\n%s", want, md)
		}
	}

	// Unmeasured session (nil durations, nil cache hit, nil peak context) -> never emits NaN or fake 0%.
	empty := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:    "kiro-unmeasured",
			Agent: ir.AgentKiro,
		},
	}
	mdEmpty := Generate(empty, Options{Redact: redact.DefaultOptions(), Lang: "en"})
	if strings.Contains(mdEmpty, "NaN") || strings.Contains(mdEmpty, "Inf") || strings.Contains(mdEmpty, "Cache Hit `0.0%`") {
		t.Fatalf("unmeasured handoff brief emitted NaN/Inf or fake 0%%:\n%s", mdEmpty)
	}
	if !strings.Contains(mdEmpty, "Active `—` / Wall `—`") || !strings.Contains(mdEmpty, "Cache Hit `—`") {
		t.Fatalf("expected honest '—' placeholders for unmeasured metrics:\n%s", mdEmpty)
	}

	if Generate(nil, opts) != "" {
		t.Fatalf("expected empty string for nil session")
	}
}

func TestGenerateHandoffRedactsSecretStraddlingGoalBoundaryAndTurnFallback(t *testing.T) {
	boundarySecret := "sk-proj-BOUNDARY1234567890abcdef1234567890"
	// Place secret right across the 180-rune goal truncation boundary inside SpanTurn.TextPreview.
	longIntent := strings.Repeat("a", 168) + " " + boundarySecret + " trailing"
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:    "boundary-1",
			Agent: ir.AgentCodex,
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:      "turn-1",
				Kind:        ir.SpanTurn,
				TextPreview: longIntent,
			},
			{
				SpanID: "rd-home",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Read",
					ToolCategory: ir.ToolRead,
					TargetPath:   "/Users/alice/secret.env",
					OutputBytes:  ir.Int64Ptr(1024),
				},
			},
		},
	}

	md := Generate(sess, Options{
		Redact: redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"},
		Lang:   "zh",
	})

	for _, leak := range []string{"sk-proj-BOUNDARY", boundarySecret, "/Users/alice", "alice/secret.env"} {
		if strings.Contains(md, leak) {
			t.Fatalf("boundary secret or home path %q leaked into handoff:\n%s", leak, md)
		}
	}
	if !strings.Contains(md, "`~/secret.env`") {
		t.Fatalf("expected masked ~/secret.env in handoff:\n%s", md)
	}
}

func TestGenerateHandoffSanitizesBackticksInInlineCodeSpans(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:     "backtick-1",
			Agent:  ir.AgentCodex,
			Title:  "Inspect Codex JS exec",
			Models: []string{"gpt-5"},
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:     "js-1",
				Kind:       ir.SpanToolCall,
				DurationMs: ir.Int64Ptr(950),
				Outcome:    ir.OutcomeSucceeded,
				Tool: &ir.ToolSpanDetail{
					ToolName:         "exec_command",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "await eval('sh')(`git log --oneline -n 5 && echo `date``)",
					OutputBytes:      ir.Int64Ptr(512),
				},
			},
			{
				SpanID:     "js-2",
				Kind:       ir.SpanToolCall,
				DurationMs: ir.Int64Ptr(400),
				Outcome:    ir.OutcomeSucceeded,
				Tool: &ir.ToolSpanDetail{
					ToolName:         "exec_command",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "// @exec: {\"yield_time_ms\": 10000}",
					OutputBytes:      ir.Int64Ptr(256),
				},
			},
		},
	}

	md := Generate(sess, Options{Redact: redact.DefaultOptions(), Lang: "zh"})
	if strings.Contains(md, "sh://") {
		t.Fatalf("found sh:// artifact in handoff:\n%s", md)
	}
	if !strings.Contains(md, "`sh:js_exec`") {
		t.Fatalf("expected sh:js_exec hotspot in handoff:\n%s", md)
	}
	for i, line := range strings.Split(md, "\n") {
		if strings.Count(line, "`")%2 != 0 {
			t.Errorf("line %d has unbalanced backticks (%d): %q", i+1, strings.Count(line, "`"), line)
		}
	}
}
