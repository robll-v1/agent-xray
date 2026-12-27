package codex

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

func TestCodexDefaultRoots(t *testing.T) {
	a := New()
	if a.Kind() != ir.AgentCodex {
		t.Fatalf("Kind() = %q, want %q", a.Kind(), ir.AgentCodex)
	}
	roots := a.DefaultRoots("/Users/tester")
	want := filepath.Join("/Users/tester", ".codex")
	if len(roots) != 1 || roots[0] != want {
		t.Fatalf("DefaultRoots() = %v, want [%s]", roots, want)
	}
}

func TestCodexParseInclusiveToDisjointDualLayerToolsAndCompaction(t *testing.T) {
	a := New()
	rolloutPath := filepath.Join("testdata", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl")
	opts := adapters.DefaultParseOptions()
	sess, err := a.Parse(ir.TraceSessionSummary{SourcePath: rolloutPath}, opts)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}

	if sess.NativeSessionID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("NativeSessionID = %q", sess.NativeSessionID)
	}
	if sess.CWD != "/tmp/codex-repo" {
		t.Errorf("CWD = %q, want /tmp/codex-repo", sess.CWD)
	}

	// Must have exactly 3 rounds (resp-1, resp-2, resp-3-conflict); duplicate event_msg:token_count MUST NOT double-count!
	if len(sess.Rounds) != 3 {
		t.Fatalf("len(Rounds) = %d, want 3 (no double count from duplicate token_count)", len(sess.Rounds))
	}

	// Round 0: inclusive input=20000, cached=15000, out=800, reasoning=300
	// Disjoint: FreshInput=5000, CacheRead=15000, CacheCreation=0, Output=500, Reasoning=300, Occupancy=20000
	r0 := sess.Rounds[0]
	if r0.Usage.Basis != ir.UsageProviderExact {
		t.Errorf("r0.Usage.Basis = %q, want provider_exact", r0.Usage.Basis)
	}
	assertInt64Ptr(t, "r0.FreshInput", r0.Usage.FreshInputTokens, 5000)
	assertInt64Ptr(t, "r0.CacheRead", r0.Usage.CacheReadTokens, 15000)
	assertInt64Ptr(t, "r0.CacheCreation", r0.Usage.CacheCreationTokens, 0)
	assertInt64Ptr(t, "r0.Output", r0.Usage.OutputTokens, 500)
	assertInt64Ptr(t, "r0.Reasoning", r0.Usage.ReasoningTokens, 300)
	assertInt64Ptr(t, "r0.ContextOccupancy", r0.ContextOccupancyTokens, 20000)
	if r0.ContextOccupancyBasis != ir.OccupancyProviderMeasured {
		t.Errorf("r0.ContextOccupancyBasis = %q, want provider_measured", r0.ContextOccupancyBasis)
	}
	assertInt64Ptr(t, "r0.ContextWindowLimit", r0.ContextWindowLimitTokens, 272000)

	// Round 2 (resp-3-conflict): cached=5000 > input=1000 -> MUST mark Conflicted=true and clear all lanes to nil!
	r2 := sess.Rounds[2]
	if r2.Usage.Basis != ir.UsageUnavailable ||
		r2.Usage.FreshInputTokens != nil ||
		r2.Usage.CacheReadTokens != nil ||
		r2.Usage.CacheCreationTokens != nil ||
		r2.Usage.OutputTokens != nil ||
		r2.Usage.ReasoningTokens != nil ||
		r2.ContextOccupancyTokens != nil {
		t.Errorf("conflicted round did not clear lanes to nil: usage=%+v occ=%v", r2.Usage, r2.ContextOccupancyTokens)
	}
	foundConflictedSpan := false
	for _, sp := range sess.Spans {
		if sp.SpanID == r2.SpanID && sp.Conflicted {
			foundConflictedSpan = true
		}
	}
	if !foundConflictedSpan {
		t.Errorf("expected round span %q to have Conflicted=true", r2.SpanID)
	}

	// Native compactions: top-level compacted (deduped with immediate ContextCompaction on round 0) + camelCase contextCompaction on round 1.
	if len(sess.Compactions) != 2 {
		t.Fatalf("expected 2 native compactions, got %d: %+v", len(sess.Compactions), sess.Compactions)
	}
	if sess.Compactions[0].Source != ir.CompactionNative || sess.Compactions[0].Confidence != ir.ConfidenceExact {
		t.Errorf("compactions[0] = %+v, want native/exact", sess.Compactions[0])
	}
	assertInt64Ptr(t, "compactions[0].BeforeTokens", sess.Compactions[0].BeforeTokens, 180000)
	assertInt64Ptr(t, "compactions[0].AfterTokens", sess.Compactions[0].AfterTokens, 40000)
	assertInt64Ptr(t, "compactions[0].DropTokens", sess.Compactions[0].DropTokens, 140000)
	if sess.Compactions[1].TriggerReason != "context_compaction" {
		t.Errorf("compactions[1].TriggerReason = %q, want context_compaction", sess.Compactions[1].TriggerReason)
	}

	// Verify dual-layer tools: paired snake_case CommandExecution, camelCase commandExecution, McpToolCall, fileChange, CollabAgentToolCall.
	var sawSnakeCmd, sawCamelCmd, sawMCP, sawFileChange, sawCollab bool
	for _, sp := range sess.Spans {
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}
		switch {
		case sp.Tool.CallID == "call_exec_1":
			sawSnakeCmd = true
			assertInt64Ptr(t, "snakeCmd.DurationMs", sp.DurationMs, 1250)
			if sp.Tool.ExitCode == nil || *sp.Tool.ExitCode != 0 {
				t.Errorf("snakeCmd ExitCode = %v, want 0", sp.Tool.ExitCode)
			}
			if !sp.Tool.IsVerificationCmd || sp.Tool.CommandSignature != "go test ./pkg/core" {
				t.Errorf("snakeCmd verify=%v sig=%q", sp.Tool.IsVerificationCmd, sp.Tool.CommandSignature)
			}
			if strings.Contains(sp.Tool.OutputPreview, "ghp_abcdefghijklmnopqrstuvwxyz123456") {
				t.Errorf("secret leaked in OutputPreview: %q", sp.Tool.OutputPreview)
			}
			if sp.Tool.SourceRef == nil || sp.Tool.ResultSourceRef == nil {
				t.Errorf("expected both SourceRef and ResultSourceRef on paired tool")
			} else {
				raw, err := os.ReadFile(sp.Tool.SourceRef.FilePath)
				if err != nil {
					t.Fatal(err)
				}
				slice := string(raw[sp.Tool.SourceRef.ByteOffset : sp.Tool.SourceRef.ByteOffset+sp.Tool.SourceRef.ByteLength])
				if !strings.Contains(slice, `"call_exec_1"`) {
					t.Errorf("SourceByteRef slice mismatch: %q", slice)
				}
			}
		case sp.Tool.CallID == "exec-camel-2":
			sawCamelCmd = true
			assertInt64Ptr(t, "camelCmd.DurationMs", sp.DurationMs, 420)
			if sp.Tool.ExitCode == nil || *sp.Tool.ExitCode != 2 {
				t.Errorf("camelCmd ExitCode = %v, want 2", sp.Tool.ExitCode)
			}
			if sp.Tool.IsError == nil || !*sp.Tool.IsError || sp.Outcome != ir.OutcomeFailed {
				t.Errorf("camelCmd expected error/failed, got isErr=%v outcome=%q", sp.Tool.IsError, sp.Outcome)
			}
			if !sp.Tool.IsVerificationCmd {
				t.Errorf("camelCmd 'go vet ./...' should be marked IsVerificationCmd")
			}
		case sp.Tool.ToolCategory == ir.ToolMCP:
			sawMCP = true
			assertInt64Ptr(t, "mcp.DurationMs", sp.DurationMs, 150)
		case sp.Tool.ToolCategory == ir.ToolWriteEdit && sp.Tool.TargetPath == "/tmp/codex-repo/pkg/core/engine.go":
			sawFileChange = true
			assertInt64Ptr(t, "fileChange.DurationMs", sp.DurationMs, 35)
		case sp.Tool.ToolCategory == ir.ToolSubagent:
			sawCollab = true
		}
	}
	if !sawSnakeCmd || !sawCamelCmd || !sawMCP || !sawFileChange || !sawCollab {
		t.Errorf("missing expected tool types: snake=%v camel=%v mcp=%v file=%v collab=%v", sawSnakeCmd, sawCamelCmd, sawMCP, sawFileChange, sawCollab)
	}

	// Subagent child link discovered from CollabAgentToolCall.
	foundChild := false
	for _, cid := range sess.SubagentSessionIDs {
		if cid == "codex:bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb" {
			foundChild = true
		}
	}
	if !foundChild {
		t.Errorf("expected child subagent link in SubagentSessionIDs, got %v", sess.SubagentSessionIDs)
	}

	// Malformed line + conflicting token fact recorded in IntegrityIssues.
	if sess.Integrity != ir.IntegrityDegraded {
		t.Errorf("Integrity = %q, want degraded", sess.Integrity)
	}
	var sawMalformed, sawConflict bool
	for _, iss := range sess.IntegrityIssues {
		if iss.Code == ir.IntegrityMalformedLine {
			sawMalformed = true
		}
		if iss.Code == ir.IntegrityConflictingFact {
			sawConflict = true
		}
	}
	if !sawMalformed || !sawConflict {
		t.Errorf("expected both malformed_line and conflicting_fact issues, got %+v", sess.IntegrityIssues)
	}
}

func TestCodexParseSubagentAndReasoningConflict(t *testing.T) {
	a := New()
	childPath := filepath.Join("testdata", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-01-00-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb.jsonl")
	sess, err := a.Parse(ir.TraceSessionSummary{SourcePath: childPath}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse child error: %v", err)
	}
	if sess.ParentSessionID != "codex:aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("ParentSessionID = %q, want codex:aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", sess.ParentSessionID)
	}
	if len(sess.Rounds) != 2 {
		t.Fatalf("len(Rounds) = %d, want 2 (token_count fallback)", len(sess.Rounds))
	}
	// Round 0 has reasoning=500 > output=300 -> must be conflicted with nil lanes.
	if sess.Rounds[0].Usage.OutputTokens != nil || sess.Rounds[0].Usage.ReasoningTokens != nil {
		t.Errorf("expected reasoning>output conflict to clear lanes to nil, got %+v", sess.Rounds[0].Usage)
	}
	// Round 1 is valid: input=9000, cached=7000 -> fresh=2000; out=400, reasoning=150 -> visOut=250.
	assertInt64Ptr(t, "r1.FreshInput", sess.Rounds[1].Usage.FreshInputTokens, 2000)
	assertInt64Ptr(t, "r1.Output", sess.Rounds[1].Usage.OutputTokens, 250)
	assertInt64Ptr(t, "r1.Reasoning", sess.Rounds[1].Usage.ReasoningTokens, 150)
}

func TestCodexDiscoverReadOnlyChmod0444SQLiteAndZst(t *testing.T) {
	tmpRoot := t.TempDir()
	sessDir := filepath.Join(tmpRoot, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Copy static jsonl fixture into tmpRoot.
	srcJSONL, err := os.ReadFile(filepath.Join("testdata", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	dstJSONL := filepath.Join(sessDir, "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl")
	if err := os.WriteFile(dstJSONL, srcJSONL, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a .jsonl.zst compressed fixture for child session.
	srcChild, err := os.ReadFile(filepath.Join("testdata", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-01-00-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	dstZst := filepath.Join(sessDir, "rollout-2026-12-25T10-01-00-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb.jsonl.zst")
	zf, err := os.Create(dstZst)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(zf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(srcChild); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	// Build a real state_5.sqlite DB, close it, and chmod 0444 (strictly read-only!).
	dbPath := filepath.Join(tmpRoot, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE threads (
			id TEXT PRIMARY KEY,
			rollout_path TEXT,
			created_at_ms INTEGER,
			updated_at_ms INTEGER,
			source TEXT,
			model TEXT,
			cwd TEXT,
			title TEXT
		);
		CREATE TABLE thread_spawn_edges (
			parent_thread_id TEXT,
			child_thread_id TEXT,
			status TEXT
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO threads VALUES (?, ?, 1798192800100, 1798192807000, 'cli', 'gpt-6.2-sol', '/tmp/codex-repo', 'Fix engine lock')`,
		"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", dstJSONL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO threads VALUES (?, ?, 1798192860000, 1798192864000, 'subagent', 'gpt-6.2-sol', '/tmp/codex-repo', 'Review engine lock')`,
		"bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", dstZst)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO thread_spawn_edges VALUES (?, ?, 'open')`,
		"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Mark DB file read-only (0444) and record its exact stat before Discover/Parse.
	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dbPath, 0o644) }()
	beforeStat, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	a := New()
	// With IncludeZst: true -> must discover BOTH deduplicated cleanly (2 sessions, not 4!).
	opts := adapters.DefaultParseOptions()
	opts.IncludeZst = true
	summaries, err := a.Discover([]string{tmpRoot}, opts)
	if err != nil {
		t.Fatalf("Discover on chmod 0444 SQLite failed: %v", err)
	}
	if len(summaries) != 2 {
		t.Fatalf("expected 2 deduplicated sessions, got %d: %+v", len(summaries), summaries)
	}

	// Assert ZERO -wal or -shm files were created and DB mtime/size untouched!
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Errorf("unexpected -wal file created on read-only DB!")
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Errorf("unexpected -shm file created on read-only DB!")
	}
	afterStat, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterStat.ModTime().Equal(beforeStat.ModTime()) || afterStat.Size() != beforeStat.Size() {
		t.Errorf("read-only SQLite file mutated: before=(%v,%d) after=(%v,%d)", beforeStat.ModTime(), beforeStat.Size(), afterStat.ModTime(), afterStat.Size())
	}

	// Verify SQLite metadata & spawn edges + zstd Parse!
	var zstSummary ir.TraceSessionSummary
	for _, s := range summaries {
		if s.NativeSessionID == "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb" {
			zstSummary = s
		}
	}
	if zstSummary.SourceFormat != ir.FormatJSONLZst {
		t.Errorf("zstSummary.SourceFormat = %q, want jsonl_zst", zstSummary.SourceFormat)
	}
	if zstSummary.Title != "Review engine lock" {
		t.Errorf("zstSummary.Title = %q, want 'Review engine lock'", zstSummary.Title)
	}
	if zstSummary.ParentSessionID != "codex:aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("zstSummary.ParentSessionID = %q", zstSummary.ParentSessionID)
	}

	parsedZst, err := a.Parse(zstSummary, opts)
	if err != nil {
		t.Fatalf("Parse .jsonl.zst failed: %v", err)
	}
	if len(parsedZst.Rounds) != 2 {
		t.Fatalf("parsedZst len(Rounds) = %d, want 2", len(parsedZst.Rounds))
	}

	// With IncludeZst: false -> only the .jsonl session is discovered.
	opts.IncludeZst = false
	noZst, err := a.Discover([]string{tmpRoot}, opts)
	if err != nil {
		t.Fatalf("Discover(IncludeZst=false) failed: %v", err)
	}
	if len(noZst) != 1 || noZst[0].NativeSessionID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("expected only 1 non-zst session, got %+v", noZst)
	}
}

func TestCodexDiscoverCorruptSQLiteFallsBackToFilesystem(t *testing.T) {
	tmpRoot := t.TempDir()
	sessDir := filepath.Join(tmpRoot, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpRoot, "state_5.sqlite"), []byte("not a valid sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcJSONL, err := os.ReadFile(filepath.Join("testdata", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl"), srcJSONL, 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	summaries, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover should fall back on corrupt SQLite, got error: %v", err)
	}
	if len(summaries) != 1 || summaries[0].NativeSessionID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Fatalf("expected 1 session from filesystem fallback, got %+v", summaries)
	}
}

func TestCodexDiscoverWALReadOnlyZeroMutation(t *testing.T) {
	tmpRoot := t.TempDir()
	sessDir := filepath.Join(tmpRoot, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcJSONL, err := os.ReadFile(filepath.Join("testdata", "sessions", "2026", "12", "25", "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	dstJSONL := filepath.Join(sessDir, "rollout-2026-12-25T10-00-00-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa.jsonl")
	if err := os.WriteFile(dstJSONL, srcJSONL, 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(tmpRoot, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, created_at_ms INTEGER, updated_at_ms INTEGER, source TEXT, model TEXT, cwd TEXT, title TEXT);`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO threads VALUES ('aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa', ?, 1798192800100, 1798192807000, 'cli', 'gpt-6.2-sol', '/tmp/codex-repo', 'WAL test')`, dstJSONL); err != nil {
		t.Fatal(err)
	}
	// Checkpoint so data is in the main DB file while leaving WAL mode enabled, then keep a -wal file on disk.
	if _, err := db.Exec(`PRAGMA wal_checkpoint(PASSIVE);`); err != nil {
		t.Fatal(err)
	}
	// Keep writer handle open so -wal and -shm remain present on disk (simulating live Codex process).
	defer db.Close()

	snapshotDir := func(dir string) map[string][2]int64 {
		m := make(map[string][2]int64)
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if info, err := e.Info(); err == nil {
				m[e.Name()] = [2]int64{info.ModTime().UnixNano(), info.Size()}
			}
		}
		return m
	}

	before := snapshotDir(tmpRoot)
	a := New()
	summaries, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Discover on active WAL DB failed: %v", err)
	}
	if len(summaries) != 1 || summaries[0].Title != "WAL test" {
		t.Fatalf("unexpected summaries from WAL DB: %+v", summaries)
	}
	after := snapshotDir(tmpRoot)

	if len(before) != len(after) {
		t.Fatalf("directory entry count changed: before=%v after=%v", before, after)
	}
	for k, bv := range before {
		if av, ok := after[k]; !ok || av != bv {
			t.Errorf("file %q mutated during read-only Discover: before=%v after=%v", k, bv, av)
		}
	}
}

func TestCodexSingleLineTitleNormalization(t *testing.T) {
	tmpRoot := t.TempDir()
	sessDir := filepath.Join(tmpRoot, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rolloutPath := filepath.Join(sessDir, "rollout-2026-12-25T10-05-00-cccccccc-cccc-cccc-cccc-cccccccccccc.jsonl")
	lines := `{"timestamp":"2026-12-25T10:05:00.000Z","ordinal":1,"type":"session_meta","payload":{"id":"cccccccc-cccc-cccc-cccc-cccccccccccc","timestamp":"2026-12-25T10:05:00.000Z","cwd":"/tmp/codex-repo","source":"cli"}}` + "\n" +
		`{"timestamp":"2026-12-25T10:05:01.000Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Fix lock contention\n\n  Follow   strict\t\trules\r\nfor pkg/core  "}]}}}` + "\n"
	if err := os.WriteFile(rolloutPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	// 1. Filesystem Discover path
	sums, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover FS failed: sums=%v err=%v", sums, err)
	}
	want := "Fix lock contention Follow strict rules for pkg/core"
	if sums[0].Title != want {
		t.Errorf("FS Discover Title = %q, want %q", sums[0].Title, want)
	}
	if strings.ContainsAny(sums[0].Title, "\r\n\t") {
		t.Errorf("FS Discover Title still contains control whitespace: %q", sums[0].Title)
	}

	// 2. Parse path (both fresh and when passed a raw multi-line summary.Title)
	sess, err := a.Parse(ir.TraceSessionSummary{SourcePath: rolloutPath}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if sess.Title != want {
		t.Errorf("Parse Title = %q, want %q", sess.Title, want)
	}
	sess2, err := a.Parse(ir.TraceSessionSummary{SourcePath: rolloutPath, Title: "Line 1\n\nLine 2\t  Line 3"}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse with multiline summary failed: %v", err)
	}
	if sess2.Title != "Line 1 Line 2 Line 3" {
		t.Errorf("Parse summary Title = %q, want 'Line 1 Line 2 Line 3'", sess2.Title)
	}

	// 3. SQLite Discover path with multiline title
	dbPath := filepath.Join(tmpRoot, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, created_at_ms INTEGER, updated_at_ms INTEGER, source TEXT, model TEXT, cwd TEXT, title TEXT);`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO threads VALUES ('cccccccc-cccc-cccc-cccc-cccccccccccc', ?, 1798193100000, 1798193101000, 'cli', 'gpt-6.2-sol', '/tmp/codex-repo', ?)`,
		rolloutPath, "Fix lock contention\n\nLine two\r\n\tLine three"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	sqlSums, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil || len(sqlSums) != 1 {
		t.Fatalf("Discover SQLite failed: sums=%v err=%v", sqlSums, err)
	}
	if sqlSums[0].Title != "Fix lock contention Line two Line three" {
		t.Errorf("SQLite Discover Title = %q, want 'Fix lock contention Line two Line three'", sqlSums[0].Title)
	}
}

func TestCodexTitleStripsBoilerplateWrappersAndMultiTurnOrder(t *testing.T) {
	tmpRoot := t.TempDir()
	sessDir := filepath.Join(tmpRoot, "sessions", "2026", "12", "25")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rolloutPath := filepath.Join(sessDir, "rollout-2026-12-25T11-00-00-dddddddd-dddd-dddd-dddd-dddddddddddd.jsonl")
	lines := strings.Join([]string{
		`{"timestamp":"2026-12-25T11:00:00.000Z","ordinal":1,"type":"session_meta","payload":{"id":"dddddddd-dddd-dddd-dddd-dddddddddddd","timestamp":"2026-12-25T11:00:00.000Z","cwd":"/tmp/codex-repo","source":"cli"}}`,
		`{"timestamp":"2026-12-25T11:00:00.100Z","ordinal":2,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1","model_context_window":272000}}`,
		`{"timestamp":"2026-12-25T11:00:00.200Z","ordinal":3,"type":"response_item","payload":{"type":"message","role":"user","content":[{"text":"# AGENTS.md instructions\n\n<INSTRUCTIONS>\nGlobal engineering rules\n</INSTRUCTIONS>"}]}}`,
		`{"timestamp":"2026-12-25T11:00:00.300Z","ordinal":4,"type":"response_item","payload":{"type":"message","role":"user","content":[{"text":"<environment_context>\n  <cwd>/tmp/codex-repo</cwd>\n</environment_context>"}]}}`,
		`{"timestamp":"2026-12-25T11:00:00.400Z","ordinal":5,"type":"response_item","payload":{"type":"message","role":"user","content":[{"text":"Implement issue #31707 cleanly"}]}}`,
		`{"timestamp":"2026-12-25T11:00:01.000Z","ordinal":6,"type":"token_usage_record","payload":{"turn_id":"turn-1","response_id":"r1","model":"gpt-6.2-sol","usage":{"input_tokens":5000,"cached_input_tokens":4000,"cache_write_input_tokens":0,"output_tokens":100,"reasoning_output_tokens":20,"total_tokens":5100}}}`,
		`{"timestamp":"2026-12-25T11:00:01.500Z","ordinal":7,"type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":"{\"command\":\"go test ./pkg/a\"}"}}`,
		`{"timestamp":"2026-12-25T11:00:02.000Z","ordinal":8,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":"ok"}}`,
		`{"timestamp":"2026-12-25T11:00:02.500Z","ordinal":9,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","duration_ms":2400}}`,
		`{"timestamp":"2026-12-25T11:05:00.000Z","ordinal":10,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-2","model_context_window":272000}}`,
		`{"timestamp":"2026-12-25T11:05:01.000Z","ordinal":11,"type":"token_usage_record","payload":{"turn_id":"turn-2","response_id":"r2","model":"gpt-6.2-sol","usage":{"input_tokens":6000,"cached_input_tokens":5000,"cache_write_input_tokens":0,"output_tokens":120,"reasoning_output_tokens":30,"total_tokens":6120}}}`,
		`{"timestamp":"2026-12-25T11:05:02.000Z","ordinal":12,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-2","duration_ms":2000}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(rolloutPath, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	a := New()
	sums, err := a.Discover([]string{tmpRoot}, adapters.DefaultParseOptions())
	if err != nil || len(sums) != 1 {
		t.Fatalf("Discover failed: sums=%v err=%v", sums, err)
	}
	if sums[0].Title != "Implement issue #31707 cleanly" {
		t.Fatalf("Discover Title=%q want 'Implement issue #31707 cleanly'", sums[0].Title)
	}
	if sums[0].UpdatedAtISO == "" || sums[0].SourceMtimeUnix <= 0 || sums[0].SourceSizeBytes <= 0 {
		t.Fatalf("Discover missing Explorer metadata: %+v", sums[0])
	}

	sess, err := a.Parse(ir.TraceSessionSummary{SourcePath: rolloutPath}, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if sess.Title != "Implement issue #31707 cleanly" {
		t.Fatalf("Parse Title=%q want 'Implement issue #31707 cleanly'", sess.Title)
	}

	// Verify strict parent-before-child and Turn 1 -> Round 1 -> Tool 1 -> Turn 2 -> Round 2 order.
	seen := make(map[string]int, len(sess.Spans))
	var t1Pos, r1Pos, tool1Pos, t2Pos, r2Pos int = -1, -1, -1, -1, -1
	var t1ID, t2ID string
	for i, sp := range sess.Spans {
		if sp.ParentSpanID != "" {
			pPos, ok := seen[sp.ParentSpanID]
			if !ok || pPos >= i {
				t.Fatalf("span[%d] %s has parent %q not emitted before it", i, sp.SpanID, sp.ParentSpanID)
			}
		}
		seen[sp.SpanID] = i
		switch {
		case sp.Kind == ir.SpanTurn && sp.Label == "Turn turn-1":
			t1Pos, t1ID = i, sp.SpanID
		case sp.Kind == ir.SpanTurn && sp.Label == "Turn turn-2":
			t2Pos, t2ID = i, sp.SpanID
		case sp.Kind == ir.SpanModelRound && sp.RoundIndex != nil && *sp.RoundIndex == 0:
			r1Pos = i
			if sp.ParentSpanID != t1ID {
				t.Fatalf("Round 1 ParentSpanID=%q want %q", sp.ParentSpanID, t1ID)
			}
		case sp.Kind == ir.SpanToolCall && sp.Tool != nil && sp.Tool.CallID == "call_1":
			tool1Pos = i
			if sp.ParentSpanID != t1ID {
				t.Fatalf("Tool 1 ParentSpanID=%q want %q", sp.ParentSpanID, t1ID)
			}
		case sp.Kind == ir.SpanModelRound && sp.RoundIndex != nil && *sp.RoundIndex == 1:
			r2Pos = i
			if sp.ParentSpanID != t2ID {
				t.Fatalf("Round 2 ParentSpanID=%q want %q", sp.ParentSpanID, t2ID)
			}
		}
	}
	if !(t1Pos >= 0 && t1Pos < r1Pos && r1Pos < tool1Pos && tool1Pos < t2Pos && t2Pos < r2Pos) {
		t.Fatalf("Codex spans out of chronological order: t1=%d r1=%d tool1=%d t2=%d r2=%d", t1Pos, r1Pos, tool1Pos, t2Pos, r2Pos)
	}
}

func TestCodexRealCorpusReadOnlySmoke(t *testing.T) {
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
		t.Fatalf("Discover real codex failed: %v", err)
	}
	t.Logf("Codex Discover: %d sessions in %v", len(sums), dDisc)
	if len(sums) == 0 {
		return
	}
	maxIdx := 0
	zstIdx := -1
	for i, s := range sums {
		if s.SourceSizeBytes > sums[maxIdx].SourceSizeBytes {
			maxIdx = i
		}
		if s.SourceFormat == ir.FormatJSONLZst && zstIdx == -1 {
			zstIdx = i
		}
	}
	indices := []int{0, maxIdx}
	if zstIdx >= 0 {
		indices = append(indices, zstIdx)
	}
	seen := make(map[int]bool)
	for _, idx := range indices {
		if seen[idx] {
			continue
		}
		seen[idx] = true
		tp := time.Now()
		sess, err := a.Parse(sums[idx], opts)
		dp := time.Since(tp)
		if err != nil {
			t.Fatalf("Parse real codex %s failed: %v", sums[idx].ID, err)
		}
		t.Logf("Codex Parse %s (fmt=%s size=%dB) in %v: rounds=%d tools=%d compactions=%d gaps=%d issues=%d subagents=%d",
			sess.ID, sess.SourceFormat, sess.SourceSizeBytes, dp, len(sess.Rounds), *sess.ToolCallCount, len(sess.Compactions), len(sess.CoverageGaps), len(sess.IntegrityIssues), len(sess.SubagentSessionIDs))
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
