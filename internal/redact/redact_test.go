package redact

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTextSecretPatterns(t *testing.T) {
	opts := Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"}

	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkFsaWNlIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAv3fakeKeyData1234567890==\n-----END RSA PRIVATE KEY-----"
	raw := strings.Join([]string{
		"Authorization: Bearer super_secret_bearer_token_998877",
		"Cookie: session_id=abc123def456; csrftoken=xyz987",
		"standalone Bearer another_token_value_123456",
		"jwt=" + jwt,
		"openai=sk-proj-FAKE1234567890abcdef1234567890",
		"openai2=sk-1234567890abcdef1234",
		"anthropic=sk-ant-api03-abcdef1234567890",
		"gh1=ghp_1234567890abcdefghij1234567890",
		"gh2=github_pat_11ABCDEFG_0123456789abcdefghij",
		"aws=AKIAIOSFODNN7EXAMPLE",
		"gcp=AIzaSyFakeKey1234567890abcdefghijklm",
		"db=postgres://admin:SuperPass123!@db.internal:5432/prod",
		"MY_APP_SECRET=topsecretvalue999",
		pem,
		"path=/Users/alice/work/repo and /Users/bob/src and /Users/Shared/data",
	}, "\n")

	masked, counts := Text(raw, opts)

	forbidden := []string{
		"super_secret_bearer_token_998877",
		"session_id=abc123def456",
		"another_token_value_123456",
		"SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
		"sk-proj-FAKE1234567890abcdef1234567890",
		"sk-1234567890abcdef1234",
		"sk-ant-api03-abcdef1234567890",
		"ghp_1234567890abcdefghij1234567890",
		"github_pat_11ABCDEFG_0123456789abcdefghij",
		"AKIAIOSFODNN7EXAMPLE",
		"AIzaSyFakeKey1234567890abcdefghijklm",
		"admin:SuperPass123!",
		"topsecretvalue999",
		"MIIEpAIBAAKCAQEAv3fakeKeyData1234567890==",
		"/Users/alice",
		"/Users/bob",
	}
	for _, secret := range forbidden {
		if strings.Contains(masked, secret) {
			t.Errorf("secret %q leaked in redacted output:\n%s", secret, masked)
		}
	}

	if !strings.Contains(masked, "/Users/Shared/data") {
		t.Errorf("expected /Users/Shared/data to remain unmasked, got:\n%s", masked)
	}
	if !strings.Contains(masked, "~/work/repo") {
		t.Errorf("expected /Users/alice to be masked to ~, got:\n%s", masked)
	}

	for _, cat := range []string{
		"pem_private_key", "auth_header", "cookie_header", "bearer_token", "jwt",
		"anthropic_key", "openai_key", "github_token", "aws_access_key",
		"google_api_key", "url_credentials", "secret_kv", "home_dir",
	} {
		if counts[cat] == 0 {
			t.Errorf("expected non-zero redaction count for category %q, got counts=%v", cat, counts)
		}
	}
}

func TestTextDisabledOptions(t *testing.T) {
	input := "key=sk-proj-FAKE1234567890abcdef1234567890 path=/Users/alice/project"
	out, counts := Text(input, Options{RedactSecrets: false, MaskHomeDir: false})
	if out != input {
		t.Fatalf("expected input unchanged when options disabled, got %q", out)
	}
	if len(counts) != 0 {
		t.Fatalf("expected zero counts when options disabled, got %v", counts)
	}
}

func TestPreviewRedactsBeforeTruncation(t *testing.T) {
	prefix := strings.Repeat("a", 25)
	secret := "sk-proj-FAKE1234567890abcdef1234567890"
	input := prefix + " " + secret + " trailing text"

	out, counts := Preview(input, 32, DefaultOptions())
	if utf8.RuneCountInString(out) > 32 {
		t.Fatalf("expected <=32 runes, got %d (%q)", utf8.RuneCountInString(out), out)
	}
	if strings.Contains(out, "FAKE") || strings.Contains(out, "sk-proj") {
		t.Fatalf("secret partially leaked across truncation boundary: %q", out)
	}
	if counts["openai_key"] != 1 {
		t.Fatalf("expected openai_key count 1, got %v", counts)
	}
}

func TestPreviewMultibyteRunesAndDefaultMax(t *testing.T) {
	input := strings.Repeat("中", 600)
	out, _ := Preview(input, 0, Options{})
	if got := utf8.RuneCountInString(out); got != 512 {
		t.Fatalf("expected default preview length 512 runes, got %d", got)
	}
	if !strings.HasSuffix(out, "…") {
		t.Fatalf("expected ellipsis suffix on truncated preview")
	}
}

func TestHasLikelySecret(t *testing.T) {
	if !HasLikelySecret("export OPENAI_API_KEY=sk-proj-FAKE1234567890abcdef1234567890") {
		t.Error("expected secret to be detected")
	}
	if !HasLikelySecret(`{"authorization": "Bearer abcdef1234567890"}`) {
		t.Error("expected JSON authorization header to be detected")
	}
	if HasLikelySecret("normal log line at /Users/alice/work/main.go with API_KEY=true and token=$ENV_TOKEN") {
		t.Error("false positive secret detection on home path and placeholder values")
	}
}

func TestHomeDirBoundarySafety(t *testing.T) {
	opts := Options{RedactSecrets: false, MaskHomeDir: true, HomeDir: "/tmp/al"}
	out, counts := Text("/tmp/al/file.go /tmp/alice/file.go", opts)
	if !strings.Contains(out, "~/file.go") {
		t.Errorf("expected exact home dir to be masked: %q", out)
	}
	if !strings.Contains(out, "/tmp/alice/file.go") {
		t.Errorf("expected prefix-colliding path /tmp/alice to NOT be masked: %q", out)
	}
	if counts["home_dir"] != 1 {
		t.Errorf("expected 1 home_dir replacement, got %d", counts["home_dir"])
	}
}

func TestBareSecretKeysAndNonSecretTokenCounters(t *testing.T) {
	opts := Options{RedactSecrets: true}
	input := "PASSWORD=hunter22 SECRET=mysecret99 API_KEY=abcd1234efgh5678 TOKEN=tok_abcdefghij1234 input_tokens=12345678 next_token=987654321"
	out, counts := Text(input, opts)

	for _, leak := range []string{"hunter22", "mysecret99", "abcd1234efgh5678", "tok_abcdefghij1234"} {
		if strings.Contains(out, leak) {
			t.Errorf("bare key secret %q leaked: %q", leak, out)
		}
	}
	for _, keep := range []string{"input_tokens=12345678", "next_token=987654321"} {
		if !strings.Contains(out, keep) {
			t.Errorf("non-secret numeric token counter %q was wrongly masked: %q", keep, out)
		}
	}
	if counts["secret_kv"] != 4 {
		t.Errorf("expected 4 secret_kv redactions, got %d (%q)", counts["secret_kv"], out)
	}
}
