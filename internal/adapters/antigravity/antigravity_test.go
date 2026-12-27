package antigravity

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

func TestAntigravityDefaultRoots(t *testing.T) {
	a := New()
	if a.Kind() != ir.AgentAntigravity {
		t.Fatalf("Kind() = %q, want %q", a.Kind(), ir.AgentAntigravity)
	}
	roots := a.DefaultRoots("/Users/tester")
	want := filepath.Join("/Users/tester", ".gemini", "antigravity")
	if len(roots) != 1 || roots[0] != want {
		t.Fatalf("DefaultRoots() = %v, want [%s]", roots, want)
	}
}

func TestAntigravityDiscoverPrefersFullAndReadsChmod0444DB(t *testing.T) {
	tmpRoot := t.TempDir()
	// Copy testdata/brain into tmpRoot/brain
	for _, rel := range []string{
		"brain/conv-parent-001/.system_generated/logs/transcript_full.jsonl",
		"brain/conv-parent-001/.system_generated/logs/transcript.jsonl",
		"brain/conv-child-002/.system_generated/logs/transcript.jsonl",
	} {
		data, err := os.ReadFile(filepath.Join("testdata", rel))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tmpRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dbPath := filepath.Join(tmpRoot, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT,
			workspace_uris TEXT,
			parent_conversation_id TEXT,
			nesting_depth INTEGER,
			agent_name TEXT,
			status TEXT,
			last_modified_time TEXT,
			not_fully_idle INTEGER
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES ('conv-parent-001', 'Parent X-Ray Run', '["file:///tmp/ag-repo"]', '', 0, 'coordinator', 'IDLE', '2026-12-25 11:00:14', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO conversation_summaries VALUES ('conv-child-002', 'Child Subagent', '["file:///tmp/ag-repo"]', 'conv-parent-001', 1, 'adapters-a', 'IDLE', '2026-12-25 11:02:01', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dbPath, 0o644) }()

	a := New()
	summaries, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 sessions, got %d: %+v", len(summaries), summaries)
	}

	// Ensure ZERO -wal or -shm files were created.
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Errorf("unexpected -wal file created on read-only DB")
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Errorf("unexpected -shm file created on read-only DB")
	}

	byID := make(map[string]ir.TraceSessionSummary)
	for _, s := range summaries {
		byID[s.NativeSessionID] = s
	}

	p := byID["conv-parent-001"]
	if !strings.HasSuffix(p.SourcePath, "transcript_full.jsonl") {
		t.Errorf("expected transcript_full.jsonl preference, got %q", p.SourcePath)
	}
	if p.Title != "Parent X-Ray Run" || p.CWD != "/tmp/ag-repo" {
		t.Errorf("parent enrichment mismatch: title=%q cwd=%q", p.Title, p.CWD)
	}

	c := byID["conv-child-002"]
	if !strings.HasSuffix(c.SourcePath, "transcript.jsonl") {
		t.Errorf("expected transcript.jsonl fallback, got %q", c.SourcePath)
	}
	if c.ParentSessionID != "antigravity:conv-parent-001" {
		t.Errorf("child ParentSessionID = %q, want antigravity:conv-parent-001", c.ParentSessionID)
	}

	// Parse parent and verify SubagentSessionIDs enrichment from sibling DB!
	parsedParent, err := a.Parse(p, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse parent error: %v", err)
	}
	if len(parsedParent.SubagentSessionIDs) != 1 || parsedParent.SubagentSessionIDs[0] != "antigravity:conv-child-002" {
		t.Errorf("SubagentSessionIDs = %v, want [antigravity:conv-child-002]", parsedParent.SubagentSessionIDs)
	}
}

func TestAntigravityParseExclusiveTokensCheckpointAnd1sZeroDeltaGuard(t *testing.T) {
	a := New()
	parentPath := filepath.Join("testdata", "brain", "conv-parent-001", ".system_generated", "logs", "transcript_full.jsonl")
	sess, err := a.Parse(ir.TraceSessionSummary{SourcePath: parentPath}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if len(sess.Rounds) != 2 {
		t.Fatalf("len(Rounds) = %d, want 2", len(sess.Rounds))
	}

	// CRITICAL Exclusive Invariant:
	// input_tokens=2500 (exclusive!), cache_read_tokens=48000, output_tokens=320
	// -> FreshInput=2500, CacheRead=48000, MeasuredInput=50500, ContextOccupancy=50500 (provider_measured),
	//    CacheCreation=nil, Reasoning=nil, Basis=provider_partial.
	r0 := sess.Rounds[0]
	if r0.Usage.Basis != ir.UsageProviderPartial {
		t.Errorf("r0.Usage.Basis = %q, want provider_partial", r0.Usage.Basis)
	}
	assertInt64Ptr(t, "r0.FreshInput", r0.Usage.FreshInputTokens, 2500)
	assertInt64Ptr(t, "r0.CacheRead", r0.Usage.CacheReadTokens, 48000)
	assertInt64Ptr(t, "r0.MeasuredInput", r0.Usage.MeasuredInputTokens, 50500)
	assertInt64Ptr(t, "r0.Output", r0.Usage.OutputTokens, 320)
	if r0.Usage.CacheCreationTokens != nil {
		t.Errorf("r0.CacheCreationTokens = %v, want nil", *r0.Usage.CacheCreationTokens)
	}
	if r0.Usage.ReasoningTokens != nil {
		t.Errorf("r0.ReasoningTokens = %v, want nil", *r0.Usage.ReasoningTokens)
	}
	assertInt64Ptr(t, "r0.ContextOccupancy", r0.ContextOccupancyTokens, 50500)
	if r0.ContextOccupancyBasis != ir.OccupancyProviderMeasured {
		t.Errorf("r0.ContextOccupancyBasis = %q, want provider_measured", r0.ContextOccupancyBasis)
	}

	// Native CHECKPOINT compaction: before=84000 (from checkpoint input+cache_read), after=20000 (round 1: 1500+18500) -> drop=64000.
	if len(sess.Compactions) != 1 {
		t.Fatalf("len(Compactions) = %d, want 1", len(sess.Compactions))
	}
	cm := sess.Compactions[0]
	if cm.Source != ir.CompactionNative || cm.Confidence != ir.ConfidenceExact {
		t.Errorf("checkpoint compaction = %+v, want native/exact", cm)
	}
	assertInt64Ptr(t, "cm.BeforeTokens", cm.BeforeTokens, 84000)
	assertInt64Ptr(t, "cm.AfterTokens", cm.AfterTokens, 20000)
	assertInt64Ptr(t, "cm.DropTokens", cm.DropTokens, 64000)

	// Positional tool pairing & 1-second timestamp precision guard:
	// Round 0 had 2 parallel tools (read_file at 0s delta, run_command at 1s delta in a 2-tool batch) -> BOTH must have DurationMs == nil!
	// Round 1 had 1 single tool (go test ./... at +3s delta) -> DurationMs == 3000, IsVerificationCmd == true, ExitCode == 0.
	var tools []*ir.TraceSpan
	for i := range sess.Spans {
		if sess.Spans[i].Kind == ir.SpanToolCall {
			tools = append(tools, &sess.Spans[i])
		}
	}
	if len(tools) != 3 {
		t.Fatalf("expected 3 paired tools, got %d", len(tools))
	}
	if tools[0].Tool.ToolName != "read_file" || tools[0].Tool.TargetPath != "/tmp/ag-repo/main.go" {
		t.Errorf("tool[0] = %+v", tools[0].Tool)
	}
	if tools[0].DurationMs != nil {
		t.Errorf("tool[0] (0s delta on 1s timestamp) MUST have DurationMs == nil, got %d", *tools[0].DurationMs)
	}
	if strings.Contains(tools[0].Tool.OutputPreview, "sk-secretkey1234567890abcdef") {
		t.Errorf("secret was not redacted in OutputPreview: %q", tools[0].Tool.OutputPreview)
	}
	if tools[1].Tool.ToolName != "run_command" || tools[1].DurationMs != nil {
		t.Errorf("tool[1] (parallel batch on 1s timestamp) MUST have DurationMs == nil, got %v", tools[1].DurationMs)
	}
	if tools[2].Tool.ToolName != "run_command" || !tools[2].Tool.IsVerificationCmd {
		t.Errorf("tool[2] expected verification run_command, got %+v", tools[2].Tool)
	}
	assertInt64Ptr(t, "tool[2].DurationMs", tools[2].DurationMs, 3000)
	if tools[2].Tool.ExitCode == nil || *tools[2].Tool.ExitCode != 0 {
		t.Errorf("tool[2].ExitCode = %v, want 0", tools[2].Tool.ExitCode)
	}
	if tools[2].Tool.SourceRef == nil || tools[2].Tool.ResultSourceRef == nil {
		t.Errorf("expected both SourceRef and ResultSourceRef on tool[2]")
	}

	// Verify exact SourceByteRef slice matches file on disk.
	rawFile, err := os.ReadFile(tools[2].Tool.ResultSourceRef.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	ref := tools[2].Tool.ResultSourceRef
	slice := string(rawFile[ref.ByteOffset : ref.ByteOffset+ref.ByteLength])
	if !strings.Contains(slice, `"step_index":6`) || !strings.Contains(slice, `"PASS`) {
		t.Errorf("ResultSourceRef slice mismatch: %q", slice)
	}

	// Mandatory CoverageGaps check!
	gapSet := make(map[ir.CoverageGapCode]bool)
	for _, g := range sess.CoverageGaps {
		gapSet[g.Code] = true
	}
	for _, required := range []ir.CoverageGapCode{
		ir.GapCoarseTimestamps1s,
		ir.GapCacheWriteLaneUnreported,
		ir.GapThinkingTokensUnreported,
		ir.GapToolCallIDUnpairedPositional,
		ir.GapToolDurationUnmeasured,
	} {
		if !gapSet[required] {
			t.Errorf("missing mandatory CoverageGap %q in %+v", required, sess.CoverageGaps)
		}
	}

	// Malformed line -> IntegrityDegraded.
	if sess.Integrity != ir.IntegrityDegraded {
		t.Errorf("Integrity = %q, want degraded", sess.Integrity)
	}
}

func TestAntigravitySingleToolZeroSecondDeltaAndTruncatedFields(t *testing.T) {
	a := New()
	childPath := filepath.Join("testdata", "brain", "conv-child-002", ".system_generated", "logs", "transcript.jsonl")
	sess, err := a.Parse(ir.TraceSessionSummary{SourcePath: childPath}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse child error: %v", err)
	}
	var tool *ir.TraceSpan
	for i := range sess.Spans {
		if sess.Spans[i].Kind == ir.SpanToolCall {
			tool = &sess.Spans[i]
		}
	}
	if tool == nil {
		t.Fatalf("expected 1 tool span")
	}
	// Single tool call with identical 1-second timestamp -> MUST NOT claim 0ms!
	if tool.DurationMs != nil {
		t.Errorf("single tool with 0s delta MUST have DurationMs == nil, got %d", *tool.DurationMs)
	}

	gapSet := make(map[ir.CoverageGapCode]bool)
	for _, g := range sess.CoverageGaps {
		gapSet[g.Code] = true
	}
	if !gapSet[ir.GapToolDurationUnmeasured] {
		t.Errorf("expected %q for 0s delta tool", ir.GapToolDurationUnmeasured)
	}
	if !gapSet[ir.GapToolOutputTruncatedInSource] {
		t.Errorf("expected %q when truncated_fields present", ir.GapToolOutputTruncatedInSource)
	}
}

func TestAntigravityRealCorpusReadOnlySmoke(t *testing.T) {
	if os.Getenv("AGENT_XRAY_REAL_SMOKE") != "1" {
		t.Skip("set AGENT_XRAY_REAL_SMOKE=1 to run read-only real-corpus check")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	a := New()
	opts := adapters.DefaultParseOptions()
	t0 := time.Now()
	sums, err := a.Discover(a.DefaultRoots(home), opts)
	dDisc := time.Since(t0)
	if err != nil {
		t.Fatalf("Discover real antigravity failed: %v", err)
	}
	t.Logf("Antigravity Discover: %d sessions in %v", len(sums), dDisc)
	if len(sums) == 0 {
		return
	}
	maxIdx := 0
	for i, s := range sums {
		if s.SourceSizeBytes > sums[maxIdx].SourceSizeBytes {
			maxIdx = i
		}
	}
	for _, idx := range []int{0, maxIdx} {
		tp := time.Now()
		sess, err := a.Parse(sums[idx], opts)
		dp := time.Since(tp)
		if err != nil {
			t.Fatalf("Parse real antigravity %s failed: %v", sums[idx].ID, err)
		}
		t.Logf("Antigravity Parse %s (size=%dB) in %v: rounds=%d tools=%d compactions=%d gaps=%d issues=%d subagents=%d",
			sess.ID, sess.SourceSizeBytes, dp, len(sess.Rounds), *sess.ToolCallCount, len(sess.Compactions), len(sess.CoverageGaps), len(sess.IntegrityIssues), len(sess.SubagentSessionIDs))
	}
}

func assertInt64Ptr(t *testing.T, label string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = nil, want %d", label, want)
		return
	}
	if *got != want {
		t.Errorf("%s = %d, want %d", label, *got, want)
	}
}

func TestAntigravityMultiTurnChronologicalOrderAndCleanTitle(t *testing.T) {
	tmpRoot := t.TempDir()
	logPath := filepath.Join(tmpRoot, "brain", "conv-multi-01", ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-25T11:00:00Z","content":"<USER_REQUEST>\nFix parser panic\n</USER_REQUEST>\n<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T11:00:02Z","model":"gemini-3-pro","input_tokens":1000,"cache_read_tokens":5000,"output_tokens":100,"tool_calls":[{"name":"read_file","args":{"Path":"/tmp/a.go"}}]}`,
		`{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-25T11:00:04Z","content":"package a"}`,
		`{"step_index":3,"type":"USER_INPUT","status":"DONE","created_at":"2026-12-25T11:02:00Z","content":"Run tests"}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-25T11:02:03Z","model":"gemini-3-pro","input_tokens":1200,"cache_read_tokens":6000,"output_tokens":90,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}`,
		`{"step_index":5,"type":"GENERIC","status":"DONE","created_at":"2026-12-25T11:02:06Z","content":"PASS","exit_code":0}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	sums, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(sums), err)
	}
	if sums[0].Title != "Fix parser panic" {
		t.Fatalf("Discover Title=%q want 'Fix parser panic'", sums[0].Title)
	}
	if sums[0].UpdatedAtISO == "" || sums[0].SourceMtimeUnix <= 0 || sums[0].SourceSizeBytes <= 0 {
		t.Fatalf("Discover missing Explorer metadata: %+v", sums[0])
	}

	sess, err := a.Parse(sums[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if sess.Title != "Fix parser panic" {
		t.Fatalf("Parse Title=%q want 'Fix parser panic'", sess.Title)
	}

	seen := make(map[string]int, len(sess.Spans))
	var t1Pos, r1Pos, tool1Pos, t2Pos, r2Pos, tool2Pos int = -1, -1, -1, -1, -1, -1
	var turn1Span ir.TraceSpan
	for i, sp := range sess.Spans {
		if sp.ParentSpanID != "" {
			pPos, ok := seen[sp.ParentSpanID]
			if !ok || pPos >= i {
				t.Fatalf("span[%d] %s has parent %q not emitted before it", i, sp.SpanID, sp.ParentSpanID)
			}
		}
		seen[sp.SpanID] = i
		switch {
		case sp.Kind == ir.SpanTurn && strings.HasPrefix(sp.Label, "Turn 1"):
			t1Pos = i
			turn1Span = sp
		case sp.Kind == ir.SpanTurn && strings.HasPrefix(sp.Label, "Turn 2"):
			t2Pos = i
		case sp.Kind == ir.SpanModelRound && sp.RoundIndex != nil && *sp.RoundIndex == 0:
			r1Pos = i
		case sp.Kind == ir.SpanModelRound && sp.RoundIndex != nil && *sp.RoundIndex == 1:
			r2Pos = i
		case sp.Kind == ir.SpanToolCall && sp.RoundIndex != nil && *sp.RoundIndex == 0:
			tool1Pos = i
		case sp.Kind == ir.SpanToolCall && sp.RoundIndex != nil && *sp.RoundIndex == 1:
			tool2Pos = i
		}
	}
	if !(t1Pos >= 0 && t1Pos < r1Pos && r1Pos < tool1Pos && tool1Pos < t2Pos && t2Pos < r2Pos && r2Pos < tool2Pos) {
		t.Fatalf("Antigravity spans out of order: t1=%d r1=%d tool1=%d t2=%d r2=%d tool2=%d", t1Pos, r1Pos, tool1Pos, t2Pos, r2Pos, tool2Pos)
	}
	assertInt64Ptr(t, "turn1Span.DurationMs", turn1Span.DurationMs, 4000)
}
