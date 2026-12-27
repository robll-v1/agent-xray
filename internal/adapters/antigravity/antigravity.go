// Package antigravity implements the strictly read-only Agent X-Ray adapter for Antigravity.
package antigravity

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

// Adapter discovers and parses Antigravity local transcript logs and read-only summary DBs.
type Adapter struct{}

// New returns a new read-only Antigravity adapter.
func New() adapters.Adapter {
	return &Adapter{}
}

// Kind returns ir.AgentAntigravity.
func (a *Adapter) Kind() ir.AgentKind {
	return ir.AgentAntigravity
}

// DefaultRoots returns the default Antigravity data directory under homeDir.
func (a *Adapter) DefaultRoots(homeDir string) []string {
	if strings.TrimSpace(homeDir) == "" {
		return nil
	}
	return []string{filepath.Join(homeDir, ".gemini", "antigravity")}
}

type summaryDBRow struct {
	ConversationID       string
	Title                string
	WorkspaceURIs        string
	ParentConversationID string
	NestingDepth         int
	AgentName            string
	Status               string
	LastModifiedTime     string
	NotFullyIdle         bool
}

func loadConversationSummaries(dbPath string) map[string]summaryDBRow {
	out := make(map[string]summaryDBRow)
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return out
	}
	defer db.Close()

	cols, err := sqliteTableColumns(db, "conversation_summaries")
	if err != nil || !cols["conversation_id"] {
		return out
	}

	selCol := func(name, fallback string) string {
		if cols[name] {
			return name
		}
		return fallback
	}
	query := fmt.Sprintf(
		"SELECT conversation_id, %s, %s, %s, %s, %s, %s, %s, %s FROM conversation_summaries",
		selCol("title", "''"),
		selCol("workspace_uris", "''"),
		selCol("parent_conversation_id", "''"),
		selCol("nesting_depth", "0"),
		selCol("agent_name", "''"),
		selCol("status", "''"),
		selCol("last_modified_time", "''"),
		selCol("not_fully_idle", "0"),
	)

	rows, err := db.Query(query)
	if err != nil {
		return out
	}
	defer rows.Close()

	for rows.Next() {
		var (
			convID, title, wsURIs, parentID, agentName, status, lastMod sql.NullString
			nestingDepth                                                sql.NullInt64
			notIdle                                                     sql.NullInt64
		)
		if err := rows.Scan(&convID, &title, &wsURIs, &parentID, &nestingDepth, &agentName, &status, &lastMod, &notIdle); err != nil {
			continue
		}
		cid := strings.TrimSpace(convID.String)
		if cid == "" {
			continue
		}
		out[cid] = summaryDBRow{
			ConversationID:       cid,
			Title:                strings.TrimSpace(title.String),
			WorkspaceURIs:        strings.TrimSpace(wsURIs.String),
			ParentConversationID: strings.TrimSpace(parentID.String),
			NestingDepth:         int(nestingDepth.Int64),
			AgentName:            strings.TrimSpace(agentName.String),
			Status:               strings.TrimSpace(status.String),
			LastModifiedTime:     strings.TrimSpace(lastMod.String),
			NotFullyIdle:         notIdle.Int64 != 0,
		}
	}
	return out
}

// Discover scans <root>/brain/*/.system_generated/logs/{transcript_full.jsonl,transcript.jsonl},
// preferring transcript_full.jsonl for exact byte counts, and enriches metadata via read-only
// query against <root>/conversation_summaries.db when present.
func (a *Adapter) Discover(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
	seenConv := make(map[string]struct{})
	var summaries []ir.TraceSessionSummary

	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if strings.HasSuffix(root, ".jsonl") {
				convID := deriveConvIDFromPath(root)
				if sum, ok := a.discoverTranscript(root, convID, info, nil, opts); ok {
					summaries = append(summaries, sum)
				}
			}
			continue
		}

		dbRows := loadConversationSummaries(filepath.Join(root, "conversation_summaries.db"))

		brainDir := filepath.Join(root, "brain")
		if fi, err := os.Stat(brainDir); err != nil || !fi.IsDir() {
			// Also allow root itself to be a brain/ dir containing <conv_uuid>/.system_generated/logs.
			brainDir = root
		}

		entries, err := os.ReadDir(brainDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			convID := e.Name()
			if _, dup := seenConv[convID]; dup {
				continue
			}
			logsDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
			transcriptPath := filepath.Join(logsDir, "transcript_full.jsonl")
			fi, statErr := os.Stat(transcriptPath)
			if statErr != nil || fi.IsDir() {
				transcriptPath = filepath.Join(logsDir, "transcript.jsonl")
				fi, statErr = os.Stat(transcriptPath)
				if statErr != nil || fi.IsDir() {
					continue
				}
			}

			var dbMeta *summaryDBRow
			if row, ok := dbRows[convID]; ok {
				r := row
				dbMeta = &r
			}
			if sum, ok := a.discoverTranscript(transcriptPath, convID, fi, dbMeta, opts); ok {
				seenConv[convID] = struct{}{}
				summaries = append(summaries, sum)
			}
		}
	}

	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].SourceMtimeUnix != summaries[j].SourceMtimeUnix {
			return summaries[i].SourceMtimeUnix > summaries[j].SourceMtimeUnix
		}
		return summaries[i].ID < summaries[j].ID
	})
	return summaries, nil
}

func deriveConvIDFromPath(path string) string {
	clean := filepath.Clean(path)
	parts := strings.Split(filepath.ToSlash(clean), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == ".system_generated" && i > 0 {
			return parts[i-1]
		}
	}
	return strings.TrimSuffix(filepath.Base(clean), ".jsonl")
}

type transcriptHeaderLine struct {
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Model     string `json:"model"`
	Content   string `json:"content"`
}

func (a *Adapter) discoverTranscript(
	path string,
	convID string,
	fi os.FileInfo,
	dbMeta *summaryDBRow,
	opts adapters.ParseOptions,
) (ir.TraceSessionSummary, bool) {
	var title, cwd, parentID, startedISO, updatedISO string
	var models []string
	isLive := false

	if dbMeta != nil {
		if dbMeta.Title != "" {
			title = makeTitle(dbMeta.Title, opts, nil)
		}
		if dbMeta.WorkspaceURIs != "" {
			cwd = parseWorkspaceURIs(dbMeta.WorkspaceURIs)
		}
		if dbMeta.ParentConversationID != "" {
			parentID = "antigravity:" + dbMeta.ParentConversationID
		}
		if dbMeta.LastModifiedTime != "" {
			if t, ok := parseTimestamp(dbMeta.LastModifiedTime); ok {
				updatedISO = t.Format(time.RFC3339Nano)
			}
		}
		if dbMeta.NotFullyIdle || strings.EqualFold(dbMeta.Status, "RUNNING") {
			isLive = true
		}
	}

	reachedEOF := false
	lastHeaderTS := ""
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		reader := bufio.NewReaderSize(f, 8*1024)
		const maxLines = 16
		var scanBytes int64
		const maxScanBytes = 64 * 1024
		for i := 0; i < maxLines && scanBytes < maxScanBytes; i++ {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				scanBytes += int64(len(line))
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					var hdr transcriptHeaderLine
					if json.Unmarshal(trimmed, &hdr) == nil {
						if hdr.CreatedAt != "" {
							if startedISO == "" {
								startedISO = hdr.CreatedAt
							}
							lastHeaderTS = hdr.CreatedAt
						}
						if hdr.Model != "" {
							models = appendUniqueString(models, hdr.Model)
						}
						if title == "" && hdr.Type == "USER_INPUT" && strings.TrimSpace(hdr.Content) != "" {
							title = makeTitle(hdr.Content, opts, nil)
						}
						if startedISO != "" && title != "" && len(models) > 0 {
							break
						}
					}
				}
			}
			if readErr == io.EOF {
				reachedEOF = true
				break
			}
			if readErr != nil {
				break
			}
		}
	} else {
		return ir.TraceSessionSummary{}, false
	}

	mtime := fi.ModTime().UTC()
	if updatedISO == "" {
		if reachedEOF && lastHeaderTS != "" {
			updatedISO = lastHeaderTS
		} else if t0, ok0 := parseTimestamp(startedISO); ok0 && mtime.Before(t0) {
			if lastHeaderTS != "" {
				updatedISO = lastHeaderTS
			} else {
				updatedISO = startedISO
			}
		} else {
			updatedISO = mtime.Format(time.RFC3339)
		}
	}
	if startedISO == "" {
		startedISO = updatedISO
	}
	if updatedISO == "" {
		updatedISO = startedISO
	}
	if time.Since(mtime) < 5*time.Minute {
		isLive = true
	}

	var wallDur *int64
	if t0, ok0 := parseTimestamp(startedISO); ok0 {
		if t1, ok1 := parseTimestamp(updatedISO); ok1 && !t1.Before(t0) {
			d := t1.Sub(t0).Milliseconds()
			wallDur = &d
		}
	}

	return ir.TraceSessionSummary{
		ID:              "antigravity:" + convID,
		Agent:           ir.AgentAntigravity,
		NativeSessionID: convID,
		Title:           title,
		CWD:             cwd,
		Models:          models,
		SourcePath:      path,
		SourceFormat:    ir.FormatJSONL,
		SourceSizeBytes: fi.Size(),
		SourceMtimeUnix: mtime.Unix(),
		StartedAtISO:    startedISO,
		UpdatedAtISO:    updatedISO,
		WallDurationMs:  wallDur,
		IsLiveCandidate: isLive,
		Integrity:       ir.IntegrityUnknown,
		HeadlineHealth:  ir.HealthUnknown,
		ParentSessionID: parentID,
	}, true
}

// --- Full Parse types ---

type transcriptLine struct {
	StepIndex       int                 `json:"step_index"`
	Source          string              `json:"source"`
	Type            string              `json:"type"`
	Status          string              `json:"status"`
	CreatedAt       string              `json:"created_at"`
	Model           string              `json:"model"`
	InputTokens     *int64              `json:"input_tokens"`
	CacheReadTokens *int64              `json:"cache_read_tokens"`
	OutputTokens    *int64              `json:"output_tokens"`
	Content         string              `json:"content"`
	Thinking        string              `json:"thinking"`
	Error           string              `json:"error"`
	ErrorCode       json.RawMessage     `json:"error_code"`
	ExitCode        *int                `json:"exit_code"`
	TruncatedFields []string            `json:"truncated_fields"`
	ToolCalls       []agToolCallRequest `json:"tool_calls"`
}

type agToolCallRequest struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type pendingAGTool struct {
	spanIdx     int
	batchSize   int
	plannerTime time.Time
	hasPlanTime bool
}

// normalizeAntigravityExclusive converts Antigravity's exclusive input_tokens + cache_read_tokens
// into IR TokenLanes with Basis=UsageProviderPartial, MeasuredInputTokens = input + cache_read,
// CacheCreationTokens = nil, ReasoningTokens = nil.
func normalizeAntigravityExclusive(inputTok, cacheReadTok, outputTok *int64) (ir.TokenLanes, *int64, ir.ContextOccupancyBasis, bool) {
	for _, p := range []*int64{inputTok, cacheReadTok, outputTok} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, true
		}
	}
	if inputTok == nil && cacheReadTok == nil && outputTok == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, false
	}

	var measuredIn *int64
	var occ *int64
	occBasis := ir.OccupancyUnavailable
	if inputTok != nil && cacheReadTok != nil {
		sum := *inputTok + *cacheReadTok
		measuredIn = &sum
		occCopy := sum
		occ = &occCopy
		occBasis = ir.OccupancyProviderMeasured
	} else if inputTok != nil {
		sum := *inputTok
		measuredIn = &sum
		occCopy := sum
		occ = &occCopy
		occBasis = ir.OccupancyProviderMeasured
	}

	return ir.TokenLanes{
		Basis:               ir.UsageProviderPartial,
		FreshInputTokens:    copyInt64Ptr(inputTok),
		CacheReadTokens:     copyInt64Ptr(cacheReadTok),
		CacheCreationTokens: nil,
		OutputTokens:        copyInt64Ptr(outputTok),
		ReasoningTokens:     nil,
		MeasuredInputTokens: measuredIn,
	}, occ, occBasis, false
}

// Parse performs a full streaming read-only parse of an Antigravity transcript JSONL file
// and optionally enriches metadata/children from sibling conversation_summaries.db.
func (a *Adapter) Parse(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	transcriptPath := summary.SourcePath
	if strings.TrimSpace(transcriptPath) == "" {
		return nil, fmt.Errorf("antigravity: empty source path")
	}
	fi, err := os.Stat(transcriptPath)
	if err != nil {
		return nil, fmt.Errorf("antigravity: stat %q: %w", transcriptPath, err)
	}

	convID := summary.NativeSessionID
	if convID == "" {
		convID = deriveConvIDFromPath(transcriptPath)
	}
	sessID := summary.ID
	if sessID == "" {
		sessID = "antigravity:" + convID
	}

	redactCounts := make(map[string]int)
	title := makeTitle(summary.Title, opts, nil)
	cwd := summary.CWD
	parentSessionID := summary.ParentSessionID
	var subagentIDs []string
	var models []string
	for _, m := range summary.Models {
		models = appendUniqueString(models, m)
	}

	// Enrich from sibling conversation_summaries.db if present.
	enrichFromSiblingSummaryDB(transcriptPath, convID, opts, &title, &cwd, &parentSessionID, &subagentIDs, redactCounts)

	f, err := os.Open(transcriptPath)
	if err != nil {
		return nil, fmt.Errorf("antigravity: open %q: %w", transcriptPath, err)
	}
	defer f.Close()

	var (
		originTime      time.Time
		hasOrigin       bool
		lastTime        time.Time
		hasLastTime     bool
		spans           []ir.TraceSpan
		rounds          []ir.TraceRound
		compactions     []ir.CompactionMarker
		gaps            []ir.CoverageGap
		seenGaps        = make(map[string]struct{})
		integrityIssues []ir.IntegrityIssue

		currentTurnSpanID   string
		currentTurnSpanIdx  = -1
		currentTurnStart    time.Time
		hasCurrentTurnStart bool
		currentTurnNum      int
		toolCallCount       int
		spanSeq             int
		compactionSeq       int
		pendingTools        []pendingAGTool
		pendingToolOutByte  int64
		sawTruncated        bool
		sawUnmeasuredDur    bool
	)

	nextSpanID := func(prefix string) string {
		spanSeq++
		return fmt.Sprintf("ag-%s-%d", prefix, spanSeq)
	}
	recordTime := func(t time.Time) {
		if !hasOrigin || t.Before(originTime) {
			originTime = t
			hasOrigin = true
		}
		if !hasLastTime || t.After(lastTime) {
			lastTime = t
			hasLastTime = true
		}
	}
	offsetMs := func(t time.Time, ok bool) *int64 {
		if !ok || !hasOrigin {
			return nil
		}
		v := t.Sub(originTime).Milliseconds()
		return &v
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	var byteOffset int64
	lineNum := 0

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineNum++
			rawLen := int64(len(lineBytes))
			trimmed := bytes.TrimRight(lineBytes, "\r\n")
			ref := &ir.SourceByteRef{
				FilePath:   transcriptPath,
				LineStart:  lineNum,
				ByteOffset: byteOffset,
				ByteLength: int64(len(trimmed)),
			}
			byteOffset += rawLen

			if len(bytes.TrimSpace(trimmed)) > 0 {
				var ev transcriptLine
				if uErr := json.Unmarshal(trimmed, &ev); uErr != nil {
					integrityIssues = append(integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityMalformedLine,
						Detail: fmt.Sprintf("transcript line %d: %v", lineNum, uErr),
					})
				} else {
					if len(ev.TruncatedFields) > 0 {
						sawTruncated = true
					}
					evTime, evTimeOK := parseTimestamp(ev.CreatedAt)
					if evTimeOK {
						recordTime(evTime)
					}

					extendCurrentTurn := func() {
						if evTimeOK && currentTurnSpanIdx >= 0 && currentTurnSpanIdx < len(spans) {
							endOff := offsetMs(evTime, true)
							if endOff != nil && (spans[currentTurnSpanIdx].EndOffsetMs == nil || *endOff > *spans[currentTurnSpanIdx].EndOffsetMs) {
								spans[currentTurnSpanIdx].EndOffsetMs = endOff
							}
							if hasCurrentTurnStart {
								d := evTime.Sub(currentTurnStart).Milliseconds()
								if d > 0 && (spans[currentTurnSpanIdx].DurationMs == nil || d > *spans[currentTurnSpanIdx].DurationMs) {
									spans[currentTurnSpanIdx].DurationMs = &d
								}
							}
						}
					}

					switch ev.Type {
					case "USER_INPUT", "SYSTEM_MESSAGE":
						currentTurnNum++
						tSpanID := nextSpanID("turn")
						currentTurnSpanID = tSpanID
						if ev.Type == "USER_INPUT" && title == "" && strings.TrimSpace(ev.Content) != "" {
							title = makeTitle(ev.Content, opts, redactCounts)
						}
						tOff := offsetMs(evTime, evTimeOK)
						label := fmt.Sprintf("Turn %d (%s)", currentTurnNum, ev.Type)
						spans = append(spans, ir.TraceSpan{
							SpanID:           tSpanID,
							ClockDomainID:    "root",
							Kind:             ir.SpanTurn,
							Label:            label,
							StartOffsetMs:    tOff,
							WallStartISO:     ev.CreatedAt,
							Outcome:          mapAGStatus(ev.Status),
							TextPreview:      makePreview(ev.Content, opts, redactCounts),
							StartObserved:    tOff != nil,
							TerminalObserved: true,
							SourceRef:        ref,
						})
						currentTurnSpanIdx = len(spans) - 1
						currentTurnStart = evTime
						hasCurrentTurnStart = evTimeOK
						// Clear any stale unmatched tool queue across user turns.
						pendingTools = nil

					case "PLANNER_RESPONSE":
						extendCurrentTurn()
						// New planner response starts a fresh tool pairing batch.
						pendingTools = nil
						if ev.Model != "" {
							models = appendUniqueString(models, ev.Model)
						}
						roundIdx := len(rounds)
						rSpanID := nextSpanID("round")

						lanes, occ, occBasis, conflicted := normalizeAntigravityExclusive(ev.InputTokens, ev.CacheReadTokens, ev.OutputTokens)
						if conflicted {
							integrityIssues = append(integrityIssues, ir.IntegrityIssue{
								Code:   ir.IntegrityConflictingFact,
								SpanID: rSpanID,
								Detail: fmt.Sprintf("negative token counter on PLANNER_RESPONSE line %d", lineNum),
							})
						}

						rOff := offsetMs(evTime, evTimeOK)
						outcome := mapAGStatus(ev.Status)
						if ev.Error != "" && outcome == ir.OutcomeSucceeded {
							outcome = ir.OutcomeFailed
						}
						roundLabel := fmt.Sprintf("Round %d", roundIdx+1)
						if ev.Model != "" {
							roundLabel = fmt.Sprintf("Round %d (%s)", roundIdx+1, ev.Model)
						}

						spans = append(spans, ir.TraceSpan{
							SpanID:           rSpanID,
							ParentSpanID:     currentTurnSpanID,
							ClockDomainID:    "root",
							Kind:             ir.SpanModelRound,
							Label:            roundLabel,
							RoundIndex:       ir.IntPtr(roundIdx),
							StartOffsetMs:    rOff,
							EndOffsetMs:      nil,
							DurationMs:       nil, // 1s timestamps: no exact round duration
							WallStartISO:     ev.CreatedAt,
							Outcome:          outcome,
							Usage:            &lanes,
							TextPreview:      makePreview(ev.Content, opts, redactCounts),
							StartObserved:    rOff != nil,
							TerminalObserved: true,
							Conflicted:       conflicted,
							SourceRef:        ref,
						})

						if strings.TrimSpace(ev.Thinking) != "" {
							spans = append(spans, ir.TraceSpan{
								SpanID:           nextSpanID("think"),
								ParentSpanID:     rSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanThinking,
								Label:            "Thinking",
								RoundIndex:       ir.IntPtr(roundIdx),
								StartOffsetMs:    rOff,
								DurationMs:       nil,
								WallStartISO:     ev.CreatedAt,
								Outcome:          ir.OutcomeSucceeded,
								TextPreview:      makePreview(ev.Thinking, opts, redactCounts),
								StartObserved:    rOff != nil,
								TerminalObserved: true,
								SourceRef:        ref,
							})
						}

						if ev.Error != "" {
							spans = append(spans, ir.TraceSpan{
								SpanID:           nextSpanID("err"),
								ParentSpanID:     rSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanErrorEvent,
								Label:            "Planner error",
								RoundIndex:       ir.IntPtr(roundIdx),
								StartOffsetMs:    rOff,
								WallStartISO:     ev.CreatedAt,
								Outcome:          ir.OutcomeFailed,
								TextPreview:      makePreview(ev.Error, opts, redactCounts),
								StartObserved:    rOff != nil,
								TerminalObserved: true,
								SourceRef:        ref,
							})
						}

						var roundToolIDs []string
						batchSize := len(ev.ToolCalls)
						for _, tc := range ev.ToolCalls {
							toolCallCount++
							tSpanID := nextSpanID("tool")
							roundToolIDs = append(roundToolIDs, tSpanID)

							cat := classifyToolCategory(tc.Name)
							targetPath, lineRange, cmdSig, isVerify := extractToolArgsMetadata(tc.Args, cat, cwd)
							argsJSONBytes, _ := json.Marshal(tc.Args)
							argsRaw := string(argsJSONBytes)
							if argsRaw == "null" {
								argsRaw = ""
							}
							argsBytes := int64(len(argsRaw))

							label := tc.Name
							if targetPath != "" {
								label = fmt.Sprintf("%s %s", tc.Name, filepath.Base(targetPath))
							} else if cmdSig != "" {
								label = fmt.Sprintf("%s: %s", tc.Name, makePreview(cmdSig, adapters.ParseOptions{Redact: opts.Redact, MaskHomeDir: opts.MaskHomeDir, MaxPreviewRunes: 48}, redactCounts))
							}

							spans = append(spans, ir.TraceSpan{
								SpanID:           tSpanID,
								ParentSpanID:     rSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanToolCall,
								Label:            label,
								RoundIndex:       ir.IntPtr(roundIdx),
								StartOffsetMs:    rOff,
								EndOffsetMs:      nil,
								DurationMs:       nil, // Updated on paired GENERIC ONLY if single-tool delta > 0s!
								WallStartISO:     ev.CreatedAt,
								Outcome:          ir.OutcomeUnknown,
								StartObserved:    rOff != nil,
								TerminalObserved: false,
								SourceRef:        ref,
								Tool: &ir.ToolSpanDetail{
									ToolName:          tc.Name,
									ToolCategory:      cat,
									TargetPath:        targetPath,
									TargetLineRange:   lineRange,
									CommandSignature:  cmdSig,
									IsVerificationCmd: isVerify,
									ArgsBytes:         &argsBytes,
									ArgsHash:          hashPrefix16(argsRaw),
									ArgsPreview:       makePreview(argsRaw, opts, redactCounts),
									SourceRef:         ref,
								},
							})
							pendingTools = append(pendingTools, pendingAGTool{
								spanIdx:     len(spans) - 1,
								batchSize:   batchSize,
								plannerTime: evTime,
								hasPlanTime: evTimeOK,
							})
						}

						turnID := ""
						if currentTurnNum > 0 {
							turnID = fmt.Sprintf("turn-%d", currentTurnNum)
						}
						rounds = append(rounds, ir.TraceRound{
							RoundIndex:               roundIdx,
							TurnID:                   turnID,
							ClockDomainID:            "root",
							SpanID:                   rSpanID,
							Model:                    ev.Model,
							StartOffsetMs:            rOff,
							DurationMs:               nil,
							WallStartISO:             ev.CreatedAt,
							Usage:                    lanes,
							ContextOccupancyTokens:   occ,
							ContextOccupancyBasis:    occBasis,
							PrecedingToolOutputBytes: pendingToolOutByte,
							ToolCallSpanIDs:          roundToolIDs,
							HadRetry:                 outcome == ir.OutcomeFailed,
						})
						pendingToolOutByte = 0

					case "GENERIC":
						extendCurrentTurn()
						outText := ev.Content
						if outText == "" && ev.Error != "" {
							outText = ev.Error
						}
						outBytes := int64(len(outText))
						outEst := estimatedTokensFromBytes(outBytes)
						pendingToolOutByte += outBytes

						isErr := ev.Error != "" ||
							strings.EqualFold(ev.Status, "ERROR") ||
							strings.EqualFold(ev.Status, "INVALID") ||
							(ev.ExitCode != nil && *ev.ExitCode != 0)
						outcome := mapAGStatus(ev.Status)
						if isErr && outcome == ir.OutcomeSucceeded {
							outcome = ir.OutcomeFailed
						}

						if len(pendingTools) > 0 {
							pt := pendingTools[0]
							pendingTools = pendingTools[1:]
							sp := &spans[pt.spanIdx]
							sp.TerminalObserved = true
							sp.Outcome = outcome

							// 1-second timestamp precision guard:
							// - NEVER claim 0ms exact duration when delta == 0s!
							// - Parallel tool batches (batchSize > 1) share 1s timestamps and cannot be individually timed!
							if evTimeOK {
								sp.EndOffsetMs = offsetMs(evTime, true)
								if pt.hasPlanTime {
									delta := evTime.Sub(pt.plannerTime).Milliseconds()
									switch {
									case delta < 0:
										integrityIssues = append(integrityIssues, ir.IntegrityIssue{
											Code:   ir.IntegrityNegativeDuration,
											SpanID: sp.SpanID,
											Detail: fmt.Sprintf("negative tool delta %dms at step %d", delta, ev.StepIndex),
										})
										sp.DurationMs = nil
										sawUnmeasuredDur = true
									case delta == 0 || pt.batchSize > 1:
										// Indistinguishable sub-second / parallel batch duration on 1s timestamps.
										sp.DurationMs = nil
										sawUnmeasuredDur = true
									default:
										sp.DurationMs = &delta
									}
								} else {
									sawUnmeasuredDur = true
								}
							} else {
								sawUnmeasuredDur = true
							}

							if sp.Tool != nil {
								sp.Tool.ExitCode = copyIntPtr(ev.ExitCode)
								sp.Tool.OutputBytes = &outBytes
								sp.Tool.OutputEstimatedTokens = &outEst
								sp.Tool.OutputHash = hashPrefix16(outText)
								sp.Tool.OutputPreview = makePreview(outText, opts, redactCounts)
								sp.Tool.IsError = ir.BoolPtr(isErr)
								if ev.Error != "" {
									sp.Tool.ErrorKind = makePreview(ev.Error, adapters.ParseOptions{Redact: opts.Redact, MaskHomeDir: opts.MaskHomeDir, MaxPreviewRunes: 80}, redactCounts)
								}
								sp.Tool.ResultSourceRef = ref
							}
						} else {
							// Orphan GENERIC line without preceding queued tool call.
							toolCallCount++
							tSpanID := nextSpanID("tool")
							gOff := offsetMs(evTime, evTimeOK)
							var roundPtr *int
							if len(rounds) > 0 {
								roundPtr = ir.IntPtr(len(rounds) - 1)
							}
							sawUnmeasuredDur = true
							spans = append(spans, ir.TraceSpan{
								SpanID:           tSpanID,
								ParentSpanID:     currentTurnSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanToolCall,
								Label:            "generic_output",
								RoundIndex:       roundPtr,
								StartOffsetMs:    gOff,
								EndOffsetMs:      gOff,
								DurationMs:       nil,
								WallStartISO:     ev.CreatedAt,
								Outcome:          outcome,
								StartObserved:    gOff != nil,
								TerminalObserved: true,
								SourceRef:        ref,
								Tool: &ir.ToolSpanDetail{
									ToolName:              "generic_output",
									ToolCategory:          ir.ToolOther,
									ExitCode:              copyIntPtr(ev.ExitCode),
									OutputBytes:           &outBytes,
									OutputEstimatedTokens: &outEst,
									OutputHash:            hashPrefix16(outText),
									OutputPreview:         makePreview(outText, opts, redactCounts),
									IsError:               ir.BoolPtr(isErr),
									SourceRef:             ref,
									ResultSourceRef:       ref,
								},
							})
						}

					case "CHECKPOINT":
						extendCurrentTurn()
						compactionSeq++
						cSpanID := nextSpanID("checkpoint")
						cID := fmt.Sprintf("ag-comp-%d", compactionSeq)
						rIdx := len(rounds)
						if rIdx > 0 {
							rIdx = len(rounds) - 1
						}
						cOff := offsetMs(evTime, evTimeOK)
						var cUsage *ir.TokenLanes
						var beforeTok *int64
						if ev.InputTokens != nil || ev.CacheReadTokens != nil || ev.OutputTokens != nil {
							lanes, cpOcc, _, conflicted := normalizeAntigravityExclusive(ev.InputTokens, ev.CacheReadTokens, ev.OutputTokens)
							if !conflicted {
								cUsage = &lanes
								if cpOcc != nil {
									beforeTok = copyInt64Ptr(cpOcc)
								}
							}
						}
						spans = append(spans, ir.TraceSpan{
							SpanID:           cSpanID,
							ParentSpanID:     currentTurnSpanID,
							ClockDomainID:    "root",
							Kind:             ir.SpanCompaction,
							Label:            fmt.Sprintf("CHECKPOINT (step %d)", ev.StepIndex),
							RoundIndex:       ir.IntPtr(rIdx),
							StartOffsetMs:    cOff,
							EndOffsetMs:      cOff,
							DurationMs:       nil,
							WallStartISO:     ev.CreatedAt,
							Outcome:          mapAGStatus(ev.Status),
							Usage:            cUsage,
							TextPreview:      makePreview(ev.Content, opts, redactCounts),
							StartObserved:    cOff != nil,
							TerminalObserved: true,
							SourceRef:        ref,
						})
						compactions = append(compactions, ir.CompactionMarker{
							ID:            cID,
							RoundIndex:    rIdx,
							ClockDomainID: "root",
							SpanID:        cSpanID,
							Source:        ir.CompactionNative,
							Confidence:    ir.ConfidenceExact,
							BeforeTokens:  beforeTok,
							TriggerReason: "antigravity_checkpoint",
						})

					case "ERROR_MESSAGE":
						extendCurrentTurn()
						eOff := offsetMs(evTime, evTimeOK)
						errText := ev.Error
						if errText == "" {
							errText = ev.Content
						}
						spans = append(spans, ir.TraceSpan{
							SpanID:           nextSpanID("err"),
							ParentSpanID:     currentTurnSpanID,
							ClockDomainID:    "root",
							Kind:             ir.SpanErrorEvent,
							Label:            "Error message",
							StartOffsetMs:    eOff,
							EndOffsetMs:      eOff,
							WallStartISO:     ev.CreatedAt,
							Outcome:          ir.OutcomeFailed,
							TextPreview:      makePreview(errText, opts, redactCounts),
							StartObserved:    eOff != nil,
							TerminalObserved: true,
							SourceRef:        ref,
						})
					}
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			integrityIssues = append(integrityIssues, ir.IntegrityIssue{
				Code:   ir.IntegrityMalformedLine,
				Detail: fmt.Sprintf("read error at line %d: %v", lineNum, readErr),
			})
			break
		}
	}

	// Any unpaired remaining pending tools have unmeasured duration.
	if len(pendingTools) > 0 {
		sawUnmeasuredDur = true
	}

	// Backfill compaction before/after/drop metrics and link rounds.
	for i := range compactions {
		cm := &compactions[i]
		if cm.RoundIndex >= 0 && cm.RoundIndex < len(rounds) {
			if rounds[cm.RoundIndex].CompactionMarkerID == "" {
				rounds[cm.RoundIndex].CompactionMarkerID = cm.ID
			}
			if cm.BeforeTokens == nil && rounds[cm.RoundIndex].ContextOccupancyTokens != nil {
				cm.BeforeTokens = copyInt64Ptr(rounds[cm.RoundIndex].ContextOccupancyTokens)
			}
			if cm.AfterTokens == nil && cm.RoundIndex+1 < len(rounds) && rounds[cm.RoundIndex+1].ContextOccupancyTokens != nil {
				cm.AfterTokens = copyInt64Ptr(rounds[cm.RoundIndex+1].ContextOccupancyTokens)
			}
		}
		if cm.BeforeTokens != nil && cm.AfterTokens != nil && *cm.BeforeTokens > 0 {
			drop := *cm.BeforeTokens - *cm.AfterTokens
			cm.DropTokens = &drop
			ratio := float64(drop) / float64(*cm.BeforeTokens)
			cm.DropRatio = &ratio
		}
	}

	// Mandatory Antigravity coverage gaps.
	addGap(&gaps, seenGaps, ir.GapCoarseTimestamps1s, ir.GapScopeSession, "", "Antigravity transcripts record RFC3339 timestamps at 1-second resolution only")
	addGap(&gaps, seenGaps, ir.GapCacheWriteLaneUnreported, ir.GapScopeSession, "", "Antigravity transcripts do not report cache_creation_tokens")
	addGap(&gaps, seenGaps, ir.GapThinkingTokensUnreported, ir.GapScopeSession, "", "Antigravity transcripts do not report a separate reasoning_tokens counter")
	if toolCallCount > 0 {
		addGap(&gaps, seenGaps, ir.GapToolCallIDUnpairedPositional, ir.GapScopeSession, "", "PLANNER_RESPONSE.tool_calls has no tool_call_id; paired positionally with subsequent GENERIC records")
	}
	if sawUnmeasuredDur {
		addGap(&gaps, seenGaps, ir.GapToolDurationUnmeasured, ir.GapScopeSession, "", "Zero-second deltas or parallel tool batches cannot be timed at 1-second timestamp granularity")
	}
	if sawTruncated {
		addGap(&gaps, seenGaps, ir.GapToolOutputTruncatedInSource, ir.GapScopeSession, "", "Compact transcript.jsonl contains truncated_fields; inspect transcript_full.jsonl for exact bytes")
	}
	if len(rounds) > 0 {
		addGap(&gaps, seenGaps, ir.GapFirstTokenLatencyUnmeasured, ir.GapScopeSession, "", "Antigravity transcripts do not record time-to-first-token latency")
	}
	if !hasOrigin {
		addGap(&gaps, seenGaps, ir.GapWallClockMissing, ir.GapScopeSession, "", "No parseable timestamps found in Antigravity transcript")
	}

	mtime := fi.ModTime().UTC()
	startedISO := summary.StartedAtISO
	updatedISO := summary.UpdatedAtISO
	var wallDur *int64
	if hasOrigin {
		startedISO = originTime.Format(time.RFC3339)
		if hasLastTime {
			updatedISO = lastTime.Format(time.RFC3339)
			d := lastTime.Sub(originTime).Milliseconds()
			if d >= 0 {
				wallDur = &d
			}
		}
	}
	if updatedISO == "" {
		if startedISO != "" {
			updatedISO = startedISO
		} else {
			updatedISO = mtime.Format(time.RFC3339)
		}
	}
	if startedISO == "" {
		startedISO = updatedISO
	}
	var extentMs *int64
	if wallDur != nil {
		d := *wallDur
		extentMs = &d
	}

	integrity := ir.IntegrityConsistent
	if len(integrityIssues) > 0 {
		integrity = ir.IntegrityDegraded
	}
	var outRedactCounts map[string]int
	if len(redactCounts) > 0 {
		outRedactCounts = redactCounts
	}

	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              sessID,
			Agent:           ir.AgentAntigravity,
			NativeSessionID: convID,
			Title:           title,
			CWD:             cwd,
			Models:          models,
			SourcePath:      transcriptPath,
			SourceFormat:    ir.FormatJSONL,
			SourceSizeBytes: fi.Size(),
			SourceMtimeUnix: mtime.Unix(),
			StartedAtISO:    startedISO,
			UpdatedAtISO:    updatedISO,
			WallDurationMs:  wallDur,
			IsLiveCandidate: time.Since(mtime) < 5*time.Minute,
			RoundCount:      ir.IntPtr(len(rounds)),
			ToolCallCount:   ir.IntPtr(toolCallCount),
			Integrity:       integrity,
			HeadlineHealth:  ir.HealthUnknown,
			ParentSessionID: parentSessionID,
		},
		IRVersion: ir.IRVersion,
		ClockDomains: []ir.ClockDomain{
			{
				ClockDomainID: "root",
				Kind:          ir.ClockDomainRoot,
				Label:         "main",
				OriginWallISO: startedISO,
				ExtentMs:      extentMs,
			},
		},
		Rounds:             rounds,
		Spans:              spans,
		Compactions:        compactions,
		CoverageGaps:       gaps,
		IntegrityIssues:    integrityIssues,
		SubagentSessionIDs: subagentIDs,
		Redacted:           opts.Redact,
		RedactionCounts:    outRedactCounts,
	}, nil
}

func mapAGStatus(status string) ir.SpanOutcome {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DONE", "COMPLETED", "SUCCESS":
		return ir.OutcomeSucceeded
	case "ERROR", "FAILED", "INVALID":
		return ir.OutcomeFailed
	case "CANCELED", "CANCELLED":
		return ir.OutcomeCancelled
	case "RUNNING", "PENDING":
		return ir.OutcomeWaiting
	default:
		return ir.OutcomeUnknown
	}
}

func enrichFromSiblingSummaryDB(
	transcriptPath, convID string,
	opts adapters.ParseOptions,
	title, cwd, parentSessionID *string,
	subagentIDs *[]string,
	redactCounts map[string]int,
) {
	if convID == "" {
		return
	}
	dir := filepath.Dir(transcriptPath)
	var dbPath string
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "conversation_summaries.db")
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			dbPath = candidate
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if dbPath == "" {
		return
	}
	rows := loadConversationSummaries(dbPath)
	if self, ok := rows[convID]; ok {
		if *title == "" && self.Title != "" {
			*title = makeTitle(self.Title, opts, redactCounts)
		}
		if *cwd == "" && self.WorkspaceURIs != "" {
			*cwd = parseWorkspaceURIs(self.WorkspaceURIs)
		}
		if *parentSessionID == "" && self.ParentConversationID != "" {
			*parentSessionID = "antigravity:" + self.ParentConversationID
		}
	}
	// Collect child subagent conversations pointing to this conversation_id.
	var children []string
	for cid, row := range rows {
		if row.ParentConversationID == convID && cid != convID {
			children = append(children, "antigravity:"+cid)
		}
	}
	sort.Strings(children)
	for _, ch := range children {
		*subagentIDs = appendUniqueString(*subagentIDs, ch)
	}
}
