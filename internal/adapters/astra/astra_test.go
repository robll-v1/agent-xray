package astra

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

func TestAstraDefaultRoots(t *testing.T) {
	a := New()
	if a.Kind() != ir.AgentAstra {
		t.Fatalf("Kind() = %q, want %q", a.Kind(), ir.AgentAstra)
	}
	roots := a.DefaultRoots("/Users/tester")
	want := filepath.Join("/Users/tester", ".astra", "sessions")
	if len(roots) != 1 || roots[0] != want {
		t.Fatalf("DefaultRoots() = %v, want [%s]", roots, want)
	}
}

func TestAstraDiscoverSkipsSidecarsAndEnrichesWorkspace(t *testing.T) {
	a := New()
	root := filepath.Join("testdata", "sessions")
	summaries, err := a.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 primary journals (skipping step_events/conversation_log), got %d: %+v", len(summaries), summaries)
	}

	byID := make(map[string]ir.TraceSessionSummary)
	for _, s := range summaries {
		byID[s.NativeSessionID] = s
	}

	s1, ok := byID["11111111-1111-1111-1111-111111111111"]
	if !ok {
		t.Fatalf("missing session 11111111-1111-1111-1111-111111111111")
	}
	if s1.CWD != "/tmp/demo-repo" {
		t.Errorf("CWD = %q, want /tmp/demo-repo", s1.CWD)
	}
	if s1.ParentSessionID != "astra:00000000-0000-0000-0000-000000000001" {
		t.Errorf("ParentSessionID = %q, want astra:00000000-0000-0000-0000-000000000001", s1.ParentSessionID)
	}
	if !strings.Contains(s1.Title, "Inspect auth flow") {
		t.Errorf("Title = %q, want substring 'Inspect auth flow'", s1.Title)
	}
}

func TestAstraParseKimiPartialUsageSidecarsAndByteRef(t *testing.T) {
	a := New()
	root := filepath.Join("testdata", "sessions")
	summaries, err := a.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	var target ir.TraceSessionSummary
	for _, s := range summaries {
		if s.NativeSessionID == "11111111-1111-1111-1111-111111111111" {
			target = s
			break
		}
	}

	opts := adapters.DefaultParseOptions()
	opts.MaxPreviewRunes = 64
	sess, err := a.Parse(target, opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if sess.IRVersion != ir.IRVersion {
		t.Errorf("IRVersion = %d, want %d", sess.IRVersion, ir.IRVersion)
	}
	if len(sess.Rounds) != 2 {
		t.Fatalf("len(Rounds) = %d, want 2", len(sess.Rounds))
	}

	// Critical Kimi quirk: tokens_in and cache_creation_tokens MUST remain nil, NOT 0!
	r0 := sess.Rounds[0]
	if r0.Usage.Basis != ir.UsageProviderPartial {
		t.Errorf("r0.Usage.Basis = %q, want %q", r0.Usage.Basis, ir.UsageProviderPartial)
	}
	if r0.Usage.FreshInputTokens != nil {
		t.Errorf("r0.Usage.FreshInputTokens = %v, want nil", *r0.Usage.FreshInputTokens)
	}
	if r0.Usage.CacheCreationTokens != nil {
		t.Errorf("r0.Usage.CacheCreationTokens = %v, want nil", *r0.Usage.CacheCreationTokens)
	}
	if r0.Usage.CacheReadTokens == nil || *r0.Usage.CacheReadTokens != 38500 {
		t.Errorf("r0.Usage.CacheReadTokens = %v, want 38500", r0.Usage.CacheReadTokens)
	}
	if r0.Usage.OutputTokens == nil || *r0.Usage.OutputTokens != 412 {
		t.Errorf("r0.Usage.OutputTokens = %v, want 412", r0.Usage.OutputTokens)
	}
	if r0.ContextOccupancyTokens == nil || *r0.ContextOccupancyTokens != 42000 {
		t.Errorf("r0.ContextOccupancyTokens = %v, want 42000 (from context_assembly_trace)", r0.ContextOccupancyTokens)
	}
	if r0.ContextOccupancyBasis != ir.OccupancyRuntimeEstimated {
		t.Errorf("r0.ContextOccupancyBasis = %q, want %q", r0.ContextOccupancyBasis, ir.OccupancyRuntimeEstimated)
	}
	if r0.ContextWindowLimitTokens == nil || *r0.ContextWindowLimitTokens != 256000 {
		t.Errorf("r0.ContextWindowLimitTokens = %v, want 256000", r0.ContextWindowLimitTokens)
	}

	// Round 2 occupancy comes from pipeline_feedback runtime_feedback.context.estimated_input_tokens.
	r1 := sess.Rounds[1]
	if r1.ContextOccupancyTokens == nil || *r1.ContextOccupancyTokens != 24500 {
		t.Errorf("r1.ContextOccupancyTokens = %v, want 24500", r1.ContextOccupancyTokens)
	}
	if r1.ContextOccupancyBasis != ir.OccupancyRuntimeEstimated {
		t.Errorf("r1.ContextOccupancyBasis = %q, want %q", r1.ContextOccupancyBasis, ir.OccupancyRuntimeEstimated)
	}
	if r1.PrecedingToolOutputBytes != 4097+120 {
		t.Errorf("r1.PrecedingToolOutputBytes = %d, want %d", r1.PrecedingToolOutputBytes, 4097+120)
	}

	// Must emit per_round_split_unreported gap when no llm_round/explain_analyze exists.
	hasPerRoundGap := false
	for _, g := range sess.CoverageGaps {
		if g.Code == ir.GapPerRoundSplitUnreported {
			hasPerRoundGap = true
			break
		}
	}
	if !hasPerRoundGap {
		t.Errorf("expected CoverageGap %q, got %+v", ir.GapPerRoundSplitUnreported, sess.CoverageGaps)
	}

	// Sidecar compactions: CompactionFired (turn 1 -> round 0) AND CSL snapshot seq=2 (turn 2 -> round 1).
	if len(sess.Compactions) != 2 {
		t.Fatalf("expected 2 native compactions (step_events + CSL snapshot seq>0), got %d: %+v", len(sess.Compactions), sess.Compactions)
	}
	if sess.Compactions[0].Source != ir.CompactionNative || sess.Compactions[0].Confidence != ir.ConfidenceExact {
		t.Errorf("compaction[0] = %+v, want native/exact", sess.Compactions[0])
	}
	if sess.Compactions[0].DropTokens == nil || *sess.Compactions[0].DropTokens != 17500 {
		t.Errorf("compaction[0].DropTokens = %v, want 17500", sess.Compactions[0].DropTokens)
	}
	if sess.Compactions[1].TriggerReason != "csl_snapshot_fold" {
		t.Errorf("compaction[1].TriggerReason = %q, want csl_snapshot_fold", sess.Compactions[1].TriggerReason)
	}

	// Regression check: sidecar CompactionFired (round 0) MUST be inserted chronologically
	// AFTER round 0's tool spans and strictly BEFORE round 1's Turn/Tool/Round spans!
	comp0Pos, r0LastToolPos, r1FirstSpanPos := -1, -1, -1
	for idx, sp := range sess.Spans {
		if sp.SpanID == sess.Compactions[0].SpanID {
			comp0Pos = idx
		}
		if sp.Kind == ir.SpanToolCall && sp.RoundIndex != nil && *sp.RoundIndex == 0 {
			r0LastToolPos = idx
		}
		if r1FirstSpanPos == -1 && sp.RoundIndex != nil && *sp.RoundIndex == 1 {
			r1FirstSpanPos = idx
		}
	}
	if comp0Pos == -1 || r0LastToolPos == -1 || r1FirstSpanPos == -1 {
		t.Fatalf("missing spans for chronological check: comp0=%d r0Tool=%d r1First=%d", comp0Pos, r0LastToolPos, r1FirstSpanPos)
	}
	if !(r0LastToolPos < comp0Pos && comp0Pos < r1FirstSpanPos) {
		t.Errorf("sidecar SpanCompaction not chronological: r0LastToolPos=%d comp0Pos=%d r1FirstSpanPos=%d", r0LastToolPos, comp0Pos, r1FirstSpanPos)
	}

	// Verify tool call details, redaction, preview bound, canonical path, verification cmd, estimated tokens.
	var readTool, bashTool, editTool *ir.TraceSpan
	for i := range sess.Spans {
		sp := &sess.Spans[i]
		if sp.Kind == ir.SpanToolCall && sp.Tool != nil {
			switch sp.Tool.CallID {
			case "tc-read-1":
				readTool = sp
			case "tc-bash-2":
				bashTool = sp
			case "tc-edit-3":
				editTool = sp
			}
		}
	}
	if readTool == nil || bashTool == nil || editTool == nil {
		t.Fatalf("missing expected tool spans: read=%v bash=%v edit=%v", readTool != nil, bashTool != nil, editTool != nil)
	}
	if readTool.Tool.ToolCategory != ir.ToolRead {
		t.Errorf("readTool.ToolCategory = %q, want read", readTool.Tool.ToolCategory)
	}
	if readTool.Tool.TargetPath != "/tmp/demo-repo/pkg/auth.go" {
		t.Errorf("readTool.TargetPath = %q, want /tmp/demo-repo/pkg/auth.go", readTool.Tool.TargetPath)
	}
	if readTool.Tool.TargetLineRange == nil || *readTool.Tool.TargetLineRange != [2]int{10, 85} {
		t.Errorf("readTool.TargetLineRange = %v, want [10 85]", readTool.Tool.TargetLineRange)
	}
	// ceil(4097 / 4) = 1025
	if readTool.Tool.OutputEstimatedTokens == nil || *readTool.Tool.OutputEstimatedTokens != 1025 {
		t.Errorf("readTool.OutputEstimatedTokens = %v, want 1025", readTool.Tool.OutputEstimatedTokens)
	}
	if strings.Contains(readTool.Tool.OutputPreview, "sk-ant-api03") {
		t.Errorf("secret was not redacted in OutputPreview: %q", readTool.Tool.OutputPreview)
	}
	if len([]rune(readTool.Tool.OutputPreview)) > opts.MaxPreviewRunes {
		t.Errorf("OutputPreview rune len %d exceeds MaxPreviewRunes %d", len([]rune(readTool.Tool.OutputPreview)), opts.MaxPreviewRunes)
	}
	if bashTool.Tool.ToolCategory != ir.ToolShell || !bashTool.Tool.IsVerificationCmd {
		t.Errorf("bashTool category=%q verify=%v, want shell/true", bashTool.Tool.ToolCategory, bashTool.Tool.IsVerificationCmd)
	}
	if bashTool.Tool.CommandSignature != "go test ./pkg/auth" {
		t.Errorf("bashTool.CommandSignature = %q, want 'go test ./pkg/auth'", bashTool.Tool.CommandSignature)
	}
	if editTool.Tool.IsError == nil || !*editTool.Tool.IsError || editTool.Outcome != ir.OutcomeFailed {
		t.Errorf("editTool expected error/failed, got isError=%v outcome=%q", editTool.Tool.IsError, editTool.Outcome)
	}

	// Verify exact SourceByteRef slice matches raw file contents on disk!
	ref := readTool.SourceRef
	if ref == nil {
		t.Fatalf("readTool.SourceRef is nil")
	}
	rawFile, err := os.ReadFile(ref.FilePath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", ref.FilePath, err)
	}
	slice := string(rawFile[ref.ByteOffset : ref.ByteOffset+ref.ByteLength])
	if !strings.HasPrefix(slice, `{"type":"turn"`) || !strings.Contains(slice, `"tc-read-1"`) {
		t.Errorf("SourceByteRef slice mismatch: got %q", slice[:min(len(slice), 80)])
	}

	// Verify malformed JSON line triggered IntegrityDegraded + IntegrityMalformedLine.
	if sess.Integrity != ir.IntegrityDegraded {
		t.Errorf("Integrity = %q, want degraded", sess.Integrity)
	}
	if len(sess.IntegrityIssues) == 0 || sess.IntegrityIssues[0].Code != ir.IntegrityMalformedLine {
		t.Errorf("expected IntegrityMalformedLine, got %+v", sess.IntegrityIssues)
	}
}

func TestAstraParseExplainAnalyzeAndLongLine(t *testing.T) {
	a := New()
	root := filepath.Join("testdata", "sessions")
	summaries, err := a.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	var target ir.TraceSessionSummary
	for _, s := range summaries {
		if s.NativeSessionID == "22222222-2222-2222-2222-222222222222" {
			target = s
			break
		}
	}

	sess, err := a.Parse(target, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(sess.Rounds) != 2 {
		t.Fatalf("expected 2 explain_analyze rounds (no duplicate turn round), got %d", len(sess.Rounds))
	}
	for _, g := range sess.CoverageGaps {
		if g.Code == ir.GapPerRoundSplitUnreported {
			t.Errorf("did not expect %q when explain_analyze provides per-round split", g.Code)
		}
	}
	if sess.Rounds[0].Usage.Basis != ir.UsageProviderExact || sess.Rounds[0].ContextOccupancyBasis != ir.OccupancyProviderMeasured {
		t.Errorf("round 0 expected exact/provider_measured, got %q/%q", sess.Rounds[0].Usage.Basis, sess.Rounds[0].ContextOccupancyBasis)
	}
	if sess.Rounds[0].ContextOccupancyTokens == nil || *sess.Rounds[0].ContextOccupancyTokens != 4800 {
		t.Errorf("round 0 occupancy = %v, want 4800", sess.Rounds[0].ContextOccupancyTokens)
	}

	// Verify >64 KiB line parses without bufio.Scanner limit error.
	tmpDir := t.TempDir()
	longPath := filepath.Join(tmpDir, "sessions", "33333333-3333-3333-3333-333333333333.jsonl")
	if err := os.MkdirAll(filepath.Dir(longPath), 0o755); err != nil {
		t.Fatal(err)
	}
	bigText := strings.Repeat("A", 100*1024)
	content := `{"type":"session_start","ts":"2026-12-25T10:00:00Z","session_id":"33333333-3333-3333-3333-333333333333"}` + "\n" +
		`{"type":"turn","ts":"2026-12-25T10:00:02Z","session_id":"33333333-3333-3333-3333-333333333333","turn":1,"model":"kimi-k3.1-pro","user_input":"big","assistant_output":"` + bigText + `","tokens_out":100}` + "\n"
	if err := os.WriteFile(longPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	longSess, err := a.Parse(ir.TraceSessionSummary{SourcePath: longPath}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse >100KB line failed: %v", err)
	}
	if len(longSess.Rounds) != 1 || longSess.Integrity != ir.IntegrityConsistent {
		t.Fatalf("unexpected longSess result: rounds=%d integrity=%q issues=%+v", len(longSess.Rounds), longSess.Integrity, longSess.IntegrityIssues)
	}
}

func TestAstraRealCorpusReadOnlySmoke(t *testing.T) {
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
		t.Fatalf("Discover real astra failed: %v", err)
	}
	t.Logf("Astra Discover: %d sessions in %v", len(sums), dDisc)
	if len(sums) == 0 {
		return
	}
	// Parse newest + largest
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
			t.Fatalf("Parse real astra %s failed: %v", sums[idx].ID, err)
		}
		t.Logf("Astra Parse %s (size=%dB) in %v: rounds=%d tools=%d compactions=%d gaps=%d issues=%d",
			sess.ID, sess.SourceSizeBytes, dp, len(sess.Rounds), *sess.ToolCallCount, len(sess.Compactions), len(sess.CoverageGaps), len(sess.IntegrityIssues))
	}
}

func TestAstraChronologicalParentChildTreeOrderAndTitleClean(t *testing.T) {
	tmpDir := t.TempDir()
	jPath := filepath.Join(tmpDir, "sessions", "44444444-4444-4444-4444-444444444444.jsonl")
	if err := os.MkdirAll(filepath.Dir(jPath), 0o755); err != nil {
		t.Fatal(err)
	}

	content := strings.Join([]string{
		`{"type":"session_start","ts":"2026-12-25T10:00:00Z","session_id":"44444444-4444-4444-4444-444444444444"}`,
		`{"type":"transcript_item","ts":"2026-12-25T10:00:01Z","transcript_item":{"message":{"role":"user","content":"<environment_context>\n<cwd>/tmp/demo</cwd>\n</environment_context>"}}}`,
		`{"type":"context_assembly_recorded","ts":"2026-12-25T10:00:02Z","turn":1,"context_assembly_trace":{"token_budget":{"total_used":12000,"max_tokens":200000,"compression_triggered":true}}}`,
		`{"type":"llm_round","ts":"2026-12-25T10:00:03Z","turn":1,"model":"kimi-k3.1-pro","tokens_in":500,"cache_read_tokens":10000,"cache_creation_tokens":100,"tokens_out":80,"duration_ms":400}`,
		`{"type":"turn","ts":"2026-12-25T10:00:05Z","turn":1,"model":"kimi-k3.1-pro","user_input":"# AGENTS.md instructions\n<INSTRUCTIONS>rules</INSTRUCTIONS>\nFix cache break bug","duration_ms":2500,"tool_calls":[{"tool_call_id":"tc-1","name":"read_file","ok":true,"ms":12,"args_full":"{\"path\":\"/tmp/demo/a.go\"}","result_preview":"package demo"}]}`,
		`{"type":"turn","ts":"2026-12-25T10:01:00Z","turn":2,"model":"kimi-k3.1-pro","user_input":"Run unit tests","duration_ms":1500,"tokens_in":600,"cache_read_tokens":11000,"cache_creation_tokens":0,"tokens_out":50,"tool_calls":[{"tool_call_id":"tc-2","name":"bash","ok":true,"ms":500,"args_full":"{\"command\":\"go test ./...\"}","result_preview":"PASS"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(jPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	sums, err := a.Discover([]string{filepath.Join(tmpDir, "sessions")}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(sums), err)
	}
	if sums[0].Title != "Fix cache break bug" {
		t.Fatalf("Discover Title=%q want 'Fix cache break bug'", sums[0].Title)
	}
	if sums[0].UpdatedAtISO == "" || sums[0].SourceMtimeUnix <= 0 || sums[0].SourceSizeBytes <= 0 {
		t.Fatalf("Discover missing Explorer metadata: %+v", sums[0])
	}

	sess, err := a.Parse(sums[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if sess.Title != "Fix cache break bug" {
		t.Fatalf("Parse Title=%q want 'Fix cache break bug'", sess.Title)
	}

	// Assert strict parent-before-child ordering and zero dangling ParentSpanIDs!
	pos := make(map[string]int, len(sess.Spans))
	var turn1Pos, round1Pos, tool1Pos, turn2Pos, round2Pos, tool2Pos int = -1, -1, -1, -1, -1, -1
	for i, sp := range sess.Spans {
		if sp.ParentSpanID != "" {
			pPos, ok := pos[sp.ParentSpanID]
			if !ok || pPos >= i {
				t.Fatalf("span[%d] %s (%s) references ParentSpanID %q not emitted before it", i, sp.SpanID, sp.Kind, sp.ParentSpanID)
			}
		}
		pos[sp.SpanID] = i
		switch {
		case sp.Kind == ir.SpanTurn && sp.Label == "Turn 1":
			turn1Pos = i
		case sp.Kind == ir.SpanTurn && sp.Label == "Turn 2":
			turn2Pos = i
		case sp.Kind == ir.SpanModelRound && sp.RoundIndex != nil && *sp.RoundIndex == 0:
			round1Pos = i
		case sp.Kind == ir.SpanModelRound && sp.RoundIndex != nil && *sp.RoundIndex == 1:
			round2Pos = i
		case sp.Kind == ir.SpanToolCall && sp.Tool != nil && sp.Tool.CallID == "tc-1":
			tool1Pos = i
		case sp.Kind == ir.SpanToolCall && sp.Tool != nil && sp.Tool.CallID == "tc-2":
			tool2Pos = i
		}
	}
	if !(turn1Pos >= 0 && turn1Pos < round1Pos && round1Pos < tool1Pos && tool1Pos < turn2Pos && turn2Pos < round2Pos && round2Pos < tool2Pos) {
		t.Fatalf("Astra spans not in chronological tree order: t1=%d r1=%d tool1=%d t2=%d r2=%d tool2=%d",
			turn1Pos, round1Pos, tool1Pos, turn2Pos, round2Pos, tool2Pos)
	}

	// Also verify explain_analyze fixture has zero dangling ParentSpanIDs and strict parent-before-child order.
	eaSums, err := a.Discover([]string{filepath.Join("testdata", "sessions")}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover testdata error: %v", err)
	}
	for _, s := range eaSums {
		parsed, err := a.Parse(s, adapters.DefaultParseOptions())
		if err != nil {
			t.Fatalf("Parse %s error: %v", s.ID, err)
		}
		seen := make(map[string]int, len(parsed.Spans))
		for i, sp := range parsed.Spans {
			if sp.ParentSpanID != "" {
				if _, ok := seen[sp.ParentSpanID]; !ok {
					t.Fatalf("fixture %s span[%d] %s (%s) has dangling/later ParentSpanID %q", s.ID, i, sp.SpanID, sp.Kind, sp.ParentSpanID)
				}
			}
			seen[sp.SpanID] = i
		}
	}
}
