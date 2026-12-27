package registry

import (
	"os"
	"strings"
	"testing"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

func TestDefaultAdaptersCanonicalOrder(t *testing.T) {
	list := DefaultAdapters()
	want := []ir.AgentKind{
		ir.AgentAstra,
		ir.AgentCodex,
		ir.AgentAntigravity,
		ir.AgentClaudeCode,
		ir.AgentKiro,
	}
	if len(list) != len(want) {
		t.Fatalf("expected %d adapters, got %d", len(want), len(list))
	}
	seen := make(map[ir.AgentKind]bool)
	for i, a := range list {
		if a == nil {
			t.Fatalf("adapter %d is nil", i)
		}
		if a.Kind() != want[i] {
			t.Fatalf("adapter %d kind = %q, want %q", i, a.Kind(), want[i])
		}
		if seen[a.Kind()] {
			t.Fatalf("duplicate adapter kind %q", a.Kind())
		}
		seen[a.Kind()] = true
		if roots := a.DefaultRoots("/tmp/fake-home"); len(roots) == 0 {
			t.Fatalf("adapter %q returned empty DefaultRoots", a.Kind())
		}
	}
}

func TestParseAgentKind(t *testing.T) {
	cases := map[string]ir.AgentKind{
		"astra":       ir.AgentAstra,
		"AST":         ir.AgentAstra,
		"codex":       ir.AgentCodex,
		"cdx":         ir.AgentCodex,
		"antigravity": ir.AgentAntigravity,
		"agy":         ir.AgentAntigravity,
		"claude_code": ir.AgentClaudeCode,
		"claude-code": ir.AgentClaudeCode,
		"claude":      ir.AgentClaudeCode,
		"cld":         ir.AgentClaudeCode,
		"kiro":        ir.AgentKiro,
		"kir":         ir.AgentKiro,
	}
	for in, want := range cases {
		got, ok := ParseAgentKind(in)
		if !ok || got != want {
			t.Fatalf("ParseAgentKind(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	if _, ok := ParseAgentKind("unknown-agent"); ok {
		t.Fatalf("expected unknown-agent to return ok=false")
	}
}

func TestRealCorpusAllAdaptersReadOnlyInvariants(t *testing.T) {
	if os.Getenv("AGENT_XRAY_REAL_SMOKE") != "1" {
		t.Skip("set AGENT_XRAY_REAL_SMOKE=1 to run read-only real-corpus check")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	opts := adapters.DefaultParseOptions()
	total := 0
	for _, ad := range DefaultAdapters() {
		sums, err := ad.Discover(ad.DefaultRoots(home), opts)
		if err != nil {
			t.Fatalf("%s Discover failed: %v", ad.Kind(), err)
		}
		total += len(sums)
		missingUpdated := 0
		missingMtime := 0
		boilerplateTitles := 0
		var sampleBadTitles []string
		for _, s := range sums {
			if s.UpdatedAtISO == "" {
				missingUpdated++
			}
			if s.SourceMtimeUnix <= 0 {
				missingMtime++
			}
			low := strings.ToLower(strings.TrimSpace(s.Title))
			if strings.HasPrefix(low, "<environment_context") ||
				strings.HasPrefix(low, "<instructions") ||
				strings.HasPrefix(low, "# agents.md") ||
				strings.HasPrefix(low, "<user_request") ||
				strings.HasPrefix(low, "the following is a <system_message>") {
				boilerplateTitles++
				if len(sampleBadTitles) < 3 {
					sampleBadTitles = append(sampleBadTitles, s.Title)
				}
			}
		}
		t.Logf("%s: discovered=%d missingUpdated=%d missingMtime=%d boilerplateTitles=%d", ad.Kind(), len(sums), missingUpdated, missingMtime, boilerplateTitles)
		if missingUpdated > 0 || missingMtime > 0 || boilerplateTitles > 0 {
			t.Errorf("%s Discover invariant violation: missingUpdated=%d missingMtime=%d boilerplateTitles=%d samples=%v",
				ad.Kind(), missingUpdated, missingMtime, boilerplateTitles, sampleBadTitles)
		}

		// Parse up to 3 largest sessions per adapter and assert strict parent-before-child span order.
		if len(sums) == 0 {
			continue
		}
		picked := []int{0}
		maxIdx := 0
		for i, s := range sums {
			if s.SourceSizeBytes > sums[maxIdx].SourceSizeBytes {
				maxIdx = i
			}
		}
		if maxIdx != 0 {
			picked = append(picked, maxIdx)
		}
		for _, idx := range picked {
			sess, err := ad.Parse(sums[idx], opts)
			if err != nil {
				t.Errorf("%s Parse(%s) failed: %v", ad.Kind(), sums[idx].ID, err)
				continue
			}
			seen := make(map[string]int, len(sess.Spans))
			for i, sp := range sess.Spans {
				if sp.ParentSpanID != "" {
					pPos, ok := seen[sp.ParentSpanID]
					if !ok || pPos >= i {
						t.Errorf("%s %s span[%d] %s (%s) references ParentSpanID %q not emitted before it",
							ad.Kind(), sess.ID, i, sp.SpanID, sp.Kind, sp.ParentSpanID)
						break
					}
				}
				seen[sp.SpanID] = i
			}
			t.Logf("  parsed %s: rounds=%d spans=%d title=%q", sess.ID, len(sess.Rounds), len(sess.Spans), sess.Title)
		}
	}
	t.Logf("Total real sessions verified across all 5 adapters: %d", total)
}
