// Package tui provides the low-footprint, offline-only Bubble Tea + Lipgloss
// interactive terminal workspace for Agent X-Ray.
package tui

import (
	"context"

	tea "github.com/charmbracelet/bubbletea"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

// Options configures initial state for the Agent X-Ray Bubble Tea workspace.
type Options struct {
	InitialAgent ir.AgentKind
	Redact       bool
	Lang         string // "zh" (default when empty) or "en"
}

// WatchEvent delivers a live local-tail update for a watched session.
type WatchEvent struct {
	LiveState string // "active" | "idle" | "closed"
	Session   *ir.TraceSession
	Err       error
}

// Backend supplies read-only session discovery, parsing, lazy payload reads,
// cross-session comparison, offline HTML export, and local live tailing.
type Backend interface {
	ListSessions(ctx context.Context) ([]ir.TraceSessionSummary, error)
	LoadSession(ctx context.Context, summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error)
	ReadPayload(ctx context.Context, ref ir.SourceByteRef, opts adapters.ParseOptions, maxBytes int64) (*adapters.SourceWindow, error)
	CompareSessions(a, b *ir.TraceSession, alignMode string) *ir.SessionDiffReport
	ExportHTML(session *ir.TraceSession, opts adapters.ParseOptions) (outPath string, err error)
	WatchSession(ctx context.Context, summary ir.TraceSessionSummary, opts adapters.ParseOptions) (<-chan WatchEvent, error)
}

// HandoffExporter is an optional Backend extension that copies a secret-redacted
// Handoff / Bug Triage Markdown brief for the active session to the local clipboard.
type HandoffExporter interface {
	CopyHandoff(session *ir.TraceSession, opts adapters.ParseOptions, lang string) (lines int, err error)
}

// NewProgram creates a configured full-screen Bubble Tea program backed by backend
// with secret redaction enabled and default Chinese ("zh") UI.
func NewProgram(backend Backend, initialAgent ir.AgentKind) *tea.Program {
	return NewProgramWithOptions(backend, Options{
		InitialAgent: initialAgent,
		Redact:       true,
		Lang:         LangZH,
	})
}

// NewProgramWithRedact creates a configured full-screen Bubble Tea program with
// explicit initial secret-redaction state (e.g. for `agent-xray tui --no-redact`).
func NewProgramWithRedact(backend Backend, initialAgent ir.AgentKind, redact bool) *tea.Program {
	return NewProgramWithOptions(backend, Options{
		InitialAgent: initialAgent,
		Redact:       redact,
		Lang:         LangZH,
	})
}

// NewProgramWithOptions creates a configured full-screen Bubble Tea program using
// the supplied Options (defaulting Lang to "zh" when empty).
func NewProgramWithOptions(backend Backend, opts Options) *tea.Program {
	return tea.NewProgram(
		NewModelWithOptions(backend, opts),
		tea.WithAltScreen(),
		tea.WithMouseCellMotion(),
	)
}
