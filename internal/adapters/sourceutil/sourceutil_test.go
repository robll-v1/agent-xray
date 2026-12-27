package sourceutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

func TestReadSourceWindow_HappyPathAndBounds(t *testing.T) {
	root := t.TempDir()
	fpath := filepath.Join(root, "session.jsonl")
	payload := "{\"line\":1}\n{\"token\":\"sk-proj-FAKE1234567890abcdef1234567890\"}\n"
	if err := os.WriteFile(fpath, []byte(payload), 0o444); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Read line 2 with redaction.
	line1Len := int64(len("{\"line\":1}\n"))
	line2Len := int64(len("{\"token\":\"sk-proj-FAKE1234567890abcdef1234567890\"}"))
	win, err := ReadSourceWindow(
		ir.SourceByteRef{FilePath: fpath, LineStart: 2, ByteOffset: line1Len, ByteLength: line2Len},
		[]string{root},
		64*1024,
		func(s string) (string, map[string]int) {
			return RedactBasic(s, false)
		},
	)
	if err != nil {
		t.Fatalf("ReadSourceWindow failed: %v", err)
	}
	if !win.Redacted {
		t.Fatalf("expected Redacted=true")
	}
	if strings.Contains(win.Content, "sk-proj-FAKE") {
		t.Fatalf("secret leaked in window: %q", win.Content)
	}
	if win.RedactionCounts["api_key"] != 1 {
		t.Fatalf("expected api_key count 1, got %v", win.RedactionCounts)
	}
	if win.ByteOffset != line1Len || win.ByteLength != line2Len || win.NextOffset != line1Len+line2Len {
		t.Fatalf("unexpected offsets: %+v", win)
	}
	if win.TotalBytes != int64(len(payload)) {
		t.Fatalf("TotalBytes=%d want %d", win.TotalBytes, len(payload))
	}
}

func TestReadSourceWindow_CapsAt256KiBAndUTF8Safe(t *testing.T) {
	root := t.TempDir()
	fpath := filepath.Join(root, "big.txt")
	// Construct >300 KiB UTF-8 content with 3-byte runes ("中").
	chunk := strings.Repeat("中", 120000) // 360,000 bytes
	if err := os.WriteFile(fpath, []byte(chunk), 0o444); err != nil {
		t.Fatalf("write big file: %v", err)
	}

	win, err := ReadSourceWindow(
		ir.SourceByteRef{FilePath: fpath, ByteOffset: 0, ByteLength: 0},
		[]string{root},
		1024*1024, // ask for 1 MiB -> must cap at 256 KiB
		nil,
	)
	if err != nil {
		t.Fatalf("ReadSourceWindow big failed: %v", err)
	}
	if win.ByteLength > MaxSourceWindowBytes {
		t.Fatalf("ByteLength %d exceeded cap %d", win.ByteLength, MaxSourceWindowBytes)
	}
	if !utf8.ValidString(win.Content) {
		t.Fatalf("window split a UTF-8 rune")
	}
	if win.NextOffset != win.ByteLength {
		t.Fatalf("NextOffset=%d want %d", win.NextOffset, win.ByteLength)
	}
	if win.Redacted {
		t.Fatalf("expected Redacted=false when redactFn is nil")
	}

	// Continue from NextOffset to ensure pagination stays valid UTF-8.
	win2, err := ReadSourceWindow(
		ir.SourceByteRef{FilePath: fpath, ByteOffset: win.NextOffset, ByteLength: 0},
		[]string{root},
		64*1024,
		nil,
	)
	if err != nil {
		t.Fatalf("ReadSourceWindow page 2 failed: %v", err)
	}
	if !utf8.ValidString(win2.Content) || len(win2.Content) == 0 {
		t.Fatalf("invalid page 2 content")
	}
}

func TestReadSourceWindow_BlocksTraversalAndSymlinkEscape(t *testing.T) {
	outer := t.TempDir()
	allowed := filepath.Join(outer, "allowed")
	sibling := filepath.Join(outer, "allowed_other")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(sibling, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(allowed, "escape.jsonl")
	if err := os.Symlink(secretFile, escapeLink); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
	}{
		{"dotdot_traversal", filepath.Join(allowed, "..", "allowed_other", "secret.txt")},
		{"prefix_collision_sibling", secretFile},
		{"symlink_escape", escapeLink},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadSourceWindow(
				ir.SourceByteRef{FilePath: tc.path, ByteOffset: 0, ByteLength: 100},
				[]string{allowed},
				1024,
				nil,
			)
			if !errors.Is(err, ErrPathOutsideAllowedRoots) {
				t.Fatalf("expected ErrPathOutsideAllowedRoots for %s, got %v", tc.path, err)
			}
		})
	}

	// Reject directory path even inside allowed root.
	_, err := ReadSourceWindow(
		ir.SourceByteRef{FilePath: allowed, ByteOffset: 0},
		[]string{allowed},
		1024,
		nil,
	)
	if !errors.Is(err, ErrSourceIsDirectory) {
		t.Fatalf("expected ErrSourceIsDirectory, got %v", err)
	}

	// Reject negative offset.
	_, err = ReadSourceWindow(
		ir.SourceByteRef{FilePath: filepath.Join(allowed, "x"), ByteOffset: -1},
		[]string{allowed},
		1024,
		nil,
	)
	if !errors.Is(err, ErrInvalidSourceRef) {
		t.Fatalf("expected ErrInvalidSourceRef, got %v", err)
	}
}

func TestClassifyToolCategory(t *testing.T) {
	tests := []struct {
		name string
		want ir.ToolCategory
	}{
		{"Read", ir.ToolRead},
		{"read_file", ir.ToolRead},
		{"load_resource", ir.ToolRead},
		{"Write", ir.ToolWriteEdit},
		{"Edit", ir.ToolWriteEdit},
		{"MultiEdit", ir.ToolWriteEdit},
		{"fs_write", ir.ToolWriteEdit},
		{"apply_patch", ir.ToolWriteEdit},
		{"Bash", ir.ToolShell},
		{"shell", ir.ToolShell},
		{"execute_bash", ir.ToolShell},
		{"run_command", ir.ToolShell},
		{"Grep", ir.ToolSearch},
		{"Glob", ir.ToolSearch},
		{"grep_search", ir.ToolSearch},
		{"WebFetch", ir.ToolWeb},
		{"web_search", ir.ToolWeb},
		{"Task", ir.ToolSubagent},
		{"invoke_sub_agent", ir.ToolSubagent},
		{"mcp__github__get_issue", ir.ToolMCP},
		{"todo_list", ir.ToolOther},
		{"", ir.ToolOther},
	}
	for _, tc := range tests {
		if got := ClassifyToolCategory(tc.name); got != tc.want {
			t.Errorf("ClassifyToolCategory(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestIsVerificationCommand(t *testing.T) {
	positives := []string{
		"go test ./...",
		"cd \"/tmp/demo/my project\" && CGO_ENABLED=0 go test -race -count=1 ./internal/...",
		"go vet ./internal/ir",
		"golangci-lint run ./...",
		"pytest -q tests/",
		"python3 -m pytest tests/",
		"vitest run",
		"npx jest --ci",
		"cargo test --workspace",
		"cargo clippy",
		"npm test",
		"pnpm run typecheck",
		"pnpm test",
		"make test",
		"make vet",
		"tsc --noEmit",
		"eslint src/",
		"ruff check .",
		"mypy pkg/",
		"bash -c 'go build ./...'",
		"timeout 60 go test ./pkg/sql",
	}
	for _, cmd := range positives {
		if !IsVerificationCommand(cmd) {
			t.Errorf("IsVerificationCommand(%q) = false, want true", cmd)
		}
	}

	negatives := []string{
		"",
		"git status --short",
		"cat pkg/foo_test.go",
		"ls -la build/",
		"echo 'go test ./...'",
		"rg pytest src/",
		"git log --oneline -5",
	}
	for _, cmd := range negatives {
		if IsVerificationCommand(cmd) {
			t.Errorf("IsVerificationCommand(%q) = true, want false", cmd)
		}
	}
}

func TestNormalizeHashTruncateAndPreview(t *testing.T) {
	if got := NormalizeCommand("  go   test\n\t-race   ./...  "); got != "go test -race ./..." {
		t.Fatalf("NormalizeCommand = %q", got)
	}
	h := HashPrefix16("hello world")
	if len(h) != 16 {
		t.Fatalf("HashPrefix16 len=%d want 16 (%q)", len(h), h)
	}
	if h != "b94d27b9934d3e08" {
		t.Fatalf("HashPrefix16 = %q want b94d27b9934d3e08", h)
	}
	if got := TruncatePreview("你好世界测试", 4); got != "你好世…" || utf8.RuneCountInString(got) != 4 {
		t.Fatalf("TruncatePreview = %q (runes=%d)", got, utf8.RuneCountInString(got))
	}
	if got := TruncatePreview("abc", 5); got != "abc" {
		t.Fatalf("TruncatePreview short = %q", got)
	}

	opts := adapters.ParseOptions{Redact: true, MaskHomeDir: true, MaxPreviewRunes: 120}
	counts := map[string]int{}
	prev := FormatPreview("Bearer eyJhbGciOiJIUzI1NiJ9.payload1234.sig12345 in /Users/alice/repo", opts, counts)
	if strings.Contains(prev, "eyJhbGci") || strings.Contains(prev, "/Users/alice") {
		t.Fatalf("FormatPreview leaked sensitive info: %q", prev)
	}
	if counts["home_dir"] == 0 {
		t.Fatalf("expected home_dir redaction count > 0, got %v", counts)
	}

	// Ensure huge truncated PEM private key is still redacted cleanly.
	hugePEM := "prefix\n-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("A", 10000) + "\n-----END RSA PRIVATE KEY-----\n"
	pemPrev := FormatPreview(hugePEM, adapters.ParseOptions{Redact: true, MaxPreviewRunes: 120}, counts)
	if strings.Contains(pemPrev, "AAAA") || !strings.Contains(pemPrev, "[REDACTED:PRIVATE_KEY]") {
		t.Fatalf("truncated PEM leaked: %q", pemPrev)
	}
}

func TestCleanTitleText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain_prompt_preserved",
			in:   "Fix lock contention in pkg/sql/plan",
			want: "Fix lock contention in pkg/sql/plan",
		},
		{
			name: "angle_bracket_non_boilerplate_preserved",
			in:   "<nil> pointer dereference in executor",
			want: "<nil> pointer dereference in executor",
		},
		{
			name: "environment_context_only_skipped",
			in:   "<environment_context>\n  <cwd>/Users/dev/repo</cwd>\n  <shell>zsh</shell>\n</environment_context>",
			want: "",
		},
		{
			name: "environment_context_truncated_skipped",
			in:   "<environment_context>\n  <cwd>/Users/dev/repo</cwd>\n  <shell>zsh",
			want: "",
		},
		{
			name: "environment_context_prefix_stripped",
			in:   "<environment_context>\n  <cwd>/repo</cwd>\n</environment_context>\n\nImplement issue #31707",
			want: "Implement issue #31707",
		},
		{
			name: "agents_md_with_instructions_only_skipped",
			in:   "# AGENTS.md instructions\n\n<INSTRUCTIONS>\n# Global engineering rules\n</INSTRUCTIONS>",
			want: "",
		},
		{
			name: "agents_md_with_instructions_prefix_stripped",
			in:   "# AGENTS.md instructions\n\n<INSTRUCTIONS>\nRules here\n</INSTRUCTIONS>\nFix deadlock in txn.go",
			want: "Fix deadlock in txn.go",
		},
		{
			name: "agents_md_standalone_skipped",
			in:   "# AGENTS.md instructions\n\nFollow strict repo rules",
			want: "",
		},
		{
			name: "instructions_block_prefix_stripped",
			in:   "<INSTRUCTIONS>Never skip tests</INSTRUCTIONS>\n<environment_context><cwd>/tmp</cwd></environment_context>\nAudit cache hit rate",
			want: "Audit cache hit rate",
		},
		{
			name: "user_request_unwrapped_and_metadata_dropped",
			in:   "<USER_REQUEST>\n帮我看下架构设计\n</USER_REQUEST>\n<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA>",
			want: "帮我看下架构设计",
		},
		{
			name: "system_message_only_skipped",
			in:   "The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n<SYSTEM_MESSAGE>internal</SYSTEM_MESSAGE>",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CleanTitleText(tc.in); got != tc.want {
				t.Errorf("CleanTitleText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
