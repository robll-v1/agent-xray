// Package ir defines the frozen, single-source-of-truth Intermediate Representation
// for Agent X-Ray across all adapters, diagnostic rules, diff engine, exporter,
// runtime indexer, and Bubble Tea TUI views.
//
// Epistemic invariants:
//   - Pointer numeric/boolean fields (*int, *int64, *float64, *bool) distinguish
//     nil (unmeasured/unavailable) from 0 / false (explicitly reported by source).
//     Never coerce nil to 0.
//   - TokenLanes stores strictly disjoint billed token lanes. Byte-estimated or
//     context-assembly estimates must never enter billed TokenLanes totals or
//     prompt-cache read share denominators.
//   - CoverageGap records expected instrumentation omissions of an agent log format;
//     IntegrityIssue records structural corruption or contradictory facts in a log.
package ir

// IRVersion is the canonical schema version emitted on TraceSession records.
const IRVersion = 1

// AgentKind identifies one of the five supported local coding agents.
type AgentKind string

const (
	AgentClaudeCode  AgentKind = "claude_code"
	AgentCodex       AgentKind = "codex"
	AgentAstra       AgentKind = "astra"
	AgentKiro        AgentKind = "kiro"
	AgentAntigravity AgentKind = "antigravity"
)

// AllAgentKinds returns the canonical ordered list of supported agents.
func AllAgentKinds() []AgentKind {
	return []AgentKind{
		AgentCodex,
		AgentAstra,
		AgentAntigravity,
		AgentKiro,
		AgentClaudeCode,
	}
}

// DisplayName returns a concise human-readable label for the agent.
func (k AgentKind) DisplayName() string {
	switch k {
	case AgentClaudeCode:
		return "Claude Code"
	case AgentCodex:
		return "Codex CLI"
	case AgentAstra:
		return "Astra CLI"
	case AgentKiro:
		return "Kiro CLI"
	case AgentAntigravity:
		return "Antigravity"
	default:
		return string(k)
	}
}

// ShortCode returns a compact 3-letter badge used in dense TUI tables.
func (k AgentKind) ShortCode() string {
	switch k {
	case AgentClaudeCode:
		return "CLD"
	case AgentCodex:
		return "CDX"
	case AgentAstra:
		return "AST"
	case AgentKiro:
		return "KIR"
	case AgentAntigravity:
		return "AGY"
	default:
		return "UNK"
	}
}

// UsageBasis classifies the epistemic provenance of TokenLanes values.
type UsageBasis string

const (
	UsageProviderExact    UsageBasis = "provider_exact"
	UsageProviderPartial  UsageBasis = "provider_partial"
	UsageRuntimeEstimated UsageBasis = "runtime_estimated"
	UsageUnavailable      UsageBasis = "unavailable"
)

// ContextOccupancyBasis classifies the provenance of TraceRound.ContextOccupancyTokens.
type ContextOccupancyBasis string

const (
	OccupancyProviderMeasured ContextOccupancyBasis = "provider_measured"
	OccupancyRuntimeEstimated ContextOccupancyBasis = "runtime_estimated"
	OccupancyUnavailable      ContextOccupancyBasis = "unavailable"
)

// CoverageGapCode enumerates known format-level missing telemetry signals.
type CoverageGapCode string

const (
	GapTokenUsageUnreported         CoverageGapCode = "token_usage_unreported"
	GapCacheLanesUnreported         CoverageGapCode = "cache_lanes_unreported"
	GapCacheWriteLaneUnreported     CoverageGapCode = "cache_write_lane_unreported"
	GapThinkingTokensUnreported     CoverageGapCode = "thinking_tokens_unreported"
	GapToolDurationUnmeasured       CoverageGapCode = "tool_duration_unmeasured"
	GapCoarseTimestamps1s           CoverageGapCode = "coarse_timestamps_1s"
	GapToolCallIDUnpairedPositional CoverageGapCode = "tool_call_id_unpaired_positional"
	GapPerRoundSplitUnreported      CoverageGapCode = "per_round_split_unreported"
	GapCompactionEventsImplicitOnly CoverageGapCode = "compaction_events_implicit_only"
	GapSubagentClockUnaligned       CoverageGapCode = "subagent_clock_unaligned"
	GapToolOutputTruncatedInSource  CoverageGapCode = "tool_output_truncated_in_source"
	GapFirstTokenLatencyUnmeasured  CoverageGapCode = "first_token_latency_unmeasured"
	GapApprovalWaitUnmeasured       CoverageGapCode = "approval_wait_unmeasured"
	GapRetryBackoffUnmeasured       CoverageGapCode = "retry_backoff_unmeasured"
	GapPartialLogTruncation         CoverageGapCode = "partial_log_truncation"
	GapWallClockMissing             CoverageGapCode = "wall_clock_missing"
	GapAuxiliaryUsageUnavailable    CoverageGapCode = "auxiliary_usage_unavailable"
)

// CoverageGapScope identifies the granularity at which a CoverageGap applies.
type CoverageGapScope string

const (
	GapScopeSession CoverageGapScope = "session"
	GapScopeRound   CoverageGapScope = "round"
	GapScopeSpan    CoverageGapScope = "span"
)

// CoverageGap explicitly documents missing instrumentation so downstream rules
// and UI views never misrepresent absent measurements as zero.
type CoverageGap struct {
	Code     CoverageGapCode  `json:"code"`
	Scope    CoverageGapScope `json:"scope"`
	TargetID string           `json:"target_id,omitempty"`
	Reason   string           `json:"reason"`
}

// TokenLanes stores strictly disjoint billed token counters.
// Nil means unmeasured/unavailable; 0 means explicitly reported as zero.
type TokenLanes struct {
	Basis               UsageBasis `json:"basis"`
	FreshInputTokens    *int64     `json:"fresh_input_tokens"`
	CacheReadTokens     *int64     `json:"cache_read_tokens"`
	CacheCreationTokens *int64     `json:"cache_creation_tokens"`
	OutputTokens        *int64     `json:"output_tokens"`
	ReasoningTokens     *int64     `json:"reasoning_tokens"`
	// MeasuredInputTokens is an optional denominator-only inclusive input total for
	// partial provider splits (e.g., Antigravity where fresh + cache_read are known
	// while cache_creation is unreported). Never fabricates fresh or cache-write lanes.
	MeasuredInputTokens *int64 `json:"measured_input_tokens,omitempty"`
}

// SpanKind classifies an execution span in the unified trace tree/waterfall.
type SpanKind string

const (
	SpanSession         SpanKind = "session"
	SpanTurn            SpanKind = "turn"
	SpanModelRound      SpanKind = "model_round"
	SpanProviderAttempt SpanKind = "provider_attempt"
	SpanThinking        SpanKind = "thinking"
	SpanToolBatch       SpanKind = "tool_batch"
	SpanToolCall        SpanKind = "tool_call"
	SpanCompaction      SpanKind = "compaction"
	SpanWait            SpanKind = "wait"
	SpanSubagent        SpanKind = "subagent"
	SpanPreparation     SpanKind = "preparation"
	SpanAuxiliaryCall   SpanKind = "auxiliary_call"
	SpanErrorEvent      SpanKind = "error_event"
)

// SpanOutcome captures the terminal or observed status of a span.
type SpanOutcome string

const (
	OutcomeSucceeded   SpanOutcome = "succeeded"
	OutcomeFailed      SpanOutcome = "failed"
	OutcomeCancelled   SpanOutcome = "cancelled"
	OutcomeInterrupted SpanOutcome = "interrupted"
	OutcomeWaiting     SpanOutcome = "waiting"
	OutcomeBlocked     SpanOutcome = "blocked"
	OutcomeRetried     SpanOutcome = "retried"
	OutcomeUnknown     SpanOutcome = "unknown"
)

// ToolCategory normalizes heterogeneous agent tool names into diagnostic buckets.
type ToolCategory string

const (
	ToolRead      ToolCategory = "read"
	ToolWriteEdit ToolCategory = "write_edit"
	ToolShell     ToolCategory = "shell"
	ToolSearch    ToolCategory = "search"
	ToolWeb       ToolCategory = "web"
	ToolSubagent  ToolCategory = "subagent"
	ToolMCP       ToolCategory = "mcp"
	ToolOther     ToolCategory = "other"
)

// SourceByteRef locates the exact raw source slice in a local log file for
// zero-bloat lazy payload inspection.
type SourceByteRef struct {
	FilePath   string `json:"file_path"`
	LineStart  int    `json:"line_start"`
	ByteOffset int64  `json:"byte_offset"`
	ByteLength int64  `json:"byte_length"`
}

// ToolSpanDetail holds normalized metadata and bounded previews for a tool_call span.
type ToolSpanDetail struct {
	ToolName          string       `json:"tool_name"`
	ToolCategory      ToolCategory `json:"tool_category"`
	CallID            string       `json:"call_id,omitempty"`
	TargetPath        string       `json:"target_path,omitempty"`
	TargetLineRange   *[2]int      `json:"target_line_range,omitempty"`
	CommandSignature  string       `json:"command_signature,omitempty"`
	IsVerificationCmd bool         `json:"is_verification_cmd"`
	ExitCode          *int         `json:"exit_code"`
	ArgsBytes         *int64       `json:"args_bytes"`
	OutputBytes       *int64       `json:"output_bytes"`
	// OutputEstimatedTokens is strictly byte-estimated (ceil(output_bytes / 4));
	// never sum into billed TokenLanes or cache-hit denominators.
	OutputEstimatedTokens *int64         `json:"output_estimated_tokens"`
	ArgsHash              string         `json:"args_hash,omitempty"`
	OutputHash            string         `json:"output_hash,omitempty"`
	ArgsPreview           string         `json:"args_preview,omitempty"`
	OutputPreview         string         `json:"output_preview,omitempty"`
	IsError               *bool          `json:"is_error"`
	ErrorKind             string         `json:"error_kind,omitempty"`
	SourceRef             *SourceByteRef `json:"source_ref,omitempty"`
	// ResultSourceRef optionally points to the paired tool_result record when stored
	// on a separate log line from the tool_call invocation.
	ResultSourceRef *SourceByteRef `json:"result_source_ref,omitempty"`
}

// TraceSpan represents a single hierarchical event or execution interval.
type TraceSpan struct {
	SpanID            string          `json:"span_id"`
	ParentSpanID      string          `json:"parent_span_id,omitempty"`
	DependencySpanIDs []string        `json:"dependency_span_ids,omitempty"`
	ClockDomainID     string          `json:"clock_domain_id"`
	Kind              SpanKind        `json:"kind"`
	Label             string          `json:"label"`
	RoundIndex        *int            `json:"round_index"`
	AttemptIndex      *int            `json:"attempt_index,omitempty"`
	StartOffsetMs     *int64          `json:"start_offset_ms"`
	EndOffsetMs       *int64          `json:"end_offset_ms"`
	DurationMs        *int64          `json:"duration_ms"`
	WallStartISO      string          `json:"wall_start_iso,omitempty"`
	Outcome           SpanOutcome     `json:"outcome"`
	Usage             *TokenLanes     `json:"usage,omitempty"`
	Tool              *ToolSpanDetail `json:"tool,omitempty"`
	TextPreview       string          `json:"text_preview,omitempty"`
	SubagentSessionID string          `json:"subagent_session_id,omitempty"`
	StartObserved     bool            `json:"start_observed"`
	TerminalObserved  bool            `json:"terminal_observed"`
	Conflicted        bool            `json:"conflicted,omitempty"`
	SourceRef         *SourceByteRef  `json:"source_ref,omitempty"`
}

// TraceRound represents one model invocation round plotted on the Context ECG.
type TraceRound struct {
	RoundIndex               int                   `json:"round_index"`
	TurnID                   string                `json:"turn_id,omitempty"`
	ClockDomainID            string                `json:"clock_domain_id"`
	SpanID                   string                `json:"span_id"`
	Model                    string                `json:"model,omitempty"`
	StartOffsetMs            *int64                `json:"start_offset_ms"`
	DurationMs               *int64                `json:"duration_ms"`
	WallStartISO             string                `json:"wall_start_iso,omitempty"`
	Usage                    TokenLanes            `json:"usage"`
	ContextOccupancyTokens   *int64                `json:"context_occupancy_tokens"`
	ContextOccupancyBasis    ContextOccupancyBasis `json:"context_occupancy_basis"`
	ContextWindowLimitTokens *int64                `json:"context_window_limit_tokens"`
	CacheHitRate             *float64              `json:"cache_hit_rate"`
	ContextDeltaTokens       *int64                `json:"context_delta_tokens"`
	PrecedingToolOutputBytes int64                 `json:"preceding_tool_output_bytes"`
	ToolCallSpanIDs          []string              `json:"tool_call_span_ids,omitempty"`
	HadRetry                 bool                  `json:"had_retry"`
	CompactionMarkerID       string                `json:"compaction_marker_id,omitempty"`
	CacheBreakMarkerID       string                `json:"cache_break_marker_id,omitempty"`
}

// CompactionSource distinguishes explicit log markers from inferred context cliffs.
type CompactionSource string

const (
	CompactionNative   CompactionSource = "native"
	CompactionInferred CompactionSource = "inferred"
)

// Confidence expresses certainty for compaction markers.
type Confidence string

const (
	ConfidenceExact  Confidence = "exact"
	ConfidenceHigh   Confidence = "high"
	ConfidenceMedium Confidence = "medium"
)

// CompactionMarker marks a context compaction or checkpoint fold event on the ECG.
type CompactionMarker struct {
	ID              string           `json:"id"`
	RoundIndex      int              `json:"round_index"`
	ClockDomainID   string           `json:"clock_domain_id,omitempty"`
	SpanID          string           `json:"span_id,omitempty"`
	Source          CompactionSource `json:"source"`
	Confidence      Confidence       `json:"confidence"`
	BeforeTokens    *int64           `json:"before_tokens"`
	AfterTokens     *int64           `json:"after_tokens"`
	DropTokens      *int64           `json:"drop_tokens"`
	DropRatio       *float64         `json:"drop_ratio"`
	TriggerReason   string           `json:"trigger_reason,omitempty"`
	EvidenceSpanIDs []string         `json:"evidence_span_ids,omitempty"`
}

// CacheBreakCause attributes a sharp prompt-cache drop using deterministic priority.
type CacheBreakCause string

const (
	CacheBreakCompaction           CacheBreakCause = "compaction"
	CacheBreakModelSwitch          CacheBreakCause = "model_switch"
	CacheBreakIdleTTLGap           CacheBreakCause = "idle_ttl_gap"
	CacheBreakSessionRestart       CacheBreakCause = "session_restart"
	CacheBreakToolOrPromptMutation CacheBreakCause = "tool_or_prompt_mutation_unverified"
)

// CacheBreakMarker marks a sharp drop in prompt-cache read tokens with replacement guard.
type CacheBreakMarker struct {
	ID                        string          `json:"id"`
	RoundIndex                int             `json:"round_index"`
	ClockDomainID             string          `json:"clock_domain_id,omitempty"`
	SpanID                    string          `json:"span_id"`
	PrevRoundIndex            int             `json:"prev_round_index"`
	PrevCacheReadTokens       int64           `json:"prev_cache_read_tokens"`
	CurrCacheReadTokens       int64           `json:"curr_cache_read_tokens"`
	PrevCacheHitRate          *float64        `json:"prev_cache_hit_rate"`
	CurrCacheHitRate          *float64        `json:"curr_cache_hit_rate"`
	DropTokens                int64           `json:"drop_tokens"`
	DropRatio                 float64         `json:"drop_ratio"`
	UncachedReplacementTokens *int64          `json:"uncached_replacement_tokens"`
	AttributedCause           CacheBreakCause `json:"attributed_cause"`
	IdleGapMs                 *int64          `json:"idle_gap_ms"`
	EvidenceSpanIDs           []string        `json:"evidence_span_ids,omitempty"`
}

// DiagnosticRuleID identifies one deterministic diagnostic detector.
type DiagnosticRuleID string

const (
	RuleCompactionThrashing         DiagnosticRuleID = "compaction_thrashing"
	RuleCacheBreakCascade           DiagnosticRuleID = "cache_break_cascade"
	RuleLargeToolOutputAssassin     DiagnosticRuleID = "large_tool_output_assassin"
	RuleDuplicateFileRead           DiagnosticRuleID = "duplicate_file_read"
	RulePostCompactionAmnesiaReread DiagnosticRuleID = "post_compaction_amnesia_reread"
	RuleRepeatedIdenticalCommand    DiagnosticRuleID = "repeated_identical_command"
	RulePatchSpiral                 DiagnosticRuleID = "patch_spiral"
	RuleRetryStorm                  DiagnosticRuleID = "retry_storm"
)

// AllDiagnosticRules returns the canonical ordered list of diagnostic rules.
func AllDiagnosticRules() []DiagnosticRuleID {
	return []DiagnosticRuleID{
		RuleCompactionThrashing,
		RuleCacheBreakCascade,
		RuleLargeToolOutputAssassin,
		RuleDuplicateFileRead,
		RulePostCompactionAmnesiaReread,
		RuleRepeatedIdenticalCommand,
		RulePatchSpiral,
		RuleRetryStorm,
	}
}

// Severity ranks diagnostic findings.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// WasteBasis indicates whether estimated waste comes from provider metrics or byte heuristics.
type WasteBasis string

const (
	WasteProviderMeasured WasteBasis = "provider_measured"
	WasteByteEstimated    WasteBasis = "byte_estimated"
)

// WasteEstimate quantifies tokens, bytes, or duration wasted by a finding.
type WasteEstimate struct {
	Basis        WasteBasis `json:"basis"`
	WastedTokens *int64     `json:"wasted_tokens"`
	WastedBytes  *int64     `json:"wasted_bytes"`
	WastedMs     *int64     `json:"wasted_ms"`
}

// DiagnosticFinding represents one actionable finding emitted by the rule engine.
type DiagnosticFinding struct {
	ID                   string           `json:"id"`
	RuleID               DiagnosticRuleID `json:"rule_id"`
	Severity             Severity         `json:"severity"`
	Title                string           `json:"title"`
	Summary              string           `json:"summary"`
	Metrics              map[string]any   `json:"metrics,omitempty"`
	EvidenceRoundIndices []int            `json:"evidence_round_indices,omitempty"`
	EvidenceSpanIDs      []string         `json:"evidence_span_ids,omitempty"`
	WasteEstimate        *WasteEstimate   `json:"waste_estimate,omitempty"`
	RemediationHint      string           `json:"remediation_hint"`
}

// RuleStatus records whether a diagnostic rule had sufficient telemetry to execute.
type RuleStatus string

const (
	RuleStatusRan                RuleStatus = "ran"
	RuleStatusSkippedCoverageGap RuleStatus = "skipped_coverage_gap"
	RuleStatusPartialCoverage    RuleStatus = "partial_coverage"
)

// RuleEvaluationStatus explains per-rule execution coverage so skipped rules are
// never confused with zero findings.
type RuleEvaluationStatus struct {
	RuleID       DiagnosticRuleID  `json:"rule_id"`
	Status       RuleStatus        `json:"status"`
	MissingGaps  []CoverageGapCode `json:"missing_gaps,omitempty"`
	FindingCount int               `json:"finding_count"`
}

// LaneSubtotal rolls up a single disjoint token lane with explicit lower-bound honesty.
type LaneSubtotal struct {
	Sum          *int64 `json:"sum"`
	Reported     int    `json:"reported"`
	Observed     int    `json:"observed"`
	IsLowerBound bool   `json:"is_lower_bound"`
}

// BilledUsageTotals aggregates the five strictly disjoint billed token lanes.
type BilledUsageTotals struct {
	FreshInput    LaneSubtotal `json:"fresh_input"`
	CacheRead     LaneSubtotal `json:"cache_read"`
	CacheCreation LaneSubtotal `json:"cache_creation"`
	Output        LaneSubtotal `json:"output"`
	Reasoning     LaneSubtotal `json:"reasoning"`
}

// ClockDomainKind classifies an independent monotonic/wall clock timeline.
type ClockDomainKind string

const (
	ClockDomainRoot           ClockDomainKind = "root"
	ClockDomainSubagent       ClockDomainKind = "subagent"
	ClockDomainRestartedEpoch ClockDomainKind = "restarted_epoch"
)

// ClockDomain bounds spans sharing a mutually comparable clock origin.
type ClockDomain struct {
	ClockDomainID      string          `json:"clock_domain_id"`
	Kind               ClockDomainKind `json:"kind"`
	Label              string          `json:"label"`
	OriginWallISO      string          `json:"origin_wall_iso,omitempty"`
	ExtentMs           *int64          `json:"extent_ms"`
	ParentAnchorSpanID string          `json:"parent_anchor_span_id,omitempty"`
}

// IntegrityLevel summarizes structural log soundness.
type IntegrityLevel string

const (
	IntegrityConsistent IntegrityLevel = "consistent"
	IntegrityDegraded   IntegrityLevel = "degraded"
	IntegrityUnknown    IntegrityLevel = "unknown"
)

// HeadlineHealth summarizes the highest diagnostic severity for sidebar badges.
type HeadlineHealth string

const (
	HealthHealthy  HeadlineHealth = "healthy"
	HealthWarning  HeadlineHealth = "warning"
	HealthCritical HeadlineHealth = "critical"
	HealthUnknown  HeadlineHealth = "unknown"
)

// IntegrityIssueCode enumerates structural log defects distinct from CoverageGaps.
type IntegrityIssueCode string

const (
	IntegrityMalformedLine          IntegrityIssueCode = "malformed_line"
	IntegrityConflictingFact        IntegrityIssueCode = "conflicting_fact"
	IntegrityMissingParent          IntegrityIssueCode = "missing_parent"
	IntegrityParentCycle            IntegrityIssueCode = "parent_cycle"
	IntegrityDependencyCycle        IntegrityIssueCode = "dependency_cycle"
	IntegrityUnresolvedTerminalSpan IntegrityIssueCode = "unresolved_terminal_span"
	IntegrityNegativeDuration       IntegrityIssueCode = "negative_duration"
)

// IntegrityIssue records a structural defect encountered while parsing a session.
type IntegrityIssue struct {
	Code   IntegrityIssueCode `json:"code"`
	SpanID string             `json:"span_id,omitempty"`
	Detail string             `json:"detail"`
}

// SessionTotals holds precomputed session-wide epistemic KPI rollups.
type SessionTotals struct {
	BilledUsage          BilledUsageTotals     `json:"billed_usage"`
	OverallCacheHitRate  *float64              `json:"overall_cache_hit_rate"`
	PeakContextTokens    *int64                `json:"peak_context_tokens"`
	PeakContextBasis     ContextOccupancyBasis `json:"peak_context_basis,omitempty"`
	SummedWorkMs         *int64                `json:"summed_work_ms"`
	PeakOverlapPerDomain map[string]*int       `json:"peak_overlap_per_domain,omitempty"`
	TotalToolOutputBytes int64                 `json:"total_tool_output_bytes"`
}

// SourceFormat identifies the primary on-disk storage layout of a session.
type SourceFormat string

const (
	FormatJSONL    SourceFormat = "jsonl"
	FormatJSONLZst SourceFormat = "jsonl_zst"
	FormatSQLite   SourceFormat = "sqlite"
	FormatJSONPair SourceFormat = "json_pair"
	FormatDir      SourceFormat = "directory"
)

// TraceSessionSummary is the lightweight metadata row produced by fast discovery
// for the Session Explorer and two-tier (mtime, size) index cache.
type TraceSessionSummary struct {
	ID              string         `json:"id"`
	Agent           AgentKind      `json:"agent"`
	NativeSessionID string         `json:"native_session_id"`
	Title           string         `json:"title,omitempty"`
	CWD             string         `json:"cwd,omitempty"`
	Models          []string       `json:"models,omitempty"`
	SourcePath      string         `json:"source_path"`
	SourceFormat    SourceFormat   `json:"source_format"`
	SourceSizeBytes int64          `json:"source_size_bytes"`
	SourceMtimeUnix int64          `json:"source_mtime_unix,omitempty"`
	StartedAtISO    string         `json:"started_at_iso,omitempty"`
	UpdatedAtISO    string         `json:"updated_at_iso,omitempty"`
	WallDurationMs  *int64         `json:"wall_duration_ms"`
	IsLiveCandidate bool           `json:"is_live_candidate"`
	RoundCount      *int           `json:"round_count"`
	ToolCallCount   *int           `json:"tool_call_count"`
	Integrity       IntegrityLevel `json:"integrity"`
	HeadlineHealth  HeadlineHealth `json:"headline_health"`
	ParentSessionID string         `json:"parent_session_id,omitempty"`
}

// TraceSession is the complete parsed and analyzed diagnostic session record.
type TraceSession struct {
	TraceSessionSummary
	IRVersion          int                    `json:"ir_version"`
	ClockDomains       []ClockDomain          `json:"clock_domains"`
	Rounds             []TraceRound           `json:"rounds"`
	Spans              []TraceSpan            `json:"spans"`
	Compactions        []CompactionMarker     `json:"compactions"`
	CacheBreaks        []CacheBreakMarker     `json:"cache_breaks"`
	Findings           []DiagnosticFinding    `json:"findings"`
	RuleStatuses       []RuleEvaluationStatus `json:"rule_statuses"`
	CoverageGaps       []CoverageGap          `json:"coverage_gaps"`
	IntegrityIssues    []IntegrityIssue       `json:"integrity_issues"`
	SubagentSessionIDs []string               `json:"subagent_session_ids,omitempty"`
	Totals             SessionTotals          `json:"totals"`
	Redacted           bool                   `json:"redacted"`
	RedactionCounts    map[string]int         `json:"redaction_counts,omitempty"`
}

// Comparability labels whether a cross-session delta is exact, lower-bounded,
// or incomparable due to missing telemetry on either side.
type Comparability string

const (
	ComparabilityExact           Comparability = "exact"
	ComparabilityLowerBound      Comparability = "lower_bound"
	ComparabilityIncomparableGap Comparability = "incomparable_gap"
)

// DiffMetricRow compares one KPI metric across baseline session A and target session B.
type DiffMetricRow struct {
	Key           string        `json:"key"`
	Label         string        `json:"label"`
	Unit          string        `json:"unit,omitempty"`
	ValueA        *float64      `json:"value_a"`
	ValueB        *float64      `json:"value_b"`
	Delta         *float64      `json:"delta"`
	DeltaPct      *float64      `json:"delta_pct"`
	Comparability Comparability `json:"comparability"`
	NoteA         string        `json:"note_a,omitempty"`
	NoteB         string        `json:"note_b,omitempty"`
	HigherIsWorse bool          `json:"higher_is_worse"`
}

// DiffECGPoint aligns context occupancy from sessions A and B for overlaid ECG charts.
type DiffECGPoint struct {
	ProgressPct float64               `json:"progress_pct"`
	RoundIndexA *int                  `json:"round_index_a"`
	RoundIndexB *int                  `json:"round_index_b"`
	OccupancyA  *int64                `json:"occupancy_a"`
	OccupancyB  *int64                `json:"occupancy_b"`
	BasisA      ContextOccupancyBasis `json:"basis_a"`
	BasisB      ContextOccupancyBasis `json:"basis_b"`
}

// DiffToolCategoryDelta compares tool call counts, output bytes, and errors per category.
type DiffToolCategoryDelta struct {
	Category   ToolCategory `json:"category"`
	CallsA     int          `json:"calls_a"`
	CallsB     int          `json:"calls_b"`
	DeltaCalls int          `json:"delta_calls"`
	BytesA     int64        `json:"bytes_a"`
	BytesB     int64        `json:"bytes_b"`
	DeltaBytes int64        `json:"delta_bytes"`
	ErrorsA    int          `json:"errors_a"`
	ErrorsB    int          `json:"errors_b"`
}

// DiffFileTouch summarizes file read/edit overlap across two compared sessions.
type DiffFileTouch struct {
	Path       string `json:"path"`
	ReadsA     int    `json:"reads_a"`
	EditsA     int    `json:"edits_a"`
	ReadBytesA int64  `json:"read_bytes_a"`
	ReadsB     int    `json:"reads_b"`
	EditsB     int    `json:"edits_b"`
	ReadBytesB int64  `json:"read_bytes_b"`
	InBoth     bool   `json:"in_both"`
}

// SessionDiffReport is the full cross-session / cross-agent comparison payload.
type SessionDiffReport struct {
	SessionA           TraceSessionSummary     `json:"session_a"`
	SessionB           TraceSessionSummary     `json:"session_b"`
	Metrics            []DiffMetricRow         `json:"metrics"`
	ECGNormalized      []DiffECGPoint          `json:"ecg_normalized"`
	ECGByRound         []DiffECGPoint          `json:"ecg_by_round"`
	ToolCategoryDeltas []DiffToolCategoryDelta `json:"tool_category_deltas"`
	FileTouches        []DiffFileTouch         `json:"file_touches"`
	SharedCoverageGaps []CoverageGapCode       `json:"shared_coverage_gaps,omitempty"`
	OnlyAGaps          []CoverageGapCode       `json:"only_a_gaps,omitempty"`
	OnlyBGaps          []CoverageGapCode       `json:"only_b_gaps,omitempty"`
}

// IntPtr returns a pointer to v.
func IntPtr(v int) *int { return &v }

// Int64Ptr returns a pointer to v.
func Int64Ptr(v int64) *int64 { return &v }

// Float64Ptr returns a pointer to v.
func Float64Ptr(v float64) *float64 { return &v }

// BoolPtr returns a pointer to v.
func BoolPtr(v bool) *bool { return &v }

// StringPtr returns a pointer to v.
func StringPtr(v string) *string { return &v }
