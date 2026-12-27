package kiro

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
	if ad.Kind() != ir.AgentKiro {
		t.Fatalf("Kind()=%q want %q", ad.Kind(), ir.AgentKiro)
	}
	roots := ad.DefaultRoots("/tmp/home")
	if len(roots) != 1 || roots[0] != filepath.Join("/tmp/home", ".kiro", "sessions") {
		t.Fatalf("DefaultRoots=%v", roots)
	}
}

func TestFormatA_HardcodedZeroRejectionAndEstimatedECG(t *testing.T) {
	root := t.TempDir()
	cliDir := filepath.Join(root, "cli")
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rawJSON, err := os.ReadFile(filepath.Join("testdata", "format_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	rawJSONL, err := os.ReadFile(filepath.Join("testdata", "format_a.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "0cc9b2e1-3c9b-4978-85f5-4653766a7304.json"), rawJSON, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "0cc9b2e1-3c9b-4978-85f5-4653766a7304.jsonl"), rawJSONL, 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	opts := adapters.DefaultParseOptions()
	summaries, err := ad.Discover([]string{root}, opts)
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(summaries) != 1 {
		t.Fatalf("expected 1 Format A summary, got %d", len(summaries))
	}
	if summaries[0].SourceFormat != ir.FormatJSONPair {
		t.Fatalf("SourceFormat=%q want json_pair", summaries[0].SourceFormat)
	}

	sess, err := ad.Parse(summaries[0], opts)
	if err != nil {
		t.Fatalf("Parse Format A error: %v", err)
	}
	if sess.Integrity != ir.IntegrityConsistent {
		t.Fatalf("Integrity=%q issues=%+v", sess.Integrity, sess.IntegrityIssues)
	}
	if len(sess.Rounds) != 2 {
		t.Fatalf("len(Rounds)=%d want 2", len(sess.Rounds))
	}

	// CRITICAL epistemic assertion: hardcoded 0 token counters MUST be rejected -> nil + UsageUnavailable!
	for i, r := range sess.Rounds {
		if r.Usage.Basis != ir.UsageUnavailable {
			t.Fatalf("round %d Usage.Basis=%q want unavailable", i, r.Usage.Basis)
		}
		if r.Usage.FreshInputTokens != nil || r.Usage.CacheReadTokens != nil ||
			r.Usage.CacheCreationTokens != nil || r.Usage.OutputTokens != nil || r.Usage.ReasoningTokens != nil {
			t.Fatalf("round %d leaked non-nil billed token lane (hardcoded 0 MUST be nil): %+v", i, r.Usage)
		}
	}
	if sess.Totals.BilledUsage.FreshInput.Sum != nil || sess.Totals.BilledUsage.Output.Sum != nil {
		t.Fatalf("billed totals must be nil when Format A tokens are unavailable: %+v", sess.Totals.BilledUsage)
	}

	// Estimated ECG occupancy: round 0 = 22% of 200k = 44000, round 1 = 51.5% of 200k = 103000.
	r0 := sess.Rounds[0]
	r1 := sess.Rounds[1]
	if r0.ContextOccupancyTokens == nil || *r0.ContextOccupancyTokens != 44000 || r0.ContextOccupancyBasis != ir.OccupancyRuntimeEstimated {
		t.Fatalf("r0 occupancy=%v basis=%q want 44000 runtime_estimated", r0.ContextOccupancyTokens, r0.ContextOccupancyBasis)
	}
	if r1.ContextOccupancyTokens == nil || *r1.ContextOccupancyTokens != 103000 || r1.ContextOccupancyBasis != ir.OccupancyRuntimeEstimated {
		t.Fatalf("r1 occupancy=%v basis=%q want 103000 runtime_estimated", r1.ContextOccupancyTokens, r1.ContextOccupancyBasis)
	}
	if r1.ContextWindowLimitTokens == nil || *r1.ContextWindowLimitTokens != 200000 {
		t.Fatalf("r1 window=%v want 200000", r1.ContextWindowLimitTokens)
	}
	if sess.Totals.PeakContextTokens == nil || *sess.Totals.PeakContextTokens != 103000 || sess.Totals.PeakContextBasis != ir.OccupancyRuntimeEstimated {
		t.Fatalf("peak context=%v basis=%q", sess.Totals.PeakContextTokens, sess.Totals.PeakContextBasis)
	}

	// Required Format A coverage gaps.
	for _, wantGap := range []ir.CoverageGapCode{
		ir.GapTokenUsageUnreported,
		ir.GapToolDurationUnmeasured,
		ir.GapCompactionEventsImplicitOnly,
	} {
		if !hasGap(sess.CoverageGaps, wantGap) {
			t.Fatalf("missing required Format A gap %q in %+v", wantGap, sess.CoverageGaps)
		}
	}

	// Tool pairing, read operations extraction, redaction, shell exit code & verification flag, and nil DurationMs.
	var readSpan, shellSpan *ir.TraceSpan
	for i := range sess.Spans {
		sp := &sess.Spans[i]
		if sp.Kind == ir.SpanToolCall && sp.Tool != nil {
			switch sp.Tool.CallID {
			case "toolu_a_read_1":
				readSpan = sp
			case "toolu_a_shell_1":
				shellSpan = sp
			}
		}
	}
	if readSpan == nil || shellSpan == nil {
		t.Fatalf("missing Format A tool spans: read=%v shell=%v", readSpan, shellSpan)
	}
	if readSpan.DurationMs != nil || shellSpan.DurationMs != nil {
		t.Fatalf("Format A tool durations must be nil (unmeasured), got read=%v shell=%v", readSpan.DurationMs, shellSpan.DurationMs)
	}
	if readSpan.Tool.TargetPath != "/Users/dev/matrixone/pkg/sql/plan/build.go" {
		t.Fatalf("readSpan TargetPath=%q", readSpan.Tool.TargetPath)
	}
	if readSpan.Tool.TargetLineRange == nil || *readSpan.Tool.TargetLineRange != [2]int{10, 109} {
		t.Fatalf("readSpan TargetLineRange=%v want [10,109]", readSpan.Tool.TargetLineRange)
	}
	if strings.Contains(readSpan.Tool.OutputPreview, "sk-ant-FAKE") {
		t.Fatalf("secret leaked in Format A tool output preview: %q", readSpan.Tool.OutputPreview)
	}
	if !shellSpan.Tool.IsVerificationCmd || shellSpan.Tool.ExitCode == nil || *shellSpan.Tool.ExitCode != 0 {
		t.Fatalf("shellSpan verify=%v exitCode=%v", shellSpan.Tool.IsVerificationCmd, shellSpan.Tool.ExitCode)
	}

	// Verify SourceByteRef via ReadSourceWindow.
	win, err := sourceutil.ReadSourceWindow(*shellSpan.Tool.ResultSourceRef, []string{root}, 64*1024, nil)
	if err != nil {
		t.Fatalf("ReadSourceWindow failed: %v", err)
	}
	if !strings.Contains(win.Content, `"toolu_a_shell_1"`) {
		t.Fatalf("unexpected source window content: %q", win.Content)
	}
}

func TestFormatB_ToolsApprovalWaitSubagentsAndWindowEpistemics(t *testing.T) {
	root := t.TempDir()
	wsDir := filepath.Join(root, "bf69a106ae379116")
	parentDir := filepath.Join(wsDir, "sess_58b74a6c-d1e0-4c94-838c-ea0c7f6867d5")
	childDir := filepath.Join(wsDir, "sess_48a4b915-e24b-4351-9ba0-62dfe2a820dd")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rawSJ, err := os.ReadFile(filepath.Join("testdata", "format_b_session.json"))
	if err != nil {
		t.Fatal(err)
	}
	rawMsg, err := os.ReadFile(filepath.Join("testdata", "format_b_messages.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "session.json"), rawSJ, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "messages.jsonl"), rawMsg, 0o444); err != nil {
		t.Fatal(err)
	}

	// Child subagent session WITHOUT skillCatalogueContextWindow — must NOT fabricate 200k window!
	childSJ := `{
		"schemaVersion": "1.0.0",
		"dataModelVersion": 1,
		"id": "sess_48a4b915-e24b-4351-9ba0-62dfe2a820dd",
		"title": "Subagent semantic_reviewer",
		"status": "idle",
		"modelId": "claude-opus-5.5",
		"createdAt": "2026-12-24T03:20:45.000Z",
		"lastModifiedAt": "2026-12-24T03:20:55.000Z",
		"parentSessionId": "sess_58b74a6c-d1e0-4c94-838c-ea0c7f6867d5",
		"workspacePaths": ["/Users/dev/work"]
	}`
	childMsg := `{"id":"c1","timestamp":"2026-12-24T03:20:46.000Z","payload":{"type":"assistant","operationType":"Say","responseMessageId":"cr1","turnId":"ct1","content":"Reviewed"}}` + "\n" +
		`{"id":"c2","timestamp":"2026-12-24T03:20:46.100Z","payload":{"type":"session_metadata","key":"contextUsage","value":{"usagePercentage":12.5}}}` + "\n"
	if err := os.WriteFile(filepath.Join(childDir, "session.json"), []byte(childSJ), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childDir, "messages.jsonl"), []byte(childMsg), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	opts := adapters.DefaultParseOptions()
	summaries, err := ad.Discover([]string{root}, opts)
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 Format B summaries, got %d", len(summaries))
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

	// Parse parent (HAS skillCatalogueContextWindow.tokens = 1,000,000).
	parentSess, err := ad.Parse(*parentSum, opts)
	if err != nil {
		t.Fatalf("Parse parent error: %v", err)
	}
	if len(parentSess.SubagentSessionIDs) != 1 || parentSess.SubagentSessionIDs[0] != childSum.ID {
		t.Fatalf("parent SubagentSessionIDs=%v want [%s]", parentSess.SubagentSessionIDs, childSum.ID)
	}
	// Expect 3 rounds: resp-1 (with load_resource), tool-only round (execute_bash), resp-3 (Say).
	if len(parentSess.Rounds) != 3 {
		t.Fatalf("len(Rounds)=%d want 3", len(parentSess.Rounds))
	}
	// Round 0: 1.25% * 1,000,000 = 12,500 (runtime_estimated).
	if parentSess.Rounds[0].ContextOccupancyTokens == nil || *parentSess.Rounds[0].ContextOccupancyTokens != 12500 ||
		parentSess.Rounds[0].ContextOccupancyBasis != ir.OccupancyRuntimeEstimated {
		t.Fatalf("r0 occupancy=%v basis=%q want 12500 runtime_estimated", parentSess.Rounds[0].ContextOccupancyTokens, parentSess.Rounds[0].ContextOccupancyBasis)
	}
	// Round 1 (tool-only round): 2.5% * 1,000,000 = 25,000 (runtime_estimated).
	if parentSess.Rounds[1].ContextOccupancyTokens == nil || *parentSess.Rounds[1].ContextOccupancyTokens != 25000 {
		t.Fatalf("r1 occupancy=%v want 25000", parentSess.Rounds[1].ContextOccupancyTokens)
	}
	// All billed token lanes must be nil + UsageUnavailable.
	for i, r := range parentSess.Rounds {
		if r.Usage.Basis != ir.UsageUnavailable || r.Usage.FreshInputTokens != nil || r.Usage.OutputTokens != nil {
			t.Fatalf("Format B round %d must have unavailable/nil tokens, got %+v", i, r.Usage)
		}
	}

	// Verify exact tool durations (native durationMs=15 on load_resource, timestamp delta 1790ms on execute_bash)
	// AND exact SpanWait approval span (31ms) linked to execute_bash!
	var resTool, bashTool, waitSpan *ir.TraceSpan
	for i := range parentSess.Spans {
		sp := &parentSess.Spans[i]
		if sp.Kind == ir.SpanToolCall && sp.Tool != nil {
			switch sp.Tool.CallID {
			case "toolu_b_res_1":
				resTool = sp
			case "toolu_b_bash_1":
				bashTool = sp
			}
		}
		if sp.Kind == ir.SpanWait {
			waitSpan = sp
		}
	}
	if resTool == nil || bashTool == nil || waitSpan == nil {
		t.Fatalf("missing spans: res=%v bash=%v wait=%v", resTool, bashTool, waitSpan)
	}
	if resTool.DurationMs == nil || *resTool.DurationMs != 15 {
		t.Fatalf("resTool DurationMs=%v want 15 (native durationMs)", resTool.DurationMs)
	}
	if bashTool.DurationMs == nil || *bashTool.DurationMs != 1790 {
		t.Fatalf("bashTool DurationMs=%v want 1790 (timestamp delta)", bashTool.DurationMs)
	}
	if bashTool.Tool.IsError == nil || !*bashTool.Tool.IsError || bashTool.Tool.ExitCode == nil || *bashTool.Tool.ExitCode != 1 {
		t.Fatalf("bashTool isError=%v exitCode=%v want true/1", bashTool.Tool.IsError, bashTool.Tool.ExitCode)
	}
	if !bashTool.Tool.IsVerificationCmd {
		t.Fatalf("expected execute_bash go test to have IsVerificationCmd=true")
	}
	if waitSpan.DurationMs == nil || *waitSpan.DurationMs != 31 {
		t.Fatalf("waitSpan DurationMs=%v want 31", waitSpan.DurationMs)
	}
	if waitSpan.Outcome != ir.OutcomeSucceeded || !waitSpan.TerminalObserved {
		t.Fatalf("waitSpan outcome=%q term=%v", waitSpan.Outcome, waitSpan.TerminalObserved)
	}
	if len(waitSpan.DependencySpanIDs) != 1 || waitSpan.DependencySpanIDs[0] != bashTool.SpanID {
		t.Fatalf("waitSpan DependencySpanIDs=%v want [%s]", waitSpan.DependencySpanIDs, bashTool.SpanID)
	}

	// Parse child (NO skillCatalogueContextWindow -> MUST NOT fabricate 200k window!).
	childSess, err := ad.Parse(*childSum, opts)
	if err != nil {
		t.Fatalf("Parse child error: %v", err)
	}
	if len(childSess.Rounds) != 1 {
		t.Fatalf("child len(Rounds)=%d want 1", len(childSess.Rounds))
	}
	if childSess.Rounds[0].ContextOccupancyTokens != nil || childSess.Rounds[0].ContextOccupancyBasis != ir.OccupancyUnavailable {
		t.Fatalf("child without skillCatalogueContextWindow must NOT fabricate occupancy, got %v / %q",
			childSess.Rounds[0].ContextOccupancyTokens, childSess.Rounds[0].ContextOccupancyBasis)
	}
	if childSess.Rounds[0].ContextWindowLimitTokens != nil {
		t.Fatalf("child ContextWindowLimitTokens must be nil, got %v", *childSess.Rounds[0].ContextWindowLimitTokens)
	}
	if !hasGap(childSess.CoverageGaps, ir.GapTokenUsageUnreported) || !hasGap(childSess.CoverageGaps, ir.GapCompactionEventsImplicitOnly) {
		t.Fatalf("missing required Format B gaps: %+v", childSess.CoverageGaps)
	}
}

func TestMalformedJSONLResilienceAndEmptyFormatA(t *testing.T) {
	root := t.TempDir()

	// 1. Format A with empty 0-byte .jsonl (common in local ~/.kiro/sessions/cli) + valid .json
	cliDir := filepath.Join(root, "cli")
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rawJSON, err := os.ReadFile(filepath.Join("testdata", "format_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "empty-jsonl-sess.json"), rawJSON, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "empty-jsonl-sess.jsonl"), []byte{}, 0o444); err != nil {
		t.Fatal(err)
	}

	// 2. Format B with corrupted JSONL line in the middle
	bDir := filepath.Join(root, "ws1", "sess_corrupt-1")
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bDir, "session.json"), []byte(`{"id":"sess_corrupt-1","title":"Corrupt test","createdAt":"2026-12-24T01:00:00Z","lastModifiedAt":"2026-12-24T01:01:00Z"}`), 0o444); err != nil {
		t.Fatal(err)
	}
	corruptMsg := strings.Join([]string{
		`{"id":"m1","timestamp":"2026-12-24T01:00:01Z","payload":{"type":"assistant","operationType":"Say","responseMessageId":"r1","content":"ok"}}`,
		`{corrupt json line`,
		`{"id":"m2","timestamp":"2026-12-24T01:00:02Z","payload":{"type":"tool_call","toolCallId":"tc_orphan","toolName":"read_file","args":{"path":"/a.go"}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(bDir, "messages.jsonl"), []byte(corruptMsg), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	summaries, err := ad.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 summaries (Format A + Format B), got %d", len(summaries))
	}

	for _, s := range summaries {
		sess, err := ad.Parse(s, adapters.DefaultParseOptions())
		if err != nil {
			t.Fatalf("Parse(%s) unexpected error: %v", s.ID, err)
		}
		if s.SourceFormat == ir.FormatJSONPair {
			// Empty .jsonl Format A still yields metadata-derived round cleanly.
			if len(sess.Rounds) != 1 || sess.Rounds[0].Usage.Basis != ir.UsageUnavailable {
				t.Fatalf("empty jsonl Format A rounds=%+v", sess.Rounds)
			}
		} else {
			if sess.Integrity != ir.IntegrityDegraded {
				t.Fatalf("corrupt Format B Integrity=%q want degraded", sess.Integrity)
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
				t.Fatalf("expected malformed_line + unresolved_terminal_span, got %+v", sess.IntegrityIssues)
			}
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

func assertStrictParentBeforeChildOrder(t *testing.T, spans []ir.TraceSpan) map[string]int {
	t.Helper()
	pos := make(map[string]int, len(spans))
	for i, sp := range spans {
		if sp.ParentSpanID != "" {
			pPos, ok := pos[sp.ParentSpanID]
			if !ok {
				t.Fatalf("span[%d] %s (%s) references ParentSpanID %q which was not emitted before it", i, sp.SpanID, sp.Kind, sp.ParentSpanID)
			}
			if pPos >= i {
				t.Fatalf("span[%d] %s (%s) has parent %q at %d >= %d", i, sp.SpanID, sp.Kind, sp.ParentSpanID, pPos, i)
			}
		}
		pos[sp.SpanID] = i
	}
	return pos
}

func TestFormatB_ChronologicalTurnRoundToolWaitOrder(t *testing.T) {
	root := t.TempDir()
	sessDir := filepath.Join(root, "ws01", "sess_multi-turn-order")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sj := `{
		"schemaVersion": "1.0.0",
		"dataModelVersion": 1,
		"id": "sess_multi-turn-order",
		"title": "Multi-turn chronological ordering check",
		"status": "idle",
		"modelId": "claude-opus-5.5",
		"createdAt": "2026-12-24T03:00:00.000Z",
		"lastModifiedAt": "2026-12-24T03:05:00.000Z",
		"workspacePaths": ["/tmp/demo"]
	}`
	msgs := strings.Join([]string{
		`{"id":"u1","timestamp":"2026-12-24T03:00:00.100Z","payload":{"type":"user","content":"First turn request"}}`,
		`{"id":"t1s","timestamp":"2026-12-24T03:00:00.200Z","payload":{"type":"turn_start","turnId":"turn-1","executionId":"turn-1"}}`,
		`{"id":"a1","timestamp":"2026-12-24T03:00:01.000Z","payload":{"type":"assistant","operationType":"Reasoning","responseMessageId":"resp-1","turnId":"turn-1","content":"Thinking turn 1"}}`,
		`{"id":"tc1","timestamp":"2026-12-24T03:00:01.100Z","payload":{"type":"tool_call","toolCallId":"toolu_1","toolName":"execute_bash","args":{"command":"go test ./..."},"turnId":"turn-1"}}`,
		`{"id":"pi1","timestamp":"2026-12-24T03:00:01.200Z","payload":{"type":"pending_interaction","interactionType":"tool_approval","toolCallId":"run_command_toolu_1","modelToolUseId":"toolu_1","question":"go test ./...","turnId":"turn-1"}}`,
		`{"id":"ir1","timestamp":"2026-12-24T03:00:01.300Z","payload":{"type":"interaction_resolved","toolCallId":"run_command_toolu_1","modelToolUseId":"toolu_1","outcome":"selected","selectedOption":"accept"}}`,
		`{"id":"tr1","timestamp":"2026-12-24T03:00:02.000Z","payload":{"type":"tool_result","toolCallId":"toolu_1","content":"PASS","success":true,"status":"completed","durationMs":700,"turnId":"turn-1"}}`,
		`{"id":"a2","timestamp":"2026-12-24T03:00:03.000Z","payload":{"type":"assistant","operationType":"Say","responseMessageId":"resp-2","turnId":"turn-1","content":"Done turn 1"}}`,
		`{"id":"t1e","timestamp":"2026-12-24T03:00:03.100Z","payload":{"type":"turn_end","turnId":"turn-1","stopReason":"end_turn"}}`,
		`{"id":"u2","timestamp":"2026-12-24T03:02:00.000Z","payload":{"type":"user","content":"Second turn request"}}`,
		`{"id":"t2s","timestamp":"2026-12-24T03:02:00.100Z","payload":{"type":"turn_start","turnId":"turn-2","executionId":"turn-2"}}`,
		`{"id":"a3","timestamp":"2026-12-24T03:02:01.000Z","payload":{"type":"assistant","operationType":"Say","responseMessageId":"resp-3","turnId":"turn-2","content":"Checking file"}}`,
		`{"id":"tc2","timestamp":"2026-12-24T03:02:01.100Z","payload":{"type":"tool_call","toolCallId":"toolu_2","toolName":"read_file","args":{"path":"/tmp/demo/a.go"},"turnId":"turn-2"}}`,
		`{"id":"tr2","timestamp":"2026-12-24T03:02:01.200Z","payload":{"type":"tool_result","toolCallId":"toolu_2","content":"package demo","success":true,"status":"completed","durationMs":10,"turnId":"turn-2"}}`,
		`{"id":"err2","timestamp":"2026-12-24T03:02:02.000Z","payload":{"type":"session_metadata","key":"displayError","value":{"errorType":"Warning","message":"Transient retry"},"turnId":"turn-2"}}`,
		`{"id":"t2e","timestamp":"2026-12-24T03:02:02.500Z","payload":{"type":"turn_end","turnId":"turn-2","stopReason":"end_turn"}}`,
	}, "\n") + "\n"

	if err := os.WriteFile(filepath.Join(sessDir, "session.json"), []byte(sj), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "messages.jsonl"), []byte(msgs), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	sums, err := ad.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(sums), err)
	}
	if sums[0].UpdatedAtISO == "" || sums[0].SourceMtimeUnix <= 0 || sums[0].SourceSizeBytes <= 0 {
		t.Fatalf("Discover missing Explorer metadata: %+v", sums[0])
	}

	sess, err := ad.Parse(sums[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	pos := assertStrictParentBeforeChildOrder(t, sess.Spans)
	wantOrder := []string{
		"span-session",
		"span-turn-1",
		"span-round-1",
		"span-thinking-1",
		"span-tool-1",
		"span-wait-1",
		"span-round-2",
		"span-turn-2",
		"span-round-3",
		"span-tool-2",
		"span-error-1",
	}
	for i := 0; i < len(wantOrder)-1; i++ {
		a, okA := pos[wantOrder[i]]
		b, okB := pos[wantOrder[i+1]]
		if !okA || !okB {
			t.Fatalf("missing expected span %s(%v) or %s(%v); all=%v", wantOrder[i], okA, wantOrder[i+1], okB, pos)
		}
		if a >= b {
			t.Fatalf("out-of-order spans: %s (%d) must appear strictly BEFORE %s (%d); all=%v", wantOrder[i], a, wantOrder[i+1], b, pos)
		}
	}

	// Verify exact ParentSpanID links for Turn 1 and Turn 2 children.
	byID := make(map[string]ir.TraceSpan, len(sess.Spans))
	for _, sp := range sess.Spans {
		byID[sp.SpanID] = sp
	}
	if byID["span-round-1"].ParentSpanID != "span-turn-1" {
		t.Fatalf("span-round-1.ParentSpanID=%q want span-turn-1", byID["span-round-1"].ParentSpanID)
	}
	r1Span := byID["span-round-1"]
	thk1Span := byID["span-thinking-1"]
	if r1Span.StartOffsetMs == nil || thk1Span.StartOffsetMs == nil || *thk1Span.StartOffsetMs != *r1Span.StartOffsetMs {
		t.Fatalf("span-thinking-1.StartOffsetMs=%v want equal to span-round-1.StartOffsetMs=%v", thk1Span.StartOffsetMs, r1Span.StartOffsetMs)
	}
	if r1Span.EndOffsetMs == nil || thk1Span.EndOffsetMs == nil || *thk1Span.EndOffsetMs != *r1Span.EndOffsetMs {
		t.Fatalf("span-thinking-1.EndOffsetMs=%v want equal to span-round-1.EndOffsetMs=%v", thk1Span.EndOffsetMs, r1Span.EndOffsetMs)
	}
	if thk1Span.DurationMs == nil || *thk1Span.DurationMs != (*thk1Span.EndOffsetMs-*thk1Span.StartOffsetMs) {
		t.Fatalf("span-thinking-1.DurationMs=%v inconsistent with [%d, %d]", thk1Span.DurationMs, *thk1Span.StartOffsetMs, *thk1Span.EndOffsetMs)
	}
	if byID["span-tool-1"].ParentSpanID != "span-round-1" {
		t.Fatalf("span-tool-1.ParentSpanID=%q want span-round-1", byID["span-tool-1"].ParentSpanID)
	}
	if byID["span-wait-1"].ParentSpanID != "span-turn-1" {
		t.Fatalf("span-wait-1.ParentSpanID=%q want span-turn-1", byID["span-wait-1"].ParentSpanID)
	}
	if len(byID["span-wait-1"].DependencySpanIDs) != 1 || byID["span-wait-1"].DependencySpanIDs[0] != "span-tool-1" {
		t.Fatalf("span-wait-1.DependencySpanIDs=%v want [span-tool-1]", byID["span-wait-1"].DependencySpanIDs)
	}
	if byID["span-round-3"].ParentSpanID != "span-turn-2" {
		t.Fatalf("span-round-3.ParentSpanID=%q want span-turn-2", byID["span-round-3"].ParentSpanID)
	}
	if byID["span-tool-2"].ParentSpanID != "span-round-3" {
		t.Fatalf("span-tool-2.ParentSpanID=%q want span-round-3", byID["span-tool-2"].ParentSpanID)
	}
	if byID["span-error-1"].ParentSpanID != "span-turn-2" {
		t.Fatalf("span-error-1.ParentSpanID=%q want span-turn-2", byID["span-error-1"].ParentSpanID)
	}
}

func TestFormatA_ChronologicalMultiTurnOrder(t *testing.T) {
	root := t.TempDir()
	cliDir := filepath.Join(root, "cli")
	if err := os.MkdirAll(cliDir, 0o755); err != nil {
		t.Fatal(err)
	}

	metaJSON := `{
		"session_id": "fa-multi-turn-1",
		"cwd": "/tmp/demo",
		"title": "Format A multi-turn check",
		"created_at": "2026-12-24T01:00:00Z",
		"updated_at": "2026-12-24T01:05:00Z",
		"session_state": {
			"rts_model_state": {
				"model_info": {"model_id": "claude-opus-5.5", "context_window_tokens": 200000}
			},
			"conversation_metadata": {
				"user_turn_metadatas": [
					{"model": "claude-opus-5.5", "end_timestamp": "2026-12-24T01:01:00Z", "total_request_count": 1, "context_usage_percentage": 10.0, "message_ids": ["p1", "a1"]},
					{"model": "claude-opus-5.5", "end_timestamp": "2026-12-24T01:05:00Z", "total_request_count": 1, "context_usage_percentage": 20.0, "message_ids": ["p2", "a2"]}
				]
			}
		}
	}`
	eventsJSONL := strings.Join([]string{
		`{"version":"v1","kind":"Prompt","data":{"message_id":"p1","meta":{"timestamp":1798074000},"content":[{"kind":"text","data":"Turn 1 prompt"}]}}`,
		`{"version":"v1","kind":"AssistantMessage","data":{"message_id":"a1","content":[{"kind":"toolUse","data":{"toolUseId":"tu1","name":"shell","input":{"command":"go test ./..."}}}]}}`,
		`{"version":"v1","kind":"ToolResults","data":{"message_id":"tr1","content":[{"kind":"toolResult","data":{"toolUseId":"tu1","status":"success","content":[{"kind":"text","data":"ok"}]}}]}}`,
		`{"version":"v1","kind":"Prompt","data":{"message_id":"p2","meta":{"timestamp":1798074200},"content":[{"kind":"text","data":"Turn 2 prompt"}]}}`,
		`{"version":"v1","kind":"AssistantMessage","data":{"message_id":"a2","content":[{"kind":"toolUse","data":{"toolUseId":"tu2","name":"read","input":{"path":"/tmp/demo/a.go"}}}]}}`,
		`{"version":"v1","kind":"ToolResults","data":{"message_id":"tr2","content":[{"kind":"toolResult","data":{"toolUseId":"tu2","status":"success","content":[{"kind":"text","data":"package a"}]}}]}}`,
	}, "\n") + "\n"

	if err := os.WriteFile(filepath.Join(cliDir, "fa-multi-turn-1.json"), []byte(metaJSON), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "fa-multi-turn-1.jsonl"), []byte(eventsJSONL), 0o444); err != nil {
		t.Fatal(err)
	}

	ad := New()
	sums, err := ad.Discover([]string{root}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover got %d, err=%v", len(sums), err)
	}
	sess, err := ad.Parse(sums[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	pos := assertStrictParentBeforeChildOrder(t, sess.Spans)
	wantOrder := []string{"span-session", "span-turn-1", "span-round-1", "span-tool-1", "span-turn-2", "span-round-2", "span-tool-2"}
	for i := 0; i < len(wantOrder)-1; i++ {
		if pos[wantOrder[i]] >= pos[wantOrder[i+1]] {
			t.Fatalf("Format A out-of-order: %s (%d) >= %s (%d); all=%v", wantOrder[i], pos[wantOrder[i]], wantOrder[i+1], pos[wantOrder[i+1]], pos)
		}
	}
}

func TestKiroRealCorpusReadOnlySmoke(t *testing.T) {
	if os.Getenv("AGENT_XRAY_REAL_SMOKE") != "1" {
		t.Skip("set AGENT_XRAY_REAL_SMOKE=1 to run read-only real-corpus check")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	ad := New()
	opts := adapters.DefaultParseOptions()
	sums, err := ad.Discover(ad.DefaultRoots(home), opts)
	if err != nil {
		t.Fatalf("Discover real kiro failed: %v", err)
	}
	t.Logf("Kiro Discover: %d sessions", len(sums))

	// Find largest Format B session and verify Turn 1 -> Round 1 -> Tools -> Turn 2 chronological order!
	var largestB *ir.TraceSessionSummary
	for i := range sums {
		s := &sums[i]
		if s.UpdatedAtISO == "" || s.SourceMtimeUnix <= 0 {
			t.Errorf("summary %s missing UpdatedAtISO/SourceMtimeUnix: %+v", s.ID, *s)
		}
		if s.SourceFormat == ir.FormatDir && (largestB == nil || s.SourceSizeBytes > largestB.SourceSizeBytes) {
			largestB = s
		}
	}
	if largestB == nil {
		t.Skip("no real Format B session found")
	}

	sess, err := ad.Parse(*largestB, opts)
	if err != nil {
		t.Fatalf("Parse real Format B %s failed: %v", largestB.ID, err)
	}
	pos := assertStrictParentBeforeChildOrder(t, sess.Spans)

	byID := make(map[string]ir.TraceSpan, len(sess.Spans))
	for _, sp := range sess.Spans {
		byID[sp.SpanID] = sp
	}
	thinkingChecked := 0
	for _, sp := range sess.Spans {
		if sp.Kind != ir.SpanThinking {
			continue
		}
		thinkingChecked++
		parent, ok := byID[sp.ParentSpanID]
		if !ok {
			t.Fatalf("thinking span %s missing parent %q", sp.SpanID, sp.ParentSpanID)
		}
		if (parent.StartOffsetMs == nil) != (sp.StartOffsetMs == nil) ||
			(parent.StartOffsetMs != nil && *parent.StartOffsetMs != *sp.StartOffsetMs) {
			t.Fatalf("thinking span %s StartOffsetMs=%v != parent %s StartOffsetMs=%v",
				sp.SpanID, sp.StartOffsetMs, parent.SpanID, parent.StartOffsetMs)
		}
	}
	t.Logf("Verified %d SpanThinking spans match parent StartOffsetMs", thinkingChecked)

	var first15 []string
	for i := 0; i < len(sess.Spans) && i < 15; i++ {
		sp := sess.Spans[i]
		first15 = append(first15, sp.SpanID+"("+string(sp.Kind)+"->"+sp.ParentSpanID+")")
	}
	t.Logf("Real Format B %s: rounds=%d spans=%d first15=%v", sess.ID, len(sess.Rounds), len(sess.Spans), first15)

	if posT1, ok1 := pos["span-turn-1"]; ok1 {
		if posR1, okR1 := pos["span-round-1"]; okR1 {
			if posT2, ok2 := pos["span-turn-2"]; ok2 {
				if !(posT1 < posR1 && posR1 < posT2) {
					t.Fatalf("real Format B Turn/Round out of order: turn1=%d round1=%d turn2=%d", posT1, posR1, posT2)
				}
				t.Logf("Verified real Format B order: span-turn-1(%d) < span-round-1(%d) < span-turn-2(%d)", posT1, posR1, posT2)
			}
		}
	}
}
