// Package adapters defines the frozen read-only adapter contract and lazy source
// window type implemented by all five local coding agent adapters.
package adapters

import "agent-xray/internal/ir"

// ParseOptions controls read-only session discovery and parsing behavior.
type ParseOptions struct {
	Redact          bool `json:"redact"`
	MaskHomeDir     bool `json:"mask_home_dir"`
	MaxPreviewRunes int  `json:"max_preview_runes"`
	IncludeZst      bool `json:"include_zst"`
}

// DefaultParseOptions returns privacy-safe local inspection defaults.
func DefaultParseOptions() ParseOptions {
	return ParseOptions{
		Redact:          true,
		MaskHomeDir:     false,
		MaxPreviewRunes: 512,
		IncludeZst:      true,
	}
}

// Adapter discovers and parses local, strictly read-only session logs for one coding agent.
type Adapter interface {
	Kind() ir.AgentKind
	DefaultRoots(homeDir string) []string
	Discover(roots []string, opts ParseOptions) ([]ir.TraceSessionSummary, error)
	Parse(summary ir.TraceSessionSummary, opts ParseOptions) (*ir.TraceSession, error)
}

// SourceWindow holds a bounded byte-range slice lazily read from a local source log.
type SourceWindow struct {
	Content         string         `json:"content"`
	ByteOffset      int64          `json:"byte_offset"`
	ByteLength      int64          `json:"byte_length"`
	TotalBytes      int64          `json:"total_bytes"`
	NextOffset      int64          `json:"next_offset"`
	Redacted        bool           `json:"redacted"`
	RedactionCounts map[string]int `json:"redaction_counts,omitempty"`
}
