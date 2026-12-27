package hotspot

import (
	"math"
	"strings"
	"testing"

	"agent-xray/internal/ir"
)

func TestBuildMetricTimeOverlapFlatCumAndSorting(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:     "sess-overlap",
			Agent:  ir.AgentCodex,
			Models: []string{"gpt-5"},
		},
		Rounds: []ir.TraceRound{
			{RoundIndex: 0, SpanID: "r0", Model: "gpt-5"},
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:        "turn-1",
				ClockDomainID: "root",
				Kind:          ir.SpanTurn,
				StartOffsetMs: ir.Int64Ptr(0),
				EndOffsetMs:   ir.Int64Ptr(5000),
				DurationMs:    ir.Int64Ptr(5000),
			},
			{
				// Parent model round [0, 4000] with two overlapping child tools:
				// sh:go test [500, 2500] (2000ms) and rd:pkg/state.go [2000, 3000] (1000ms).
				// Union overlap inside [0, 4000] is [500, 3000] = 2500ms -> llm flat = 1500ms!
				SpanID:        "r0",
				ParentSpanID:  "turn-1",
				ClockDomainID: "root",
				Kind:          ir.SpanModelRound,
				Label:         "Model round 1 (gpt-5)",
				RoundIndex:    ir.IntPtr(0),
				StartOffsetMs: ir.Int64Ptr(0),
				EndOffsetMs:   ir.Int64Ptr(4000),
				DurationMs:    ir.Int64Ptr(4000),
			},
			{
				SpanID:        "batch-1",
				ParentSpanID:  "r0",
				ClockDomainID: "root",
				Kind:          ir.SpanToolBatch,
				StartOffsetMs: ir.Int64Ptr(500),
				EndOffsetMs:   ir.Int64Ptr(3000),
				DurationMs:    ir.Int64Ptr(2500),
			},
			{
				SpanID:        "tc-sh-1",
				ParentSpanID:  "batch-1",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				StartOffsetMs: ir.Int64Ptr(500),
				EndOffsetMs:   ir.Int64Ptr(2500),
				DurationMs:    ir.Int64Ptr(2000),
				Tool: &ir.ToolSpanDetail{
					ToolName:         "Bash",
					ToolCategory:     ir.ToolShell,
					CommandSignature: `cd "/repo/dir" && CGO_ENABLED=0 go test -race -v ./internal/pkg`,
					OutputBytes:      ir.Int64Ptr(12_000),
				},
			},
			{
				SpanID:        "tc-rd-1",
				ParentSpanID:  "batch-1",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				StartOffsetMs: ir.Int64Ptr(2000),
				EndOffsetMs:   ir.Int64Ptr(3000),
				DurationMs:    ir.Int64Ptr(1000),
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Read",
					ToolCategory: ir.ToolRead,
					TargetPath:   "/workspace/repo/pkg/state.go",
					OutputBytes:  ir.Int64Ptr(4_096),
				},
			},
			{
				SpanID:        "cmp-1",
				ParentSpanID:  "turn-1",
				ClockDomainID: "root",
				Kind:          ir.SpanCompaction,
				Label:         "Context compaction (auto)",
				StartOffsetMs: ir.Int64Ptr(4000),
				EndOffsetMs:   ir.Int64Ptr(4500),
				DurationMs:    ir.Int64Ptr(500),
			},
			{
				SpanID:        "wt-1",
				ParentSpanID:  "turn-1",
				ClockDomainID: "root",
				Kind:          ir.SpanWait,
				Label:         "Waiting for approval",
				StartOffsetMs: ir.Int64Ptr(4500),
				EndOffsetMs:   ir.Int64Ptr(5000),
				DurationMs:    ir.Int64Ptr(500),
			},
		},
	}

	p := Build(sess, MetricTime)
	if !p.Measured {
		t.Fatalf("expected Measured=true")
	}
	// Total flat: sh:go test (2000) + llm:gpt-5 (1500) + rd:pkg/state.go (1000) + cmp:auto (500) + wt:approval (500) = 5500.
	if p.Total != 5500 {
		t.Fatalf("expected Total=5500, got %d", p.Total)
	}
	if len(p.Rows) != 5 {
		t.Fatalf("expected 5 rows, got %d: %+v", len(p.Rows), p.Rows)
	}

	wantOrder := []struct {
		key  string
		flat int64
		cum  int64
		span string
	}{
		{"sh:go test", 2000, 2000, "tc-sh-1"},
		{"llm:gpt-5", 1500, 4500, "r0"},
		{"rd:pkg/state.go", 1000, 1000, "tc-rd-1"},
		{"cmp:auto", 500, 500, "cmp-1"},
		{"wt:approval", 500, 500, "wt-1"},
	}
	for i, w := range wantOrder {
		got := p.Rows[i]
		if got.Key != w.key || got.Flat != w.flat || got.Cum != w.cum || got.SampleSpanID != w.span {
			t.Errorf("row[%d] got {Key:%q Flat:%d Cum:%d Span:%q}, want %+v", i, got.Key, got.Flat, got.Cum, got.SampleSpanID, w)
		}
		if math.IsNaN(got.FlatPct) || math.IsInf(got.FlatPct, 0) || math.IsNaN(got.CumPct) || math.IsNaN(got.SumPct) {
			t.Fatalf("row[%d] has non-finite percentage: %+v", i, got)
		}
	}
	if math.Abs(p.Rows[len(p.Rows)-1].SumPct-100.0) > 0.05 {
		t.Errorf("expected final SumPct ~100.0, got %.3f", p.Rows[len(p.Rows)-1].SumPct)
	}
}

func TestBuildMetricTimeSequentialClaudeStyleAndThinkingDedup(t *testing.T) {
	// Claude Code emits SpanThinking with exact same interval as SpanModelRound,
	// and SpanToolCall with ParentSpanID=roundSpanID running AFTER roundSpan ends.
	sess := &ir.TraceSession{
		Rounds: []ir.TraceRound{
			{RoundIndex: 0, SpanID: "r0", Model: "claude-sonnet-4-5"},
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:        "r0",
				ClockDomainID: "root",
				Kind:          ir.SpanModelRound,
				StartOffsetMs: ir.Int64Ptr(0),
				EndOffsetMs:   ir.Int64Ptr(2000),
				DurationMs:    ir.Int64Ptr(2000),
			},
			{
				SpanID:        "think-0",
				ParentSpanID:  "r0",
				ClockDomainID: "root",
				Kind:          ir.SpanThinking,
				StartOffsetMs: ir.Int64Ptr(0),
				EndOffsetMs:   ir.Int64Ptr(2000),
				DurationMs:    ir.Int64Ptr(2000),
			},
			{
				SpanID:        "tool-0",
				ParentSpanID:  "r0",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				StartOffsetMs: ir.Int64Ptr(2000),
				EndOffsetMs:   ir.Int64Ptr(2800),
				DurationMs:    ir.Int64Ptr(800),
				Tool: &ir.ToolSpanDetail{
					ToolName:         "Bash",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "git status --short",
				},
			},
		},
	}

	p := Build(sess, MetricTime)
	if !p.Measured || p.Total != 2800 {
		t.Fatalf("expected Measured=true Total=2800, got Measured=%v Total=%d", p.Measured, p.Total)
	}
	if len(p.Rows) != 2 {
		t.Fatalf("expected 2 rows (llm + sh, thinking deduped), got %+v", p.Rows)
	}
	if p.Rows[0].Key != "llm:claude-sonnet-4-5" || p.Rows[0].Flat != 2000 || p.Rows[0].Cum != 2800 {
		t.Fatalf("unexpected row[0]: %+v", p.Rows[0])
	}
	if p.Rows[1].Key != "sh:git status" || p.Rows[1].Flat != 800 || p.Rows[1].Cum != 800 {
		t.Fatalf("unexpected row[1]: %+v", p.Rows[1])
	}
}

func TestBuildMetricTimeUntimedClampCycleAndZeroTotal(t *testing.T) {
	// 1. Child duration exceeds parent duration with no timestamps -> parent flat clamped to 0.
	sessClamp := &ir.TraceSession{
		Spans: []ir.TraceSpan{
			{SpanID: "p", Kind: ir.SpanSubagent, Label: "worker", DurationMs: ir.Int64Ptr(500)},
			{SpanID: "c", ParentSpanID: "p", Kind: ir.SpanToolCall, DurationMs: ir.Int64Ptr(800), Tool: &ir.ToolSpanDetail{ToolName: "Grep", ToolCategory: ir.ToolSearch, CommandSignature: "TODO"}},
		},
	}
	pClamp := Build(sessClamp, MetricTime)
	if !pClamp.Measured || pClamp.Total != 800 {
		t.Fatalf("expected Total=800, got %+v", pClamp)
	}
	if pClamp.Rows[0].Key != "sr:TODO" || pClamp.Rows[0].Flat != 800 {
		t.Fatalf("expected sr:TODO first with flat 800, got %+v", pClamp.Rows[0])
	}
	if pClamp.Rows[1].Key != "sub:worker" || pClamp.Rows[1].Flat != 0 || pClamp.Rows[1].Cum != 800 {
		t.Fatalf("expected sub:worker clamped flat=0 cum=800, got %+v", pClamp.Rows[1])
	}

	// 2. Unmeasured session (DurationMs == nil everywhere) -> Measured=false, Total=0, TopFiles preserved.
	sessUnmeasured := &ir.TraceSession{
		Spans: []ir.TraceSpan{
			{
				SpanID: "rd-1",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Read",
					ToolCategory: ir.ToolRead,
					TargetPath:   "/repo/pkg/a/b.go",
				},
			},
		},
	}
	pUnm := Build(sessUnmeasured, MetricTime)
	if pUnm.Measured || pUnm.Total != 0 || len(pUnm.Rows) != 0 {
		t.Fatalf("expected Measured=false Total=0 Rows=0, got %+v", pUnm)
	}
	if len(pUnm.TopFiles) != 1 || pUnm.TopFiles[0].ShortPath != "a/b.go" {
		t.Fatalf("expected TopFiles preserved even when unmeasured, got %+v", pUnm.TopFiles)
	}

	// 3. Explicit 0ms durations -> Measured=true, Total=0, zero NaN/Inf.
	sessZero := &ir.TraceSession{
		Spans: []ir.TraceSpan{
			{SpanID: "z1", Kind: ir.SpanCompaction, Label: "auto", DurationMs: ir.Int64Ptr(0)},
		},
	}
	pZero := Build(sessZero, MetricTime)
	if !pZero.Measured || pZero.Total != 0 || len(pZero.Rows) != 1 {
		t.Fatalf("expected Measured=true Total=0 1 row, got %+v", pZero)
	}
	r := pZero.Rows[0]
	if math.IsNaN(r.FlatPct) || math.IsInf(r.FlatPct, 0) || math.IsNaN(r.SumPct) || math.IsNaN(r.CumPct) || r.FlatPct != 0 || r.CumPct != 0 {
		t.Fatalf("expected clean 0%% without NaN/Inf, got %+v", r)
	}

	// 4. Parent cycle must terminate cleanly without panic or infinite recursion.
	sessCycle := &ir.TraceSession{
		Spans: []ir.TraceSpan{
			{SpanID: "a", ParentSpanID: "b", Kind: ir.SpanSubagent, Label: "cycA", DurationMs: ir.Int64Ptr(100)},
			{SpanID: "b", ParentSpanID: "a", Kind: ir.SpanSubagent, Label: "cycB", DurationMs: ir.Int64Ptr(100)},
		},
	}
	pCycle := Build(sessCycle, MetricTime)
	if !pCycle.Measured {
		t.Fatalf("expected cycle session to terminate and report Measured=true")
	}
}

func TestBuildMetricBytesAndTopFilesRanking(t *testing.T) {
	sess := &ir.TraceSession{
		Spans: []ir.TraceSpan{
			{
				SpanID: "s1",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:         "Bash",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "bash -lc 'cat /tmp/dump.log'",
					OutputBytes:      ir.Int64Ptr(140 * 1024),
				},
			},
			{
				SpanID: "s2",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Read",
					ToolCategory: ir.ToolRead,
					TargetPath:   "/repo/pkg/engine/state.go",
					OutputBytes:  ir.Int64Ptr(20 * 1024),
				},
			},
			{
				SpanID: "s3",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Read",
					ToolCategory: ir.ToolRead,
					TargetPath:   "/repo/pkg/engine/state.go",
					OutputBytes:  ir.Int64Ptr(25 * 1024),
				},
			},
			{
				SpanID: "s4",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Edit",
					ToolCategory: ir.ToolWriteEdit,
					TargetPath:   "/repo/pkg/engine/worker.go",
					OutputBytes:  ir.Int64Ptr(64),
				},
			},
			{
				SpanID: "s5",
				Kind:   ir.SpanToolCall,
				Tool: &ir.ToolSpanDetail{
					ToolName:     "Edit",
					ToolCategory: ir.ToolWriteEdit,
					TargetPath:   "/repo/pkg/engine/worker.go",
					OutputBytes:  ir.Int64Ptr(64),
				},
			},
		},
	}

	p := Build(sess, MetricBytes)
	if !p.Measured {
		t.Fatalf("expected MetricBytes Measured=true")
	}
	wantTotal := int64(140*1024 + 20*1024 + 25*1024 + 128)
	if p.Total != wantTotal {
		t.Fatalf("expected Total=%d, got %d", wantTotal, p.Total)
	}
	if len(p.Rows) != 3 {
		t.Fatalf("expected 3 rows, got %+v", p.Rows)
	}
	if p.Rows[0].Key != "sh:cat" || p.Rows[0].SampleSpanID != "s1" {
		t.Fatalf("expected sh:cat top bytes row, got %+v", p.Rows[0])
	}
	if p.Rows[1].Key != "rd:engine/state.go" || p.Rows[1].Count != 2 || p.Rows[1].SampleSpanID != "s3" {
		t.Fatalf("expected rd:engine/state.go with biggest sample s3, got %+v", p.Rows[1])
	}

	// TopFiles: worker.go (2 edits*3 = 6) MUST rank above state.go (2 reads = 2).
	if len(p.TopFiles) != 2 {
		t.Fatalf("expected 2 TopFiles, got %+v", p.TopFiles)
	}
	if p.TopFiles[0].ShortPath != "engine/worker.go" || p.TopFiles[0].Edits != 2 || p.TopFiles[0].Reads != 0 {
		t.Fatalf("expected engine/worker.go ranked first, got %+v", p.TopFiles[0])
	}
	if p.TopFiles[1].ShortPath != "engine/state.go" || p.TopFiles[1].Reads != 2 || p.TopFiles[1].OutputBytes != 45*1024 {
		t.Fatalf("expected engine/state.go ranked second, got %+v", p.TopFiles[1])
	}
}

func TestFormatTopTableAndFormatFolded(t *testing.T) {
	sess := &ir.TraceSession{
		Rounds: []ir.TraceRound{
			{RoundIndex: 0, SpanID: "r0", Model: "claude-sonnet-4-5"},
		},
		Spans: []ir.TraceSpan{
			{SpanID: "sess", ClockDomainID: "root", Kind: ir.SpanSession, DurationMs: ir.Int64Ptr(15000)},
			{SpanID: "turn", ParentSpanID: "sess", ClockDomainID: "root", Kind: ir.SpanTurn, DurationMs: ir.Int64Ptr(15000)},
			{
				SpanID: "r0", ParentSpanID: "turn", ClockDomainID: "root", Kind: ir.SpanModelRound,
				StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(2600), DurationMs: ir.Int64Ptr(2600),
			},
			{
				SpanID: "t0", ParentSpanID: "r0", ClockDomainID: "root", Kind: ir.SpanToolCall,
				StartOffsetMs: ir.Int64Ptr(2600), EndOffsetMs: ir.Int64Ptr(15000), DurationMs: ir.Int64Ptr(12400),
				Tool: &ir.ToolSpanDetail{
					ToolName:         "Bash",
					ToolCategory:     ir.ToolShell,
					CommandSignature: "go test -v ./internal/...",
					OutputBytes:      ir.Int64Ptr(8192),
				},
			},
		},
	}

	tp := Build(sess, MetricTime)
	tblEN := FormatTopTable(tp, 5, "en")
	for _, tok := range []string{"flat", "flat%", "sum%", "cum", "cum%", "times", "frame", "sh:go test", "llm:claude-sonnet-4-5"} {
		if !strings.Contains(tblEN, tok) {
			t.Errorf("expected EN top table to contain %q:\n%s", tok, tblEN)
		}
	}
	tblZH := FormatTopTable(tp, 1, "zh")
	if !strings.Contains(tblZH, "耗时热点") || !strings.Contains(tblZH, "sh:go test") || strings.Contains(tblZH, "llm:claude-sonnet-4-5") {
		t.Errorf("expected ZH limit=1 table to show only top row:\n%s", tblZH)
	}

	foldedTime := FormatFolded(sess, MetricTime)
	wantLines := []string{
		"root;turn;llm:claude-sonnet-4-5 2600",
		"root;turn;llm:claude-sonnet-4-5;sh:go test 12400",
	}
	for _, line := range wantLines {
		if !strings.Contains(foldedTime, line+"\n") {
			t.Errorf("expected folded time stack line %q, got:\n%s", line, foldedTime)
		}
	}

	foldedBytes := FormatFolded(sess, MetricBytes)
	wantBytes := "root;turn;llm:claude-sonnet-4-5;sh:go test 8192\n"
	if foldedBytes != wantBytes {
		t.Errorf("expected folded bytes %q, got %q", wantBytes, foldedBytes)
	}

	// Unmeasured table output should never emit NaN or fake 0ms.
	unmTable := FormatTopTable(Profile{Metric: MetricTime, Measured: false}, 10, "zh")
	if strings.Contains(unmTable, "NaN") || strings.Contains(unmTable, "0ms") {
		t.Errorf("unmeasured table leaked NaN or 0ms: %s", unmTable)
	}
}

func TestActiveDurationMsFoldsIdleGaps(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			WallDurationMs: ir.Int64Ptr(400_000),
		},
		Spans: []ir.TraceSpan{
			{SpanID: "r0", ClockDomainID: "root", Kind: ir.SpanModelRound, StartOffsetMs: ir.Int64Ptr(0), EndOffsetMs: ir.Int64Ptr(2_000), DurationMs: ir.Int64Ptr(2_000)},
			{SpanID: "t0", ClockDomainID: "root", Kind: ir.SpanToolCall, StartOffsetMs: ir.Int64Ptr(2_000), EndOffsetMs: ir.Int64Ptr(3_000), DurationMs: ir.Int64Ptr(1_000)},
			// 385s idle gap (>60s)
			{SpanID: "r1", ClockDomainID: "root", Kind: ir.SpanModelRound, StartOffsetMs: ir.Int64Ptr(388_000), EndOffsetMs: ir.Int64Ptr(390_000), DurationMs: ir.Int64Ptr(2_000)},
		},
	}

	act := ActiveDurationMs(sess)
	if act == nil || *act != 5_000 {
		t.Fatalf("expected active duration 5000ms (folding 385s idle gap), got %v", act)
	}
	if ActiveDurationMs(&ir.TraceSession{}) != nil {
		t.Fatalf("expected nil active duration on empty session")
	}
}

func TestNormalizeShellCmdAndShortPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`cd "/tmp/my project" && CGO_ENABLED=0 go test -race -v ./internal/...`, "go test"},
		{`bash -lc "export FOO=1 && git diff --stat"`, "git diff"},
		{`pnpm run typecheck --filter web`, "pnpm run typecheck"},
		{`echo secret=sk-proj-abc1234567890`, "echo"},
		{`timeout 30 pytest -q tests/`, "pytest"},
		{`// @exec: {"yield_time_ms": 10000}`, "js_exec"},
		{"// @exec: {\"yield_time_ms\": 10000}\nawait eval(\"git log\")", "js_exec"},
		{"#!/usr/bin/env bash\n# run tests\n(cd /tmp/repo && bash -lc \"go vet ./...\")", "go vet"},
		{`//`, ""},
		{`: ; {} ()`, ""},
	}
	for _, tc := range cases {
		if got := normalizeShellCmd(tc.in); got != tc.want {
			t.Errorf("normalizeShellCmd(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Verify punctuation-only CommandSignature falls back to ToolName (never sh://).
	pJS := Build(&ir.TraceSession{
		Spans: []ir.TraceSpan{
			{
				SpanID:     "js-1",
				Kind:       ir.SpanToolCall,
				DurationMs: ir.Int64Ptr(1200),
				Tool: &ir.ToolSpanDetail{
					ToolName:         "exec_command",
					ToolCategory:     ir.ToolShell,
					CommandSignature: `// @exec: {"yield_time_ms": 10000}`,
				},
			},
			{
				SpanID:     "punct-1",
				Kind:       ir.SpanToolCall,
				DurationMs: ir.Int64Ptr(300),
				Tool: &ir.ToolSpanDetail{
					ToolName:         "exec_command",
					ToolCategory:     ir.ToolShell,
					CommandSignature: `//`,
				},
			},
		},
	}, MetricTime)
	if len(pJS.Rows) != 2 || pJS.Rows[0].Key != "sh:js_exec" || pJS.Rows[1].Key != "sh:exec_command" {
		t.Fatalf("unexpected js_exec/punctuation fallback rows: %+v", pJS.Rows)
	}

	if got := ShortPath(`/a/b/c/worker.go`); got != "c/worker.go" {
		t.Errorf("ShortPath unix = %q, want c/worker.go", got)
	}
	if got := ShortPath(`C:\repo\pkg\worker.go`); got != "pkg/worker.go" {
		t.Errorf("ShortPath windows = %q, want pkg/worker.go", got)
	}
	if got := ShortPath(`main.go`); got != "main.go" {
		t.Errorf("ShortPath single = %q, want main.go", got)
	}
}
