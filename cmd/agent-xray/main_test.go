package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/hotspot"
	"agent-xray/internal/ir"
	"agent-xray/internal/redact"
	"agent-xray/internal/tui"
)

func createSyntheticFixtures(t *testing.T) (homeDir, claudeFileA, claudeFileB, kiroJSON string) {
	t.Helper()
	homeDir = t.TempDir()

	claudeDir := filepath.Join(homeDir, ".claude", "projects", "-tmp-demo")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir claude: %v", err)
	}
	kiroDir := filepath.Join(homeDir, ".kiro", "sessions", "cli")
	if err := os.MkdirAll(kiroDir, 0o755); err != nil {
		t.Fatalf("mkdir kiro: %v", err)
	}

	const secret = "sk-proj-FAKE1234567890abcdef1234567890"
	claudeA := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"aaaa1111-1111-4111-8111-111111111111","cwd":"/tmp/demo","timestamp":"2026-12-25T10:00:00Z","message":{"role":"user","content":"Check auth token ` + secret + `"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"aaaa1111-1111-4111-8111-111111111111","cwd":"/tmp/demo","timestamp":"2026-12-25T10:00:02Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"tool_use","id":"tool_1","name":"Read","input":{"file_path":"/tmp/demo/main.go"}}],"usage":{"input_tokens":4000,"cache_read_input_tokens":20000,"cache_creation_input_tokens":500,"output_tokens":300}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"aaaa1111-1111-4111-8111-111111111111","cwd":"/tmp/demo","timestamp":"2026-12-25T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_1","content":"package main // key=` + secret + `"}]}}`,
	}, "\n") + "\n"
	claudeFileA = filepath.Join(claudeDir, "aaaa1111-1111-4111-8111-111111111111.jsonl")
	if err := os.WriteFile(claudeFileA, []byte(claudeA), 0o644); err != nil {
		t.Fatalf("write claudeA: %v", err)
	}

	claudeB := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"bbbb2222-2222-4222-8222-222222222222","cwd":"/tmp/demo","timestamp":"2026-12-25T11:00:00Z","message":{"role":"user","content":"Run tests"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"bbbb2222-2222-4222-8222-222222222222","cwd":"/tmp/demo","timestamp":"2026-12-25T11:00:02Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":"All green"}],"usage":{"input_tokens":1500,"cache_read_input_tokens":18000,"cache_creation_input_tokens":200,"output_tokens":120}}}`,
	}, "\n") + "\n"
	claudeFileB = filepath.Join(claudeDir, "bbbb2222-2222-4222-8222-222222222222.jsonl")
	if err := os.WriteFile(claudeFileB, []byte(claudeB), 0o644); err != nil {
		t.Fatalf("write claudeB: %v", err)
	}

	// Kiro Format A fixture with hardcoded 0 token counters + 45% context usage.
	kiroMeta := `{
  "session_id": "cccc3333-3333-4333-8333-333333333333",
  "cwd": "/tmp/demo",
  "created_at": "2026-12-25T09:00:00Z",
  "updated_at": "2026-12-25T09:05:00Z",
  "session_state": {
    "rts_model_state": {
      "model_info": {"model_id": "claude-sonnet-4", "context_window_tokens": 200000},
      "context_usage_percentage": 45.0
    },
    "conversation_metadata": {
      "user_turn_metadatas": [
        {
          "message_ids": ["m1"],
          "model": "claude-sonnet-4",
          "turn_duration": {"secs": 2, "nanos": 0},
          "context_usage_percentage": 45.0,
          "input_tokens": 0,
          "output_tokens": 0,
          "cache_read_tokens": 0,
          "cache_write_tokens": 0,
          "credits": 0.42
        }
      ]
    }
  }
}`
	kiroEvents := `{"event_type":"Prompt","message_id":"m1","timestamp":"2026-12-25T09:00:00Z","content":"Inspect workspace"}` + "\n" +
		`{"event_type":"AssistantMessage","message_id":"m1","timestamp":"2026-12-25T09:00:02Z","content":"Done"}` + "\n"
	kiroJSON = filepath.Join(kiroDir, "cccc3333-3333-4333-8333-333333333333.json")
	kiroJSONL := filepath.Join(kiroDir, "cccc3333-3333-4333-8333-333333333333.jsonl")
	if err := os.WriteFile(kiroJSON, []byte(kiroMeta), 0o644); err != nil {
		t.Fatalf("write kiro json: %v", err)
	}
	if err := os.WriteFile(kiroJSONL, []byte(kiroEvents), 0o644); err != nil {
		t.Fatalf("write kiro jsonl: %v", err)
	}

	return homeDir, claudeFileA, claudeFileB, kiroJSON
}

func TestCLIInspectDiffExportAndSmoke(t *testing.T) {
	homeDir, claudeFileA, claudeFileB, kiroJSON := createSyntheticFixtures(t)
	t.Setenv("HOME", homeDir)

	// 1. inspect --json on direct file path (flags AFTER positional arg!) + default redaction check.
	var out, errBuf bytes.Buffer
	code := run([]string{"inspect", claudeFileA, "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("inspect exited %d: stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "sk-proj-FAKE") {
		t.Fatalf("secret leaked in redacted inspect --json output!")
	}
	var sess ir.TraceSession
	if err := json.Unmarshal(out.Bytes(), &sess); err != nil {
		t.Fatalf("invalid inspect json: %v", err)
	}
	if sess.Agent != ir.AgentClaudeCode || len(sess.Rounds) == 0 {
		t.Fatalf("unexpected parsed session: agent=%s rounds=%d", sess.Agent, len(sess.Rounds))
	}

	// 2. inspect text mode on Kiro Format A: default Chinese + --lang en (both show '—', never fake 0%).
	out.Reset()
	errBuf.Reset()
	code = run([]string{"inspect", kiroJSON}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("inspect kiro (zh) exited %d: stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "缓存命中率") || !strings.Contains(out.String(), "—") || !strings.Contains(out.String(), "token_usage_unreported") {
		t.Fatalf("expected Chinese Kiro inspect output with '—' and canonical gap code, got:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"inspect", kiroJSON, "--lang", "en"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("inspect kiro (en) exited %d: stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Cache Hit %") || !strings.Contains(out.String(), "—") {
		t.Fatalf("expected English Kiro inspect output with '—', got:\n%s", out.String())
	}

	// 3. diff --align round --json using ID prefixes.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"diff", "aaaa1111", "bbbb2222", "--align", "round", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("diff exited %d: stderr=%s", code, errBuf.String())
	}
	var diffRep ir.SessionDiffReport
	if err := json.Unmarshal(out.Bytes(), &diffRep); err != nil {
		t.Fatalf("invalid diff json: %v", err)
	}
	if len(diffRep.Metrics) == 0 {
		t.Fatalf("expected diff metrics, got 0")
	}

	// 4. export <path> -o <out.html> (flags AFTER positional arg!) verifying default Chinese + --lang en + zero-JS CSP + redaction.
	out.Reset()
	errBuf.Reset()
	htmlPath := filepath.Join(t.TempDir(), "report.html")
	code = run([]string{"export", claudeFileA, "-o", htmlPath}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("export exited %d: stderr=%s", code, errBuf.String())
	}
	htmlBytes, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatalf("read exported html: %v", err)
	}
	htmlStr := string(htmlBytes)
	if !strings.Contains(htmlStr, "default-src 'none'") {
		t.Fatalf("exported HTML missing strict CSP")
	}
	if strings.Contains(strings.ToLower(htmlStr), "<script") {
		t.Fatalf("exported HTML must contain ZERO <script tags")
	}
	if !strings.Contains(htmlStr, "<svg") {
		t.Fatalf("exported HTML missing inline SVG")
	}
	if strings.Contains(htmlStr, "sk-proj-FAKE") {
		t.Fatalf("raw secret leaked in exported HTML!")
	}
	if !strings.Contains(htmlStr, `<html lang="zh-CN">`) || !strings.Contains(htmlStr, "上下文心电图 (Context ECG)") {
		t.Fatalf("expected default Chinese HTML from export")
	}

	out.Reset()
	errBuf.Reset()
	htmlPathEN := filepath.Join(t.TempDir(), "report-en.html")
	code = run([]string{"export", claudeFileA, "-o", htmlPathEN, "--lang", "en"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("export --lang en exited %d: stderr=%s", code, errBuf.String())
	}
	htmlBytesEN, err := os.ReadFile(htmlPathEN)
	if err != nil {
		t.Fatalf("read exported en html: %v", err)
	}
	htmlStrEN := string(htmlBytesEN)
	if !strings.Contains(htmlStrEN, `<html lang="en">`) || !strings.Contains(htmlStrEN, "Context ECG (Stacked Disjoint Token Lanes)") {
		t.Fatalf("expected English HTML from export --lang en")
	}

	// 5. smoke --limit 5 --json with --dir overrides.
	out.Reset()
	errBuf.Reset()
	code = run([]string{
		"smoke", "--limit", "5", "--json",
		"--dir", "claude_code=" + filepath.Join(homeDir, ".claude", "projects"),
		"--dir", "kiro=" + filepath.Join(homeDir, ".kiro", "sessions"),
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("smoke exited %d: stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}
	var smoke smokeReport
	if err := json.Unmarshal(out.Bytes(), &smoke); err != nil {
		t.Fatalf("invalid smoke json: %v\n%s", err, out.String())
	}
	if !smoke.ZeroCrash || smoke.TotalDiscovered < 3 || smoke.TotalParsed < 3 || len(smoke.Agents) != 5 {
		t.Fatalf("unexpected smoke report: %+v", smoke)
	}

	// 6. Verify direct diff via file paths in default Chinese AND --lang en.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"diff", claudeFileA, claudeFileB}, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "基线 A") || !strings.Contains(out.String(), "核心指标对比") {
		t.Fatalf("text diff (zh) failed (code=%d): stderr=%s out=%s", code, errBuf.String(), out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"diff", claudeFileA, claudeFileB, "--lang", "en"}, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "Baseline A") || !strings.Contains(out.String(), "COMPARABILITY") {
		t.Fatalf("text diff (en) failed (code=%d): stderr=%s out=%s", code, errBuf.String(), out.String())
	}

	// 7. Invalid --lang value returns exit code 2 across all subcommands.
	for _, cmdArgs := range [][]string{
		{"tui", "--lang", "fr"},
		{"inspect", claudeFileA, "--lang", "jp"},
		{"diff", claudeFileA, claudeFileB, "--lang", "de"},
		{"export", claudeFileA, "-o", htmlPath, "--lang", "es"},
	} {
		out.Reset()
		errBuf.Reset()
		if got := run(cmdArgs, &out, &errBuf); got != 2 {
			t.Fatalf("expected exit 2 for invalid --lang in %v, got %d (stderr=%s)", cmdArgs, got, errBuf.String())
		}
	}
}

func TestTUIBackendPayloadAndWatchSession(t *testing.T) {
	homeDir, claudeFileA, _, _ := createSyntheticFixtures(t)

	opts := adapters.DefaultParseOptions()
	store, backend := newStoreAndBackend(homeDir, opts, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sums, err := backend.ListSessions(ctx)
	if err != nil || len(sums) < 3 {
		t.Fatalf("ListSessions failed: len=%d err=%v", len(sums), err)
	}

	sumA, err := store.ResolveSession(claudeFileA)
	if err != nil {
		t.Fatalf("ResolveSession: %v", err)
	}
	sessA, err := backend.LoadSession(ctx, sumA, opts)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}

	// Verify ReadPayload applies full redaction and enforces AllowedRoots confinement.
	win, err := backend.ReadPayload(ctx, ir.SourceByteRef{
		FilePath:   claudeFileA,
		ByteOffset: 0,
		ByteLength: 4096,
	}, opts, 64*1024)
	if err != nil {
		t.Fatalf("ReadPayload: %v", err)
	}
	if !win.Redacted || strings.Contains(win.Content, "sk-proj-FAKE") {
		t.Fatalf("ReadPayload failed to redact secret: redacted=%v", win.Redacted)
	}
	if _, err := backend.ReadPayload(ctx, ir.SourceByteRef{
		FilePath:   "/etc/hosts",
		ByteOffset: 0,
		ByteLength: 64,
	}, opts, 1024); err == nil {
		t.Fatalf("expected ReadPayload to reject file outside AllowedRoots")
	}

	// Verify ExportHTML writes to temp file cleanly.
	exportedPath, err := backend.ExportHTML(sessA, opts)
	if err != nil {
		t.Fatalf("ExportHTML: %v", err)
	}
	defer os.Remove(exportedPath)
	if _, err := os.Stat(exportedPath); err != nil {
		t.Fatalf("exported file missing: %v", err)
	}

	// Verify WatchSession streams initial + live append re-parsed session cleanly.
	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	ch, err := backend.WatchSession(watchCtx, sumA, opts)
	if err != nil {
		t.Fatalf("WatchSession: %v", err)
	}

	select {
	case ev := <-ch:
		if ev.LiveState != "active" || ev.Session == nil {
			t.Fatalf("unexpected initial watch event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for initial WatchEvent")
	}

	// Append a new assistant turn to claudeFileA and verify updated session arrives.
	f, err := os.OpenFile(claudeFileA, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	_, err = f.WriteString(`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"aaaa1111-1111-4111-8111-111111111111","cwd":"/tmp/demo","timestamp":"2026-12-25T10:00:10Z","message":{"id":"msg_99","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":"Live append ok"}],"usage":{"input_tokens":500,"cache_read_input_tokens":21000,"cache_creation_input_tokens":100,"output_tokens":90}}}` + "\n")
	_ = f.Close()
	if err != nil {
		t.Fatalf("append: %v", err)
	}

	select {
	case ev := <-ch:
		if ev.Err != nil || ev.Session == nil {
			t.Fatalf("unexpected append watch event: %+v", ev)
		}
		if len(ev.Session.Rounds) <= len(sessA.Rounds) {
			t.Fatalf("expected appended turn to increase rounds: before=%d after=%d", len(sessA.Rounds), len(ev.Session.Rounds))
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for append WatchEvent")
	}
}

func TestDiffPercentageFormattingRegression(t *testing.T) {
	// internal/diff stores '%' values and DeltaPct in 0..100 percentage points,
	// never 0..1 fractions.
	if got := fmtDiffVal(ir.Float64Ptr(95.287), "%"); got != "95.3%" {
		t.Fatalf("fmtDiffVal(95.287, %%) = %q, want %q", got, "95.3%")
	}
	if got := fmtDiffVal(ir.Float64Ptr(25.0), "%"); got != "25.0%" {
		t.Fatalf("fmtDiffVal(25.0, %%) = %q, want %q", got, "25.0%")
	}
	if got := fmtDiffSigned(ir.Float64Ptr(-4.25), "%"); got != "-4.2pp" && got != "-4.3pp" {
		t.Fatalf("fmtDiffSigned(-4.25, %%) = %q, want -4.3pp", got)
	}
	if got := fmtDiffSigned(ir.Float64Ptr(2.5), "%"); got != "+2.5pp" {
		t.Fatalf("fmtDiffSigned(2.5, %%) = %q, want +2.5pp", got)
	}
	if got := fmtDiffPct(ir.Float64Ptr(-12.5)); got != "-12.5%" {
		t.Fatalf("fmtDiffPct(-12.5) = %q, want -12.5%%", got)
	}

	// End-to-end CLI text diff must render sane percentages (never 8000%+).
	homeDir, claudeFileA, claudeFileB, _ := createSyntheticFixtures(t)
	t.Setenv("HOME", homeDir)

	var out, errBuf bytes.Buffer
	code := run([]string{"diff", claudeFileA, claudeFileB}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("diff exited %d: stderr=%s", code, errBuf.String())
	}
	text := out.String()
	// Session A has 20000 / 24500 = 81.6% cache hit; Session B has 18000 / 19700 = 91.4%.
	if !strings.Contains(text, "81.6%") || !strings.Contains(text, "91.4%") {
		t.Fatalf("expected ~81.6%% and ~91.4%% in diff output, got:\n%s", text)
	}
	if !strings.Contains(text, "pp") {
		t.Fatalf("expected percentage-point delta 'pp' in diff output, got:\n%s", text)
	}
	if strings.Contains(text, "8163.") || strings.Contains(text, "9137.") {
		t.Fatalf("detected 100x scaled percentage bug in diff output:\n%s", text)
	}
}

func TestInspectMaskHomeMasksTextAndJSONWithoutMutatingCache(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	claudeDir := filepath.Join(homeDir, ".claude", "projects", "-home-demo")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	repoFile := filepath.Join(homeDir, "src", "app.go")
	logFile := filepath.Join(claudeDir, "dddd4444-4444-4444-8444-444444444444.jsonl")

	// Include 3 identical reads of repoFile so duplicate_file_read finding also mentions homeDir!
	lines := []string{
		`{"type":"user","uuid":"u1","sessionId":"dddd4444-4444-4444-8444-444444444444","cwd":` + mustJSONString(t, filepath.Join(homeDir, "src")) + `,"timestamp":"2026-12-25T10:00:00Z","message":{"role":"user","content":"Inspect ` + repoFile + `"}}`,
	}
	for i := 1; i <= 3; i++ {
		callID := "t" + string(rune('0'+i))
		msgID := "m" + string(rune('0'+i))
		lines = append(lines,
			`{"type":"assistant","uuid":"a`+callID+`","sessionId":"dddd4444-4444-4444-8444-444444444444","cwd":`+mustJSONString(t, filepath.Join(homeDir, "src"))+`,"timestamp":"2026-12-25T10:00:0`+string(rune('0'+i))+`Z","message":{"id":"`+msgID+`","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"tool_use","id":"`+callID+`","name":"Read","input":{"file_path":`+mustJSONString(t, repoFile)+`}}],"usage":{"input_tokens":1000,"cache_read_input_tokens":5000,"cache_creation_input_tokens":100,"output_tokens":50}}}`,
			`{"type":"user","uuid":"u`+callID+`","sessionId":"dddd4444-4444-4444-8444-444444444444","cwd":`+mustJSONString(t, filepath.Join(homeDir, "src"))+`,"timestamp":"2026-12-25T10:00:0`+string(rune('0'+i+1))+`Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+callID+`","content":"`+strings.Repeat("package main // "+repoFile+"\n", 400)+`"}]}}`,
		)
	}
	if err := os.WriteFile(logFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write logFile: %v", err)
	}

	// 1. Text mode with --mask-home must mask homeDir in Source & Findings.
	var out, errBuf bytes.Buffer
	code := run([]string{"inspect", logFile, "--mask-home"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("inspect --mask-home text exited %d: %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), homeDir) {
		t.Fatalf("raw homeDir %q leaked in inspect --mask-home text output:\n%s", homeDir, out.String())
	}
	if !strings.Contains(out.String(), "~/.claude/") {
		t.Fatalf("expected masked ~/.claude/ source path in text output, got:\n%s", out.String())
	}

	// 2. JSON mode with --mask-home must mask homeDir everywhere (SourcePath, CWD, TargetPath, SourceRef, Findings).
	out.Reset()
	errBuf.Reset()
	code = run([]string{"inspect", logFile, "--json", "--mask-home"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("inspect --json --mask-home exited %d: %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), homeDir) {
		t.Fatalf("raw homeDir %q leaked in inspect --json --mask-home output:\n%s", homeDir, out.String())
	}
	var masked ir.TraceSession
	if err := json.Unmarshal(out.Bytes(), &masked); err != nil {
		t.Fatalf("unmarshal masked json: %v", err)
	}
	if !strings.HasPrefix(masked.SourcePath, "~/") || !strings.HasPrefix(masked.CWD, "~/") {
		t.Fatalf("expected masked SourcePath/CWD starting with ~/, got source=%q cwd=%q", masked.SourcePath, masked.CWD)
	}

	// 3. Verify cloneSessionWithRedaction does NOT mutate the cached Store session SourcePath!
	opts := adapters.DefaultParseOptions()
	opts.MaskHomeDir = true
	store, backend := newStoreAndBackend(homeDir, opts, nil)
	sum, err := store.ResolveSession(logFile)
	if err != nil {
		t.Fatalf("ResolveSession: %v", err)
	}
	cachedSess, err := backend.LoadSession(context.Background(), sum, opts)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	_ = cloneSessionWithRedaction(cachedSess, redact.Options{
		RedactSecrets: true,
		MaskHomeDir:   true,
		HomeDir:       homeDir,
	})
	if cachedSess.SourcePath != logFile {
		t.Fatalf("cached Store session SourcePath was mutated: got %q, want %q", cachedSess.SourcePath, logFile)
	}
	// ReadPayload still succeeds on cached span SourceRef!
	for _, sp := range cachedSess.Spans {
		if sp.SourceRef != nil {
			if _, err := backend.ReadPayload(context.Background(), *sp.SourceRef, opts, 1024); err != nil {
				t.Fatalf("ReadPayload broke after cloneSessionWithRedaction: %v", err)
			}
			break
		}
	}
}

func TestTUINoRedactAndLangOptionsWiring(t *testing.T) {
	homeDir, claudeFileA, _, _ := createSyntheticFixtures(t)
	opts := adapters.DefaultParseOptions()
	opts.Redact = false
	store, backend := newStoreAndBackend(homeDir, opts, nil)

	if prog := tui.NewProgramWithRedact(backend, ir.AgentClaudeCode, false); prog == nil {
		t.Fatalf("NewProgramWithRedact returned nil")
	}
	model := tui.NewModelWithRedact(backend, ir.AgentClaudeCode, false)
	if view := model.View(); view == "" {
		t.Fatalf("expected non-empty View from NewModelWithRedact")
	}

	for _, lang := range []string{"zh", "en"} {
		tOpts := tui.Options{
			InitialAgent: ir.AgentClaudeCode,
			Redact:       false,
			Lang:         lang,
		}
		if prog := tui.NewProgramWithOptions(backend, tOpts); prog == nil {
			t.Fatalf("NewProgramWithOptions(%s) returned nil", lang)
		}
		m := tui.NewModelWithOptions(backend, tOpts)
		if view := m.View(); view == "" {
			t.Fatalf("expected non-empty View from NewModelWithOptions(%s)", lang)
		}
	}

	// Verify backend.ExportHTML respects backend.lang ("zh" default and "en").
	sumA, err := store.ResolveSession(claudeFileA)
	if err != nil {
		t.Fatalf("ResolveSession: %v", err)
	}
	sessA, err := backend.LoadSession(context.Background(), sumA, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}

	backend.lang = "zh"
	pZH, err := backend.ExportHTML(sessA, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("ExportHTML(zh): %v", err)
	}
	defer os.Remove(pZH)
	rawZH, err := os.ReadFile(pZH)
	if err != nil {
		t.Fatalf("read zh export: %v", err)
	}
	if !strings.Contains(string(rawZH), `<html lang="zh-CN">`) {
		t.Fatalf("expected zh-CN HTML from tuiBackend.ExportHTML when lang=zh")
	}

	backend.lang = "en"
	pEN, err := backend.ExportHTML(sessA, adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("ExportHTML(en): %v", err)
	}
	defer os.Remove(pEN)
	rawEN, err := os.ReadFile(pEN)
	if err != nil {
		t.Fatalf("read en export: %v", err)
	}
	if !strings.Contains(string(rawEN), `<html lang="en">`) {
		t.Fatalf("expected en HTML from tuiBackend.ExportHTML when lang=en")
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return string(b)
}

func createRichHotspotFixture(t *testing.T) (homeDir, claudeRoot, logFile, secret string) {
	t.Helper()
	homeDir = t.TempDir()
	claudeRoot = filepath.Join(homeDir, ".claude", "projects")
	projDir := filepath.Join(claudeRoot, "-home-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir projDir: %v", err)
	}

	secret = "sk-proj-TOPSECRET1234567890abcdef1234"
	repoDir := filepath.Join(homeDir, "repo")
	workerFile := filepath.Join(repoDir, "pkg", "worker.go")
	sid := "eeee5555-5555-4555-8555-555555555555"

	bigRead := strings.Repeat("package pkg // "+workerFile+"\n", 180)
	bigBash := strings.Repeat("FAIL TestWorker "+secret+"\n", 120)

	lines := []string{
		`{"type":"user","uuid":"u1","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:00Z","message":{"role":"user","content":"Fix timeout in ` + workerFile + ` using token ` + secret + `"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:03Z","message":{"id":"msg_1","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"tool_use","id":"tool_1","name":"Read","input":{"file_path":` + mustJSONString(t, workerFile) + `}}],"usage":{"input_tokens":3000,"cache_read_input_tokens":18000,"cache_creation_input_tokens":400,"output_tokens":250}}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:04Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_1","content":` + mustJSONString(t, bigRead) + `}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:07Z","message":{"id":"msg_2","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"tool_use","id":"tool_2","name":"Edit","input":{"file_path":` + mustJSONString(t, workerFile) + `,"old_string":"a","new_string":"b"}}],"usage":{"input_tokens":1200,"cache_read_input_tokens":22000,"cache_creation_input_tokens":200,"output_tokens":180}}}`,
		`{"type":"user","uuid":"u3","parentUuid":"a2","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:08Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_2","content":"edited ok"}]}}`,
		`{"type":"assistant","uuid":"a3","parentUuid":"u3","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:11Z","message":{"id":"msg_3","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"tool_use","id":"tool_3","name":"Bash","input":{"command":"go test ./pkg/... && echo ` + secret + `"}}],"usage":{"input_tokens":1000,"cache_read_input_tokens":23000,"cache_creation_input_tokens":100,"output_tokens":150}}}`,
		`{"type":"user","uuid":"u4","parentUuid":"a3","sessionId":"` + sid + `","cwd":` + mustJSONString(t, repoDir) + `,"timestamp":"2026-12-25T10:00:14Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool_3","is_error":true,"content":` + mustJSONString(t, bigBash) + `}]}}`,
	}

	logFile = filepath.Join(projDir, sid+".jsonl")
	if err := os.WriteFile(logFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write rich fixture: %v", err)
	}
	return homeDir, claudeRoot, logFile, secret
}

func TestCLITopSubcommand(t *testing.T) {
	homeDir, claudeRoot, logFile, secret := createRichHotspotFixture(t)
	t.Setenv("HOME", homeDir)

	// 1. Default top (ZH, --metric time, flags after positional arg).
	var out, errBuf bytes.Buffer
	code := run([]string{"top", logFile, "--metric", "time"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("top --metric time exited %d: stderr=%s", code, errBuf.String())
	}
	zhTable := out.String()
	for _, want := range []string{"耗时热点", "flat", "flat%", "sum%", "cum", "cum%", "times", "frame", "llm:claude-sonnet-4-5"} {
		if !strings.Contains(zhTable, want) {
			t.Fatalf("expected top ZH table to contain %q, got:\n%s", want, zhTable)
		}
	}
	if strings.Contains(zhTable, secret) {
		t.Fatalf("secret leaked in top time table:\n%s", zhTable)
	}

	// 2. Flags BEFORE positional arg + --limit + --lang en.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"top", "--metric", "time", "--limit", "1", "--lang", "en", logFile}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("top --limit 1 --lang en exited %d: stderr=%s", code, errBuf.String())
	}
	enLimit := out.String()
	if !strings.Contains(enLimit, "Time Profile") || !strings.Contains(enLimit, "showing top 1 of") {
		t.Fatalf("expected EN time table limited to 1 row, got:\n%s", enLimit)
	}

	// 3. --metric bytes (both by path and via --dir + session ID prefix).
	out.Reset()
	errBuf.Reset()
	code = run([]string{"top", "eeee5555", "--metric", "bytes", "--lang", "en", "--dir", "claude_code=" + claudeRoot}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("top --metric bytes exited %d: stderr=%s", code, errBuf.String())
	}
	bytesTable := out.String()
	for _, want := range []string{"Output Bytes Profile", "rd:pkg/worker.go", "sh:go test"} {
		if !strings.Contains(bytesTable, want) {
			t.Fatalf("expected top bytes table to contain %q, got:\n%s", want, bytesTable)
		}
	}
	if strings.Contains(bytesTable, secret) {
		t.Fatalf("secret leaked in top bytes table:\n%s", bytesTable)
	}

	// 4. --folded for both time and bytes metrics.
	for _, metric := range []string{"time", "bytes"} {
		out.Reset()
		errBuf.Reset()
		code = run([]string{"top", logFile, "--metric", metric, "--folded"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("top --folded --metric %s exited %d: stderr=%s", metric, code, errBuf.String())
		}
		folded := strings.TrimSpace(out.String())
		if folded == "" {
			t.Fatalf("expected non-empty folded stacks for metric=%s", metric)
		}
		if strings.Contains(folded, secret) || strings.Contains(folded, "NaN") || strings.Contains(folded, "Inf") {
			t.Fatalf("folded output for metric=%s leaked secret or NaN/Inf:\n%s", metric, folded)
		}
		for _, line := range strings.Split(folded, "\n") {
			idx := strings.LastIndexByte(line, ' ')
			if idx <= 0 {
				t.Fatalf("malformed folded stack line (metric=%s): %q", metric, line)
			}
			val, err := strconv.ParseInt(line[idx+1:], 10, 64)
			if err != nil || val <= 0 {
				t.Fatalf("expected positive integer sample count in folded line %q: err=%v val=%d", line, err, val)
			}
			if !strings.HasPrefix(line[:idx], "root;") {
				t.Fatalf("expected folded stack to start with root;, got %q", line)
			}
		}
	}

	// 5. --json for both time and bytes + --mask-home leak check.
	for _, metric := range []string{"time", "bytes"} {
		out.Reset()
		errBuf.Reset()
		code = run([]string{"top", logFile, "--metric", metric, "--json", "--mask-home"}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("top --json --mask-home --metric %s exited %d: stderr=%s", metric, code, errBuf.String())
		}
		rawJSON := out.String()
		if strings.Contains(rawJSON, secret) || strings.Contains(rawJSON, homeDir) {
			t.Fatalf("top --json --mask-home leaked secret or homeDir:\n%s", rawJSON)
		}
		var prof hotspot.Profile
		if err := json.Unmarshal(out.Bytes(), &prof); err != nil {
			t.Fatalf("invalid top --json output (metric=%s): %v\n%s", metric, err, rawJSON)
		}
		if string(prof.Metric) != metric || !prof.Measured || prof.Total <= 0 || len(prof.Rows) == 0 || len(prof.TopFiles) == 0 {
			t.Fatalf("unexpected hotspot.Profile (metric=%s): %+v", metric, prof)
		}
		if !strings.HasPrefix(prof.TopFiles[0].Path, "~/") {
			t.Fatalf("expected masked TopFiles path starting with ~/, got %q", prof.TopFiles[0].Path)
		}
	}

	// 6. Error handling returns exit code 2 on bad flags/args.
	for _, badArgs := range [][]string{
		{"top"},
		{"top", logFile, "--metric", "cpu"},
		{"top", logFile, "--limit", "-1"},
		{"top", logFile, "--folded", "--json"},
		{"top", logFile, "--lang", "jp"},
	} {
		out.Reset()
		errBuf.Reset()
		if got := run(badArgs, &out, &errBuf); got != 2 {
			t.Fatalf("expected exit 2 for %v, got %d (stderr=%s)", badArgs, got, errBuf.String())
		}
	}
}

func TestCLIHandoffSubcommand(t *testing.T) {
	homeDir, claudeRoot, logFile, secret := createRichHotspotFixture(t)
	t.Setenv("HOME", homeDir)

	// 1. Default redacted ZH handoff brief.
	var out, errBuf bytes.Buffer
	code := run([]string{"handoff", logFile}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("handoff (default zh) exited %d: stderr=%s", code, errBuf.String())
	}
	mdZH := out.String()
	if strings.Contains(mdZH, secret) {
		t.Fatalf("secret leaked in default redacted handoff brief:\n%s", mdZH)
	}
	for _, want := range []string{
		"## 会话交接摘要",
		"### 任务目标",
		"### 关键文件",
		"### 性能与体积热点",
		"### 发现的问题与阻塞",
		"### 最近 3 步操作",
		"pkg/worker.go",
	} {
		if !strings.Contains(mdZH, want) {
			t.Fatalf("expected ZH handoff brief to contain %q, got:\n%s", want, mdZH)
		}
	}

	// 2. --mask-home masks raw homeDir everywhere.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"handoff", logFile, "--mask-home"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("handoff --mask-home exited %d: stderr=%s", code, errBuf.String())
	}
	mdMasked := out.String()
	if strings.Contains(mdMasked, homeDir) || strings.Contains(mdMasked, secret) {
		t.Fatalf("homeDir or secret leaked in handoff --mask-home:\n%s", mdMasked)
	}
	if !strings.Contains(mdMasked, "`~/repo`") {
		t.Fatalf("expected masked ~/repo working dir in handoff --mask-home:\n%s", mdMasked)
	}

	// 3. --lang en (flags BEFORE positional arg) + --dir ID prefix resolution.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"handoff", "--lang", "en", "--mask-home", "--dir", "claude_code=" + claudeRoot, "eeee5555"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("handoff --lang en exited %d: stderr=%s", code, errBuf.String())
	}
	mdEN := out.String()
	if strings.Contains(mdEN, homeDir) || strings.Contains(mdEN, secret) {
		t.Fatalf("homeDir or secret leaked in handoff --lang en:\n%s", mdEN)
	}
	for _, want := range []string{
		"## Session Handoff Brief",
		"### Task Goal",
		"### Key Files Touched",
		"### Top Hotspots",
		"### Detected Issues & Blockers",
		"### Last 3 Actions",
	} {
		if !strings.Contains(mdEN, want) {
			t.Fatalf("expected EN handoff brief to contain %q, got:\n%s", want, mdEN)
		}
	}

	// 4. --no-redact preserves raw secret when explicitly requested.
	out.Reset()
	errBuf.Reset()
	code = run([]string{"handoff", logFile, "--no-redact"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("handoff --no-redact exited %d: stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), secret) {
		t.Fatalf("expected raw secret in handoff --no-redact output:\n%s", out.String())
	}

	// 5. --copy pipes exact generated Markdown to clipboardWriter without polluting stdout.
	origWriter := clipboardWriter
	t.Cleanup(func() { clipboardWriter = origWriter })

	var captured string
	clipboardWriter = func(text string) error {
		captured = text
		return nil
	}

	out.Reset()
	errBuf.Reset()
	code = run([]string{"handoff", logFile, "--copy", "--lang", "en", "--mask-home"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("handoff --copy exited %d: stderr=%s", code, errBuf.String())
	}
	if captured == "" || captured != out.String() {
		t.Fatalf("clipboard payload mismatch: len(captured)=%d len(stdout)=%d", len(captured), out.Len())
	}
	if !strings.Contains(errBuf.String(), "Copied handoff brief to clipboard") {
		t.Fatalf("expected clipboard confirmation on stderr, got: %q", errBuf.String())
	}

	// 6. --copy propagates clipboard failure cleanly with exit code 1.
	clipboardWriter = func(string) error {
		return errors.New("mock clipboard unavailable")
	}
	out.Reset()
	errBuf.Reset()
	code = run([]string{"handoff", logFile, "--copy"}, &out, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "mock clipboard unavailable") {
		t.Fatalf("expected exit 1 with clipboard error, got code=%d stderr=%q", code, errBuf.String())
	}

	// 7. Invalid flags/args return exit code 2.
	for _, badArgs := range [][]string{
		{"handoff"},
		{"handoff", logFile, "--lang", "de"},
	} {
		out.Reset()
		errBuf.Reset()
		if got := run(badArgs, &out, &errBuf); got != 2 {
			t.Fatalf("expected exit 2 for %v, got %d (stderr=%s)", badArgs, got, errBuf.String())
		}
	}
}

func TestTUIBackendCopyHandoffAndClipboard(t *testing.T) {
	homeDir, _, logFile, secret := createRichHotspotFixture(t)
	opts := adapters.DefaultParseOptions()
	store, backend := newStoreAndBackend(homeDir, opts, nil)

	// Verify interface satisfaction at runtime as well as compile time.
	var asBackend tui.Backend = backend
	exp, ok := asBackend.(tui.HandoffExporter)
	if !ok {
		t.Fatalf("*tuiBackend must implement tui.HandoffExporter")
	}

	sum, err := store.ResolveSession(logFile)
	if err != nil {
		t.Fatalf("ResolveSession: %v", err)
	}
	sess, err := backend.LoadSession(context.Background(), sum, opts)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}

	origWriter := clipboardWriter
	t.Cleanup(func() { clipboardWriter = origWriter })

	var captured string
	clipboardWriter = func(text string) error {
		captured = text
		return nil
	}

	// 1. CopyHandoff in ZH (redacted).
	linesZH, err := exp.CopyHandoff(sess, opts, "zh")
	if err != nil {
		t.Fatalf("CopyHandoff(zh) failed: %v", err)
	}
	if linesZH != countLines(captured) || linesZH < 10 {
		t.Fatalf("unexpected line count=%d for captured (%d lines):\n%s", linesZH, countLines(captured), captured)
	}
	if !strings.Contains(captured, "## 会话交接摘要") || strings.Contains(captured, secret) {
		t.Fatalf("unexpected ZH CopyHandoff content:\n%s", captured)
	}

	// 2. CopyHandoff in EN with MaskHomeDir=true.
	maskOpts := adapters.DefaultParseOptions()
	maskOpts.Redact = true
	maskOpts.MaskHomeDir = true
	linesEN, err := exp.CopyHandoff(sess, maskOpts, "en")
	if err != nil {
		t.Fatalf("CopyHandoff(en) failed: %v", err)
	}
	if linesEN != countLines(captured) || linesEN < 10 {
		t.Fatalf("unexpected EN line count=%d", linesEN)
	}
	if !strings.Contains(captured, "## Session Handoff Brief") || strings.Contains(captured, secret) || strings.Contains(captured, homeDir) {
		t.Fatalf("unexpected EN CopyHandoff content:\n%s", captured)
	}

	// 3. Empty lang falls back to backend.lang.
	backend.lang = "en"
	if _, err := exp.CopyHandoff(sess, opts, ""); err != nil {
		t.Fatalf("CopyHandoff(fallback lang) failed: %v", err)
	}
	if !strings.Contains(captured, "## Session Handoff Brief") {
		t.Fatalf("expected CopyHandoff empty lang to fall back to backend.lang=en:\n%s", captured)
	}

	// 4. Nil session & clipboard error handling.
	if _, err := exp.CopyHandoff(nil, opts, "zh"); err == nil {
		t.Fatalf("expected error for nil session")
	}
	clipboardWriter = func(string) error {
		return errors.New("clipboard denied")
	}
	if lines, err := exp.CopyHandoff(sess, opts, "zh"); err == nil || lines != 0 {
		t.Fatalf("expected clipboard error propagation, got lines=%d err=%v", lines, err)
	}

	// 5. Real writeClipboard helper with isolated PATH (never touches OS clipboard).
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)
	if err := writeClipboard("hello"); err == nil || !strings.Contains(err.Error(), "clipboard unavailable") {
		t.Fatalf("expected descriptive unavailable error with empty PATH, got: %v", err)
	}

	if runtime.GOOS != "windows" {
		fakeBin := t.TempDir()
		outFile := filepath.Join(fakeBin, "captured.txt")
		scriptName := "xclip"
		if runtime.GOOS == "darwin" {
			scriptName = "pbcopy"
		}
		scriptPath := filepath.Join(fakeBin, scriptName)
		script := "#!/bin/sh\n/bin/cat > " + strconv.Quote(outFile) + "\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", scriptName, err)
		}
		t.Setenv("PATH", fakeBin)
		const payload = "## Session Handoff Brief\nline 2\n"
		if err := writeClipboard(payload); err != nil {
			t.Fatalf("writeClipboard with fake %s failed: %v", scriptName, err)
		}
		gotBytes, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("read fake clipboard file: %v", err)
		}
		if string(gotBytes) != payload {
			t.Fatalf("fake %s payload mismatch: got %q, want %q", scriptName, string(gotBytes), payload)
		}
	}
}

func TestHelpUsageIncludesTopAndHandoff(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run([]string{"--help"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("--help exited %d: stderr=%s", code, errBuf.String())
	}
	help := out.String()
	for _, want := range []string{
		"agent-xray top <id|path>",
		"agent-xray handoff <id|path>",
		"--metric",
		"--folded",
		"--copy",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("expected --help output to contain %q, got:\n%s", want, help)
		}
	}
}
