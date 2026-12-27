package claudecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-xray/internal/adapters"
	"agent-xray/internal/adapters/sourceutil"
	"agent-xray/internal/ir"
)

func TestAdapterMetadata(t *testing.T) {
	ad := New()
	if ad.Kind() != ir.AgentClaudeCode {
		t.Fatalf("Kind() = %q, want %q", ad.Kind(), ir.AgentClaudeCode)
	}
	roots := ad.DefaultRoots("/tmp/home")
	if len(roots) != 1 || roots[0] != filepath.Join("/tmp/home", ".claude", "projects") {
		t.Fatalf("DefaultRoots = %v", roots)
	}
}

func TestMultiTurnDedupeToolsCompactionAndSubagents(t *testing.T) {
	root := t.TempDir()
	projDir := filepath.Join(root, "-Users-dev-demo-repo")
	subDir := filepath.Join(projDir, "sess-multi-001", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join("testdata", "multi_turn_session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	sessFile := filepath.Join(projDir, "sess-multi-001.jsonl")
	if err := os.WriteFile(sessFile, raw, 0o444); err != nil {
		t.Fatal(err)
	}

	// Add a sibling subagent JSONL file.
	subJSONL := `{"type":"user","sessionId":"sess-multi-001","isSidechain":true,"agentId":"helper1","timestamp":"2026-12-20T10:00:02.100Z","message":{"role":"user","content":"Check callers"}}` + "\n" +
		`{"type":"assistant","sessionId":"sess-multi-001","isSidechain":true,"agentId":"helper1","timestamp":"2026-12-20T10:00:02.900Z","message":{"id":"msg_sub1","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"text","text":"No other callers."}],"usage":{"input_tokens":300,"cache_creation_input_tokens":0,"cache_read_input_tokens":1000,"output_tokens":20,"output_tokens_details":null}}}` + "\n"
	subFile := filepath.Join(subDir, "agent-helper1.jsonl")
	if err := os.WriteFile(subFile, []byte(subJSONL), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	opts := adapters.DefaultParseOptions()
	summaries, err := ad.Discover([]string{root}, opts)
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 summaries (parent + subagent), got %d: %+v", len(summaries), summaries)
	}

	var parentSum, childSum *ir.TraceSessionSummary
	for i := range summaries {
		if summaries[i].ParentSessionID == "" {
			parentSum = &summaries[i]
		} else {
			childSum = &summaries[i]
		}
	}
	if parentSum == nil || childSum == nil {
		t.Fatalf("expected 1 parent and 1 child summary, got %+v", summaries)
	}
	if childSum.ParentSessionID != parentSum.ID {
		t.Fatalf("child ParentSessionID=%q want %q", childSum.ParentSessionID, parentSum.ID)
	}

	// Verify Discover deduplicated streaming frames (3 rounds, 3 tools).
	if parentSum.RoundCount == nil || *parentSum.RoundCount != 3 {
		t.Fatalf("Discover RoundCount=%v want 3", parentSum.RoundCount)
	}
	if parentSum.ToolCallCount == nil || *parentSum.ToolCallCount != 3 {
		t.Fatalf("Discover ToolCallCount=%v want 3", parentSum.ToolCallCount)
	}

	sess, err := ad.Parse(*parentSum, opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if sess.IRVersion != ir.IRVersion {
		t.Fatalf("IRVersion=%d want %d", sess.IRVersion, ir.IRVersion)
	}
	if sess.Integrity != ir.IntegrityConsistent {
		t.Fatalf("Integrity=%q issues=%+v", sess.Integrity, sess.IntegrityIssues)
	}
	if len(sess.SubagentSessionIDs) != 1 || sess.SubagentSessionIDs[0] != childSum.ID {
		t.Fatalf("SubagentSessionIDs=%v want [%s]", sess.SubagentSessionIDs, childSum.ID)
	}

	// Must have exactly 3 deduplicated rounds (msg_01stream merged, msg_02edit, msg_03final).
	if len(sess.Rounds) != 3 {
		t.Fatalf("len(Rounds)=%d want 3", len(sess.Rounds))
	}

	// Round 0 (merged streaming msg_01stream): must keep FINAL usage (1200 fresh, not 1000+1200=2200!).
	r0 := sess.Rounds[0]
	if r0.Usage.Basis != ir.UsageProviderExact {
		t.Fatalf("r0 Basis=%q want provider_exact", r0.Usage.Basis)
	}
	if r0.Usage.FreshInputTokens == nil || *r0.Usage.FreshInputTokens != 1200 {
		t.Fatalf("r0 FreshInputTokens=%v want 1200", r0.Usage.FreshInputTokens)
	}
	if r0.Usage.CacheReadTokens == nil || *r0.Usage.CacheReadTokens != 20000 {
		t.Fatalf("r0 CacheReadTokens=%v want 20000", r0.Usage.CacheReadTokens)
	}
	if r0.Usage.CacheCreationTokens == nil || *r0.Usage.CacheCreationTokens != 5000 {
		t.Fatalf("r0 CacheCreationTokens=%v want 5000", r0.Usage.CacheCreationTokens)
	}
	if r0.Usage.OutputTokens == nil || *r0.Usage.OutputTokens != 180 {
		t.Fatalf("r0 OutputTokens=%v want 180", r0.Usage.OutputTokens)
	}
	if r0.Usage.ReasoningTokens != nil {
		t.Fatalf("r0 ReasoningTokens=%v want nil when output_tokens_details is null", r0.Usage.ReasoningTokens)
	}
	if r0.ContextOccupancyTokens == nil || *r0.ContextOccupancyTokens != 26200 || r0.ContextOccupancyBasis != ir.OccupancyProviderMeasured {
		t.Fatalf("r0 occupancy=%v basis=%q want 26200 provider_measured", r0.ContextOccupancyTokens, r0.ContextOccupancyBasis)
	}

	// Round 1 (msg_02edit): has explicit reasoning_tokens=40 -> disjoint output=200, reasoning=40!
	r1 := sess.Rounds[1]
	if r1.Usage.OutputTokens == nil || *r1.Usage.OutputTokens != 200 {
		t.Fatalf("r1 disjoint OutputTokens=%v want 200", r1.Usage.OutputTokens)
	}
	if r1.Usage.ReasoningTokens == nil || *r1.Usage.ReasoningTokens != 40 {
		t.Fatalf("r1 ReasoningTokens=%v want 40", r1.Usage.ReasoningTokens)
	}
	if r1.PrecedingToolOutputBytes <= 0 {
		t.Fatalf("r1 PrecedingToolOutputBytes=%d want > 0", r1.PrecedingToolOutputBytes)
	}

	// Native compaction: compact_boundary + adjacent isCompactSummary must produce exactly 1 CompactionMarker!
	if len(sess.Compactions) != 1 {
		t.Fatalf("len(Compactions)=%d want 1: %+v", len(sess.Compactions), sess.Compactions)
	}
	cm := sess.Compactions[0]
	if cm.Source != ir.CompactionNative || cm.Confidence != ir.ConfidenceExact || cm.TriggerReason != "auto" {
		t.Fatalf("unexpected CompactionMarker: %+v", cm)
	}
	if cm.RoundIndex != 2 || sess.Rounds[2].CompactionMarkerID != cm.ID {
		t.Fatalf("compaction not linked to round 2: cm.RoundIndex=%d round2.CompactionMarkerID=%q", cm.RoundIndex, sess.Rounds[2].CompactionMarkerID)
	}
	if cm.BeforeTokens == nil || *cm.BeforeTokens != 142000 || cm.AfterTokens == nil || *cm.AfterTokens != 40000 {
		t.Fatalf("compaction tokens before=%v after=%v want 142000/40000", cm.BeforeTokens, cm.AfterTokens)
	}
	if cm.DropTokens == nil || *cm.DropTokens != 102000 {
		t.Fatalf("compaction DropTokens=%v want 102000", cm.DropTokens)
	}

	// Regression check: SpanCompaction MUST appear chronologically in sess.Spans
	// strictly AFTER Round 1's tools (toolu_bash_1) and strictly BEFORE Round 2 (span-round-3)!
	var round2SpanPos, bashToolPos, compactSpanPos, round3SpanPos int = -1, -1, -1, -1
	for i, sp := range sess.Spans {
		switch {
		case sp.SpanID == "span-round-2":
			round2SpanPos = i
		case sp.Kind == ir.SpanToolCall && sp.Tool != nil && sp.Tool.CallID == "toolu_bash_1":
			bashToolPos = i
		case sp.Kind == ir.SpanCompaction:
			compactSpanPos = i
		case sp.SpanID == "span-round-3":
			round3SpanPos = i
		}
	}
	if round2SpanPos < 0 || bashToolPos < 0 || compactSpanPos < 0 || round3SpanPos < 0 {
		t.Fatalf("missing spans for chronological order check: r2=%d bash=%d cmp=%d r3=%d",
			round2SpanPos, bashToolPos, compactSpanPos, round3SpanPos)
	}
	if !(round2SpanPos < bashToolPos && bashToolPos < compactSpanPos && compactSpanPos < round3SpanPos) {
		t.Fatalf("SpanCompaction not chronologically ordered between round 1 tools and round 2: r2=%d bash=%d cmp=%d r3=%d",
			round2SpanPos, bashToolPos, compactSpanPos, round3SpanPos)
	}

	// Verify thinking_tokens_unreported gap was emitted.
	if !hasGap(sess.CoverageGaps, ir.GapThinkingTokensUnreported) {
		t.Fatalf("expected thinking_tokens_unreported gap, got %+v", sess.CoverageGaps)
	}

	// Verify tool details, redaction, verification command classification, line range, and exact SourceByteRef!
	var readTool, bashTool *ir.TraceSpan
	for i := range sess.Spans {
		sp := &sess.Spans[i]
		if sp.Kind == ir.SpanToolCall && sp.Tool != nil {
			switch sp.Tool.CallID {
			case "toolu_read_1":
				readTool = sp
			case "toolu_bash_1":
				bashTool = sp
			}
		}
	}
	if readTool == nil || bashTool == nil {
		t.Fatalf("missing expected tool spans: read=%v bash=%v", readTool, bashTool)
	}
	if readTool.Tool.TargetPath != "/Users/dev/demo-repo/pkg/calc.go" {
		t.Fatalf("readTool.TargetPath=%q", readTool.Tool.TargetPath)
	}
	if readTool.Tool.TargetLineRange == nil || *readTool.Tool.TargetLineRange != [2]int{10, 49} {
		t.Fatalf("readTool.TargetLineRange=%v want [10,49]", readTool.Tool.TargetLineRange)
	}
	if strings.Contains(readTool.Tool.OutputPreview, "sk-proj-FAKE") {
		t.Fatalf("secret leaked in readTool.OutputPreview: %q", readTool.Tool.OutputPreview)
	}
	if readTool.DurationMs == nil || *readTool.DurationMs != 350 {
		t.Fatalf("readTool.DurationMs=%v want 350", readTool.DurationMs)
	}
	if !bashTool.Tool.IsVerificationCmd || bashTool.Tool.ToolCategory != ir.ToolShell {
		t.Fatalf("bashTool category=%q isVerify=%v", bashTool.Tool.ToolCategory, bashTool.Tool.IsVerificationCmd)
	}
	if bashTool.DurationMs == nil || *bashTool.DurationMs != 2500 {
		t.Fatalf("bashTool.DurationMs=%v want 2500", bashTool.DurationMs)
	}
	if bashTool.Tool.ExitCode == nil || *bashTool.Tool.ExitCode != 0 {
		t.Fatalf("bashTool.ExitCode=%v want 0", bashTool.Tool.ExitCode)
	}

	// Verify lazy SourceByteRef points to the exact line in the file via sourceutil.ReadSourceWindow.
	if readTool.Tool.ResultSourceRef == nil {
		t.Fatalf("expected non-nil ResultSourceRef on readTool")
	}
	win, err := sourceutil.ReadSourceWindow(*readTool.Tool.ResultSourceRef, []string{root}, 64*1024, nil)
	if err != nil {
		t.Fatalf("ReadSourceWindow failed: %v", err)
	}
	if !strings.Contains(win.Content, `"tool_use_id":"toolu_read_1"`) {
		t.Fatalf("ReadSourceWindow returned wrong slice: %q", win.Content)
	}

	// Parse child subagent session and verify sidechain ClockDomain.
	childSess, err := ad.Parse(*childSum, opts)
	if err != nil {
		t.Fatalf("Parse child error: %v", err)
	}
	if len(childSess.Rounds) != 1 || childSess.Rounds[0].ClockDomainID != "subagent:helper1" {
		t.Fatalf("child rounds=%+v", childSess.Rounds)
	}
}

func TestSyntheticAuthFailedV21337(t *testing.T) {
	root := t.TempDir()
	projDir := filepath.Join(root, "-Users-dev-worktree")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "synthetic_auth_failed.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	fpath := filepath.Join(projDir, "3c3a0d3e-6c66-4ca3-a0b5-467eff4f9d23.jsonl")
	if err := os.WriteFile(fpath, raw, 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	opts := adapters.DefaultParseOptions()
	summaries, err := ad.Discover([]string{root}, opts)
	if err != nil || len(summaries) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(summaries), err)
	}

	sess, err := ad.Parse(summaries[0], opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	// Real model must be extracted from api-request/attachment, NEVER "<synthetic>".
	if len(sess.Models) != 1 || sess.Models[0] != "claude-opus-5-5" {
		t.Fatalf("Models=%v want [claude-opus-5-5]", sess.Models)
	}
	if len(sess.Rounds) != 1 {
		t.Fatalf("len(Rounds)=%d want 1", len(sess.Rounds))
	}
	r0 := sess.Rounds[0]
	if r0.Model != "claude-opus-5-5" {
		t.Fatalf("r0.Model=%q want claude-opus-5-5", r0.Model)
	}
	if r0.Usage.Basis != ir.UsageUnavailable {
		t.Fatalf("r0.Usage.Basis=%q want unavailable", r0.Usage.Basis)
	}
	if r0.Usage.FreshInputTokens != nil || r0.Usage.CacheReadTokens != nil ||
		r0.Usage.CacheCreationTokens != nil || r0.Usage.OutputTokens != nil || r0.Usage.ReasoningTokens != nil {
		t.Fatalf("expected all 5 token lanes nil on synthetic auth-failed turn, got %+v", r0.Usage)
	}
	if r0.ContextOccupancyTokens != nil || r0.ContextOccupancyBasis != ir.OccupancyUnavailable {
		t.Fatalf("expected unavailable occupancy on synthetic turn, got %v / %q", r0.ContextOccupancyTokens, r0.ContextOccupancyBasis)
	}
	if !hasGap(sess.CoverageGaps, ir.GapTokenUsageUnreported) {
		t.Fatalf("expected token_usage_unreported gap, got %+v", sess.CoverageGaps)
	}
	if sess.Totals.BilledUsage.FreshInput.Sum != nil {
		t.Fatalf("expected nil billed fresh input sum, got %v", *sess.Totals.BilledUsage.FreshInput.Sum)
	}

	// Must have failed SpanModelRound and SpanErrorEvent.
	sawErrSpan := false
	for _, sp := range sess.Spans {
		if sp.Kind == ir.SpanModelRound && sp.Outcome != ir.OutcomeFailed {
			t.Fatalf("expected failed round span, got %q", sp.Outcome)
		}
		if sp.Kind == ir.SpanErrorEvent {
			sawErrSpan = true
		}
	}
	if !sawErrSpan {
		t.Fatalf("expected SpanErrorEvent on authentication_failed turn")
	}
}

func TestMalformedJSONLAndUnpairedToolResilience(t *testing.T) {
	root := t.TempDir()
	fpath := filepath.Join(root, "broken.jsonl")
	content := strings.Join([]string{
		`{"type":"user","sessionId":"broken-1","timestamp":"2026-12-20T11:00:00.000Z","message":{"role":"user","content":"run"}}`,
		`{not valid json at all`,
		`{"type":"assistant","sessionId":"broken-1","timestamp":"2026-12-20T11:00:01.000Z","message":{"id":"m1","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"tool_use","id":"tu_orphan","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":20}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(fpath, []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	summaries, err := ad.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil || len(summaries) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(summaries), err)
	}
	sess, err := ad.Parse(summaries[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse should recover from malformed JSONL, got err: %v", err)
	}
	if sess.Integrity != ir.IntegrityDegraded {
		t.Fatalf("Integrity=%q want degraded", sess.Integrity)
	}
	if len(sess.Rounds) != 1 {
		t.Fatalf("len(Rounds)=%d want 1", len(sess.Rounds))
	}
	sawMalformed := false
	sawUnresolved := false
	for _, iss := range sess.IntegrityIssues {
		if iss.Code == ir.IntegrityMalformedLine {
			sawMalformed = true
		}
		if iss.Code == ir.IntegrityUnresolvedTerminalSpan {
			sawUnresolved = true
		}
	}
	if !sawMalformed || !sawUnresolved {
		t.Fatalf("expected malformed_line and unresolved_terminal_span issues, got %+v", sess.IntegrityIssues)
	}
}

func TestChronologicalCompactionOrdering(t *testing.T) {
	root := t.TempDir()
	fpath := filepath.Join(root, "multi_compact.jsonl")
	content := strings.Join([]string{
		`{"type":"user","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:00.000Z","message":{"role":"user","content":"investigate"}}`,
		`{"type":"assistant","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:01.000Z","message":{"id":"m1","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"/tmp/demo/state.go"}}],"usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":150000,"output_tokens":50}}}`,
		`{"type":"user","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:02.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"package state","is_error":false}]}}`,
		`{"type":"system","subtype":"compact_boundary","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:03.000Z","compactMetadata":{"trigger":"auto","preTokens":151000}}`,
		`{"type":"assistant","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:04.000Z","message":{"id":"m2","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"tool_use","id":"tu2","name":"Read","input":{"file_path":"/tmp/demo/state.go"}}],"usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":40000,"output_tokens":50}}}`,
		`{"type":"user","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:05.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","content":"package state","is_error":false}]}}`,
		`{"type":"system","subtype":"compact_boundary","sessionId":"cmp-order-1","timestamp":"2026-12-20T12:00:06.000Z","compactMetadata":{"trigger":"manual","preTokens":41000}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(fpath, []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	summaries, err := ad.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil || len(summaries) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(summaries), err)
	}
	sess, err := ad.Parse(summaries[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(sess.Compactions) != 2 {
		t.Fatalf("len(Compactions)=%d want 2", len(sess.Compactions))
	}

	pos := make(map[string]int)
	for i, sp := range sess.Spans {
		pos[sp.SpanID] = i
	}
	// Expected chronological span sequence:
	// span-round-1 < span-tool-1 < span-compact-1 < span-round-2 < span-tool-2 < span-compact-2
	order := []string{"span-round-1", "span-tool-1", "span-compact-1", "span-round-2", "span-tool-2", "span-compact-2"}
	for i := 0; i < len(order)-1; i++ {
		a, okA := pos[order[i]]
		b, okB := pos[order[i+1]]
		if !okA || !okB {
			t.Fatalf("missing span in order check: %s(%v) %s(%v) all=%v", order[i], okA, order[i+1], okB, pos)
		}
		if a >= b {
			t.Fatalf("expected %s (%d) < %s (%d); full order=%v", order[i], a, order[i+1], b, pos)
		}
	}
}

func hasGap(gaps []ir.CoverageGap, code ir.CoverageGapCode) bool {
	for _, g := range gaps {
		if g.Code == code {
			return true
		}
	}
	return false
}

func TestMultiTurnChronologicalSpanTreeOrder(t *testing.T) {
	root := t.TempDir()
	fpath := filepath.Join(root, "two_turns.jsonl")
	content := strings.Join([]string{
		`{"type":"user","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:00:00.000Z","message":{"role":"user","content":"<system-reminder>skip me</system-reminder>"}}`,
		`{"type":"user","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:00:00.100Z","message":{"role":"user","content":"First real user turn"}}`,
		`{"type":"assistant","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:00:01.000Z","message":{"id":"m1","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"/tmp/a.go"}}],"usage":{"input_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":10000,"output_tokens":50}}}`,
		`{"type":"user","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:00:02.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"package a","is_error":false}]}}`,
		`{"type":"system","subtype":"compact_boundary","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:00:03.000Z","compactMetadata":{"trigger":"auto","preTokens":11000}}`,
		`{"type":"user","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:01:00.000Z","message":{"role":"user","content":"Second real user turn"}}`,
		`{"type":"assistant","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:01:01.000Z","message":{"id":"m2","model":"claude-sonnet-5-5","role":"assistant","content":[{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"go test ./..."}}],"usage":{"input_tokens":500,"cache_creation_input_tokens":0,"cache_read_input_tokens":4000,"output_tokens":40}}}`,
		`{"type":"user","sessionId":"cc-two-turns","timestamp":"2026-12-20T12:01:02.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","content":"PASS","is_error":false}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(fpath, []byte(content), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	sums, err := ad.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(sums), err)
	}
	if sums[0].Title != "First real user turn" {
		t.Fatalf("Discover Title=%q want 'First real user turn'", sums[0].Title)
	}
	if sums[0].UpdatedAtISO == "" || sums[0].SourceMtimeUnix <= 0 || sums[0].SourceSizeBytes <= 0 {
		t.Fatalf("Discover missing metadata: %+v", sums[0])
	}

	sess, err := ad.Parse(sums[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	pos := make(map[string]int, len(sess.Spans))
	byID := make(map[string]ir.TraceSpan, len(sess.Spans))
	for i, sp := range sess.Spans {
		if sp.ParentSpanID != "" {
			pPos, ok := pos[sp.ParentSpanID]
			if !ok || pPos >= i {
				t.Fatalf("span[%d] %s has parent %q not emitted before it", i, sp.SpanID, sp.ParentSpanID)
			}
		}
		pos[sp.SpanID] = i
		byID[sp.SpanID] = sp
	}

	order := []string{"span-session", "span-turn-2", "span-round-1", "span-tool-1", "span-compact-1", "span-turn-3", "span-round-2", "span-tool-2"}
	for i := 0; i < len(order)-1; i++ {
		if pos[order[i]] >= pos[order[i+1]] {
			t.Fatalf("out-of-order ClaudeCode spans: %s (%d) >= %s (%d); all=%v", order[i], pos[order[i]], order[i+1], pos[order[i+1]], pos)
		}
	}
	if byID["span-round-1"].ParentSpanID != "span-turn-2" {
		t.Fatalf("span-round-1.ParentSpanID=%q want span-turn-2", byID["span-round-1"].ParentSpanID)
	}
	if byID["span-round-2"].ParentSpanID != "span-turn-3" {
		t.Fatalf("span-round-2.ParentSpanID=%q want span-turn-3", byID["span-round-2"].ParentSpanID)
	}
}
