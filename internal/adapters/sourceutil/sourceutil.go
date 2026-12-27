// Package sourceutil provides shared strictly read-only source window readers,
// tool classification, command normalization, hashing, preview truncation, and
// basic secret redaction helpers for Agent X-Ray adapters and runtime callers.
package sourceutil

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

// MaxSourceWindowBytes is the hard upper bound for lazy source payload reads.
const MaxSourceWindowBytes int64 = 256 * 1024

var (
	// ErrInvalidSourceRef is returned when a SourceByteRef has missing path or negative offsets.
	ErrInvalidSourceRef = errors.New("sourceutil: invalid source byte reference")
	// ErrPathOutsideAllowedRoots is returned when a requested file resolves outside all allowed roots.
	ErrPathOutsideAllowedRoots = errors.New("sourceutil: path is outside allowed roots")
	// ErrSourceIsDirectory is returned when the requested source path resolves to a directory.
	ErrSourceIsDirectory = errors.New("sourceutil: source path is a directory")
)

// ReadSourceWindow opens ref.FilePath strictly read-only (O_RDONLY) after
// canonicalizing both ref.FilePath and allowedRoots via filepath.EvalSymlinks
// and filepath.Clean to prevent path traversal or symlink escapes.
//
// It seeks to ref.ByteOffset, reads at most min(maxBytes, MaxSourceWindowBytes)
// (further bounded by ref.ByteLength when ref.ByteLength > 0), applies optional
// redactFn, and returns a populated SourceWindow.
func ReadSourceWindow(
	ref ir.SourceByteRef,
	allowedRoots []string,
	maxBytes int64,
	redactFn func(string) (string, map[string]int),
) (*adapters.SourceWindow, error) {
	if strings.TrimSpace(ref.FilePath) == "" || ref.ByteOffset < 0 || ref.ByteLength < 0 {
		return nil, fmt.Errorf("%w: path=%q offset=%d length=%d", ErrInvalidSourceRef, ref.FilePath, ref.ByteOffset, ref.ByteLength)
	}
	if len(allowedRoots) == 0 {
		return nil, ErrPathOutsideAllowedRoots
	}

	canonPath, err := canonicalizeExistingPath(ref.FilePath)
	if err != nil {
		return nil, fmt.Errorf("sourceutil: resolve source path: %w", err)
	}

	if !isWithinAllowedRoots(canonPath, allowedRoots) {
		return nil, fmt.Errorf("%w: %s", ErrPathOutsideAllowedRoots, canonPath)
	}

	f, err := os.Open(canonPath)
	if err != nil {
		return nil, fmt.Errorf("sourceutil: open read-only: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("sourceutil: stat: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: %s", ErrSourceIsDirectory, canonPath)
	}

	totalBytes := info.Size()
	limit := maxBytes
	if limit <= 0 || limit > MaxSourceWindowBytes {
		limit = MaxSourceWindowBytes
	}
	if ref.ByteLength > 0 && ref.ByteLength < limit {
		limit = ref.ByteLength
	}

	if ref.ByteOffset >= totalBytes {
		content := ""
		var counts map[string]int
		redacted := false
		if redactFn != nil {
			content, counts = redactFn(content)
			redacted = true
			if len(counts) == 0 {
				counts = nil
			}
		}
		return &adapters.SourceWindow{
			Content:         content,
			ByteOffset:      ref.ByteOffset,
			ByteLength:      0,
			TotalBytes:      totalBytes,
			NextOffset:      ref.ByteOffset,
			Redacted:        redacted,
			RedactionCounts: counts,
		}, nil
	}

	remaining := totalBytes - ref.ByteOffset
	toRead := limit
	if remaining < toRead {
		toRead = remaining
	}

	if _, err := f.Seek(ref.ByteOffset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("sourceutil: seek offset %d: %w", ref.ByteOffset, err)
	}

	buf := make([]byte, toRead)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("sourceutil: read window: %w", err)
	}
	buf = buf[:n]

	// If the read stopped before EOF, avoid splitting a trailing multi-byte UTF-8 rune
	// so pagination via NextOffset advances cleanly on UTF-8 rune boundaries.
	if int64(len(buf)) > 0 && ref.ByteOffset+int64(len(buf)) < totalBytes {
		buf = trimTrailingIncompleteUTF8(buf)
	}

	raw := string(buf)
	content := raw
	var counts map[string]int
	redacted := false
	if redactFn != nil {
		content, counts = redactFn(raw)
		redacted = true
		if len(counts) == 0 {
			counts = nil
		}
	}

	byteLen := int64(len(buf))
	return &adapters.SourceWindow{
		Content:         content,
		ByteOffset:      ref.ByteOffset,
		ByteLength:      byteLen,
		TotalBytes:      totalBytes,
		NextOffset:      ref.ByteOffset + byteLen,
		Redacted:        redacted,
		RedactionCounts: counts,
	}, nil
}

func canonicalizeExistingPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func isWithinAllowedRoots(canonPath string, allowedRoots []string) bool {
	for _, root := range allowedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		canonRoot, err := canonicalizeExistingPath(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(canonRoot, canonPath)
		if err != nil {
			continue
		}
		if rel == "." {
			return true
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func trimTrailingIncompleteUTF8(b []byte) []byte {
	// Walk back at most 3 bytes to see if the tail starts an incomplete multi-byte UTF-8 rune.
	maxBack := 3
	if len(b) < maxBack {
		maxBack = len(b)
	}
	for i := 1; i <= maxBack; i++ {
		tail := b[len(b)-i:]
		if utf8.RuneStart(tail[0]) {
			if !utf8.FullRune(tail) {
				if len(b)-i > 0 {
					return b[:len(b)-i]
				}
			}
			break
		}
	}
	return b
}

// ClassifyToolCategory maps heterogeneous agent tool names into canonical IR categories.
func ClassifyToolCategory(toolName string) ir.ToolCategory {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if name == "" {
		return ir.ToolOther
	}

	if strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "mcp:") || strings.HasPrefix(name, "mcp.") {
		return ir.ToolMCP
	}

	switch name {
	// MCP
	case "list_resources", "read_resource", "mcp_tool_call", "mcptoolcall":
		return ir.ToolMCP

	// Subagent
	case "task", "agent", "subagent", "dispatch_agent", "spawn_agent",
		"invoke_subagent", "invoke_sub_agent", "run_subagent",
		"collab_agent", "collab_agent_tool_call", "collabagenttoolcall":
		return ir.ToolSubagent

	// Web
	case "webfetch", "web_fetch", "websearch", "web_search",
		"read_url_content", "search_web", "fetch_url", "http_request", "browser":
		return ir.ToolWeb

	// Shell
	case "bash", "shell", "execute_bash", "exec_command", "run_command",
		"command_execution", "commandexecution", "terminal", "sh", "zsh",
		"powershell", "cmd", "bash_command", "execute_command", "shell_command",
		"write_stdin", "run_shell_command":
		return ir.ToolShell

	// Write / Edit
	case "write", "edit", "multiedit", "multi_edit", "notebookedit", "notebook_edit",
		"write_file", "write_to_file", "fs_write", "edit_file",
		"replace_file_content", "multi_replace_file_content",
		"apply_patch", "patch", "file_change", "filechange",
		"create_file", "delete_file", "str_replace", "str_replace_editor",
		"str_replace_based_edit_tool", "insert_edit":
		return ir.ToolWriteEdit

	// Search
	case "grep", "glob", "grep_search", "find_by_name", "find_files",
		"ripgrep", "rg", "search_files", "codebase_search",
		"list_dir", "list_files", "ls", "find", "file_search", "symbol_search":
		return ir.ToolSearch

	// Read
	case "read", "read_file", "view_file", "view_file_outline", "view_code_item",
		"fs_read", "cat", "open_file", "get_file", "load_resource",
		"read_notebook", "notebook_read":
		return ir.ToolRead
	}

	if strings.Contains(name, "mcp") {
		return ir.ToolMCP
	}
	if strings.Contains(name, "subagent") || strings.Contains(name, "sub_agent") {
		return ir.ToolSubagent
	}
	if strings.HasPrefix(name, "web_") || strings.HasPrefix(name, "browser_") ||
		strings.Contains(name, "fetch_url") || strings.Contains(name, "websearch") || strings.Contains(name, "webfetch") {
		return ir.ToolWeb
	}
	if strings.Contains(name, "bash") || strings.Contains(name, "shell") ||
		strings.Contains(name, "exec") || strings.Contains(name, "terminal") {
		return ir.ToolShell
	}
	if strings.Contains(name, "write") || strings.Contains(name, "edit") ||
		strings.Contains(name, "patch") || strings.Contains(name, "replace") {
		return ir.ToolWriteEdit
	}
	if strings.Contains(name, "grep") || strings.Contains(name, "glob") ||
		strings.Contains(name, "search") || strings.Contains(name, "find") {
		return ir.ToolSearch
	}
	if strings.Contains(name, "read") || strings.Contains(name, "view") {
		return ir.ToolRead
	}
	return ir.ToolOther
}

// NormalizeCommand trims and collapses whitespace into a canonical single-line signature.
func NormalizeCommand(cmd string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
}

// IsVerificationCommand reports whether a shell command invokes a test, lint,
// typecheck, static analysis, or build verification step.
func IsVerificationCommand(cmd string) bool {
	return isVerificationCommandDepth(cmd, 0)
}

func isVerificationCommandDepth(cmd string, depth int) bool {
	if depth > 3 {
		return false
	}
	norm := strings.TrimSpace(cmd)
	if norm == "" {
		return false
	}
	segments := splitShellSegments(norm)
	for _, seg := range segments {
		if matchVerificationSegment(seg, depth) {
			return true
		}
	}
	return false
}

func splitShellSegments(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}

	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			cur.WriteRune(r)
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			cur.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			cur.WriteRune(r)
			continue
		}
		switch r {
		case ';', '\n':
			flush()
		case '&':
			if i+1 < len(runes) && runes[i+1] == '&' {
				flush()
				i++
			} else {
				cur.WriteRune(r)
			}
		case '|':
			flush()
			if i+1 < len(runes) && runes[i+1] == '|' {
				i++
			}
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

func tokenizeShellSegment(seg string) []string {
	var tokens []string
	var cur strings.Builder
	var quote rune
	escaped := false

	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}

	for _, r := range seg {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	return tokens
}

func matchVerificationSegment(seg string, depth int) bool {
	tokens := tokenizeShellSegment(seg)
	if len(tokens) == 0 {
		return false
	}

	// Strip leading VAR=VALUE assignments and wrapper commands.
	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		if isEnvAssignment(tok) {
			i++
			continue
		}
		base := strings.ToLower(filepath.Base(tok))
		switch base {
		case "env", "time", "nice", "nohup", "caffeinate", "sudo", "command", "exec":
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				i++
			}
			continue
		case "timeout", "gtimeout":
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				i++
			}
			if i < len(tokens) {
				// Skip duration argument (e.g. 30s, 120).
				i++
			}
			continue
		case "npx", "bunx", "pnpx":
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				i++
			}
			continue
		case "uv", "poetry", "pipenv", "bundle":
			if i+1 < len(tokens) {
				next := strings.ToLower(tokens[i+1])
				if next == "run" || next == "exec" {
					i += 2
					continue
				}
			}
		case "bash", "sh", "zsh":
			// Inspect nested `bash -c "..."` payloads recursively.
			for j := i + 1; j+1 < len(tokens); j++ {
				if tokens[j] == "-c" || tokens[j] == "-lc" {
					return isVerificationCommandDepth(tokens[j+1], depth+1)
				}
			}
			return false
		}
		break
	}

	if i >= len(tokens) {
		return false
	}

	bin := strings.ToLower(filepath.Base(tokens[i]))
	args := tokens[i+1:]

	// Handle python -m <module>
	if bin == "python" || bin == "python3" || strings.HasPrefix(bin, "python3.") {
		for j := 0; j+1 < len(args); j++ {
			if args[j] == "-m" {
				mod := strings.ToLower(args[j+1])
				switch mod {
				case "pytest", "unittest", "mypy", "ruff", "flake8", "pylint", "py_compile", "compileall":
					return true
				}
			}
		}
		return false
	}

	// Single-command verification binaries.
	switch bin {
	case "pytest", "py.test", "vitest", "jest", "mocha", "ava", "tap",
		"golangci-lint", "staticcheck", "revive", "errcheck", "govulncheck",
		"tsc", "eslint", "oxlint", "ruff", "mypy", "pyright", "flake8", "pylint",
		"tox", "nox", "ctest", "rspec", "phpunit", "shellcheck", "hadolint",
		"check", "verify":
		return true
	}

	sub := firstNonFlagArg(args)
	sub2 := secondNonFlagArg(args)

	switch bin {
	case "go":
		switch sub {
		case "test", "vet", "build", "check":
			return true
		}
	case "cargo":
		switch sub {
		case "test", "check", "clippy", "build", "nextest":
			return true
		}
	case "npm", "pnpm", "yarn", "bun":
		switch sub {
		case "test", "t", "lint", "typecheck", "check", "build", "verify", "vitest", "jest":
			return true
		case "run", "exec":
			return isVerificationScriptName(sub2)
		}
	case "make", "gmake", "just", "task":
		for _, a := range args {
			if strings.HasPrefix(a, "-") || isEnvAssignment(a) {
				continue
			}
			if isVerificationScriptName(a) {
				return true
			}
		}
	case "bazel", "bazelisk", "buck", "buck2":
		switch sub {
		case "test", "build", "check":
			return true
		}
	case "mvn", "mvnw", "gradle", "gradlew":
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				continue
			}
			low := strings.ToLower(a)
			if low == "test" || low == "verify" || low == "check" || low == "build" || low == "compile" || strings.HasSuffix(low, ":test") || strings.HasSuffix(low, ":check") {
				return true
			}
		}
	case "dotnet", "swift", "zig", "mix", "deno":
		switch sub {
		case "test", "build", "check", "lint":
			return true
		}
	case "biome":
		switch sub {
		case "check", "lint", "ci":
			return true
		}
	case "playwright", "cypress":
		switch sub {
		case "test", "run":
			return true
		}
	case "cmake":
		for _, a := range args {
			if a == "--build" {
				return true
			}
		}
	}

	return false
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	key := tok[:eq]
	for idx, r := range key {
		if idx == 0 && !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
			return false
		}
		if !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

func firstNonFlagArg(args []string) string {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		return strings.ToLower(a)
	}
	return ""
}

func secondNonFlagArg(args []string) string {
	seen := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		seen++
		if seen == 2 {
			return strings.ToLower(a)
		}
	}
	return ""
}

func isVerificationScriptName(name string) bool {
	low := strings.ToLower(name)
	if low == "" {
		return false
	}
	switch low {
	case "test", "tests", "unit", "e2e", "integration",
		"vet", "lint", "typecheck", "type-check", "check", "checks",
		"build", "verify", "ci", "err-check", "errcheck", "smoke":
		return true
	}
	for _, prefix := range []string{"test:", "test-", "test_", "lint:", "lint-", "check:", "check-", "build:", "build-", "verify:", "verify-"} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	for _, suffix := range []string{":test", "-test", "_test", ":lint", "-lint", ":check", "-check", ":build", "-build"} {
		if strings.HasSuffix(low, suffix) {
			return true
		}
	}
	return false
}

// HashPrefix16 returns the first 16 lowercase hexadecimal characters of the SHA-256 digest of s.
func HashPrefix16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// TruncatePreview bounds s to at most maxRunes Unicode runes, appending an ellipsis
// when truncated while preserving valid UTF-8.
func TruncatePreview(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		for _, r := range s {
			return string(r)
		}
		return ""
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			break
		}
		b.WriteRune(r)
		count++
	}
	b.WriteRune('…')
	return b.String()
}

// EstimatedTokens computes the byte-estimated token heuristic ceil(bytes / 4).
// This value must NEVER be summed into billed TokenLanes.
func EstimatedTokens(byteCount int64) int64 {
	if byteCount <= 0 {
		return 0
	}
	return (byteCount + 3) / 4
}

var (
	rePEMBlock         = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMBlockUnclosed = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*$`)
	reBearer           = regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)
	reJWT              = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	reAPIKey           = regexp.MustCompile(`\b(?:sk-(?:ant-|proj-)?[A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35})\b`)
	reURLCreds         = regexp.MustCompile(`(https?://)([^:@/\s]+):([^@/\s]+)@`)
	reAuthHeader       = regexp.MustCompile(`(?im)^(\s*(?:Authorization|Cookie|Set-Cookie|X-Api-Key)\s*:\s*)(.+)$`)
	reEnvSecret        = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:API_KEY|SECRET|TOKEN|PASSWORD|PASSWD)[A-Z0-9_]*\s*[=:]\s*)(["']?)([^\s"'` + "`" + `,;}{]{6,})(["']?)`)
	reMacHomeDir       = regexp.MustCompile(`/Users/[A-Za-z0-9._-]+`)
	reLinHomeDir       = regexp.MustCompile(`/home/[A-Za-z0-9._-]+`)
)

// RedactBasic performs lightweight stdlib-only secret masking for adapter previews
// when ParseOptions.Redact is enabled.
func RedactBasic(input string, maskHomeDir bool) (string, map[string]int) {
	if input == "" {
		return "", nil
	}
	counts := make(map[string]int)
	out := input

	replaceCount := func(re *regexp.Regexp, key string, repl string) {
		matches := re.FindAllStringIndex(out, -1)
		if len(matches) > 0 {
			counts[key] += len(matches)
			out = re.ReplaceAllString(out, repl)
		}
	}

	replaceCount(rePEMBlock, "pem_private_key", "[REDACTED:PRIVATE_KEY]")
	replaceCount(rePEMBlockUnclosed, "pem_private_key", "[REDACTED:PRIVATE_KEY]")
	replaceCount(reAuthHeader, "auth_header", "${1}[REDACTED]")
	replaceCount(reBearer, "bearer_token", "${1}[REDACTED]")
	replaceCount(reJWT, "jwt", "[REDACTED:JWT]")
	replaceCount(reAPIKey, "api_key", "[REDACTED:API_KEY]")
	replaceCount(reURLCreds, "url_credentials", "${1}${2}:[REDACTED]@")
	replaceCount(reEnvSecret, "secret_assignment", "${1}${2}[REDACTED]${4}")

	if maskHomeDir {
		replaceCount(reMacHomeDir, "home_dir", "~")
		replaceCount(reLinHomeDir, "home_dir", "~")
	}

	if len(counts) == 0 {
		return out, nil
	}
	return out, counts
}

// FormatPreview applies optional basic redaction and truncates to maxRunes (defaulting to 512).
func FormatPreview(s string, opts adapters.ParseOptions, counts map[string]int) string {
	maxRunes := opts.MaxPreviewRunes
	if maxRunes <= 0 {
		maxRunes = 512
	}
	if s == "" {
		return ""
	}
	out := s
	// Bound the slice scanned by regexes to a generous window (>=4096 runes) so huge
	// multi-hundred-KiB tool outputs stay fast while secrets straddling maxRunes remain masked.
	if opts.Redact || opts.MaskHomeDir {
		scanCap := maxRunes * 8
		if scanCap < 4096 {
			scanCap = 4096
		}
		if len(out) > scanCap*4 {
			out = TruncatePreview(out, scanCap)
		} else if utf8.RuneCountInString(out) > scanCap {
			out = TruncatePreview(out, scanCap)
		}
		redacted, c := RedactBasic(out, opts.MaskHomeDir)
		out = redacted
		if counts != nil {
			for k, v := range c {
				counts[k] += v
			}
		}
	}
	return TruncatePreview(out, maxRunes)
}

var titleBoilerplateTags = []string{
	"environment_context",
	"instructions",
	"permissions instructions",
	"user_instructions",
	"system_instructions",
	"collaboration_mode",
	"system-reminder",
	"system_message",
	"local-command-caveat",
	"command-name",
	"turn_aborted",
	"additional_metadata",
	"ephemeral_message",
}

// CleanTitleText strips leading/wrapping system or XML boilerplate blocks
// (such as <environment_context>, <INSTRUCTIONS>, # AGENTS.md instruction
// blocks, <permissions instructions>, <SYSTEM_MESSAGE>, etc.) and unwraps
// <USER_REQUEST>...</USER_REQUEST> so session titles show real user intent.
// Returns "" when raw consists solely of boilerplate wrappers.
func CleanTitleText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}

	// Unwrap <USER_REQUEST>...</USER_REQUEST> when present (e.g. Antigravity USER_INPUT).
	if unwrapped, ok := unwrapXMLTag(s, "user_request"); ok {
		s = strings.TrimSpace(unwrapped)
		if s == "" {
			return ""
		}
	}

	for {
		s = strings.TrimSpace(s)
		if s == "" {
			return ""
		}
		low := strings.ToLower(s)

		// Antigravity system message preamble: "The following is a <SYSTEM_MESSAGE>..."
		if strings.HasPrefix(low, "the following is a <system_message>") {
			closeTag := "</system_message>"
			if idx := strings.Index(low, closeTag); idx >= 0 {
				s = s[idx+len(closeTag):]
				continue
			}
			return ""
		}

		// Codex/Astra injected "# AGENTS.md..." wrapper block.
		if strings.HasPrefix(low, "# agents.md") {
			closeTag := "</instructions>"
			if idx := strings.Index(low, closeTag); idx >= 0 {
				s = s[idx+len(closeTag):]
				continue
			}
			return ""
		}

		// Leading XML boilerplate tags (<environment_context>, <INSTRUCTIONS>, etc.).
		if strings.HasPrefix(s, "<") {
			matched := false
			for _, tag := range titleBoilerplateTags {
				if hasLeadingXMLTag(low, tag) {
					closeTag := "</" + tag + ">"
					if idx := strings.Index(low, closeTag); idx >= 0 {
						s = s[idx+len(closeTag):]
						matched = true
						break
					}
					// Unclosed or truncated boilerplate wrapper covers the remainder of this snippet.
					return ""
				}
			}
			if matched {
				continue
			}
		}

		break
	}

	return strings.TrimSpace(s)
}

func hasLeadingXMLTag(lowerStr, tag string) bool {
	prefix := "<" + tag
	if !strings.HasPrefix(lowerStr, prefix) {
		return false
	}
	if len(lowerStr) == len(prefix) {
		return false
	}
	next := lowerStr[len(prefix)]
	return next == '>' || next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '/'
}

func unwrapXMLTag(s, tag string) (string, bool) {
	low := strings.ToLower(s)
	openPrefix := "<" + tag
	openIdx := strings.Index(low, openPrefix)
	if openIdx < 0 {
		return "", false
	}
	// Only unwrap when the tag starts the message (possibly after whitespace).
	if strings.TrimSpace(s[:openIdx]) != "" {
		return "", false
	}
	if !hasLeadingXMLTag(low[openIdx:], tag) {
		return "", false
	}
	gtOff := strings.IndexByte(s[openIdx:], '>')
	if gtOff < 0 {
		return "", false
	}
	contentStart := openIdx + gtOff + 1
	closeTag := "</" + tag + ">"
	if closeIdx := strings.Index(low[contentStart:], closeTag); closeIdx >= 0 {
		return s[contentStart : contentStart+closeIdx], true
	}
	// Truncated before closing tag: keep everything after the opening tag.
	return s[contentStart:], true
}
