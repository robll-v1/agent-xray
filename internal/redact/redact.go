// Package redact provides deterministic local secret and home-directory
// redaction for bounded trace previews, lazy raw payload inspection, and
// offline HTML/JSON exports.
package redact

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Options controls which redaction passes are applied.
type Options struct {
	RedactSecrets bool
	MaskHomeDir   bool
	HomeDir       string
}

// DefaultOptions returns privacy-safe defaults with secret and home-directory
// masking enabled.
func DefaultOptions() Options {
	home, _ := os.UserHomeDir()
	return Options{
		RedactSecrets: true,
		MaskHomeDir:   true,
		HomeDir:       home,
	}
}

var (
	rePEMBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMOpen  = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\r\n]+[A-Za-z0-9+/=\r\n]{16,}`)

	reAuthHeader     = regexp.MustCompile(`(?i)\b((?:Proxy-)?Authorization)(\s*[:=]\s*)(?:(Bearer|Basic|Token|Digest|ApiKey)\s+)?([^\s\r\n"',;}{)\]]{8,})`)
	reCookieHeader   = regexp.MustCompile(`(?i)\b((?:Set-)?Cookie)(\s*:\s*)([^\r\n]+)`)
	reJSONAuthHeader = regexp.MustCompile(`(?i)"((?:proxy-)?authorization|(?:set-)?cookie)"(\s*:\s*)"([^"\r\n]{6,})"`)

	reBearerToken = regexp.MustCompile(`(?i)\b(Bearer\s+)([A-Za-z0-9._~+/=-]{12,})`)
	reJWT         = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)

	reAnthropicKey = regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{12,}\b`)
	reOpenAIKey    = regexp.MustCompile(`\bsk-(?:proj-|svcacct-|live-|test-|admin-)?[A-Za-z0-9_-]{16,}\b`)
	reGitHubToken  = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)
	reAWSKey       = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	reGoogleAPIKey = regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,45}\b`)

	reURLCreds = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:@"'<>]+):([^/\s@"'<>]+)@`)

	reSecretKV = regexp.MustCompile(
		`(?i)(["']?)\b((?:[A-Za-z_][A-Za-z0-9_.-]*[_.-])?(?:API_?KEY|SECRET(?:_?KEY)?|ACCESS_?TOKEN|AUTH_?TOKEN|REFRESH_?TOKEN|PRIVATE_?KEY|CLIENT_?SECRET|SIGNING_?KEY|PASSWORD|PASSWD|CREDENTIAL|TOKEN))\b(["']?)(\s*[:=]\s*)(["']?)([^\s"',;}{)\]]{6,})(["']?)`,
	)

	reUnixHome = regexp.MustCompile(`/(?:Users|home)/[A-Za-z0-9._-]+`)
)

// nonSecretValues lists common code/config placeholders that should not be
// treated as secret values in KEY=VAL pairs.
var nonSecretValues = map[string]bool{
	"true": true, "false": true, "null": true, "nil": true, "none": true,
	"empty": true, "unset": true, "string": true, "int": true, "int64": true,
	"bool": true, "boolean": true, "number": true, "object": true, "array": true,
	"required": true, "optional": true, "default": true, "unknown": true,
	"undefined": true, "redacted": true, "changeme": true, "example": true,
	"placeholder": true,
}

func isPlaceholderValue(val string) bool {
	if strings.Contains(val, "[REDACTED:") {
		return true
	}
	if strings.HasPrefix(val, "$") || strings.HasPrefix(val, "<") || strings.HasPrefix(val, "{") || strings.HasPrefix(val, "***") {
		return true
	}
	lower := strings.ToLower(val)
	if nonSecretValues[lower] {
		return true
	}
	// Skip pure file paths or URLs without credentials.
	if strings.HasPrefix(val, "/") || strings.HasPrefix(val, "./") || strings.HasPrefix(val, "../") {
		return true
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return true
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func replaceSimple(input string, re *regexp.Regexp, category string, counts map[string]int) string {
	placeholder := "[REDACTED:" + category + "]"
	return re.ReplaceAllStringFunc(input, func(match string) string {
		if strings.Contains(match, "[REDACTED:") {
			return match
		}
		counts[category]++
		return placeholder
	})
}

func redactSecrets(input string, counts map[string]int) string {
	out := input

	// 1. PEM private keys (complete blocks, then truncated open blocks).
	out = replaceSimple(out, rePEMBlock, "pem_private_key", counts)
	out = replaceSimple(out, rePEMOpen, "pem_private_key", counts)

	// 2. JSON Authorization / Cookie fields.
	out = replaceSubmatch(out, reJSONAuthHeader, func(s string, idx []int) string {
		key := s[idx[2]:idx[3]]
		sep := s[idx[4]:idx[5]]
		val := s[idx[6]:idx[7]]
		if isPlaceholderValue(val) {
			return s[idx[0]:idx[1]]
		}
		cat := "auth_header"
		if strings.Contains(strings.ToLower(key), "cookie") {
			cat = "cookie_header"
		}
		counts[cat]++
		return `"` + key + `"` + sep + `"[REDACTED:` + cat + `]"`
	})

	// 3. HTTP Cookie / Set-Cookie headers.
	out = replaceSubmatch(out, reCookieHeader, func(s string, idx []int) string {
		name := s[idx[2]:idx[3]]
		sep := s[idx[4]:idx[5]]
		val := strings.TrimSpace(s[idx[6]:idx[7]])
		if val == "" || strings.Contains(val, "[REDACTED:") {
			return s[idx[0]:idx[1]]
		}
		counts["cookie_header"]++
		return name + sep + "[REDACTED:cookie_header]"
	})

	// 4. HTTP Authorization headers.
	out = replaceSubmatch(out, reAuthHeader, func(s string, idx []int) string {
		name := s[idx[2]:idx[3]]
		sep := s[idx[4]:idx[5]]
		scheme := ""
		if idx[6] >= 0 && idx[7] >= 0 {
			scheme = s[idx[6]:idx[7]]
		}
		val := s[idx[8]:idx[9]]
		if isPlaceholderValue(val) {
			return s[idx[0]:idx[1]]
		}
		counts["auth_header"]++
		if scheme != "" {
			return name + sep + scheme + " [REDACTED:auth_header]"
		}
		return name + sep + "[REDACTED:auth_header]"
	})

	// 5. Standalone Bearer tokens and JWTs.
	out = replaceSubmatch(out, reBearerToken, func(s string, idx []int) string {
		prefix := s[idx[2]:idx[3]]
		val := s[idx[4]:idx[5]]
		if isPlaceholderValue(val) {
			return s[idx[0]:idx[1]]
		}
		counts["bearer_token"]++
		return prefix + "[REDACTED:bearer_token]"
	})
	out = replaceSimple(out, reJWT, "jwt", counts)

	// 6. Known provider API key formats (most specific first).
	out = replaceSimple(out, reAnthropicKey, "anthropic_key", counts)
	out = replaceSimple(out, reOpenAIKey, "openai_key", counts)
	out = replaceSimple(out, reGitHubToken, "github_token", counts)
	out = replaceSimple(out, reAWSKey, "aws_access_key", counts)
	out = replaceSimple(out, reGoogleAPIKey, "google_api_key", counts)

	// 7. Embedded user:pass@ URL credentials.
	out = replaceSubmatch(out, reURLCreds, func(s string, idx []int) string {
		scheme := s[idx[2]:idx[3]]
		user := s[idx[4]:idx[5]]
		pass := s[idx[6]:idx[7]]
		if strings.Contains(user, "[REDACTED:") || strings.Contains(pass, "[REDACTED:") {
			return s[idx[0]:idx[1]]
		}
		counts["url_credentials"]++
		return scheme + "[REDACTED:url_credentials]@"
	})

	// 8. Secret-like KEY=VAL / KEY: VAL assignments.
	out = replaceSubmatch(out, reSecretKV, func(s string, idx []int) string {
		q1 := s[idx[2]:idx[3]]
		key := s[idx[4]:idx[5]]
		q2 := s[idx[6]:idx[7]]
		sep := s[idx[8]:idx[9]]
		vq1 := s[idx[10]:idx[11]]
		val := s[idx[12]:idx[13]]
		vq2 := s[idx[14]:idx[15]]
		if isPlaceholderValue(val) {
			return s[idx[0]:idx[1]]
		}
		// Require >= 8 chars unless key explicitly says PASSWORD/PASSWD/SECRET.
		upperKey := strings.ToUpper(key)
		isExplicitSecret := strings.Contains(upperKey, "PASS") || strings.Contains(upperKey, "SECRET")
		if !isExplicitSecret && len(val) < 8 {
			return s[idx[0]:idx[1]]
		}
		// Skip pure numeric counters (e.g., token=12345678) unless key says PASS/SECRET.
		if !isExplicitSecret && isAllDigits(val) {
			return s[idx[0]:idx[1]]
		}
		// Avoid false positives on Go/JS method calls or identifiers like token=foo.bar().
		if strings.Contains(val, "(") || strings.Contains(val, ")") {
			return s[idx[0]:idx[1]]
		}
		counts["secret_kv"]++
		return q1 + key + q2 + sep + vq1 + "[REDACTED:secret_kv]" + vq2
	})

	return out
}

func replaceSubmatch(input string, re *regexp.Regexp, fn func(s string, idx []int) string) string {
	matches := re.FindAllStringSubmatchIndex(input, -1)
	if len(matches) == 0 {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	last := 0
	for _, idx := range matches {
		b.WriteString(input[last:idx[0]])
		b.WriteString(fn(input, idx))
		last = idx[1]
	}
	b.WriteString(input[last:])
	return b.String()
}

func isPathBoundary(s string, pos int) bool {
	if pos < 0 || pos >= len(s) {
		return true
	}
	c := s[pos]
	switch c {
	case '/', '\\', ' ', '\t', '\n', '\r', '"', '\'', '`', ',', ';', ':', ')', ']', '}', '>', '|', '?':
		return true
	default:
		return false
	}
}

func maskHomeDir(input, homeDir string, counts map[string]int) string {
	out := input
	cleanHome := strings.TrimRight(filepath.Clean(homeDir), "/")
	if homeDir != "" && cleanHome != "" && cleanHome != "/" && cleanHome != "." {
		var b strings.Builder
		b.Grow(len(out))
		i := 0
		for {
			pos := strings.Index(out[i:], cleanHome)
			if pos < 0 {
				b.WriteString(out[i:])
				break
			}
			absStart := i + pos
			absEnd := absStart + len(cleanHome)
			if isPathBoundary(out, absEnd) {
				b.WriteString(out[i:absStart])
				b.WriteByte('~')
				counts["home_dir"]++
				i = absEnd
			} else {
				b.WriteString(out[i : absStart+1])
				i = absStart + 1
			}
		}
		out = b.String()
	}

	// Also mask generic /Users/<user> and /home/<user> paths (skipping /Users/Shared).
	matches := reUnixHome.FindAllStringIndex(out, -1)
	if len(matches) == 0 {
		return out
	}
	var b strings.Builder
	b.Grow(len(out))
	last := 0
	for _, m := range matches {
		seg := out[m[0]:m[1]]
		if seg == "/Users/Shared" || !isPathBoundary(out, m[1]) {
			continue
		}
		// Ensure preceding char isn't part of an identifier/path segment like "foo/Users/bar".
		if m[0] > 0 {
			prev := out[m[0]-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' || prev == '-' {
				continue
			}
		}
		b.WriteString(out[last:m[0]])
		b.WriteByte('~')
		counts["home_dir"]++
		last = m[1]
	}
	b.WriteString(out[last:])
	return b.String()
}

// Text applies configured redaction passes to input and returns the redacted
// text alongside per-category replacement counts.
func Text(input string, opts Options) (string, map[string]int) {
	counts := make(map[string]int)
	if input == "" || (!opts.RedactSecrets && !opts.MaskHomeDir) {
		return input, counts
	}
	out := input
	if opts.RedactSecrets {
		out = redactSecrets(out, counts)
	}
	if opts.MaskHomeDir {
		out = maskHomeDir(out, opts.HomeDir, counts)
	}
	return out, counts
}

// Preview redacts input according to opts and bounds the output to at most
// maxRunes Unicode runes (defaulting to 512 when maxRunes <= 0). Redaction is
// applied prior to truncation so secrets straddling the preview boundary are
// never partially exposed.
func Preview(input string, maxRunes int, opts Options) (string, map[string]int) {
	if maxRunes <= 0 {
		maxRunes = 512
	}
	if input == "" {
		return "", make(map[string]int)
	}

	// For very large inputs, inspect a generous prefix before redacting so
	// Preview stays O(1) while still catching multi-line secrets crossing maxRunes.
	candidate := input
	clippedInput := false
	byteWindow := max(maxRunes*8, 65536)
	if len(candidate) > byteWindow {
		cut := byteWindow
		for cut > 0 && !utf8.RuneStart(candidate[cut]) {
			cut--
		}
		// If a PEM block begins inside the window, extend to include its end if nearby.
		if idx := strings.Index(candidate[:cut], "-----BEGIN "); idx >= 0 {
			if endIdx := strings.Index(candidate[idx:], "-----END "); endIdx >= 0 {
				endLine := strings.IndexByte(candidate[idx+endIdx:], '\n')
				endPos := idx + endIdx + 64
				if endLine >= 0 {
					endPos = idx + endIdx + endLine + 1
				}
				if endPos > cut && endPos <= len(candidate) && endPos <= byteWindow+65536 {
					cut = endPos
				}
			}
		}
		candidate = candidate[:cut]
		clippedInput = true
	}

	redacted, counts := Text(candidate, opts)
	if !clippedInput && utf8.RuneCountInString(redacted) <= maxRunes {
		return redacted, counts
	}

	runes := []rune(redacted)
	if len(runes) <= maxRunes {
		if clippedInput && maxRunes > 1 {
			if len(runes) == maxRunes {
				return string(runes[:maxRunes-1]) + "…", counts
			}
			return redacted + "…", counts
		}
		return redacted, counts
	}
	if maxRunes == 1 {
		return "…", counts
	}
	return string(runes[:maxRunes-1]) + "…", counts
}

// HasLikelySecret reports whether input contains any recognized secret or
// credential pattern (independent of home-directory path masking).
func HasLikelySecret(input string) bool {
	if input == "" {
		return false
	}
	_, counts := Text(input, Options{RedactSecrets: true, MaskHomeDir: false})
	return len(counts) > 0
}
