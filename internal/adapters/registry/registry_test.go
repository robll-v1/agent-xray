package registry

import (
	"testing"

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
