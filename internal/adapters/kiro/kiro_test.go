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
