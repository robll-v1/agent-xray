// Package registry wires all five strictly read-only local coding agent
// adapters into a single canonical discovery list.
package registry

import (
	"strings"

	"agent-xray/internal/adapters"
	"agent-xray/internal/adapters/antigravity"
	"agent-xray/internal/adapters/astra"
	"agent-xray/internal/adapters/claudecode"
	"agent-xray/internal/adapters/codex"
	"agent-xray/internal/adapters/kiro"
	"agent-xray/internal/ir"
)

// DefaultAdapters returns the five read-only local agent adapters in canonical order.
func DefaultAdapters() []adapters.Adapter {
	return []adapters.Adapter{
		astra.New(),
		codex.New(),
		antigravity.New(),
		claudecode.New(),
		kiro.New(),
	}
}

// ParseAgentKind normalizes user-supplied agent names or short codes into an ir.AgentKind.
func ParseAgentKind(raw string) (ir.AgentKind, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "astra", "astra_cli", "astra-cli", "ast":
		return ir.AgentAstra, true
	case "codex", "codex_cli", "codex-cli", "cdx":
		return ir.AgentCodex, true
	case "antigravity", "agy":
		return ir.AgentAntigravity, true
	case "claude_code", "claude-code", "claudecode", "claude", "cld":
		return ir.AgentClaudeCode, true
	case "kiro", "kiro_cli", "kiro-cli", "kir":
		return ir.AgentKiro, true
	default:
		return "", false
	}
}
