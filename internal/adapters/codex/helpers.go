package codex

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"agent-xray/internal/adapters"
	"agent-xray/internal/adapters/sourceutil"
	"agent-xray/internal/ir"
)

type redactionPattern struct {
	name string
	re   *regexp.Regexp
	repl string
}

var secretPatterns = []redactionPattern{
	{
		name: "pem_private_key",
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		repl: "[REDACTED:PEM_KEY]",
	},
	{
		name: "jwt",
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
		repl: "[REDACTED:JWT]",
	},
	{
		name: "bearer",
		re:   regexp.MustCompile(`(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]{12,}`),
		repl: "${1}[REDACTED:BEARER]",
	},
	{
		name: "anthropic_key",
		re:   regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{16,}\b`),
		repl: "[REDACTED:API_KEY]",
	},
	{
		name: "openai_key",
		re:   regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
		repl: "[REDACTED:API_KEY]",
	},
	{
		name: "github_token",
		re:   regexp.MustCompile(`\b(?:ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`),
		repl: "[REDACTED:GH_TOKEN]",
	},
	{
		name: "aws_key",
		re:   regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		repl: "[REDACTED:AWS_KEY]",
	},
	{
		name: "google_api_key",
		re:   regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`),
		repl: "[REDACTED:GOOGLE_KEY]",
	},
	{
		name: "url_credentials",
		re:   regexp.MustCompile(`(https?://)([^/\s:@]+):([^/\s@]+)@`),
		repl: "${1}[REDACTED:USER]:[REDACTED:PASS]@",
	},
	{
		name: "auth_header",
		re:   regexp.MustCompile(`(?im)^((?:Authorization|Cookie|X-Api-Key)\s*:\s*).+$`),
		repl: "${1}[REDACTED:HEADER]",
	},
	{
		name: "secret_kv",
		re:   regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:API_KEY|SECRET|TOKEN|PASSWORD|PASSWD|PRIVATE_KEY)[A-Z0-9_]*\s*[=:]\s*["']?)[^\s"',;]{8,}`),
		repl: "${1}[REDACTED:SECRET]",
	},
}

var homeDirRe = regexp.MustCompile(`/(?:Users|home)/[^/\s"']+`)

func redactText(s string, opts adapters.ParseOptions, counts map[string]int) string {
	if s == "" {
		return ""
	}
	out := s
	if opts.Redact {
		for _, p := range secretPatterns {
			matches := p.re.FindAllStringIndex(out, -1)
			if len(matches) > 0 {
				if counts != nil {
					counts[p.name] += len(matches)
				}
				out = p.re.ReplaceAllString(out, p.repl)
			}
		}
	}
	if opts.MaskHomeDir {
		if home, err := os.UserHomeDir(); err == nil && home != "" && strings.Contains(out, home) {
			n := strings.Count(out, home)
			if counts != nil {
				counts["home_dir"] += n
			}
			out = strings.ReplaceAll(out, home, "~")
		} else if matches := homeDirRe.FindAllStringIndex(out, -1); len(matches) > 0 {
			if counts != nil {
				counts["home_dir"] += len(matches)
			}
			out = homeDirRe.ReplaceAllString(out, "~")
		}
	}
	return out
}

func makePreview(s string, opts adapters.ParseOptions, counts map[string]int) string {
	maxRunes := opts.MaxPreviewRunes
	if maxRunes <= 0 {
		maxRunes = 512
	}
	preCap := maxRunes * 8
	if preCap < 8192 {
		preCap = 8192
	}
	in := s
	if len(in) > preCap {
		runes := []rune(in[:preCap])
		if len(runes) > 0 {
			in = string(runes)
		}
	}
	cleaned := redactText(in, opts, counts)
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func makeTitle(s string, opts adapters.ParseOptions, counts map[string]int) string {
	s = sourceutil.CleanTitleText(s)
	if s == "" {
		return ""
	}
	redacted := makePreview(s, adapters.ParseOptions{
		Redact:          opts.Redact,
		MaskHomeDir:     opts.MaskHomeDir,
		MaxPreviewRunes: 512,
	}, counts)
	single := strings.Join(strings.Fields(redacted), " ")
	runes := []rune(single)
	if len(runes) <= 120 {
		return single
	}
	return string(runes[:117]) + "..."
}

func hashPrefix16(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func estimatedTokensFromBytes(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n + 3) / 4
}

// openSQLiteReadOnly opens a local SQLite database strictly read-only without ever
// creating -wal or -shm files. It uses mode=ro&_pragma=query_only(1) and safely falls
// back to immutable=1 when the database or WAL is read-only / unwritable.
func openSQLiteReadOnly(dbPath string) (*sql.DB, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(absPath)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("sqlite path is a directory: %s", absPath)
	}

	escaped := (&url.URL{Path: filepath.ToSlash(absPath)}).EscapedPath()
	roURI := "file:" + escaped + "?mode=ro&_pragma=query_only(1)"
	immURI := "file:" + escaped + "?mode=ro&immutable=1&_pragma=query_only(1)"

	// Never allow SQLite to create a missing -shm file for a WAL database or touch a read-only file/dir.
	_, walErr := os.Stat(absPath + "-wal")
	_, shmErr := os.Stat(absPath + "-shm")
	dirFi, dirErr := os.Stat(filepath.Dir(absPath))

	preferImmutable := (fi.Mode().Perm()&0222 == 0) ||
		(dirErr == nil && dirFi.Mode().Perm()&0222 == 0) ||
		(walErr == nil && shmErr != nil) ||
		(walErr == nil && shmErr == nil) // WAL active: immutable=1 guarantees zero -shm mtime mutation!

	tryOpen := func(uri string) (*sql.DB, error) {
		db, err := sql.Open("sqlite", uri)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(1)
		var one int
		if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
			_ = db.Close()
			return nil, err
		}
		return db, nil
	}

	if preferImmutable {
		if db, err := tryOpen(immURI); err == nil {
			return db, nil
		}
		return tryOpen(roURI)
	}
	if db, err := tryOpen(roURI); err == nil {
		return db, nil
	}
	return tryOpen(immURI)
}

func sqliteTableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			cols[strings.ToLower(name)] = true
		}
	}
	return cols, rows.Err()
}

func classifyToolCategory(name string) ir.ToolCategory {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return ir.ToolOther
	}
	if strings.HasPrefix(n, "mcp__") || strings.HasPrefix(n, "mcp_") || strings.HasPrefix(n, "mcp:") ||
		n == "mcptoolcall" || n == "list_resources" || n == "read_resource" {
		return ir.ToolMCP
	}
	switch n {
	case "read_file", "read", "view_file", "view_file_outline", "view_code_item", "file_read", "fs_read", "open_file", "get_file":
		return ir.ToolRead
	case "edit_file", "write_file", "write_to_file", "replace_file_content", "multi_replace_file_content",
		"apply_patch", "patch", "patch_file", "edit", "write", "file_write", "file_edit", "create_file",
		"delete_file", "str_replace", "filechange":
		return ir.ToolWriteEdit
	case "bash", "exec", "exec_command", "run_command", "shell", "execute_bash", "terminal",
		"commandexecution", "local_shell", "run_shell_command":
		return ir.ToolShell
	case "grep", "grep_search", "ripgrep", "rg", "glob", "find", "find_by_name", "list_dir", "ls",
		"search", "search_files", "codebase_search":
		return ir.ToolSearch
	case "search_web", "web_search", "fetch_url", "read_url_content", "web_fetch", "open_browser_url", "browser":
		return ir.ToolWeb
	case "invoke_subagent", "spawn_agent", "send_message", "swarm", "wait", "agent", "delegate",
		"collabagenttoolcall", "subagent", "close_agent", "resume_agent":
		return ir.ToolSubagent
	}
	switch {
	case strings.Contains(n, "read") && strings.Contains(n, "file"):
		return ir.ToolRead
	case strings.Contains(n, "write") || strings.Contains(n, "edit") || strings.Contains(n, "patch"):
		return ir.ToolWriteEdit
	case strings.Contains(n, "bash") || strings.Contains(n, "shell") || strings.Contains(n, "exec"):
		return ir.ToolShell
	case strings.Contains(n, "grep") || strings.Contains(n, "glob") || strings.Contains(n, "search") || strings.Contains(n, "find"):
		return ir.ToolSearch
	case strings.Contains(n, "web") || strings.Contains(n, "url"):
		return ir.ToolWeb
	case strings.Contains(n, "subagent") || strings.Contains(n, "collab"):
		return ir.ToolSubagent
	default:
		return ir.ToolOther
	}
}

func normalizeCommand(cmd string) string {
	fields := strings.Fields(strings.TrimSpace(cmd))
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) > 256 {
		return string(runes[:253]) + "..."
	}
	return joined
}

var verifyCmdTokens = []string{
	"go test", "go vet", "go build", "golangci-lint",
	"pytest", "unittest", "vitest", "jest",
	"cargo test", "cargo check", "cargo clippy",
	"npm test", "npm run test", "npm run lint", "npm run build", "npm run check", "npm run typecheck",
	"pnpm test", "pnpm lint", "pnpm build", "pnpm check",
	"yarn test", "yarn lint", "yarn build",
	"make test", "make vet", "make lint", "make check", "make build",
	"tsc", "eslint", "ruff", "mypy", "flake8", "phpunit", "mvn test", "gradle test", "ctest",
}

func isVerificationCommand(cmd string) bool {
	norm := strings.ToLower(normalizeCommand(cmd))
	if norm == "" {
		return false
	}
	for _, pat := range verifyCmdTokens {
		if strings.Contains(norm, pat) {
			return true
		}
	}
	return false
}

func canonicalizePath(rawPath, cwd string) string {
	p := strings.TrimSpace(rawPath)
	p = strings.Trim(p, `"'`)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "file://") {
		if u, err := url.Parse(p); err == nil && u.Path != "" {
			if unesc, err2 := url.PathUnescape(u.Path); err2 == nil {
				p = unesc
			} else {
				p = u.Path
			}
		} else {
			p = strings.TrimPrefix(p, "file://")
		}
	}
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p)
}

var applyPatchFileRe = regexp.MustCompile(`(?m)^\*\*\* (?:Update|Add|Delete) File:\s*(.+)$`)

func extractToolArgsMetadata(toolName, argsRaw string, category ir.ToolCategory, cwd string) (targetPath string, lineRange *[2]int, cmdSig string, isVerify bool) {
	trimmed := strings.TrimSpace(argsRaw)
	if trimmed == "" {
		return "", nil, "", false
	}
	// Special-case Codex apply_patch freeform patch text.
	if m := applyPatchFileRe.FindStringSubmatch(trimmed); len(m) == 2 {
		targetPath = canonicalizePath(m[1], cwd)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		if category == ir.ToolShell {
			cmdSig = normalizeCommand(trimmed)
			isVerify = isVerificationCommand(cmdSig)
		}
		return targetPath, nil, cmdSig, isVerify
	}
	if targetPath == "" {
		for _, k := range []string{"path", "Path", "file_path", "filePath", "filepath", "TargetFile", "target_file", "AbsolutePath", "filename"} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				targetPath = canonicalizePath(v, cwd)
				break
			}
		}
	}
	startLine := anyToInt(obj["start_line"], obj["StartLine"], obj["line_start"], obj["offset"])
	endLine := anyToInt(obj["end_line"], obj["EndLine"], obj["line_end"])
	limit := anyToInt(obj["limit"], obj["num_lines"])
	if startLine > 0 {
		if endLine < startLine && limit > 0 {
			endLine = startLine + limit - 1
		}
		if endLine >= startLine {
			r := [2]int{startLine, endLine}
			lineRange = &r
		}
	}
	for _, k := range []string{"command", "cmd", "script", "CommandLine", "input"} {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
			if category == ir.ToolShell || k == "command" || k == "cmd" {
				cmdSig = normalizeCommand(v)
				isVerify = isVerificationCommand(cmdSig)
				break
			}
		}
		if arr, ok := obj[k].([]any); ok && len(arr) > 0 {
			parts := make([]string, 0, len(arr))
			for _, elem := range arr {
				if s, ok := elem.(string); ok {
					parts = append(parts, s)
				}
			}
			if len(parts) > 0 {
				cmdSig = normalizeCommand(strings.Join(parts, " "))
				isVerify = isVerificationCommand(cmdSig)
				break
			}
		}
	}
	if targetPath == "" && strings.EqualFold(toolName, "apply_patch") {
		if patch, ok := obj["patch"].(string); ok {
			if m := applyPatchFileRe.FindStringSubmatch(patch); len(m) == 2 {
				targetPath = canonicalizePath(m[1], cwd)
			}
		}
	}
	return targetPath, lineRange, cmdSig, isVerify
}

func anyToInt(vals ...any) int {
	for _, v := range vals {
		switch x := v.(type) {
		case float64:
			if x > 0 {
				return int(x)
			}
		case int:
			if x > 0 {
				return x
			}
		case int64:
			if x > 0 {
				return int(x)
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func parseTimestamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func parseEpochMsOrSec(ms, sec int64) (time.Time, bool) {
	if ms > 0 {
		return time.UnixMilli(ms).UTC(), true
	}
	if sec > 0 {
		if sec > 1_000_000_000_000 {
			return time.UnixMilli(sec).UTC(), true
		}
		return time.Unix(sec, 0).UTC(), true
	}
	return time.Time{}, false
}

func appendUniqueString(slice []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return slice
	}
	for _, existing := range slice {
		if existing == val {
			return slice
		}
	}
	return append(slice, val)
}

func addGap(gaps *[]ir.CoverageGap, seen map[string]struct{}, code ir.CoverageGapCode, scope ir.CoverageGapScope, targetID, reason string) {
	key := string(code) + "|" + string(scope) + "|" + targetID
	if _, ok := seen[key]; ok {
		return
	}
	seen[key] = struct{}{}
	*gaps = append(*gaps, ir.CoverageGap{
		Code:     code,
		Scope:    scope,
		TargetID: targetID,
		Reason:   reason,
	})
}

func copyInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
