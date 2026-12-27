// Package kiro implements the strictly read-only Agent X-Ray adapter for both
// coexisting Kiro CLI v3.12.0 on-disk formats:
//   - Format A (flat CLI store): ~/.kiro/sessions/cli/<uuid>.json + <uuid>.jsonl
//   - Format B (workspace-scoped): ~/.kiro/sessions/<16-hex-ws-hash>/sess_<uuid>/session.json + messages.jsonl
package kiro

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/adapters/sourceutil"
	"agent-xray/internal/ir"
)

// Adapter implements adapters.Adapter for Kiro CLI (Format A + Format B).
type Adapter struct{}

// New returns a new read-only Kiro CLI adapter.
func New() adapters.Adapter {
	return &Adapter{}
}

// Kind returns ir.AgentKiro.
func (a *Adapter) Kind() ir.AgentKind {
	return ir.AgentKiro
}

// DefaultRoots returns the default Kiro CLI sessions directory.
func (a *Adapter) DefaultRoots(homeDir string) []string {
	if homeDir == "" {
		return nil
	}
	return []string{filepath.Join(homeDir, ".kiro", "sessions")}
}

func canonicalID(nativeID string) string {
	return string(ir.AgentKiro) + ":" + nativeID
}

// Discover scans roots for both Format A (<root>/cli/<uuid>.json) and
// Format B (<root>/*/sess_<uuid>/session.json) Kiro CLI sessions.
func (a *Adapter) Discover(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
	byID := make(map[string]ir.TraceSessionSummary)
	seenPaths := make(map[string]struct{})

	addSummary := func(sum ir.TraceSessionSummary) {
		if existing, ok := byID[sum.ID]; ok {
			if sum.SourceSizeBytes <= existing.SourceSizeBytes {
				return
			}
		}
		byID[sum.ID] = sum
	}

	discoverFormatADir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".json") || name == "session.json" {
				continue
			}
			jsonPath := filepath.Clean(filepath.Join(dir, name))
			if _, seen := seenPaths[jsonPath]; seen {
				continue
			}
			seenPaths[jsonPath] = struct{}{}
			if sum, ok := discoverFormatAFile(jsonPath, opts); ok {
				addSummary(sum)
			}
		}
	}

	discoverFormatBSessionDir := func(sessDir string) {
		jsonPath := filepath.Clean(filepath.Join(sessDir, "session.json"))
		if _, seen := seenPaths[jsonPath]; seen {
			return
		}
		info, err := os.Stat(jsonPath)
		if err != nil || info.IsDir() {
			return
		}
		seenPaths[jsonPath] = struct{}{}
		if sum, ok := discoverFormatBFile(jsonPath, opts); ok {
			addSummary(sum)
		}
	}

	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			base := filepath.Base(root)
			if base == "session.json" || base == "messages.jsonl" {
				discoverFormatBSessionDir(filepath.Dir(root))
			} else if strings.HasSuffix(base, ".json") {
				if sum, ok := discoverFormatAFile(root, opts); ok {
					addSummary(sum)
				}
			} else if strings.HasSuffix(base, ".jsonl") {
				candJSON := strings.TrimSuffix(root, ".jsonl") + ".json"
				if sum, ok := discoverFormatAFile(candJSON, opts); ok {
					addSummary(sum)
				}
			}
			continue
		}

		// Direct Format B session dir (<root>/session.json)
		discoverFormatBSessionDir(root)

		// Direct Format A flat dir (<root>/<uuid>.json)
		discoverFormatADir(root)

		// Standard Format A dir (<root>/cli/<uuid>.json)
		discoverFormatADir(filepath.Join(root, "cli"))

		// Standard Format B dirs (<root>/<ws-hash>/sess_<uuid>/session.json) and <root>/sess_<uuid>/session.json
		entries, err := os.ReadDir(root)
		if err == nil {
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				subPath := filepath.Join(root, ent.Name())
				if strings.HasPrefix(ent.Name(), "sess_") {
					discoverFormatBSessionDir(subPath)
					continue
				}
				if ent.Name() == "cli" {
					continue
				}
				subEntries, err := os.ReadDir(subPath)
				if err != nil {
					continue
				}
				for _, sub := range subEntries {
					if sub.IsDir() && strings.HasPrefix(sub.Name(), "sess_") {
						discoverFormatBSessionDir(filepath.Join(subPath, sub.Name()))
					}
				}
			}
		}

		// Optional session-index enrichment (<root>/../session-index/*.jsonl), strictly confined under root.
		discoverFromSessionIndex(root, discoverFormatBSessionDir)
	}

	out := make([]ir.TraceSessionSummary, 0, len(byID))
	for _, s := range byID {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		ti := summarySortKey(out[i])
		tj := summarySortKey(out[j])
		if ti != tj {
			return ti > tj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func discoverFromSessionIndex(root string, onSessionDir func(string)) {
	canonRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(canonRoot); err == nil {
		canonRoot = filepath.Clean(resolved)
	}

	idxDir := filepath.Join(filepath.Dir(filepath.Clean(root)), "session-index")
	entries, err := os.ReadDir(idxDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".jsonl") {
			continue
		}
		f, err := os.Open(filepath.Join(idxDir, ent.Name()))
		if err != nil {
			continue
		}
		reader := bufio.NewReaderSize(f, 32*1024)
		for {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					var rec struct {
						Op          string `json:"op"`
						SessionPath string `json:"sessionPath"`
					}
					if json.Unmarshal(trimmed, &rec) == nil && rec.SessionPath != "" && rec.Op != "delete" {
						cand := rec.SessionPath
						if resolved, err := filepath.EvalSymlinks(cand); err == nil {
							cand = filepath.Clean(resolved)
							if rel, err := filepath.Rel(canonRoot, cand); err == nil &&
								rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
								onSessionDir(cand)
							}
						}
					}
				}
			}
			if readErr != nil {
				break
			}
		}
		f.Close()
	}
}

func summarySortKey(s ir.TraceSessionSummary) string {
	if s.UpdatedAtISO != "" {
		return s.UpdatedAtISO
	}
	return s.StartedAtISO
}

// Parse auto-detects Format A vs Format B and parses the full diagnostic TraceSession.
func (a *Adapter) Parse(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	if isFormatB(summary) {
		return parseFormatB(summary, opts)
	}
	return parseFormatA(summary, opts)
}

func isFormatB(summary ir.TraceSessionSummary) bool {
	if summary.SourceFormat == ir.FormatDir {
		return true
	}
	p := filepath.Clean(summary.SourcePath)
	base := filepath.Base(p)
	if base == "session.json" || base == "messages.jsonl" {
		return true
	}
	if strings.HasPrefix(base, "sess_") {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return true
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(p), "session.json")); err == nil {
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Format A: Flat CLI Store (<root>/cli/<uuid>.json + <uuid>.jsonl)
// ---------------------------------------------------------------------------

type formatAMeta struct {
	SessionID           string        `json:"session_id"`
	CWD                 string        `json:"cwd"`
	Title               string        `json:"title"`
	CreatedAt           string        `json:"created_at"`
	UpdatedAt           string        `json:"updated_at"`
	SessionCreatedReasn string        `json:"session_created_reason"`
	SessionState        *formatAState `json:"session_state"`
}

type formatAState struct {
	Version              string                   `json:"version"`
	AgentName            string                   `json:"agent_name"`
	RTSModelState        *formatARTSModelState    `json:"rts_model_state"`
	ConversationMetadata *formatAConversationMeta `json:"conversation_metadata"`
}

type formatARTSModelState struct {
	ConversationID         string            `json:"conversation_id"`
	ContextUsagePercentage float64           `json:"context_usage_percentage"`
	ModelInfo              *formatAModelInfo `json:"model_info"`
}

type formatAModelInfo struct {
	ModelID             string `json:"model_id"`
	ModelName           string `json:"model_name"`
	ContextWindowTokens int64  `json:"context_window_tokens"`
}

type formatAConversationMeta struct {
	LastContextUsage  *formatALastCtxUsage `json:"last_context_usage"`
	UserTurnMetadatas []formatAUserTurn    `json:"user_turn_metadatas"`
}

type formatALastCtxUsage struct {
	ModelID    string  `json:"model_id"`
	Percentage float64 `json:"percentage"`
}

type formatAUserTurn struct {
	Model                       string            `json:"model"`
	EndTimestamp                string            `json:"end_timestamp"`
	TurnDuration                *formatADuration  `json:"turn_duration"`
	EndReason                   string            `json:"end_reason"`
	NumberOfCycles              int               `json:"number_of_cycles"`
	TotalRequestCount           int               `json:"total_request_count"`
	RequestAttempts             int               `json:"request_attempts"`
	BuiltinToolUses             int               `json:"builtin_tool_uses"`
	ContextUsagePercentage      float64           `json:"context_usage_percentage"`
	FinalContextUsagePercentage *float64          `json:"final_context_usage_percentage"`
	InputTokenCount             *int64            `json:"input_token_count"`
	OutputTokenCount            *int64            `json:"output_token_count"`
	CacheReadInputTokenCount    *int64            `json:"cache_read_input_token_count"`
	CacheWriteInputTokenCount   *int64            `json:"cache_write_input_token_count"`
	AssistantResponseLength     int               `json:"assistant_response_length"`
	MessageIDs                  []string          `json:"message_ids"`
	MeteringUsage               []formatAMetering `json:"metering_usage"`
	Result                      json.RawMessage   `json:"result"`
	LoopID                      *formatALoopID    `json:"loop_id"`
}

type formatADuration struct {
	Secs  int64 `json:"secs"`
	Nanos int64 `json:"nanos"`
}

type formatAMetering struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

type formatALoopID struct {
	AgentID *struct {
		Name     string  `json:"name"`
		ParentID *string `json:"parent_id"`
	} `json:"agent_id"`
}

type formatAEvent struct {
	Version string          `json:"version"`
	Kind    string          `json:"kind"`
	Data    json.RawMessage `json:"data"`
}

type formatAPromptData struct {
	MessageID string `json:"message_id"`
	Meta      *struct {
		Timestamp *int64 `json:"timestamp"`
	} `json:"meta"`
	Content []struct {
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	} `json:"content"`
}

type formatAAssistantData struct {
	MessageID string `json:"message_id"`
	Content   []struct {
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	} `json:"content"`
}

type formatAToolUseData struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type formatAToolResultsData struct {
	MessageID string `json:"message_id"`
	Content   []struct {
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	} `json:"content"`
	Results map[string]struct {
		Result json.RawMessage `json:"result"`
	} `json:"results"`
}

type formatAToolResultItem struct {
	ToolUseID string `json:"toolUseId"`
	Status    string `json:"status"`
	Content   []struct {
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	} `json:"content"`
}

func readJSONFileReadOnly(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, info, err
	}
	return data, info, nil
}

func discoverFormatAFile(jsonPath string, opts adapters.ParseOptions) (ir.TraceSessionSummary, bool) {
	data, jsonInfo, err := readJSONFileReadOnly(jsonPath, 16*1024*1024)
	if err != nil {
		return ir.TraceSessionSummary{}, false
	}
	var meta formatAMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return ir.TraceSessionSummary{}, false
	}
	if meta.SessionID == "" && meta.SessionState == nil {
		return ir.TraceSessionSummary{}, false
	}

	stem := strings.TrimSuffix(filepath.Base(jsonPath), ".json")
	nativeID := meta.SessionID
	if nativeID == "" {
		nativeID = stem
	}

	jsonlPath := strings.TrimSuffix(jsonPath, ".json") + ".jsonl"
	sourcePath := jsonPath
	totalSize := jsonInfo.Size()
	latestMod := jsonInfo.ModTime()
	if jlInfo, err := os.Stat(jsonlPath); err == nil && !jlInfo.IsDir() {
		sourcePath = jsonlPath
		totalSize += jlInfo.Size()
		if jlInfo.ModTime().After(latestMod) {
			latestMod = jlInfo.ModTime()
		}
	}

	models := collectFormatAModels(&meta)
	title := formatTitle(meta.Title, opts, nil)

	var wallMs *int64
	startTS, okStart := parseISO(meta.CreatedAt)
	updTS, okUpd := parseISO(meta.UpdatedAt)
	if okStart && okUpd {
		d := updTS.Sub(startTS).Milliseconds()
		if d >= 0 {
			wallMs = &d
		}
	}

	var roundCount, toolCount *int
	if meta.SessionState != nil && meta.SessionState.ConversationMetadata != nil {
		utms := meta.SessionState.ConversationMetadata.UserTurnMetadatas
		reqSum := 0
		toolSum := 0
		for _, u := range utms {
			reqSum += u.TotalRequestCount
			toolSum += u.BuiltinToolUses
		}
		if reqSum > 0 {
			roundCount = ir.IntPtr(reqSum)
		}
		if toolSum > 0 {
			toolCount = ir.IntPtr(toolSum)
		}
	}

	updatedISO := meta.UpdatedAt
	if updatedISO == "" {
		updatedISO = meta.CreatedAt
	}
	if updatedISO == "" {
		updatedISO = latestMod.UTC().Format(time.RFC3339Nano)
	}
	startedISO := meta.CreatedAt
	if startedISO == "" {
		startedISO = updatedISO
	}

	return ir.TraceSessionSummary{
		ID:              canonicalID(nativeID),
		Agent:           ir.AgentKiro,
		NativeSessionID: nativeID,
		Title:           title,
		CWD:             meta.CWD,
		Models:          models,
		SourcePath:      sourcePath,
		SourceFormat:    ir.FormatJSONPair,
		SourceSizeBytes: totalSize,
		SourceMtimeUnix: latestMod.Unix(),
		StartedAtISO:    startedISO,
		UpdatedAtISO:    updatedISO,
		WallDurationMs:  wallMs,
		IsLiveCandidate: time.Since(latestMod) < 5*time.Minute,
		RoundCount:      roundCount,
		ToolCallCount:   toolCount,
		Integrity:       ir.IntegrityConsistent,
		HeadlineHealth:  ir.HealthUnknown,
	}, true
}

func collectFormatAModels(meta *formatAMeta) []string {
	if meta == nil || meta.SessionState == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(m string) {
		m = cleanModelName(m)
		if m == "" {
			return
		}
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	if meta.SessionState.RTSModelState != nil && meta.SessionState.RTSModelState.ModelInfo != nil {
		add(meta.SessionState.RTSModelState.ModelInfo.ModelID)
	}
	if meta.SessionState.ConversationMetadata != nil {
		if meta.SessionState.ConversationMetadata.LastContextUsage != nil {
			add(meta.SessionState.ConversationMetadata.LastContextUsage.ModelID)
		}
		for _, u := range meta.SessionState.ConversationMetadata.UserTurnMetadatas {
			add(u.Model)
		}
	}
	return out
}

func parseFormatA(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	src := filepath.Clean(summary.SourcePath)
	var jsonPath, jsonlPath string
	if strings.HasSuffix(src, ".jsonl") {
		jsonlPath = src
		jsonPath = strings.TrimSuffix(src, ".jsonl") + ".json"
	} else if strings.HasSuffix(src, ".json") {
		jsonPath = src
		jsonlPath = strings.TrimSuffix(src, ".json") + ".jsonl"
	} else {
		jsonPath = src + ".json"
		jsonlPath = src + ".jsonl"
	}

	redactionCounts := make(map[string]int)
	var (
		meta            formatAMeta
		haveMeta        bool
		totalSize       int64
		latestMod       time.Time
		integrityIssues []ir.IntegrityIssue
		coverageGaps    []ir.CoverageGap
		gapSeen         = make(map[string]struct{})
	)

	addGap := func(code ir.CoverageGapCode, scope ir.CoverageGapScope, targetID, reason string) {
		k := string(code) + "|" + string(scope) + "|" + targetID
		if _, ok := gapSeen[k]; ok {
			return
		}
		gapSeen[k] = struct{}{}
		coverageGaps = append(coverageGaps, ir.CoverageGap{
			Code:     code,
			Scope:    scope,
			TargetID: targetID,
			Reason:   reason,
		})
	}

	if data, info, err := readJSONFileReadOnly(jsonPath, 16*1024*1024); err == nil {
		totalSize += info.Size()
		if info.ModTime().After(latestMod) {
			latestMod = info.ModTime()
		}
		if err := json.Unmarshal(data, &meta); err != nil {
			integrityIssues = append(integrityIssues, ir.IntegrityIssue{
				Code:   ir.IntegrityMalformedLine,
				Detail: fmt.Sprintf("format A metadata json: %v", err),
			})
		} else {
			haveMeta = true
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("kiro format A: open metadata %q: %w", jsonPath, err)
	}

	stem := strings.TrimSuffix(filepath.Base(jsonPath), ".json")
	nativeID := summary.NativeSessionID
	if haveMeta && meta.SessionID != "" {
		nativeID = meta.SessionID
	}
	if nativeID == "" {
		nativeID = stem
	}

	models := collectFormatAModels(&meta)
	defaultModel := ""
	if len(models) > 0 {
		defaultModel = models[0]
	}

	var windowTokens int64
	var utms []formatAUserTurn
	var fallbackCtxPct float64
	if haveMeta && meta.SessionState != nil {
		if meta.SessionState.RTSModelState != nil {
			if meta.SessionState.RTSModelState.ModelInfo != nil && meta.SessionState.RTSModelState.ModelInfo.ContextWindowTokens > 0 {
				windowTokens = meta.SessionState.RTSModelState.ModelInfo.ContextWindowTokens
			}
			if meta.SessionState.RTSModelState.ContextUsagePercentage > 0 {
				fallbackCtxPct = meta.SessionState.RTSModelState.ContextUsagePercentage
			}
		}
		if meta.SessionState.ConversationMetadata != nil {
			utms = meta.SessionState.ConversationMetadata.UserTurnMetadatas
			if meta.SessionState.ConversationMetadata.LastContextUsage != nil && meta.SessionState.ConversationMetadata.LastContextUsage.Percentage > 0 {
				fallbackCtxPct = meta.SessionState.ConversationMetadata.LastContextUsage.Percentage
			}
		}
	}

	// Build message_id -> utm index lookup.
	msgToUTM := make(map[string]int)
	for i, u := range utms {
		for _, mid := range u.MessageIDs {
			msgToUTM[mid] = i
		}
	}

	type parsedToolA struct {
		callID      string
		name        string
		inputRaw    json.RawMessage
		sourceRef   ir.SourceByteRef
		roundIdx    int
		spanID      string
		gotResult   bool
		outputText  string
		outputBytes int64
		exitCode    *int
		isError     bool
		cancelled   bool
		resultRef   *ir.SourceByteRef
	}

	type parsedRoundA struct {
		msgID             string
		turnIdx           int
		utmIdx            int
		textParts         []string
		thinkingParts     []string
		tools             []*parsedToolA
		sourceRef         ir.SourceByteRef
		precedingToolByte int64
	}

	type parsedTurnA struct {
		turnID     string
		spanID     string
		promptText string
		msgID      string
		utmIdx     int
		startTS    time.Time
		sourceRef  *ir.SourceByteRef
	}

	var (
		turns            []*parsedTurnA
		roundsRaw        []*parsedRoundA
		toolByID         = make(map[string]*parsedToolA)
		pendingToolBytes int64
		title            = meta.Title
		hasJSONL         bool
	)

	ensureTurn := func(msgID string, ts time.Time, ref *ir.SourceByteRef) int {
		if len(turns) > 0 {
			return len(turns) - 1
		}
		utmIdx := -1
		if idx, ok := msgToUTM[msgID]; ok {
			utmIdx = idx
		}
		t := &parsedTurnA{
			turnID:    "turn-1",
			spanID:    "span-turn-1",
			msgID:     msgID,
			utmIdx:    utmIdx,
			startTS:   ts,
			sourceRef: ref,
		}
		turns = append(turns, t)
		return 0
	}

	if jlFile, err := os.Open(jsonlPath); err == nil {
		hasJSONL = true
		if jlInfo, err := jlFile.Stat(); err == nil {
			totalSize += jlInfo.Size()
			if jlInfo.ModTime().After(latestMod) {
				latestMod = jlInfo.ModTime()
			}
		}

		reader := bufio.NewReaderSize(jlFile, 64*1024)
		var byteOffset int64
		lineNum := 0

		for {
			rawLine, readErr := reader.ReadBytes('\n')
			if len(rawLine) > 0 {
				lineNum++
				lineOffset := byteOffset
				byteOffset += int64(len(rawLine))
				trimmedRight := bytes.TrimRight(rawLine, "\r\n")
				trimmed := bytes.TrimSpace(trimmedRight)
				if len(trimmed) > 0 {
					ref := ir.SourceByteRef{
						FilePath:   jsonlPath,
						LineStart:  lineNum,
						ByteOffset: lineOffset,
						ByteLength: int64(len(trimmedRight)),
					}
					var ev formatAEvent
					if err := json.Unmarshal(trimmed, &ev); err != nil {
						integrityIssues = append(integrityIssues, ir.IntegrityIssue{
							Code:   ir.IntegrityMalformedLine,
							Detail: fmt.Sprintf("line %d: %v", lineNum, err),
						})
					} else {
						switch ev.Kind {
						case "Prompt":
							var pd formatAPromptData
							if err := json.Unmarshal(ev.Data, &pd); err == nil {
								var parts []string
								for _, c := range pd.Content {
									if c.Kind == "text" {
										var s string
										if json.Unmarshal(c.Data, &s) == nil && strings.TrimSpace(s) != "" {
											parts = append(parts, strings.TrimSpace(s))
										}
									}
								}
								promptText := strings.Join(parts, "\n")
								if title == "" && sourceutil.CleanTitleText(promptText) != "" {
									title = promptText
								}
								var ts time.Time
								if pd.Meta != nil && pd.Meta.Timestamp != nil && *pd.Meta.Timestamp > 0 {
									ts = time.Unix(*pd.Meta.Timestamp, 0).UTC()
								}
								utmIdx := -1
								if idx, ok := msgToUTM[pd.MessageID]; ok {
									utmIdx = idx
								}
								refCopy := ref
								turns = append(turns, &parsedTurnA{
									turnID:     fmt.Sprintf("turn-%d", len(turns)+1),
									spanID:     fmt.Sprintf("span-turn-%d", len(turns)+1),
									promptText: promptText,
									msgID:      pd.MessageID,
									utmIdx:     utmIdx,
									startTS:    ts,
									sourceRef:  &refCopy,
								})
							}

						case "AssistantMessage":
							var ad formatAAssistantData
							if err := json.Unmarshal(ev.Data, &ad); err == nil {
								refCopy := ref
								tIdx := ensureTurn(ad.MessageID, time.Time{}, &refCopy)
								utmIdx := turns[tIdx].utmIdx
								if idx, ok := msgToUTM[ad.MessageID]; ok {
									utmIdx = idx
									if turns[tIdx].utmIdx < 0 {
										turns[tIdx].utmIdx = idx
									}
								}
								pr := &parsedRoundA{
									msgID:             ad.MessageID,
									turnIdx:           tIdx,
									utmIdx:            utmIdx,
									sourceRef:         ref,
									precedingToolByte: pendingToolBytes,
								}
								pendingToolBytes = 0
								for _, c := range ad.Content {
									switch c.Kind {
									case "text":
										var s string
										if json.Unmarshal(c.Data, &s) == nil && s != "" {
											pr.textParts = append(pr.textParts, s)
										}
									case "thinking":
										var obj struct {
											Text string `json:"text"`
										}
										if json.Unmarshal(c.Data, &obj) == nil && obj.Text != "" {
											pr.thinkingParts = append(pr.thinkingParts, obj.Text)
										} else {
											var s string
											if json.Unmarshal(c.Data, &s) == nil && s != "" {
												pr.thinkingParts = append(pr.thinkingParts, s)
											}
										}
									case "toolUse":
										var tu formatAToolUseData
										if json.Unmarshal(c.Data, &tu) == nil {
											pt := &parsedToolA{
												callID:    tu.ToolUseID,
												name:      tu.Name,
												inputRaw:  tu.Input,
												sourceRef: ref,
											}
											pr.tools = append(pr.tools, pt)
											if tu.ToolUseID != "" {
												toolByID[tu.ToolUseID] = pt
											}
										}
									}
								}
								roundsRaw = append(roundsRaw, pr)
							}

						case "ToolResults":
							var tr formatAToolResultsData
							if err := json.Unmarshal(ev.Data, &tr); err == nil {
								refCopy := ref
								for _, c := range tr.Content {
									if c.Kind != "toolResult" {
										continue
									}
									var item formatAToolResultItem
									if err := json.Unmarshal(c.Data, &item); err != nil {
										continue
									}
									outText, exitCode := extractFormatAToolResultContent(item.Content)
									outBytes := int64(len(outText))
									pendingToolBytes += outBytes

									isErr := strings.EqualFold(item.Status, "error")
									cancelled := false
									if resEntry, ok := tr.Results[item.ToolUseID]; ok && len(resEntry.Result) > 0 {
										var rm map[string]any
										if json.Unmarshal(resEntry.Result, &rm) == nil {
											if _, hasErr := rm["Error"]; hasErr {
												isErr = true
											}
											if _, hasCan := rm["Cancelled"]; hasCan {
												cancelled = true
											}
										}
									}
									if exitCode != nil && *exitCode != 0 {
										isErr = true
									}

									if pt, ok := toolByID[item.ToolUseID]; ok {
										pt.gotResult = true
										pt.outputText = outText
										pt.outputBytes = outBytes
										pt.exitCode = exitCode
										pt.isError = isErr
										pt.cancelled = cancelled
										pt.resultRef = &refCopy
									}
								}
							}
						}
					}
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				jlFile.Close()
				return nil, fmt.Errorf("kiro format A: read %q: %w", jsonlPath, readErr)
			}
		}
		jlFile.Close()
	} else if !haveMeta {
		return nil, fmt.Errorf("kiro format A: neither metadata %q nor events %q readable: %w", jsonPath, jsonlPath, err)
	}

	// Assign positional utmIdx for turns whose message_ids didn't explicitly map.
	for i, t := range turns {
		if t.utmIdx < 0 && i < len(utms) {
			t.utmIdx = i
		}
	}

	// Determine root clock domain origin & wall duration.
	var originTS, latestTS time.Time
	observeTS := func(ts time.Time) {
		if ts.IsZero() {
			return
		}
		if originTS.IsZero() || ts.Before(originTS) {
			originTS = ts
		}
		if latestTS.IsZero() || ts.After(latestTS) {
			latestTS = ts
		}
	}
	if ts, ok := parseISO(meta.CreatedAt); ok {
		observeTS(ts)
	}
	if ts, ok := parseISO(meta.UpdatedAt); ok {
		observeTS(ts)
	}
	for _, t := range turns {
		observeTS(t.startTS)
	}
	for _, u := range utms {
		if ts, ok := parseISO(u.EndTimestamp); ok {
			observeTS(ts)
		}
	}

	offsetOf := func(ts time.Time) *int64 {
		if ts.IsZero() || originTS.IsZero() {
			return nil
		}
		d := ts.Sub(originTS).Milliseconds()
		return &d
	}

	var rootStartMs, rootEndMs, rootDurMs *int64
	var originISO, updatedISO string
	if !originTS.IsZero() {
		originISO = originTS.UTC().Format(time.RFC3339Nano)
		rootStartMs = ir.Int64Ptr(0)
	}
	if !latestTS.IsZero() {
		updatedISO = latestTS.UTC().Format(time.RFC3339Nano)
	} else if originISO != "" {
		updatedISO = originISO
	} else if !latestMod.IsZero() {
		updatedISO = latestMod.UTC().Format(time.RFC3339Nano)
		originISO = updatedISO
	}
	if originISO == "" {
		originISO = updatedISO
	}
	if !originTS.IsZero() && !latestTS.IsZero() {
		d := latestTS.Sub(originTS).Milliseconds()
		if d >= 0 {
			rootEndMs = ir.Int64Ptr(d)
			rootDurMs = ir.Int64Ptr(d)
		}
	}

	clockDomains := []ir.ClockDomain{
		{
			ClockDomainID: "root",
			Kind:          ir.ClockDomainRoot,
			Label:         "Main session",
			OriginWallISO: originISO,
			ExtentMs:      rootDurMs,
		},
	}

	var spans []ir.TraceSpan
	spans = append(spans, ir.TraceSpan{
		SpanID:           "span-session",
		ClockDomainID:    "root",
		Kind:             ir.SpanSession,
		Label:            "Kiro CLI session (Format A)",
		StartOffsetMs:    rootStartMs,
		EndOffsetMs:      rootEndMs,
		DurationMs:       rootDurMs,
		WallStartISO:     originISO,
		Outcome:          ir.OutcomeSucceeded,
		StartObserved:    true,
		TerminalObserved: true,
	})

	// Build full turns, rounds, and tool spans when .jsonl events exist (or metadata-only rounds).
	var rounds []ir.TraceRound
	toolCounter := 0
	var totalToolOutputBytes int64
	sawUnavailableTokens := false

	if len(roundsRaw) == 0 && len(utms) > 0 {
		// If .jsonl was empty but .json has user_turn_metadatas, synthesize turn/round shells from metadata.
		for i, u := range utms {
			turnID := fmt.Sprintf("turn-%d", i+1)
			turnSpanID := fmt.Sprintf("span-turn-%d", i+1)
			var tEndTS time.Time
			if ts, ok := parseISO(u.EndTimestamp); ok {
				tEndTS = ts
			}
			var tDurMs *int64
			if u.TurnDuration != nil {
				d := u.TurnDuration.Secs*1000 + u.TurnDuration.Nanos/1_000_000
				if d >= 0 {
					tDurMs = &d
				}
			}
			var tStartOff, tEndOff *int64
			var wallISO string
			if !tEndTS.IsZero() {
				tEndOff = offsetOf(tEndTS)
				if tDurMs != nil {
					sTS := tEndTS.Add(-time.Duration(*tDurMs) * time.Millisecond)
					tStartOff = offsetOf(sTS)
					wallISO = sTS.UTC().Format(time.RFC3339Nano)
				} else {
					wallISO = tEndTS.UTC().Format(time.RFC3339Nano)
				}
			}
			tOutcome := formatATurnOutcome(u.EndReason, u.Result)
			spans = append(spans, ir.TraceSpan{
				SpanID:           turnSpanID,
				ParentSpanID:     "span-session",
				ClockDomainID:    "root",
				Kind:             ir.SpanTurn,
				Label:            fmt.Sprintf("Turn %d", i+1),
				StartOffsetMs:    tStartOff,
				EndOffsetMs:      tEndOff,
				DurationMs:       tDurMs,
				WallStartISO:     wallISO,
				Outcome:          tOutcome,
				StartObserved:    true,
				TerminalObserved: true,
			})

			lanes, unavailable := evaluateFormatAUsage(&u)
			if unavailable {
				sawUnavailableTokens = true
				addGap(ir.GapTokenUsageUnreported, ir.GapScopeSession, "",
					"Kiro CLI Format A hardcodes billed token counters to 0 despite non-zero context usage or credit metering")
			} else if lanes.ReasoningTokens == nil {
				addGap(ir.GapThinkingTokensUnreported, ir.GapScopeSession, "",
					"Kiro CLI Format A does not report separate thinking tokens")
			}

			pct := u.ContextUsagePercentage
			if u.FinalContextUsagePercentage != nil && *u.FinalContextUsagePercentage > 0 {
				pct = *u.FinalContextUsagePercentage
			}
			occ, occBasis, winPtr := computeEstimatedOccupancy(pct, windowTokens)
			roundSpanID := fmt.Sprintf("span-round-%d", i+1)
			model := cleanModelName(u.Model)
			if model == "" {
				model = defaultModel
			}
			lanesCopy := lanes
			spans = append(spans, ir.TraceSpan{
				SpanID:           roundSpanID,
				ParentSpanID:     turnSpanID,
				ClockDomainID:    "root",
				Kind:             ir.SpanModelRound,
				Label:            roundLabel(i+1, model),
				RoundIndex:       ir.IntPtr(i),
				StartOffsetMs:    tStartOff,
				EndOffsetMs:      tEndOff,
				DurationMs:       tDurMs,
				WallStartISO:     wallISO,
				Outcome:          tOutcome,
				Usage:            &lanesCopy,
				StartObserved:    true,
				TerminalObserved: true,
			})
			rounds = append(rounds, ir.TraceRound{
				RoundIndex:               i,
				TurnID:                   turnID,
				ClockDomainID:            "root",
				SpanID:                   roundSpanID,
				Model:                    model,
				StartOffsetMs:            tStartOff,
				DurationMs:               tDurMs,
				WallStartISO:             wallISO,
				Usage:                    lanes,
				ContextOccupancyTokens:   occ,
				ContextOccupancyBasis:    occBasis,
				ContextWindowLimitTokens: winPtr,
			})
		}
	} else {
		// Map turn index -> list of raw round indices belonging to that turn.
		turnRounds := make(map[int][]int)
		for rawIdx, pr := range roundsRaw {
			turnRounds[pr.turnIdx] = append(turnRounds[pr.turnIdx], rawIdx)
		}

		// Precompute which rounds get turn-level estimated context occupancy from user_turn_metadatas.
		roundPct := make(map[int]float64)
		for tIdx, rIndices := range turnRounds {
			if len(rIndices) == 0 {
				continue
			}
			utmIdx := turns[tIdx].utmIdx
			if utmIdx >= 0 && utmIdx < len(utms) {
				u := utms[utmIdx]
				endPct := u.ContextUsagePercentage
				if u.FinalContextUsagePercentage != nil && *u.FinalContextUsagePercentage > 0 {
					endPct = *u.FinalContextUsagePercentage
				}
				if endPct > 0 {
					roundPct[rIndices[len(rIndices)-1]] = endPct
				}
				if len(rIndices) > 1 && u.ContextUsagePercentage > 0 && u.ContextUsagePercentage != endPct {
					roundPct[rIndices[0]] = u.ContextUsagePercentage
				}
			}
		}
		if len(roundPct) == 0 && len(roundsRaw) > 0 && fallbackCtxPct > 0 {
			roundPct[len(roundsRaw)-1] = fallbackCtxPct
		}

		// Emit each turn immediately followed by its own rounds, thinking spans, and tool calls
		// in exact chronological parent-child tree order.
		rounds = make([]ir.TraceRound, 0, len(roundsRaw))
		for tIdx, t := range turns {
			var tStartOff, tEndOff, tDurMs *int64
			var wallISO string
			outcome := ir.OutcomeSucceeded

			if !t.startTS.IsZero() {
				tStartOff = offsetOf(t.startTS)
				wallISO = t.startTS.UTC().Format(time.RFC3339Nano)
			}
			if t.utmIdx >= 0 && t.utmIdx < len(utms) {
				u := utms[t.utmIdx]
				outcome = formatATurnOutcome(u.EndReason, u.Result)
				if u.TurnDuration != nil {
					d := u.TurnDuration.Secs*1000 + u.TurnDuration.Nanos/1_000_000
					if d >= 0 {
						tDurMs = &d
					}
				}
				if ts, ok := parseISO(u.EndTimestamp); ok {
					tEndOff = offsetOf(ts)
					if tStartOff == nil && tDurMs != nil {
						sTS := ts.Add(-time.Duration(*tDurMs) * time.Millisecond)
						tStartOff = offsetOf(sTS)
						wallISO = sTS.UTC().Format(time.RFC3339Nano)
					}
				} else if tStartOff != nil && tDurMs != nil {
					e := *tStartOff + *tDurMs
					tEndOff = &e
				}
			}

			preview := ""
			if t.promptText != "" {
				preview = sourceutil.FormatPreview(t.promptText, opts, redactionCounts)
			}
			spans = append(spans, ir.TraceSpan{
				SpanID:           t.spanID,
				ParentSpanID:     "span-session",
				ClockDomainID:    "root",
				Kind:             ir.SpanTurn,
				Label:            fmt.Sprintf("Turn %d", tIdx+1),
				StartOffsetMs:    tStartOff,
				EndOffsetMs:      tEndOff,
				DurationMs:       tDurMs,
				WallStartISO:     wallISO,
				Outcome:          outcome,
				TextPreview:      preview,
				StartObserved:    true,
				TerminalObserved: true,
				SourceRef:        t.sourceRef,
			})

			rIndices := turnRounds[tIdx]
			for _, rawIdx := range rIndices {
				pr := roundsRaw[rawIdx]
				rIdx := len(rounds)
				roundSpanID := fmt.Sprintf("span-round-%d", rIdx+1)

				var utm *formatAUserTurn
				if pr.utmIdx >= 0 && pr.utmIdx < len(utms) {
					utm = &utms[pr.utmIdx]
				} else if t.utmIdx >= 0 && t.utmIdx < len(utms) {
					utm = &utms[t.utmIdx]
				}

				model := defaultModel
				if utm != nil && cleanModelName(utm.Model) != "" {
					model = cleanModelName(utm.Model)
				}

				// Strict epistemic check: Kiro Format A hardcodes 0 tokens even with activity.
				var lanes ir.TokenLanes
				var unavailable bool
				if utm != nil && len(rIndices) == 1 {
					lanes, unavailable = evaluateFormatAUsage(utm)
				} else {
					// Either no utm, or multi-round turn where per-round tokens are absent (and Format A hardcodes 0 anyway).
					lanes = ir.TokenLanes{Basis: ir.UsageUnavailable}
					unavailable = true
				}
				if unavailable {
					sawUnavailableTokens = true
				}

				pct := roundPct[rawIdx]
				occ, occBasis, winPtr := computeEstimatedOccupancy(pct, windowTokens)

				var textPreview string
				if len(pr.textParts) > 0 {
					textPreview = sourceutil.FormatPreview(strings.Join(pr.textParts, "\n"), opts, redactionCounts)
				}

				lanesCopy := lanes
				refCopy := pr.sourceRef
				spans = append(spans, ir.TraceSpan{
					SpanID:           roundSpanID,
					ParentSpanID:     t.spanID,
					ClockDomainID:    "root",
					Kind:             ir.SpanModelRound,
					Label:            roundLabel(rIdx+1, model),
					RoundIndex:       ir.IntPtr(rIdx),
					StartOffsetMs:    nil,
					EndOffsetMs:      nil,
					DurationMs:       nil,
					Outcome:          ir.OutcomeSucceeded,
					Usage:            &lanesCopy,
					TextPreview:      textPreview,
					StartObserved:    true,
					TerminalObserved: true,
					SourceRef:        &refCopy,
				})

				if len(pr.thinkingParts) > 0 {
					spans = append(spans, ir.TraceSpan{
						SpanID:           fmt.Sprintf("span-thinking-%d", rIdx+1),
						ParentSpanID:     roundSpanID,
						ClockDomainID:    "root",
						Kind:             ir.SpanThinking,
						Label:            "Thinking",
						RoundIndex:       ir.IntPtr(rIdx),
						Outcome:          ir.OutcomeSucceeded,
						TextPreview:      sourceutil.FormatPreview(strings.Join(pr.thinkingParts, "\n"), opts, redactionCounts),
						StartObserved:    true,
						TerminalObserved: true,
						SourceRef:        &refCopy,
					})
				}

				toolSpanIDs := make([]string, 0, len(pr.tools))
				for _, pt := range pr.tools {
					toolCounter++
					toolSpanID := fmt.Sprintf("span-tool-%d", toolCounter)
					pt.spanID = toolSpanID
					pt.roundIdx = rIdx
					toolSpanIDs = append(toolSpanIDs, toolSpanID)

					cat := sourceutil.ClassifyToolCategory(pt.name)
					targetPath, lineRange, cmdSig, isVerify := extractKiroAToolInput(pt.name, cat, pt.inputRaw)
					argsStr := strings.TrimSpace(string(pt.inputRaw))
					argsBytes := int64(len(argsStr))

					srcRef := pt.sourceRef
					detail := &ir.ToolSpanDetail{
						ToolName:          pt.name,
						ToolCategory:      cat,
						CallID:            pt.callID,
						TargetPath:        targetPath,
						TargetLineRange:   lineRange,
						CommandSignature:  cmdSig,
						IsVerificationCmd: isVerify,
						ArgsBytes:         ir.Int64Ptr(argsBytes),
						ArgsHash:          sourceutil.HashPrefix16(argsStr),
						ArgsPreview:       sourceutil.FormatPreview(argsStr, opts, redactionCounts),
						SourceRef:         &srcRef,
					}

					outcome := ir.OutcomeUnknown
					termObserved := false
					if pt.gotResult {
						termObserved = true
						totalToolOutputBytes += pt.outputBytes
						detail.OutputBytes = ir.Int64Ptr(pt.outputBytes)
						detail.OutputEstimatedTokens = ir.Int64Ptr(sourceutil.EstimatedTokens(pt.outputBytes))
						detail.OutputHash = sourceutil.HashPrefix16(pt.outputText)
						detail.OutputPreview = sourceutil.FormatPreview(pt.outputText, opts, redactionCounts)
						detail.ExitCode = pt.exitCode
						detail.IsError = ir.BoolPtr(pt.isError)
						detail.ResultSourceRef = pt.resultRef
						if pt.cancelled {
							outcome = ir.OutcomeCancelled
						} else if pt.isError {
							outcome = ir.OutcomeFailed
							detail.ErrorKind = "tool_error"
						} else {
							outcome = ir.OutcomeSucceeded
						}
					} else {
						integrityIssues = append(integrityIssues, ir.IntegrityIssue{
							Code:   ir.IntegrityUnresolvedTerminalSpan,
							SpanID: toolSpanID,
							Detail: fmt.Sprintf("Format A toolUse %q (%s) has no matching ToolResults", pt.callID, pt.name),
						})
					}

					toolLabel := pt.name
					if targetPath != "" {
						toolLabel = pt.name + " " + filepath.Base(targetPath)
					} else if cmdSig != "" {
						toolLabel = pt.name + ": " + sourceutil.TruncatePreview(cmdSig, 48)
					}

					spans = append(spans, ir.TraceSpan{
						SpanID:           toolSpanID,
						ParentSpanID:     roundSpanID,
						ClockDomainID:    "root",
						Kind:             ir.SpanToolCall,
						Label:            toolLabel,
						RoundIndex:       ir.IntPtr(rIdx),
						StartOffsetMs:    nil,
						EndOffsetMs:      nil,
						DurationMs:       nil, // Format A lacks per-tool timestamps
						Outcome:          outcome,
						Tool:             detail,
						StartObserved:    true,
						TerminalObserved: termObserved,
						SourceRef:        &srcRef,
					})
				}

				rounds = append(rounds, ir.TraceRound{
					RoundIndex:               rIdx,
					TurnID:                   t.turnID,
					ClockDomainID:            "root",
					SpanID:                   roundSpanID,
					Model:                    model,
					StartOffsetMs:            nil,
					DurationMs:               nil,
					Usage:                    lanes,
					ContextOccupancyTokens:   occ,
					ContextOccupancyBasis:    occBasis,
					ContextWindowLimitTokens: winPtr,
					PrecedingToolOutputBytes: pr.precedingToolByte,
					ToolCallSpanIDs:          toolSpanIDs,
				})
			}
		}
	}

	// Compute context deltas between consecutive rounds with measured/estimated occupancy.
	computeRoundContextDeltas(rounds)

	if sawUnavailableTokens || len(rounds) == 0 {
		addGap(ir.GapTokenUsageUnreported, ir.GapScopeSession, "",
			"Kiro CLI Format A hardcodes billed token counters to 0 despite non-zero context usage / credits")
	}
	if toolCounter > 0 {
		addGap(ir.GapToolDurationUnmeasured, ir.GapScopeSession, "",
			"Kiro CLI Format A AssistantMessage and ToolResults records omit per-tool timestamps")
	}
	addGap(ir.GapCompactionEventsImplicitOnly, ir.GapScopeSession, "",
		"Kiro CLI Format A does not emit explicit compaction markers")

	formattedTitle := formatTitle(title, opts, redactionCounts)
	sourcePath := jsonPath
	if hasJSONL {
		sourcePath = jsonlPath
	}

	integrity := ir.IntegrityConsistent
	if len(integrityIssues) > 0 {
		integrity = ir.IntegrityDegraded
	}
	if len(redactionCounts) == 0 {
		redactionCounts = nil
	}

	sessID := summary.ID
	if sessID == "" {
		sessID = canonicalID(nativeID)
	}

	totals := computeBasicTotals(rounds, spans, totalToolOutputBytes)

	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              sessID,
			Agent:           ir.AgentKiro,
			NativeSessionID: nativeID,
			Title:           formattedTitle,
			CWD:             meta.CWD,
			Models:          models,
			SourcePath:      sourcePath,
			SourceFormat:    ir.FormatJSONPair,
			SourceSizeBytes: totalSize,
			SourceMtimeUnix: latestMod.Unix(),
			StartedAtISO:    originISO,
			UpdatedAtISO:    updatedISO,
			WallDurationMs:  rootDurMs,
			IsLiveCandidate: time.Since(latestMod) < 5*time.Minute,
			RoundCount:      ir.IntPtr(len(rounds)),
			ToolCallCount:   ir.IntPtr(toolCounter),
			Integrity:       integrity,
			HeadlineHealth:  ir.HealthUnknown,
		},
		IRVersion:       ir.IRVersion,
		ClockDomains:    clockDomains,
		Rounds:          rounds,
		Spans:           spans,
		Compactions:     []ir.CompactionMarker{},
		CacheBreaks:     []ir.CacheBreakMarker{},
		Findings:        []ir.DiagnosticFinding{},
		RuleStatuses:    []ir.RuleEvaluationStatus{},
		CoverageGaps:    coverageGaps,
		IntegrityIssues: integrityIssues,
		Totals:          totals,
		Redacted:        opts.Redact,
		RedactionCounts: redactionCounts,
	}, nil
}

// evaluateFormatAUsage enforces the critical Kiro epistemic rule:
// when all 4 counters are 0 (or nil) alongside non-zero context_usage_percentage / credits / requests,
// emit UsageUnavailable with ALL billed token lanes nil (NEVER 0!).
func evaluateFormatAUsage(utm *formatAUserTurn) (lanes ir.TokenLanes, unavailable bool) {
	if utm == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
	}
	valOrZero := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	inTok := valOrZero(utm.InputTokenCount)
	outTok := valOrZero(utm.OutputTokenCount)
	crTok := valOrZero(utm.CacheReadInputTokenCount)
	cwTok := valOrZero(utm.CacheWriteInputTokenCount)

	allZero := inTok == 0 && outTok == 0 && crTok == 0 && cwTok == 0
	hasActivity := utm.ContextUsagePercentage > 0 ||
		(utm.FinalContextUsagePercentage != nil && *utm.FinalContextUsagePercentage > 0) ||
		len(utm.MeteringUsage) > 0 ||
		utm.TotalRequestCount > 0 ||
		utm.AssistantResponseLength > 0

	if allZero && hasActivity {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
	}
	if utm.InputTokenCount == nil && utm.OutputTokenCount == nil &&
		utm.CacheReadInputTokenCount == nil && utm.CacheWriteInputTokenCount == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
	}
	if allZero {
		// Even with no recorded activity, Format A hardcodes 0s — treat as unavailable unless non-zero proof exists.
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, true
	}

	copyPtr := func(p *int64) *int64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	return ir.TokenLanes{
		Basis:               ir.UsageProviderExact,
		FreshInputTokens:    copyPtr(utm.InputTokenCount),
		CacheReadTokens:     copyPtr(utm.CacheReadInputTokenCount),
		CacheCreationTokens: copyPtr(utm.CacheWriteInputTokenCount),
		OutputTokens:        copyPtr(utm.OutputTokenCount),
		ReasoningTokens:     nil,
	}, false
}

func formatATurnOutcome(endReason string, resultRaw json.RawMessage) ir.SpanOutcome {
	low := strings.ToLower(endReason)
	if strings.Contains(low, "error") {
		return ir.OutcomeFailed
	}
	if strings.Contains(low, "reject") || strings.Contains(low, "cancel") {
		return ir.OutcomeCancelled
	}
	if len(resultRaw) > 0 {
		var m map[string]any
		if json.Unmarshal(resultRaw, &m) == nil {
			if _, hasErr := m["Err"]; hasErr {
				return ir.OutcomeFailed
			}
		}
	}
	return ir.OutcomeSucceeded
}

func extractKiroAToolInput(toolName string, cat ir.ToolCategory, raw json.RawMessage) (targetPath string, lineRange *[2]int, cmdSig string, isVerify bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil, "", false
	}
	var m map[string]any
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return "", nil, "", false
	}

	// Kiro Format A `read` tool packs files in `operations: [{mode:"Line", path:"...", offset:1, limit:400}]`.
	if ops, ok := m["operations"].([]any); ok {
		for _, item := range ops {
			if op, ok := item.(map[string]any); ok {
				if p, ok := op["path"].(string); ok && strings.TrimSpace(p) != "" {
					targetPath = strings.TrimSpace(p)
					start, hasStart := intFromAny(op, "offset", "start_line")
					end, hasEnd := intFromAny(op, "end_line")
					limit, hasLimit := intFromAny(op, "limit")
					if hasStart && hasEnd && end >= start {
						r := [2]int{start, end}
						lineRange = &r
					} else if hasStart && hasLimit && limit > 0 {
						s := start
						if s <= 0 {
							s = 1
						}
						r := [2]int{s, s + limit - 1}
						lineRange = &r
					}
					break
				}
			}
		}
	}

	if targetPath == "" {
		for _, k := range []string{"path", "file_path", "filePath", "directory"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				targetPath = strings.TrimSpace(v)
				break
			}
		}
	}

	if cmd, ok := m["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		if cat == ir.ToolShell || strings.EqualFold(toolName, "shell") {
			cmdSig = sourceutil.NormalizeCommand(cmd)
			isVerify = sourceutil.IsVerificationCommand(cmd)
		}
	}
	return targetPath, lineRange, cmdSig, isVerify
}

var reExitStatus = regexp.MustCompile(`(?i)exit\s+(?:status|code)\s*:\s*(-?\d+)`)

func extractFormatAToolResultContent(items []struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}) (string, *int) {
	var parts []string
	var exitCode *int
	for _, it := range items {
		switch it.Kind {
		case "text":
			var s string
			if json.Unmarshal(it.Data, &s) == nil {
				parts = append(parts, s)
			} else {
				parts = append(parts, string(it.Data))
			}
		case "json":
			var obj map[string]any
			if json.Unmarshal(it.Data, &obj) == nil {
				if es, ok := obj["exit_status"]; ok && exitCode == nil {
					exitCode = parseExitStatusAny(es)
				}
				if ec, ok := obj["exit_code"]; ok && exitCode == nil {
					exitCode = parseExitStatusAny(ec)
				}
				stdout, hasOut := obj["stdout"].(string)
				stderr, hasErr := obj["stderr"].(string)
				if hasOut || hasErr {
					combined := stdout
					if stderr != "" {
						if combined != "" {
							combined += "\n" + stderr
						} else {
							combined = stderr
						}
					}
					parts = append(parts, combined)
					continue
				}
			}
			parts = append(parts, string(it.Data))
		default:
			if len(it.Data) > 0 {
				parts = append(parts, string(it.Data))
			}
		}
	}
	joined := strings.Join(parts, "\n")
	if exitCode == nil {
		if m := reExitStatus.FindStringSubmatch(joined); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				exitCode = &n
			}
		}
	}
	return joined, exitCode
}

func parseExitStatusAny(v any) *int {
	switch x := v.(type) {
	case float64:
		n := int(x)
		return &n
	case int:
		n := x
		return &n
	case string:
		if m := reExitStatus.FindStringSubmatch(x); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil {
				return &n
			}
		}
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return &n
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Format B: Workspace-Scoped Store (<root>/<ws-hash>/sess_<uuid>/session.json + messages.jsonl)
// ---------------------------------------------------------------------------

type formatBSessionJSON struct {
	SchemaVersion               string   `json:"schemaVersion"`
	DataModelVersion            int      `json:"dataModelVersion"`
	ID                          string   `json:"id"`
	Title                       string   `json:"title"`
	Status                      string   `json:"status"`
	ModelID                     string   `json:"modelId"`
	CreatedAt                   string   `json:"createdAt"`
	LastModifiedAt              string   `json:"lastModifiedAt"`
	CreatedReason               string   `json:"createdReason"`
	ParentSessionID             string   `json:"parentSessionId"`
	RootConversationID          string   `json:"rootConversationId"`
	WorkspacePaths              []string `json:"workspacePaths"`
	RootPaths                   []string `json:"rootPaths"`
	SkillCatalogueContextWindow *struct {
		ModelID string `json:"modelId"`
		Tokens  int64  `json:"tokens"`
	} `json:"skillCatalogueContextWindow"`
}

type formatBEnvelope struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type formatBPayload struct {
	Type              string          `json:"type"`
	TurnID            string          `json:"turnId"`
	ExecutionID       string          `json:"executionId"`
	StopReason        string          `json:"stopReason"`
	Content           json.RawMessage `json:"content"`
	OperationType     string          `json:"operationType"`
	ResponseMessageID string          `json:"responseMessageId"`
	ReasoningModelID  string          `json:"reasoningModelId"`
	ToolCallID        string          `json:"toolCallId"`
	ModelToolUseID    string          `json:"modelToolUseId"`
	ToolName          string          `json:"toolName"`
	Args              json.RawMessage `json:"args"`
	Status            string          `json:"status"`
	Success           *bool           `json:"success"`
	DurationMs        *int64          `json:"durationMs"`
	FilePath          string          `json:"filePath"`
	Key               string          `json:"key"`
	Value             json.RawMessage `json:"value"`
	InteractionType   string          `json:"interactionType"`
	Question          string          `json:"question"`
	Outcome           string          `json:"outcome"`
	SelectedOption    string          `json:"selectedOption"`
	AskID             string          `json:"askId"`
	Meta              *struct {
		Kiro *struct {
			AskID string `json:"askId"`
		} `json:"kiro"`
	} `json:"_meta"`
}

func discoverFormatBFile(sessionJSONPath string, opts adapters.ParseOptions) (ir.TraceSessionSummary, bool) {
	data, jsonInfo, err := readJSONFileReadOnly(sessionJSONPath, 4*1024*1024)
	if err != nil {
		return ir.TraceSessionSummary{}, false
	}
	var sj formatBSessionJSON
	if err := json.Unmarshal(data, &sj); err != nil {
		return ir.TraceSessionSummary{}, false
	}
	sessDir := filepath.Dir(sessionJSONPath)
	nativeID := sj.ID
	if nativeID == "" {
		nativeID = filepath.Base(sessDir)
	}
	if nativeID == "" {
		return ir.TraceSessionSummary{}, false
	}

	msgPath := filepath.Join(sessDir, "messages.jsonl")
	sourcePath := sessionJSONPath
	totalSize := jsonInfo.Size()
	latestMod := jsonInfo.ModTime()
	if mInfo, err := os.Stat(msgPath); err == nil && !mInfo.IsDir() {
		sourcePath = msgPath
		totalSize += mInfo.Size()
		if mInfo.ModTime().After(latestMod) {
			latestMod = mInfo.ModTime()
		}
	}

	var models []string
	seenMod := make(map[string]struct{})
	addMod := func(m string) {
		m = cleanModelName(m)
		if m == "" {
			return
		}
		if _, ok := seenMod[m]; !ok {
			seenMod[m] = struct{}{}
			models = append(models, m)
		}
	}
	addMod(sj.ModelID)
	if sj.SkillCatalogueContextWindow != nil {
		addMod(sj.SkillCatalogueContextWindow.ModelID)
	}

	cwd := ""
	if len(sj.WorkspacePaths) > 0 {
		cwd = sj.WorkspacePaths[0]
	} else if len(sj.RootPaths) > 0 {
		cwd = sj.RootPaths[0]
	}

	var parentID string
	if sj.ParentSessionID != "" {
		parentID = canonicalID(sj.ParentSessionID)
	}

	var wallMs *int64
	if sTS, ok1 := parseISO(sj.CreatedAt); ok1 {
		if uTS, ok2 := parseISO(sj.LastModifiedAt); ok2 {
			d := uTS.Sub(sTS).Milliseconds()
			if d >= 0 {
				wallMs = &d
			}
		}
	}

	updatedISO := sj.LastModifiedAt
	if updatedISO == "" {
		updatedISO = sj.CreatedAt
	}
	if updatedISO == "" {
		updatedISO = latestMod.UTC().Format(time.RFC3339Nano)
	}
	startedISO := sj.CreatedAt
	if startedISO == "" {
		startedISO = updatedISO
	}

	return ir.TraceSessionSummary{
		ID:              canonicalID(nativeID),
		Agent:           ir.AgentKiro,
		NativeSessionID: nativeID,
		Title:           formatTitle(sj.Title, opts, nil),
		CWD:             cwd,
		Models:          models,
		SourcePath:      sourcePath,
		SourceFormat:    ir.FormatDir,
		SourceSizeBytes: totalSize,
		SourceMtimeUnix: latestMod.Unix(),
		StartedAtISO:    startedISO,
		UpdatedAtISO:    updatedISO,
		WallDurationMs:  wallMs,
		IsLiveCandidate: time.Since(latestMod) < 5*time.Minute,
		Integrity:       ir.IntegrityConsistent,
		HeadlineHealth:  ir.HealthUnknown,
		ParentSessionID: parentID,
	}, true
}

var reAgentNoteModel = regexp.MustCompile(`The current model is ([^\s.]+(?:\.[^\s.]+)*)`)

func parseFormatB(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	p := filepath.Clean(summary.SourcePath)
	sessDir := p
	if info, err := os.Stat(p); err == nil && !info.IsDir() {
		sessDir = filepath.Dir(p)
	}
	sessionJSONPath := filepath.Join(sessDir, "session.json")
	messagesPath := filepath.Join(sessDir, "messages.jsonl")

	redactionCounts := make(map[string]int)
	var (
		sj              formatBSessionJSON
		haveSJ          bool
		totalSize       int64
		latestMod       time.Time
		integrityIssues []ir.IntegrityIssue
		coverageGaps    []ir.CoverageGap
		gapSeen         = make(map[string]struct{})
	)

	addGap := func(code ir.CoverageGapCode, scope ir.CoverageGapScope, targetID, reason string) {
		k := string(code) + "|" + string(scope) + "|" + targetID
		if _, ok := gapSeen[k]; ok {
			return
		}
		gapSeen[k] = struct{}{}
		coverageGaps = append(coverageGaps, ir.CoverageGap{
			Code:     code,
			Scope:    scope,
			TargetID: targetID,
			Reason:   reason,
		})
	}

	if data, info, err := readJSONFileReadOnly(sessionJSONPath, 4*1024*1024); err == nil {
		totalSize += info.Size()
		if info.ModTime().After(latestMod) {
			latestMod = info.ModTime()
		}
		if err := json.Unmarshal(data, &sj); err != nil {
			integrityIssues = append(integrityIssues, ir.IntegrityIssue{
				Code:   ir.IntegrityMalformedLine,
				Detail: fmt.Sprintf("format B session.json: %v", err),
			})
		} else {
			haveSJ = true
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("kiro format B: open session.json %q: %w", sessionJSONPath, err)
	}

	nativeID := summary.NativeSessionID
	if haveSJ && sj.ID != "" {
		nativeID = sj.ID
	}
	if nativeID == "" {
		nativeID = filepath.Base(sessDir)
	}

	modelsSeen := make(map[string]struct{})
	var models []string
	addModel := func(m string) {
		m = cleanModelName(m)
		if m == "" {
			return
		}
		if _, ok := modelsSeen[m]; !ok {
			modelsSeen[m] = struct{}{}
			models = append(models, m)
		}
	}
	addModel(sj.ModelID)

	// CRITICAL epistemic rule: ONLY use context_window_tokens when skillCatalogueContextWindow.tokens > 0!
	var windowTokens int64
	if haveSJ && sj.SkillCatalogueContextWindow != nil {
		addModel(sj.SkillCatalogueContextWindow.ModelID)
		if sj.SkillCatalogueContextWindow.Tokens > 0 {
			windowTokens = sj.SkillCatalogueContextWindow.Tokens
		}
	}

	cwd := summary.CWD
	if cwd == "" && haveSJ {
		if len(sj.WorkspacePaths) > 0 {
			cwd = sj.WorkspacePaths[0]
		} else if len(sj.RootPaths) > 0 {
			cwd = sj.RootPaths[0]
		}
	}

	parentSessionID := summary.ParentSessionID
	if parentSessionID == "" && haveSJ && sj.ParentSessionID != "" {
		parentSessionID = canonicalID(sj.ParentSessionID)
	}

	// Discover sibling child subagent sessions in the same workspace directory.
	subagentSessionIDs := discoverFormatBChildren(sessDir, nativeID)

	type turnB struct {
		seq        int
		turnID     string
		spanID     string
		promptText string
		startTS    time.Time
		endTS      time.Time
		outcome    ir.SpanOutcome
		closed     bool
		startRef   *ir.SourceByteRef
	}

	type toolB struct {
		callID      string
		name        string
		argsRaw     json.RawMessage
		startTS     time.Time
		endTS       time.Time
		nativeDurMs *int64
		jobDurMs    *int64
		jobExitCode *int
		sourceRef   ir.SourceByteRef
		resultRef   *ir.SourceByteRef
		gotResult   bool
		outputText  string
		outputBytes int64
		exitCode    *int
		isError     bool
		cancelled   bool
		spanID      string
	}

	type roundB struct {
		seq               int
		turnID            string
		turnSpanID        string
		respMsgID         string
		model             string
		startTS           time.Time
		endTS             time.Time
		anchorTS          time.Time
		sourceRef         ir.SourceByteRef
		textParts         []string
		reasoningParts    []string
		tools             []*toolB
		gotToolResult     bool
		ctxPct            float64
		hasCtxPct         bool
		precedingToolByte int64
	}

	type waitB struct {
		seq            int
		key            string
		toolCallID     string
		modelToolUseID string
		interactionTyp string
		question       string
		turnSpanID     string
		startTS        time.Time
		endTS          time.Time
		resolved       bool
		outcome        ir.SpanOutcome
		sourceRef      ir.SourceByteRef
	}

	type errEventB struct {
		seq        int
		turnSpanID string
		errorType  string
		message    string
		ts         time.Time
		sourceRef  ir.SourceByteRef
	}

	var (
		eventSeq         int
		turns            []*turnB
		turnByID         = make(map[string]*turnB)
		curTurn          *turnB
		roundsRaw        []*roundB
		curRound         *roundB
		toolByID         = make(map[string]*toolB)
		waits            []*waitB
		waitByKey        = make(map[string]*waitB)
		errEvents        []*errEventB
		pendingToolBytes int64
		lastAnchorTS     time.Time
		lastUserPrompt   string
		originTS         time.Time
		latestTS         time.Time
		title            = sj.Title
		sawCtxPct        bool
		hasMessages      bool
	)

	nextSeq := func() int {
		eventSeq++
		return eventSeq
	}

	observeTS := func(ts time.Time) {
		if ts.IsZero() {
			return
		}
		if originTS.IsZero() || ts.Before(originTS) {
			originTS = ts
		}
		if latestTS.IsZero() || ts.After(latestTS) {
			latestTS = ts
		}
	}
	if ts, ok := parseISO(sj.CreatedAt); ok {
		observeTS(ts)
	}
	if ts, ok := parseISO(sj.LastModifiedAt); ok {
		observeTS(ts)
	}

	ensureTurn := func(tid string, ts time.Time, ref *ir.SourceByteRef) *turnB {
		if tid != "" {
			if t, ok := turnByID[tid]; ok {
				curTurn = t
				return t
			}
		}
		if curTurn != nil && !curTurn.closed {
			return curTurn
		}
		idx := len(turns) + 1
		if tid == "" {
			tid = fmt.Sprintf("turn-%d", idx)
		}
		t := &turnB{
			seq:        nextSeq(),
			turnID:     tid,
			spanID:     fmt.Sprintf("span-turn-%d", idx),
			promptText: lastUserPrompt,
			startTS:    ts,
			outcome:    ir.OutcomeUnknown,
			startRef:   ref,
		}
		lastUserPrompt = ""
		turns = append(turns, t)
		turnByID[tid] = t
		curTurn = t
		return t
	}

	startRound := func(t *turnB, respMsgID, model string, ts time.Time, ref ir.SourceByteRef) *roundB {
		r := &roundB{
			seq:               nextSeq(),
			turnID:            t.turnID,
			turnSpanID:        t.spanID,
			respMsgID:         respMsgID,
			model:             model,
			startTS:           ts,
			endTS:             ts,
			anchorTS:          lastAnchorTS,
			sourceRef:         ref,
			precedingToolByte: pendingToolBytes,
		}
		pendingToolBytes = 0
		lastAnchorTS = time.Time{}
		roundsRaw = append(roundsRaw, r)
		curRound = r
		return r
	}

	if mf, err := os.Open(messagesPath); err == nil {
		hasMessages = true
		if mInfo, err := mf.Stat(); err == nil {
			totalSize += mInfo.Size()
			if mInfo.ModTime().After(latestMod) {
				latestMod = mInfo.ModTime()
			}
		}

		reader := bufio.NewReaderSize(mf, 64*1024)
		var byteOffset int64
		lineNum := 0

		for {
			rawLine, readErr := reader.ReadBytes('\n')
			if len(rawLine) > 0 {
				lineNum++
				lineOffset := byteOffset
				byteOffset += int64(len(rawLine))
				trimmedRight := bytes.TrimRight(rawLine, "\r\n")
				trimmed := bytes.TrimSpace(trimmedRight)
				if len(trimmed) > 0 {
					ref := ir.SourceByteRef{
						FilePath:   messagesPath,
						LineStart:  lineNum,
						ByteOffset: lineOffset,
						ByteLength: int64(len(trimmedRight)),
					}
					var env formatBEnvelope
					if err := json.Unmarshal(trimmed, &env); err != nil {
						integrityIssues = append(integrityIssues, ir.IntegrityIssue{
							Code:   ir.IntegrityMalformedLine,
							Detail: fmt.Sprintf("line %d: %v", lineNum, err),
						})
					} else {
						var ts time.Time
						if parsed, ok := parseISO(env.Timestamp); ok {
							ts = parsed
							observeTS(ts)
						}
						var pl formatBPayload
						if err := json.Unmarshal(env.Payload, &pl); err != nil {
							integrityIssues = append(integrityIssues, ir.IntegrityIssue{
								Code:   ir.IntegrityMalformedLine,
								Detail: fmt.Sprintf("line %d payload: %v", lineNum, err),
							})
						} else {
							tid := pl.TurnID
							if tid == "" {
								tid = pl.ExecutionID
							}
							switch pl.Type {
							case "turn_start":
								refCopy := ref
								idx := len(turns) + 1
								if tid == "" {
									tid = fmt.Sprintf("turn-%d", idx)
								}
								t := &turnB{
									seq:        nextSeq(),
									turnID:     tid,
									spanID:     fmt.Sprintf("span-turn-%d", idx),
									promptText: lastUserPrompt,
									startTS:    ts,
									outcome:    ir.OutcomeUnknown,
									startRef:   &refCopy,
								}
								lastUserPrompt = ""
								turns = append(turns, t)
								turnByID[tid] = t
								curTurn = t
								curRound = nil
								lastAnchorTS = ts

							case "turn_end":
								t := ensureTurn(tid, ts, nil)
								if !ts.IsZero() {
									t.endTS = ts
								}
								t.closed = true
								t.outcome = formatBStopOutcome(pl.StopReason)
								curRound = nil

							case "user":
								if content := extractJSONStringOrRaw(pl.Content); content != "" {
									lastUserPrompt = content
									if title == "" && sourceutil.CleanTitleText(content) != "" {
										title = content
									}
								}
								if !ts.IsZero() {
									lastAnchorTS = ts
								}

							case "agent_note":
								if content := extractJSONStringOrRaw(pl.Content); content != "" {
									if m := reAgentNoteModel.FindStringSubmatch(content); len(m) == 2 {
										addModel(m[1])
									}
								}

							case "assistant":
								refCopy := ref
								t := ensureTurn(tid, ts, &refCopy)
								m := cleanModelName(pl.ReasoningModelID)
								if m != "" {
									addModel(m)
								}
								if sj.ModelID != "" {
									m = cleanModelName(sj.ModelID)
								}
								needNewRound := curRound == nil || curRound.gotToolResult || curRound.turnID != t.turnID
								if !needNewRound && pl.ResponseMessageID != "" && curRound.respMsgID != "" && curRound.respMsgID != pl.ResponseMessageID {
									needNewRound = true
								}
								if needNewRound {
									startRound(t, pl.ResponseMessageID, m, ts, ref)
								} else {
									if curRound.respMsgID == "" {
										curRound.respMsgID = pl.ResponseMessageID
									}
									if curRound.model == "" && m != "" {
										curRound.model = m
									}
									if !ts.IsZero() && (curRound.endTS.IsZero() || ts.After(curRound.endTS)) {
										curRound.endTS = ts
									}
								}
								text := extractJSONStringOrRaw(pl.Content)
								if strings.EqualFold(pl.OperationType, "Reasoning") {
									if text != "" {
										curRound.reasoningParts = append(curRound.reasoningParts, text)
									}
								} else if text != "" {
									curRound.textParts = append(curRound.textParts, text)
								}

							case "tool_call":
								refCopy := ref
								t := ensureTurn(tid, ts, &refCopy)
								if curRound == nil || curRound.gotToolResult || curRound.turnID != t.turnID {
									m := ""
									if len(models) > 0 {
										m = models[0]
									}
									startRound(t, "", m, ts, ref)
								}
								tb := &toolB{
									callID:    pl.ToolCallID,
									name:      pl.ToolName,
									argsRaw:   pl.Args,
									startTS:   ts,
									sourceRef: ref,
								}
								curRound.tools = append(curRound.tools, tb)
								if pl.ToolCallID != "" {
									toolByID[pl.ToolCallID] = tb
								}

							case "tool_result":
								outText := extractJSONStringOrRaw(pl.Content)
								outBytes := int64(len(outText))
								pendingToolBytes += outBytes
								if !ts.IsZero() {
									lastAnchorTS = ts
								}
								if curRound != nil {
									curRound.gotToolResult = true
								}
								if tb, ok := toolByID[pl.ToolCallID]; ok {
									tb.gotResult = true
									tb.endTS = ts
									tb.outputText = outText
									tb.outputBytes = outBytes
									refCopy := ref
									tb.resultRef = &refCopy
									if pl.DurationMs != nil && *pl.DurationMs >= 0 {
										v := *pl.DurationMs
										tb.nativeDurMs = &v
									}
									if m := reExitStatus.FindStringSubmatch(outText); len(m) == 2 {
										if n, err := strconv.Atoi(m[1]); err == nil {
											tb.exitCode = &n
										}
									}
									if pl.Success != nil {
										tb.isError = !(*pl.Success)
									} else if strings.EqualFold(pl.Status, "failed") || strings.EqualFold(pl.Status, "error") {
										tb.isError = true
									}
									if strings.EqualFold(pl.Status, "cancelled") || strings.EqualFold(pl.Status, "canceled") {
										tb.cancelled = true
									}
									if tb.exitCode != nil && *tb.exitCode != 0 {
										tb.isError = true
									}
								}

							case "pending_interaction":
								key := pl.ToolCallID
								if key == "" && pl.AskID != "" {
									key = pl.AskID
								}
								if key == "" && pl.Meta != nil && pl.Meta.Kiro != nil {
									key = pl.Meta.Kiro.AskID
								}
								if key == "" {
									key = env.ID
								}
								turnSpanID := "span-session"
								if tid != "" {
									if t, ok := turnByID[tid]; ok {
										turnSpanID = t.spanID
									} else if curTurn != nil {
										turnSpanID = curTurn.spanID
									}
								} else if curTurn != nil {
									turnSpanID = curTurn.spanID
								}
								wb := &waitB{
									seq:            nextSeq(),
									key:            key,
									toolCallID:     pl.ToolCallID,
									modelToolUseID: pl.ModelToolUseID,
									interactionTyp: pl.InteractionType,
									question:       pl.Question,
									turnSpanID:     turnSpanID,
									startTS:        ts,
									outcome:        ir.OutcomeWaiting,
									sourceRef:      ref,
								}
								waits = append(waits, wb)
								if key != "" {
									waitByKey[key] = wb
								}

							case "interaction_resolved":
								var wb *waitB
								if pl.ToolCallID != "" {
									wb = waitByKey[pl.ToolCallID]
								}
								if wb == nil && pl.AskID != "" {
									wb = waitByKey[pl.AskID]
								}
								if wb == nil && pl.Meta != nil && pl.Meta.Kiro != nil && pl.Meta.Kiro.AskID != "" {
									wb = waitByKey[pl.Meta.Kiro.AskID]
								}
								if wb != nil {
									wb.resolved = true
									wb.endTS = ts
									if pl.ModelToolUseID != "" {
										wb.modelToolUseID = pl.ModelToolUseID
									}
									lowSel := strings.ToLower(pl.SelectedOption)
									lowOut := strings.ToLower(pl.Outcome)
									if strings.Contains(lowSel, "reject") || strings.Contains(lowSel, "deny") || strings.Contains(lowOut, "reject") {
										wb.outcome = ir.OutcomeBlocked
									} else if strings.Contains(lowOut, "cancel") {
										wb.outcome = ir.OutcomeCancelled
									} else {
										wb.outcome = ir.OutcomeSucceeded
									}
								}

							case "session_metadata":
								switch pl.Key {
								case "contextUsage":
									var cv struct {
										UsagePercentage float64 `json:"usagePercentage"`
									}
									if json.Unmarshal(pl.Value, &cv) == nil && cv.UsagePercentage > 0 {
										sawCtxPct = true
										if curRound != nil {
											curRound.ctxPct = cv.UsagePercentage
											curRound.hasCtxPct = true
										}
									}
								case "job":
									var jv struct {
										JobID          string `json:"jobId"`
										CardToolCallID string `json:"cardToolCallId"`
										DurationMs     *int64 `json:"durationMs"`
										Details        *struct {
											ExitCode *int `json:"exitCode"`
										} `json:"details"`
									}
									if json.Unmarshal(pl.Value, &jv) == nil {
										id := jv.CardToolCallID
										if id == "" {
											id = jv.JobID
										}
										if tb, ok := toolByID[id]; ok {
											if jv.DurationMs != nil && *jv.DurationMs >= 0 {
												v := *jv.DurationMs
												tb.jobDurMs = &v
											}
											if jv.Details != nil && jv.Details.ExitCode != nil {
												v := *jv.Details.ExitCode
												tb.jobExitCode = &v
											}
										}
									}
								case "displayError":
									var evErr struct {
										Message   string `json:"message"`
										ErrorType string `json:"errorType"`
									}
									if json.Unmarshal(pl.Value, &evErr) == nil {
										turnSpanID := "span-session"
										if tid != "" {
											if t, ok := turnByID[tid]; ok {
												turnSpanID = t.spanID
											} else if curTurn != nil {
												turnSpanID = curTurn.spanID
											}
										} else if curTurn != nil {
											turnSpanID = curTurn.spanID
										}
										errEvents = append(errEvents, &errEventB{
											seq:        nextSeq(),
											turnSpanID: turnSpanID,
											errorType:  evErr.ErrorType,
											message:    evErr.Message,
											ts:         ts,
											sourceRef:  ref,
										})
									}
								}
							}
						}
					}
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				mf.Close()
				return nil, fmt.Errorf("kiro format B: read %q: %w", messagesPath, readErr)
			}
		}
		mf.Close()
	} else if !haveSJ {
		return nil, fmt.Errorf("kiro format B: neither session.json nor messages.jsonl readable in %q: %w", sessDir, err)
	}

	offsetOf := func(ts time.Time) *int64 {
		if ts.IsZero() || originTS.IsZero() {
			return nil
		}
		d := ts.Sub(originTS).Milliseconds()
		return &d
	}

	var rootStartMs, rootEndMs, rootDurMs *int64
	var originISO, updatedISO string
	if !originTS.IsZero() {
		originISO = originTS.UTC().Format(time.RFC3339Nano)
		rootStartMs = ir.Int64Ptr(0)
	}
	if !latestTS.IsZero() {
		updatedISO = latestTS.UTC().Format(time.RFC3339Nano)
	} else if originISO != "" {
		updatedISO = originISO
	} else if !latestMod.IsZero() {
		updatedISO = latestMod.UTC().Format(time.RFC3339Nano)
		originISO = updatedISO
	}
	if originISO == "" {
		originISO = updatedISO
	}
	if !originTS.IsZero() && !latestTS.IsZero() {
		d := latestTS.Sub(originTS).Milliseconds()
		if d >= 0 {
			rootEndMs = ir.Int64Ptr(d)
			rootDurMs = ir.Int64Ptr(d)
		}
	}

	clockDomains := []ir.ClockDomain{
		{
			ClockDomainID: "root",
			Kind:          ir.ClockDomainRoot,
			Label:         "Main session",
			OriginWallISO: originISO,
			ExtentMs:      rootDurMs,
		},
	}

	sessOutcome := ir.OutcomeSucceeded
	if strings.EqualFold(sj.Status, "failed") {
		sessOutcome = ir.OutcomeFailed
	}

	var spans []ir.TraceSpan
	spans = append(spans, ir.TraceSpan{
		SpanID:           "span-session",
		ClockDomainID:    "root",
		Kind:             ir.SpanSession,
		Label:            "Kiro CLI session (Format B)",
		StartOffsetMs:    rootStartMs,
		EndOffsetMs:      rootEndMs,
		DurationMs:       rootDurMs,
		WallStartISO:     originISO,
		Outcome:          sessOutcome,
		StartObserved:    true,
		TerminalObserved: true,
	})

	// Group rounds, waits, and errors under their enclosing turn in exact chronological
	// sequence order so spans ALWAYS obey Session -> Turn k -> Turn k's children -> Turn k+1.
	type turnChildB struct {
		seq   int
		round *roundB
		wait  *waitB
		errEv *errEventB
	}
	type sessionEntryB struct {
		seq     int
		turnIdx int
		turn    *turnB
		wait    *waitB
		errEv   *errEventB
	}

	turnSpanExists := make(map[string]bool, len(turns))
	sessionEntries := make([]sessionEntryB, 0, len(turns)+len(waits)+len(errEvents))
	for i, t := range turns {
		turnSpanExists[t.spanID] = true
		sessionEntries = append(sessionEntries, sessionEntryB{
			seq:     t.seq,
			turnIdx: i,
			turn:    t,
		})
	}

	childrenByTurn := make(map[string][]turnChildB, len(turns))
	for _, rb := range roundsRaw {
		childrenByTurn[rb.turnSpanID] = append(childrenByTurn[rb.turnSpanID], turnChildB{
			seq:   rb.seq,
			round: rb,
		})
	}
	for _, wb := range waits {
		if turnSpanExists[wb.turnSpanID] {
			childrenByTurn[wb.turnSpanID] = append(childrenByTurn[wb.turnSpanID], turnChildB{
				seq:  wb.seq,
				wait: wb,
			})
		} else {
			wb.turnSpanID = "span-session"
			sessionEntries = append(sessionEntries, sessionEntryB{
				seq:  wb.seq,
				wait: wb,
			})
		}
	}
	for _, ee := range errEvents {
		if turnSpanExists[ee.turnSpanID] {
			childrenByTurn[ee.turnSpanID] = append(childrenByTurn[ee.turnSpanID], turnChildB{
				seq:   ee.seq,
				errEv: ee,
			})
		} else {
			ee.turnSpanID = "span-session"
			sessionEntries = append(sessionEntries, sessionEntryB{
				seq:   ee.seq,
				errEv: ee,
			})
		}
	}

	sort.SliceStable(sessionEntries, func(i, j int) bool {
		return sessionEntries[i].seq < sessionEntries[j].seq
	})
	for tid := range childrenByTurn {
		kids := childrenByTurn[tid]
		sort.SliceStable(kids, func(i, j int) bool {
			return kids[i].seq < kids[j].seq
		})
		childrenByTurn[tid] = kids
	}

	// Pre-assign deterministic tool span IDs in emission order so SpanWait DependencySpanIDs
	// always resolve cleanly even if an interaction arrives before or after its tool_call.
	preToolCounter := 0
	for _, ent := range sessionEntries {
		if ent.turn == nil {
			continue
		}
		for _, ch := range childrenByTurn[ent.turn.spanID] {
			if ch.round == nil {
				continue
			}
			for _, tb := range ch.round.tools {
				preToolCounter++
				tb.spanID = fmt.Sprintf("span-tool-%d", preToolCounter)
			}
		}
	}

	rounds := make([]ir.TraceRound, 0, len(roundsRaw))
	toolCounter := 0
	waitCounter := 0
	errCounter := 0
	var totalToolOutputBytes int64
	defaultModel := ""
	if len(models) > 0 {
		defaultModel = models[0]
	}

	emitWaitSpan := func(wb *waitB, roundIdxPtr *int) {
		waitCounter++
		waitSpanID := fmt.Sprintf("span-wait-%d", waitCounter)
		sOff := offsetOf(wb.startTS)
		var eOff, durMs *int64
		if wb.resolved && !wb.endTS.IsZero() {
			eOff = offsetOf(wb.endTS)
			if !wb.startTS.IsZero() {
				d := wb.endTS.Sub(wb.startTS).Milliseconds()
				if d >= 0 {
					durMs = &d
				} else {
					integrityIssues = append(integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityNegativeDuration,
						SpanID: waitSpanID,
						Detail: fmt.Sprintf("approval wait duration %dms < 0", d),
					})
				}
			}
		}

		var deps []string
		if linked := findToolForWait(wb.modelToolUseID, wb.toolCallID, toolByID); linked != nil && linked.spanID != "" {
			deps = []string{linked.spanID}
		}

		label := "Approval wait"
		if wb.interactionTyp != "" {
			label = "Approval wait (" + wb.interactionTyp + ")"
		}
		var wallISO string
		if !wb.startTS.IsZero() {
			wallISO = wb.startTS.UTC().Format(time.RFC3339Nano)
		}
		var rPtr *int
		if roundIdxPtr != nil {
			v := *roundIdxPtr
			rPtr = &v
		}
		refCopy := wb.sourceRef
		spans = append(spans, ir.TraceSpan{
			SpanID:            waitSpanID,
			ParentSpanID:      wb.turnSpanID,
			DependencySpanIDs: deps,
			ClockDomainID:     "root",
			Kind:              ir.SpanWait,
			Label:             label,
			RoundIndex:        rPtr,
			StartOffsetMs:     sOff,
			EndOffsetMs:       eOff,
			DurationMs:        durMs,
			WallStartISO:      wallISO,
			Outcome:           wb.outcome,
			TextPreview:       sourceutil.FormatPreview(wb.question, opts, redactionCounts),
			StartObserved:     true,
			TerminalObserved:  wb.resolved,
			SourceRef:         &refCopy,
		})
	}

	emitErrSpan := func(ee *errEventB, roundIdxPtr *int) {
		errCounter++
		errSpanID := fmt.Sprintf("span-error-%d", errCounter)
		off := offsetOf(ee.ts)
		var wallISO string
		if !ee.ts.IsZero() {
			wallISO = ee.ts.UTC().Format(time.RFC3339Nano)
		}
		label := "Error"
		if ee.errorType != "" {
			label = "Error: " + ee.errorType
		}
		var rPtr *int
		if roundIdxPtr != nil {
			v := *roundIdxPtr
			rPtr = &v
		}
		refCopy := ee.sourceRef
		spans = append(spans, ir.TraceSpan{
			SpanID:           errSpanID,
			ParentSpanID:     ee.turnSpanID,
			ClockDomainID:    "root",
			Kind:             ir.SpanErrorEvent,
			Label:            label,
			RoundIndex:       rPtr,
			StartOffsetMs:    off,
			EndOffsetMs:      off,
			DurationMs:       ir.Int64Ptr(0),
			WallStartISO:     wallISO,
			Outcome:          ir.OutcomeFailed,
			TextPreview:      sourceutil.FormatPreview(ee.message, opts, redactionCounts),
			StartObserved:    true,
			TerminalObserved: true,
			SourceRef:        &refCopy,
		})
	}

	for _, ent := range sessionEntries {
		if ent.wait != nil {
			emitWaitSpan(ent.wait, nil)
			continue
		}
		if ent.errEv != nil {
			emitErrSpan(ent.errEv, nil)
			continue
		}
		t := ent.turn
		sOff := offsetOf(t.startTS)
		eOff := offsetOf(t.endTS)
		var dur *int64
		if !t.startTS.IsZero() && !t.endTS.IsZero() {
			d := t.endTS.Sub(t.startTS).Milliseconds()
			if d >= 0 {
				dur = &d
			} else {
				integrityIssues = append(integrityIssues, ir.IntegrityIssue{
					Code:   ir.IntegrityNegativeDuration,
					SpanID: t.spanID,
					Detail: fmt.Sprintf("turn duration %dms < 0", d),
				})
			}
		}
		var wallISO string
		if !t.startTS.IsZero() {
			wallISO = t.startTS.UTC().Format(time.RFC3339Nano)
		}
		turnPreview := ""
		if t.promptText != "" {
			turnPreview = sourceutil.FormatPreview(t.promptText, opts, redactionCounts)
		}
		spans = append(spans, ir.TraceSpan{
			SpanID:           t.spanID,
			ParentSpanID:     "span-session",
			ClockDomainID:    "root",
			Kind:             ir.SpanTurn,
			Label:            fmt.Sprintf("Turn %d", ent.turnIdx+1),
			StartOffsetMs:    sOff,
			EndOffsetMs:      eOff,
			DurationMs:       dur,
			WallStartISO:     wallISO,
			Outcome:          t.outcome,
			TextPreview:      turnPreview,
			StartObserved:    true,
			TerminalObserved: t.closed,
			SourceRef:        t.startRef,
		})

		var lastTurnRoundIdx *int
		for _, ch := range childrenByTurn[t.spanID] {
			if ch.wait != nil {
				emitWaitSpan(ch.wait, lastTurnRoundIdx)
				continue
			}
			if ch.errEv != nil {
				emitErrSpan(ch.errEv, lastTurnRoundIdx)
				continue
			}
			rb := ch.round
			rIdx := len(rounds)
			roundIdxCopy := rIdx
			lastTurnRoundIdx = &roundIdxCopy
			roundSpanID := fmt.Sprintf("span-round-%d", rIdx+1)
			model := rb.model
			if model == "" {
				model = defaultModel
			}

			startTS := rb.anchorTS
			if startTS.IsZero() || (!rb.startTS.IsZero() && startTS.After(rb.startTS)) {
				startTS = rb.startTS
			}
			endTS := rb.endTS
			if endTS.IsZero() {
				endTS = startTS
			}
			rStartOff := offsetOf(startTS)
			rEndOff := offsetOf(endTS)
			var rDurMs *int64
			if !startTS.IsZero() && !endTS.IsZero() {
				d := endTS.Sub(startTS).Milliseconds()
				if d >= 0 {
					rDurMs = &d
				}
			}
			var rWallISO string
			if !startTS.IsZero() {
				rWallISO = startTS.UTC().Format(time.RFC3339Nano)
			}

			// Billed tokens are always unavailable in Kiro Format B.
			lanes := ir.TokenLanes{Basis: ir.UsageUnavailable}
			// ONLY compute estimated ContextOccupancyTokens when skillCatalogueContextWindow.tokens > 0!
			var occ *int64
			occBasis := ir.OccupancyUnavailable
			var winPtr *int64
			if rb.hasCtxPct {
				occ, occBasis, winPtr = computeEstimatedOccupancy(rb.ctxPct, windowTokens)
			} else if windowTokens > 0 {
				w := windowTokens
				winPtr = &w
			}

			var textPreview string
			if len(rb.textParts) > 0 {
				textPreview = sourceutil.FormatPreview(strings.Join(rb.textParts, "\n"), opts, redactionCounts)
			}

			lanesCopy := lanes
			refCopy := rb.sourceRef
			spans = append(spans, ir.TraceSpan{
				SpanID:           roundSpanID,
				ParentSpanID:     t.spanID,
				ClockDomainID:    "root",
				Kind:             ir.SpanModelRound,
				Label:            roundLabel(rIdx+1, model),
				RoundIndex:       ir.IntPtr(rIdx),
				StartOffsetMs:    rStartOff,
				EndOffsetMs:      rEndOff,
				DurationMs:       rDurMs,
				WallStartISO:     rWallISO,
				Outcome:          ir.OutcomeSucceeded,
				Usage:            &lanesCopy,
				TextPreview:      textPreview,
				StartObserved:    true,
				TerminalObserved: true,
				SourceRef:        &refCopy,
			})

			if len(rb.reasoningParts) > 0 {
				spans = append(spans, ir.TraceSpan{
					SpanID:           fmt.Sprintf("span-thinking-%d", rIdx+1),
					ParentSpanID:     roundSpanID,
					ClockDomainID:    "root",
					Kind:             ir.SpanThinking,
					Label:            "Reasoning",
					RoundIndex:       ir.IntPtr(rIdx),
					StartOffsetMs:    rStartOff,
					EndOffsetMs:      rEndOff,
					DurationMs:       rDurMs,
					WallStartISO:     rWallISO,
					Outcome:          ir.OutcomeSucceeded,
					TextPreview:      sourceutil.FormatPreview(strings.Join(rb.reasoningParts, "\n"), opts, redactionCounts),
					StartObserved:    true,
					TerminalObserved: true,
					SourceRef:        &refCopy,
				})
			}

			toolSpanIDs := make([]string, 0, len(rb.tools))
			for _, tb := range rb.tools {
				toolCounter++
				toolSpanID := tb.spanID
				if toolSpanID == "" {
					toolSpanID = fmt.Sprintf("span-tool-%d", toolCounter)
					tb.spanID = toolSpanID
				}
				toolSpanIDs = append(toolSpanIDs, toolSpanID)

				cat := sourceutil.ClassifyToolCategory(tb.name)
				targetPath, lineRange, cmdSig, isVerify := extractKiroBToolInput(tb.name, cat, tb.argsRaw)
				argsStr := strings.TrimSpace(string(tb.argsRaw))
				argsBytes := int64(len(argsStr))

				tStartOff := offsetOf(tb.startTS)
				var tEndOff, tDurMs *int64
				var tWallISO string
				if !tb.startTS.IsZero() {
					tWallISO = tb.startTS.UTC().Format(time.RFC3339Nano)
				}

				srcRef := tb.sourceRef
				detail := &ir.ToolSpanDetail{
					ToolName:          tb.name,
					ToolCategory:      cat,
					CallID:            tb.callID,
					TargetPath:        targetPath,
					TargetLineRange:   lineRange,
					CommandSignature:  cmdSig,
					IsVerificationCmd: isVerify,
					ArgsBytes:         ir.Int64Ptr(argsBytes),
					ArgsHash:          sourceutil.HashPrefix16(argsStr),
					ArgsPreview:       sourceutil.FormatPreview(argsStr, opts, redactionCounts),
					SourceRef:         &srcRef,
				}

				outcome := ir.OutcomeUnknown
				termObserved := false
				if tb.gotResult {
					termObserved = true
					totalToolOutputBytes += tb.outputBytes
					detail.OutputBytes = ir.Int64Ptr(tb.outputBytes)
					detail.OutputEstimatedTokens = ir.Int64Ptr(sourceutil.EstimatedTokens(tb.outputBytes))
					detail.OutputHash = sourceutil.HashPrefix16(tb.outputText)
					detail.OutputPreview = sourceutil.FormatPreview(tb.outputText, opts, redactionCounts)
					detail.ResultSourceRef = tb.resultRef
					ec := tb.exitCode
					if ec == nil && tb.jobExitCode != nil {
						ec = tb.jobExitCode
					}
					detail.ExitCode = ec
					isErr := tb.isError || (ec != nil && *ec != 0)
					detail.IsError = ir.BoolPtr(isErr)
					if tb.cancelled {
						outcome = ir.OutcomeCancelled
					} else if isErr {
						outcome = ir.OutcomeFailed
						detail.ErrorKind = "tool_error"
					} else {
						outcome = ir.OutcomeSucceeded
					}

					// Duration: prefer native durationMs, else exact timestamp delta.
					if tb.nativeDurMs != nil {
						v := *tb.nativeDurMs
						tDurMs = &v
						tEndOff = offsetOf(tb.endTS)
						if tEndOff == nil && tStartOff != nil {
							e := *tStartOff + v
							tEndOff = &e
						}
					} else if !tb.startTS.IsZero() && !tb.endTS.IsZero() {
						tEndOff = offsetOf(tb.endTS)
						d := tb.endTS.Sub(tb.startTS).Milliseconds()
						if d >= 0 {
							tDurMs = &d
						} else {
							integrityIssues = append(integrityIssues, ir.IntegrityIssue{
								Code:   ir.IntegrityNegativeDuration,
								SpanID: toolSpanID,
								Detail: fmt.Sprintf("Format B tool %s duration %dms < 0", tb.name, d),
							})
						}
					} else if tb.jobDurMs != nil {
						v := *tb.jobDurMs
						tDurMs = &v
					} else {
						addGap(ir.GapToolDurationUnmeasured, ir.GapScopeSpan, toolSpanID,
							"missing timestamps for Format B tool duration")
					}
				} else {
					integrityIssues = append(integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityUnresolvedTerminalSpan,
						SpanID: toolSpanID,
						Detail: fmt.Sprintf("Format B tool_call %q (%s) has no matching tool_result", tb.callID, tb.name),
					})
				}

				toolLabel := tb.name
				if targetPath != "" {
					toolLabel = tb.name + " " + filepath.Base(targetPath)
				} else if cmdSig != "" {
					toolLabel = tb.name + ": " + sourceutil.TruncatePreview(cmdSig, 48)
				}

				spans = append(spans, ir.TraceSpan{
					SpanID:           toolSpanID,
					ParentSpanID:     roundSpanID,
					ClockDomainID:    "root",
					Kind:             ir.SpanToolCall,
					Label:            toolLabel,
					RoundIndex:       ir.IntPtr(rIdx),
					StartOffsetMs:    tStartOff,
					EndOffsetMs:      tEndOff,
					DurationMs:       tDurMs,
					WallStartISO:     tWallISO,
					Outcome:          outcome,
					Tool:             detail,
					StartObserved:    true,
					TerminalObserved: termObserved,
					SourceRef:        &srcRef,
				})
			}

			rounds = append(rounds, ir.TraceRound{
				RoundIndex:               rIdx,
				TurnID:                   rb.turnID,
				ClockDomainID:            "root",
				SpanID:                   roundSpanID,
				Model:                    model,
				StartOffsetMs:            rStartOff,
				DurationMs:               rDurMs,
				WallStartISO:             rWallISO,
				Usage:                    lanes,
				ContextOccupancyTokens:   occ,
				ContextOccupancyBasis:    occBasis,
				ContextWindowLimitTokens: winPtr,
				PrecedingToolOutputBytes: rb.precedingToolByte,
				ToolCallSpanIDs:          toolSpanIDs,
			})
		}
	}

	computeRoundContextDeltas(rounds)

	// Mandatory Kiro Format B coverage gaps.
	tokenReason := "Kiro CLI Format B omits billed token counters (only credit splits and context usage percentages are emitted)"
	if sawCtxPct && windowTokens <= 0 {
		tokenReason = "Kiro CLI Format B omits billed token counters and skillCatalogueContextWindow.tokens, so context usage percentage cannot be converted to tokens without guessing"
	}
	addGap(ir.GapTokenUsageUnreported, ir.GapScopeSession, "", tokenReason)
	addGap(ir.GapCompactionEventsImplicitOnly, ir.GapScopeSession, "",
		"Kiro CLI Format B does not emit explicit compaction markers")

	sourcePath := sessionJSONPath
	if hasMessages {
		sourcePath = messagesPath
	}
	integrity := ir.IntegrityConsistent
	if len(integrityIssues) > 0 {
		integrity = ir.IntegrityDegraded
	}
	if len(redactionCounts) == 0 {
		redactionCounts = nil
	}

	sessID := summary.ID
	if sessID == "" {
		sessID = canonicalID(nativeID)
	}

	totals := computeBasicTotals(rounds, spans, totalToolOutputBytes)

	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              sessID,
			Agent:           ir.AgentKiro,
			NativeSessionID: nativeID,
			Title:           formatTitle(title, opts, redactionCounts),
			CWD:             cwd,
			Models:          models,
			SourcePath:      sourcePath,
			SourceFormat:    ir.FormatDir,
			SourceSizeBytes: totalSize,
			SourceMtimeUnix: latestMod.Unix(),
			StartedAtISO:    originISO,
			UpdatedAtISO:    updatedISO,
			WallDurationMs:  rootDurMs,
			IsLiveCandidate: time.Since(latestMod) < 5*time.Minute,
			RoundCount:      ir.IntPtr(len(rounds)),
			ToolCallCount:   ir.IntPtr(toolCounter),
			Integrity:       integrity,
			HeadlineHealth:  ir.HealthUnknown,
			ParentSessionID: parentSessionID,
		},
		IRVersion:          ir.IRVersion,
		ClockDomains:       clockDomains,
		Rounds:             rounds,
		Spans:              spans,
		Compactions:        []ir.CompactionMarker{},
		CacheBreaks:        []ir.CacheBreakMarker{},
		Findings:           []ir.DiagnosticFinding{},
		RuleStatuses:       []ir.RuleEvaluationStatus{},
		CoverageGaps:       coverageGaps,
		IntegrityIssues:    integrityIssues,
		SubagentSessionIDs: subagentSessionIDs,
		Totals:             totals,
		Redacted:           opts.Redact,
		RedactionCounts:    redactionCounts,
	}, nil
}

func discoverFormatBChildren(sessDir, parentNativeID string) []string {
	if parentNativeID == "" {
		return nil
	}
	wsDir := filepath.Dir(sessDir)
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		return nil
	}
	var children []string
	for _, ent := range entries {
		if !ent.IsDir() || !strings.HasPrefix(ent.Name(), "sess_") {
			continue
		}
		candDir := filepath.Join(wsDir, ent.Name())
		if filepath.Clean(candDir) == filepath.Clean(sessDir) {
			continue
		}
		data, _, err := readJSONFileReadOnly(filepath.Join(candDir, "session.json"), 1024*1024)
		if err != nil {
			continue
		}
		var child formatBSessionJSON
		if json.Unmarshal(data, &child) == nil && child.ParentSessionID == parentNativeID {
			cid := child.ID
			if cid == "" {
				cid = ent.Name()
			}
			children = append(children, canonicalID(cid))
		}
	}
	sort.Strings(children)
	return children
}

func findToolForWait[T any](modelToolUseID, waitToolCallID string, byID map[string]*T) *T {
	if modelToolUseID != "" {
		if t, ok := byID[modelToolUseID]; ok {
			return t
		}
	}
	if waitToolCallID != "" {
		if t, ok := byID[waitToolCallID]; ok {
			return t
		}
		// Kiro Format B prefixes interaction toolCallId with "run_command_" or "invoke_subagent_".
		for _, prefix := range []string{"run_command_", "invoke_subagent_", "execute_bash_"} {
			if strings.HasPrefix(waitToolCallID, prefix) {
				stripped := strings.TrimPrefix(waitToolCallID, prefix)
				if t, ok := byID[stripped]; ok {
					return t
				}
			}
		}
		if idx := strings.Index(waitToolCallID, "toolu_"); idx > 0 {
			if t, ok := byID[waitToolCallID[idx:]]; ok {
				return t
			}
		}
	}
	return nil
}

func formatBStopOutcome(stopReason string) ir.SpanOutcome {
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "end_turn", "completed", "success", "":
		return ir.OutcomeSucceeded
	case "error", "failed":
		return ir.OutcomeFailed
	case "cancelled", "canceled":
		return ir.OutcomeCancelled
	case "interrupted":
		return ir.OutcomeInterrupted
	default:
		return ir.OutcomeUnknown
	}
}

func extractKiroBToolInput(toolName string, cat ir.ToolCategory, raw json.RawMessage) (targetPath string, lineRange *[2]int, cmdSig string, isVerify bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil, "", false
	}
	var m map[string]any
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return "", nil, "", false
	}
	for _, k := range []string{"path", "filePath", "file_path", "includePattern", "directory"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			targetPath = strings.TrimSpace(v)
			break
		}
	}

	start, hasStart := intFromAny(m, "offset", "startLine", "start_line")
	end, hasEnd := intFromAny(m, "endLine", "end_line")
	limit, hasLimit := intFromAny(m, "limit")
	if hasStart && hasEnd && end >= start {
		r := [2]int{start, end}
		lineRange = &r
	} else if hasStart && hasLimit && limit > 0 {
		s := start
		if s <= 0 {
			s = 1
		}
		r := [2]int{s, s + limit - 1}
		lineRange = &r
	}

	if cmd, ok := m["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		if cat == ir.ToolShell || strings.EqualFold(toolName, "execute_bash") {
			cmdSig = sourceutil.NormalizeCommand(cmd)
			isVerify = sourceutil.IsVerificationCommand(cmd)
		}
	}
	return targetPath, lineRange, cmdSig, isVerify
}

// ---------------------------------------------------------------------------
// Shared Helpers
// ---------------------------------------------------------------------------

func computeEstimatedOccupancy(pct float64, windowTokens int64) (*int64, ir.ContextOccupancyBasis, *int64) {
	var winPtr *int64
	if windowTokens > 0 {
		w := windowTokens
		winPtr = &w
	}
	if pct > 0 && windowTokens > 0 {
		occ := int64(math.Round((pct / 100.0) * float64(windowTokens)))
		return &occ, ir.OccupancyRuntimeEstimated, winPtr
	}
	return nil, ir.OccupancyUnavailable, winPtr
}

func computeRoundContextDeltas(rounds []ir.TraceRound) {
	var prevOcc *int64
	for i := range rounds {
		if rounds[i].ContextOccupancyTokens != nil {
			if prevOcc != nil {
				d := *rounds[i].ContextOccupancyTokens - *prevOcc
				rounds[i].ContextDeltaTokens = &d
			}
			v := *rounds[i].ContextOccupancyTokens
			prevOcc = &v
		}
	}
}

func roundLabel(n int, model string) string {
	if model != "" {
		return fmt.Sprintf("Model round %d (%s)", n, model)
	}
	return fmt.Sprintf("Model round %d", n)
}

func cleanModelName(m string) string {
	m = strings.TrimSpace(m)
	m = strings.TrimPrefix(m, "qdev::")
	return m
}

func formatTitle(raw string, opts adapters.ParseOptions, counts map[string]int) string {
	raw = sourceutil.CleanTitleText(raw)
	if raw == "" {
		return ""
	}
	tOpts := opts
	if tOpts.MaxPreviewRunes <= 0 || tOpts.MaxPreviewRunes > 120 {
		tOpts.MaxPreviewRunes = 120
	}
	return sourceutil.NormalizeCommand(sourceutil.FormatPreview(raw, tOpts, counts))
}

func extractJSONStringOrRaw(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	}
	return string(trimmed)
}

func intFromAny(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			return int(n), true
		case int:
			return n, true
		case int64:
			return int(n), true
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func parseISO(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func computeBasicTotals(rounds []ir.TraceRound, spans []ir.TraceSpan, totalToolOutputBytes int64) ir.SessionTotals {
	var (
		freshSum, cacheReadSum, cacheCreateSum, outSum, reasonSum int64
		freshRep, cacheReadRep, cacheCreateRep, outRep, reasonRep int
		obs                                                       = len(rounds)
		peakCtx                                                   *int64
		peakBasis                                                 ir.ContextOccupancyBasis
	)

	for _, r := range rounds {
		u := r.Usage
		if u.Basis == ir.UsageProviderExact || u.Basis == ir.UsageProviderPartial {
			if u.FreshInputTokens != nil {
				freshSum += *u.FreshInputTokens
				freshRep++
			}
			if u.CacheReadTokens != nil {
				cacheReadSum += *u.CacheReadTokens
				cacheReadRep++
			}
			if u.CacheCreationTokens != nil {
				cacheCreateSum += *u.CacheCreationTokens
				cacheCreateRep++
			}
			if u.OutputTokens != nil {
				outSum += *u.OutputTokens
				outRep++
			}
			if u.ReasoningTokens != nil {
				reasonSum += *u.ReasoningTokens
				reasonRep++
			}
		}
		if r.ContextOccupancyTokens != nil {
			if peakCtx == nil || *r.ContextOccupancyTokens > *peakCtx {
				v := *r.ContextOccupancyTokens
				peakCtx = &v
				peakBasis = r.ContextOccupancyBasis
			}
		}
	}

	makeLane := func(sum int64, rep, total int) ir.LaneSubtotal {
		if rep == 0 {
			return ir.LaneSubtotal{Sum: nil, Reported: 0, Observed: total, IsLowerBound: false}
		}
		v := sum
		return ir.LaneSubtotal{Sum: &v, Reported: rep, Observed: total, IsLowerBound: rep < total}
	}

	var summedWork int64
	haveWork := false
	for _, sp := range spans {
		if (sp.Kind == ir.SpanModelRound || sp.Kind == ir.SpanToolCall) && sp.DurationMs != nil {
			summedWork += *sp.DurationMs
			haveWork = true
		}
	}
	var summedWorkPtr *int64
	if haveWork {
		summedWorkPtr = &summedWork
	}

	return ir.SessionTotals{
		BilledUsage: ir.BilledUsageTotals{
			FreshInput:    makeLane(freshSum, freshRep, obs),
			CacheRead:     makeLane(cacheReadSum, cacheReadRep, obs),
			CacheCreation: makeLane(cacheCreateSum, cacheCreateRep, obs),
			Output:        makeLane(outSum, outRep, obs),
			Reasoning:     makeLane(reasonSum, reasonRep, obs),
		},
		OverallCacheHitRate:  nil,
		PeakContextTokens:    peakCtx,
		PeakContextBasis:     peakBasis,
		SummedWorkMs:         summedWorkPtr,
		TotalToolOutputBytes: totalToolOutputBytes,
	}
}
