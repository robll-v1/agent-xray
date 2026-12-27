// Package claudecode implements the strictly read-only Agent X-Ray adapter for
// Claude Code session JSONL logs (~/.claude/projects/<encoded-cwd>/<uuid>.jsonl).
package claudecode

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/adapters/sourceutil"
	"agent-xray/internal/ir"
)

// Adapter implements adapters.Adapter for Claude Code.
type Adapter struct{}

// New returns a new read-only Claude Code adapter.
func New() adapters.Adapter {
	return &Adapter{}
}

// Kind returns ir.AgentClaudeCode.
func (a *Adapter) Kind() ir.AgentKind {
	return ir.AgentClaudeCode
}

// DefaultRoots returns the default Claude Code project logs directory.
func (a *Adapter) DefaultRoots(homeDir string) []string {
	if homeDir == "" {
		return nil
	}
	return []string{filepath.Join(homeDir, ".claude", "projects")}
}

// Discover scans Claude Code project roots for primary and subagent JSONL session files.
func (a *Adapter) Discover(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
	type discoveredFile struct {
		path            string
		parentSessionID string
		indexTitle      string
	}

	seenPaths := make(map[string]struct{})
	var candidates []discoveredFile

	addCandidate := func(path, parentID, indexTitle string) {
		clean := filepath.Clean(path)
		if _, dup := seenPaths[clean]; dup {
			return
		}
		seenPaths[clean] = struct{}{}
		candidates = append(candidates, discoveredFile{
			path:            clean,
			parentSessionID: parentID,
			indexTitle:      indexTitle,
		})
	}

	scanProjectDir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		indexTitles := readSessionsIndex(filepath.Join(dir, "sessions-index.json"))
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			stem := strings.TrimSuffix(name, ".jsonl")
			fullPath := filepath.Join(dir, name)
			addCandidate(fullPath, "", indexTitles[stem])

			// Check optional sibling subagents directory: <dir>/<uuid>/subagents/agent-*.jsonl
			subDir := filepath.Join(dir, stem, "subagents")
			subEntries, err := os.ReadDir(subDir)
			if err != nil {
				continue
			}
			parentCanonID := canonicalID(stem)
			for _, sub := range subEntries {
				if sub.IsDir() {
					continue
				}
				subName := sub.Name()
				if strings.HasPrefix(subName, "agent-") && strings.HasSuffix(subName, ".jsonl") {
					addCandidate(filepath.Join(subDir, subName), parentCanonID, "")
				}
			}
		}
	}

	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			continue
		}
		if !info.IsDir() {
			if strings.HasSuffix(root, ".jsonl") {
				addCandidate(root, "", "")
			}
			continue
		}

		// Support direct flat fixture directories (<root>/*.jsonl)
		scanProjectDir(root)

		// Support standard layout (<root>/<encoded-cwd>/*.jsonl)
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			scanProjectDir(filepath.Join(root, ent.Name()))
		}
	}

	summaries := make([]ir.TraceSessionSummary, 0, len(candidates))
	usedIDs := make(map[string]int, len(candidates))

	for _, cand := range candidates {
		sum, err := scanSummary(cand.path, cand.parentSessionID, cand.indexTitle, opts)
		if err != nil {
			continue
		}
		usedIDs[sum.ID]++
		if usedIDs[sum.ID] > 1 {
			sum.ID = fmt.Sprintf("%s#%d", sum.ID, usedIDs[sum.ID])
		}
		summaries = append(summaries, sum)
	}

	sort.Slice(summaries, func(i, j int) bool {
		ti := summarySortKey(summaries[i])
		tj := summarySortKey(summaries[j])
		if ti != tj {
			return ti > tj
		}
		return summaries[i].ID < summaries[j].ID
	})

	return summaries, nil
}

func summarySortKey(s ir.TraceSessionSummary) string {
	if s.UpdatedAtISO != "" {
		return s.UpdatedAtISO
	}
	return s.StartedAtISO
}

func canonicalID(nativeID string) string {
	return string(ir.AgentClaudeCode) + ":" + nativeID
}

// readSessionsIndex optionally reads sessions-index.json strictly read-only for title enrichment.
func readSessionsIndex(path string) map[string]string {
	out := make(map[string]string)
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, 4*1024*1024))
	if err != nil {
		return out
	}

	var wrapped struct {
		Entries []struct {
			SessionID   string `json:"sessionId"`
			Summary     string `json:"summary"`
			FirstPrompt string `json:"firstPrompt"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(data, &wrapped); err == nil && len(wrapped.Entries) > 0 {
		for _, e := range wrapped.Entries {
			if e.SessionID == "" {
				continue
			}
			if e.Summary != "" {
				out[e.SessionID] = e.Summary
			} else if e.FirstPrompt != "" {
				out[e.SessionID] = e.FirstPrompt
			}
		}
		return out
	}

	var list []struct {
		SessionID   string `json:"sessionId"`
		Summary     string `json:"summary"`
		FirstPrompt string `json:"firstPrompt"`
	}
	if err := json.Unmarshal(data, &list); err == nil {
		for _, e := range list {
			if e.SessionID == "" {
				continue
			}
			if e.Summary != "" {
				out[e.SessionID] = e.Summary
			} else if e.FirstPrompt != "" {
				out[e.SessionID] = e.FirstPrompt
			}
		}
	}
	return out
}

// Raw JSON shapes for Claude Code JSONL records (including v2.1.337 fields).

type rawRecord struct {
	Type              string              `json:"type"`
	Subtype           string              `json:"subtype"`
	SessionID         string              `json:"sessionId"`
	UUID              string              `json:"uuid"`
	ParentUUID        string              `json:"parentUuid"`
	Timestamp         string              `json:"timestamp"`
	CWD               string              `json:"cwd"`
	GitBranch         string              `json:"gitBranch"`
	Version           string              `json:"version"`
	IsSidechain       bool                `json:"isSidechain"`
	AgentID           string              `json:"agentId"`
	IsCompactSummary  bool                `json:"isCompactSummary"`
	IsApiErrorMessage bool                `json:"isApiErrorMessage"`
	Error             string              `json:"error"`
	APIError          string              `json:"apiError"`
	LastPrompt        string              `json:"lastPrompt"`
	Summary           string              `json:"summary"`
	SentAtMs          *int64              `json:"sentAtMs"`
	StartTime         *int64              `json:"startTime"`
	TotalDuration     *int64              `json:"totalDuration"`
	ModelUsage        map[string]any      `json:"modelUsage"`
	Message           *rawMessage         `json:"message"`
	Params            *rawAPIParams       `json:"params"`
	Attachment        *rawAttachment      `json:"attachment"`
	CompactMetadata   *rawCompactMetadata `json:"compactMetadata"`
	ToolUseResult     json.RawMessage     `json:"toolUseResult"`
}

type rawAPIParams struct {
	Model         string `json:"model"`
	MaxTokens     *int64 `json:"max_tokens"`
	ContextWindow *int64 `json:"context_window_tokens"`
}

type rawAttachment struct {
	Type     string `json:"type"`
	Identity *struct {
		ModelID       string `json:"modelId"`
		MarketingName string `json:"marketingName"`
	} `json:"identity"`
	Snapshot *struct {
		WorkingDirectory string `json:"workingDirectory"`
	} `json:"snapshot"`
}

type rawCompactMetadata struct {
	Trigger   string `json:"trigger"`
	PreTokens *int64 `json:"preTokens"`
}

type rawMessage struct {
	ID         string          `json:"id"`
	Role       string          `json:"role"`
	Model      string          `json:"model"`
	StopReason string          `json:"stop_reason"`
	Content    json.RawMessage `json:"content"`
	Usage      *rawUsage       `json:"usage"`
}

type rawUsage struct {
	InputTokens              *int64                 `json:"input_tokens"`
	OutputTokens             *int64                 `json:"output_tokens"`
	CacheCreationInputTokens *int64                 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64                 `json:"cache_read_input_tokens"`
	OutputTokensDetails      *rawOutputTokenDetails `json:"output_tokens_details"`
}

type rawOutputTokenDetails struct {
	ReasoningTokens *int64 `json:"reasoning_tokens"`
	ThinkingTokens  *int64 `json:"thinking_tokens"`
}

type rawContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   *bool           `json:"is_error"`
}

type rawToolUseResult struct {
	DurationMs *int64 `json:"durationMs"`
	ExitCode   *int   `json:"exitCode"`
	ExitCodeSn *int   `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	IsError    *bool  `json:"is_error"`
	AgentID    string `json:"agentId"`
}

func scanSummary(path, parentSessionID, indexTitle string, opts adapters.ParseOptions) (ir.TraceSessionSummary, error) {
	f, err := os.Open(path)
	if err != nil {
		return ir.TraceSessionSummary{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return ir.TraceSessionSummary{}, err
	}

	stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	nativeID := stem
	if parentSessionID != "" {
		// Subagent files are named agent-<id>.jsonl; prefix with parent stem to guarantee uniqueness.
		parentStem := filepath.Base(filepath.Dir(filepath.Dir(path)))
		if parentStem != "" && parentStem != "." {
			nativeID = parentStem + "/" + stem
		}
	}

	var (
		cwd          string
		title        = indexTitle
		lastPrompt   string
		modelsSeen   = make(map[string]struct{})
		models       []string
		earliestTS   time.Time
		latestTS     time.Time
		costDuration *int64
		malformed    bool
		asstSeen     = make(map[string]struct{})
		toolIDsSeen  = make(map[string]struct{})
		anonTools    int
	)

	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || m == "<synthetic>" {
			return
		}
		if _, ok := modelsSeen[m]; !ok {
			modelsSeen[m] = struct{}{}
			models = append(models, m)
		}
	}

	observeTime := func(ts time.Time) {
		if ts.IsZero() {
			return
		}
		if earliestTS.IsZero() || ts.Before(earliestTS) {
			earliestTS = ts
		}
		if latestTS.IsZero() || ts.After(latestTS) {
			latestTS = ts
		}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	lineNum := 0
	for {
		rawLine, readErr := reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			lineNum++
			trimmed := bytes.TrimSpace(rawLine)
			if len(trimmed) > 0 {
				var rec rawRecord
				if err := json.Unmarshal(trimmed, &rec); err != nil {
					malformed = true
				} else {
					if rec.SessionID != "" && parentSessionID == "" {
						nativeID = rec.SessionID
					}
					if cwd == "" && rec.CWD != "" {
						cwd = rec.CWD
					}
					if rec.Timestamp != "" {
						if ts, ok := parseISO(rec.Timestamp); ok {
							observeTime(ts)
						}
					}
					if rec.StartTime != nil && *rec.StartTime > 0 {
						observeTime(time.UnixMilli(*rec.StartTime).UTC())
					}
					if rec.TotalDuration != nil && *rec.TotalDuration >= 0 {
						v := *rec.TotalDuration
						costDuration = &v
					}
					if rec.LastPrompt != "" {
						lastPrompt = rec.LastPrompt
					}
					if rec.Attachment != nil {
						if rec.Attachment.Type == "environment" && rec.Attachment.Snapshot != nil && cwd == "" {
							cwd = rec.Attachment.Snapshot.WorkingDirectory
						}
						if rec.Attachment.Type == "model" && rec.Attachment.Identity != nil {
							addModel(rec.Attachment.Identity.ModelID)
						}
					}
					if rec.Type == "api-request" && rec.Params != nil {
						addModel(rec.Params.Model)
					}
					if rec.Type == "cost-state" && len(rec.ModelUsage) > 0 {
						for m := range rec.ModelUsage {
							addModel(m)
						}
					}
					if rec.Type == "user" && rec.Message != nil && title == "" && !rec.IsCompactSummary {
						if txt := sourceutil.CleanTitleText(extractHumanPromptText(rec.Message.Content)); txt != "" {
							title = txt
						}
					}
					if rec.Type == "assistant" && rec.Message != nil {
						addModel(rec.Message.Model)
						key := rec.Message.ID
						if key == "" {
							key = rec.UUID
						}
						if key == "" {
							key = fmt.Sprintf("line-%d", lineNum)
						}
						asstSeen[key] = struct{}{}
						for _, blk := range parseContentBlocks(rec.Message.Content) {
							if blk.Type == "tool_use" {
								if blk.ID != "" {
									toolIDsSeen[blk.ID] = struct{}{}
								} else {
									anonTools++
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
			return ir.TraceSessionSummary{}, readErr
		}
	}

	title = sourceutil.CleanTitleText(title)
	if title == "" && lastPrompt != "" {
		title = sourceutil.CleanTitleText(lastPrompt)
	}
	if title != "" {
		titleOpts := opts
		if titleOpts.MaxPreviewRunes <= 0 || titleOpts.MaxPreviewRunes > 120 {
			titleOpts.MaxPreviewRunes = 120
		}
		title = sourceutil.NormalizeCommand(sourceutil.FormatPreview(title, titleOpts, nil))
	}

	var startedISO, updatedISO string
	var wallMs *int64
	if !earliestTS.IsZero() {
		startedISO = earliestTS.UTC().Format(time.RFC3339Nano)
	}
	if !latestTS.IsZero() {
		updatedISO = latestTS.UTC().Format(time.RFC3339Nano)
	} else if startedISO != "" {
		updatedISO = startedISO
	} else {
		updatedISO = info.ModTime().UTC().Format(time.RFC3339Nano)
		startedISO = updatedISO
	}
	if startedISO == "" {
		startedISO = updatedISO
	}
	if !earliestTS.IsZero() && !latestTS.IsZero() {
		d := latestTS.Sub(earliestTS).Milliseconds()
		if d >= 0 {
			wallMs = &d
		}
	}
	if (wallMs == nil || *wallMs == 0) && costDuration != nil && *costDuration > 0 {
		wallMs = costDuration
	}

	roundCount := len(asstSeen)
	toolCount := len(toolIDsSeen) + anonTools
	integrity := ir.IntegrityConsistent
	if malformed {
		integrity = ir.IntegrityDegraded
	}

	return ir.TraceSessionSummary{
		ID:              canonicalID(nativeID),
		Agent:           ir.AgentClaudeCode,
		NativeSessionID: nativeID,
		Title:           title,
		CWD:             cwd,
		Models:          models,
		SourcePath:      path,
		SourceFormat:    ir.FormatJSONL,
		SourceSizeBytes: info.Size(),
		SourceMtimeUnix: info.ModTime().Unix(),
		StartedAtISO:    startedISO,
		UpdatedAtISO:    updatedISO,
		WallDurationMs:  wallMs,
		IsLiveCandidate: time.Since(info.ModTime()) < 5*time.Minute,
		RoundCount:      ir.IntPtr(roundCount),
		ToolCallCount:   ir.IntPtr(toolCount),
		Integrity:       integrity,
		HeadlineHealth:  ir.HealthUnknown,
		ParentSessionID: parentSessionID,
	}, nil
}

// mergedAssistant deduplicates streaming assistant frames sharing message.id.
type mergedAssistant struct {
	seq               int
	roundIdx          int
	key               string
	domainID          string
	turnSpanID        string
	turnID            string
	model             string
	fallbackModel     string
	stopReason        string
	isApiError        bool
	errorCode         string
	isSidechain       bool
	agentID           string
	firstTS           time.Time
	lastTS            time.Time
	reqAnchorTS       time.Time
	firstRef          ir.SourceByteRef
	lastRef           ir.SourceByteRef
	usage             *rawUsage
	contextWindow     *int64
	textParts         []string
	thinkingParts     []string
	toolUses          []*parsedToolUse
	toolUseIdxByID    map[string]int
	precedingToolByte int64
}

type parsedToolUse struct {
	callID    string
	name      string
	inputRaw  json.RawMessage
	sourceRef ir.SourceByteRef
	asstTS    time.Time
	domainID  string
	roundIdx  int
	spanID    string
	result    *parsedToolResult
}

type parsedToolResult struct {
	outputText string
	outputByte int64
	isError    bool
	exitCode   *int
	durationMs *int64
	ts         time.Time
	sourceRef  ir.SourceByteRef
	agentID    string
}

type parsedTurn struct {
	seq        int
	turnID     string
	spanID     string
	domainID   string
	promptText string
	startTS    time.Time
	endTS      time.Time
	sourceRef  *ir.SourceByteRef
}

type parsedCompaction struct {
	seq             int
	compIdx         int
	afterRoundCount int // number of rounds already seen before this compaction
	domainID        string
	turnSpanID      string
	trigger         string
	preTokens       *int64
	ts              time.Time
	sourceRef       ir.SourceByteRef
	isBoundary      bool
}

// Parse streams and builds the full diagnostic TraceSession for a Claude Code JSONL file.
func (a *Adapter) Parse(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	path := summary.SourcePath
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("claudecode: open %q: %w", path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("claudecode: stat %q: %w", path, err)
	}

	redactionCounts := make(map[string]int)
	var (
		nativeID     = summary.NativeSessionID
		cwd          = summary.CWD
		title        = sourceutil.CleanTitleText(summary.Title)
		lastPrompt   string
		eventSeq     int
		modelsSeen   = make(map[string]struct{})
		models       []string
		latestReqMod string
		latestReqTS  time.Time
		latestCtxWin *int64
		costDuration *int64
		costStartTS  time.Time

		integrityIssues []ir.IntegrityIssue
		coverageGaps    []ir.CoverageGap
		gapSeen         = make(map[string]struct{})

		turns             []*parsedTurn
		curTurnByDomain   = make(map[string]*parsedTurn)
		assistants        []*mergedAssistant
		assistantByKey    = make(map[string]*mergedAssistant)
		toolByCallID      = make(map[string]*parsedToolUse)
		compactions       []*parsedCompaction
		pendingToolBytes  int64
		domainFirstTS     = make(map[string]time.Time)
		domainLastTS      = make(map[string]time.Time)
		domainOrder       []string
		domainSeen        = make(map[string]struct{})
		sidechainAgents   = make(map[string]struct{})
		pendingReqAnchors = make(map[string]time.Time)
	)

	if nativeID == "" {
		nativeID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}

	ensureDomain := func(domID string) {
		if _, ok := domainSeen[domID]; !ok {
			domainSeen[domID] = struct{}{}
			domainOrder = append(domainOrder, domID)
		}
	}
	ensureDomain("root")

	observeDomainTS := func(domID string, ts time.Time) {
		if ts.IsZero() {
			return
		}
		ensureDomain(domID)
		if cur, ok := domainFirstTS[domID]; !ok || ts.Before(cur) {
			domainFirstTS[domID] = ts
		}
		if cur, ok := domainLastTS[domID]; !ok || ts.After(cur) {
			domainLastTS[domID] = ts
		}
	}

	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || m == "<synthetic>" {
			return
		}
		if _, ok := modelsSeen[m]; !ok {
			modelsSeen[m] = struct{}{}
			models = append(models, m)
		}
	}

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

	nextSeq := func() int {
		eventSeq++
		return eventSeq
	}

	ensureTurn := func(domID string, ts time.Time, ref *ir.SourceByteRef) *parsedTurn {
		if t, ok := curTurnByDomain[domID]; ok && t != nil {
			return t
		}
		idx := len(turns) + 1
		t := &parsedTurn{
			seq:       nextSeq(),
			turnID:    fmt.Sprintf("turn-%d", idx),
			spanID:    fmt.Sprintf("span-turn-%d", idx),
			domainID:  domID,
			startTS:   ts,
			sourceRef: ref,
		}
		turns = append(turns, t)
		curTurnByDomain[domID] = t
		return t
	}

	reader := bufio.NewReaderSize(f, 64*1024)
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
					FilePath:   path,
					LineStart:  lineNum,
					ByteOffset: lineOffset,
					ByteLength: int64(len(trimmedRight)),
				}

				var rec rawRecord
				if err := json.Unmarshal(trimmed, &rec); err != nil {
					integrityIssues = append(integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityMalformedLine,
						Detail: fmt.Sprintf("line %d: %v", lineNum, err),
					})
				} else {
					if rec.SessionID != "" && summary.ParentSessionID == "" {
						nativeID = rec.SessionID
					}
					if cwd == "" && rec.CWD != "" {
						cwd = rec.CWD
					}

					domID := "root"
					if rec.IsSidechain {
						ag := rec.AgentID
						if ag == "" {
							ag = "sidechain"
						}
						domID = "subagent:" + ag
						sidechainAgents[ag] = struct{}{}
					}

					var ts time.Time
					if rec.Timestamp != "" {
						if parsed, ok := parseISO(rec.Timestamp); ok {
							ts = parsed
							observeDomainTS(domID, ts)
						}
					}
					if rec.StartTime != nil && *rec.StartTime > 0 {
						st := time.UnixMilli(*rec.StartTime).UTC()
						if costStartTS.IsZero() || st.Before(costStartTS) {
							costStartTS = st
						}
					}
					if rec.TotalDuration != nil && *rec.TotalDuration >= 0 {
						v := *rec.TotalDuration
						costDuration = &v
					}
					if rec.LastPrompt != "" {
						lastPrompt = rec.LastPrompt
					}

					switch rec.Type {
					case "attachment":
						if rec.Attachment != nil {
							if rec.Attachment.Type == "environment" && rec.Attachment.Snapshot != nil && cwd == "" {
								cwd = rec.Attachment.Snapshot.WorkingDirectory
							}
							if rec.Attachment.Type == "model" && rec.Attachment.Identity != nil {
								addModel(rec.Attachment.Identity.ModelID)
								if latestReqMod == "" {
									latestReqMod = rec.Attachment.Identity.ModelID
								}
							}
						}

					case "api-request":
						if rec.Params != nil {
							if rec.Params.Model != "" {
								addModel(rec.Params.Model)
								latestReqMod = rec.Params.Model
							}
							if rec.Params.ContextWindow != nil && *rec.Params.ContextWindow > 0 {
								v := *rec.Params.ContextWindow
								latestCtxWin = &v
							}
						}
						if !ts.IsZero() {
							latestReqTS = ts
							pendingReqAnchors[domID] = ts
						}

					case "cost-state":
						for m := range rec.ModelUsage {
							addModel(m)
						}

					case "system":
						if rec.Subtype == "compact_boundary" {
							trigger := "auto"
							var preTokens *int64
							if rec.CompactMetadata != nil {
								if rec.CompactMetadata.Trigger != "" {
									trigger = rec.CompactMetadata.Trigger
								}
								if rec.CompactMetadata.PreTokens != nil {
									v := *rec.CompactMetadata.PreTokens
									preTokens = &v
								}
							}
							var turnSpanID string
							if t := curTurnByDomain[domID]; t != nil {
								turnSpanID = t.spanID
							}
							compactions = append(compactions, &parsedCompaction{
								seq:             nextSeq(),
								afterRoundCount: len(assistants),
								domainID:        domID,
								turnSpanID:      turnSpanID,
								trigger:         trigger,
								preTokens:       preTokens,
								ts:              ts,
								sourceRef:       ref,
								isBoundary:      true,
							})
						}

					case "summary":
						if !hasCompactionAtRoundCount(compactions, len(assistants), domID) {
							var turnSpanID string
							if t := curTurnByDomain[domID]; t != nil {
								turnSpanID = t.spanID
							}
							compactions = append(compactions, &parsedCompaction{
								seq:             nextSeq(),
								afterRoundCount: len(assistants),
								domainID:        domID,
								turnSpanID:      turnSpanID,
								trigger:         "summary",
								ts:              ts,
								sourceRef:       ref,
							})
						}

					case "user":
						if rec.IsCompactSummary {
							if !hasCompactionAtRoundCount(compactions, len(assistants), domID) {
								var turnSpanID string
								if t := curTurnByDomain[domID]; t != nil {
									turnSpanID = t.spanID
								}
								compactions = append(compactions, &parsedCompaction{
									seq:             nextSeq(),
									afterRoundCount: len(assistants),
									domainID:        domID,
									turnSpanID:      turnSpanID,
									trigger:         "compact_summary",
									ts:              ts,
									sourceRef:       ref,
								})
							}
							if !ts.IsZero() {
								pendingReqAnchors[domID] = ts
							}
							break
						}

						var blocks []rawContentBlock
						if rec.Message != nil {
							blocks = parseContentBlocks(rec.Message.Content)
						}

						var trMeta *rawToolUseResult
						if len(rec.ToolUseResult) > 0 && bytes.HasPrefix(bytes.TrimSpace(rec.ToolUseResult), []byte("{")) {
							var tmp rawToolUseResult
							if json.Unmarshal(rec.ToolUseResult, &tmp) == nil {
								trMeta = &tmp
							}
						}

						toolResultCount := 0
						for _, blk := range blocks {
							if blk.Type != "tool_result" {
								continue
							}
							toolResultCount++
							outText := extractToolResultText(blk.Content)
							if outText == "" && trMeta != nil {
								if trMeta.Stdout != "" || trMeta.Stderr != "" {
									if trMeta.Stderr != "" && trMeta.Stdout != "" {
										outText = trMeta.Stdout + "\n" + trMeta.Stderr
									} else if trMeta.Stdout != "" {
										outText = trMeta.Stdout
									} else {
										outText = trMeta.Stderr
									}
								}
							}
							outBytes := int64(len(outText))
							pendingToolBytes += outBytes

							isErr := blk.IsError != nil && *blk.IsError
							var exitCode *int
							var durMs *int64
							var subAgID string
							if trMeta != nil {
								if trMeta.ExitCode != nil {
									v := *trMeta.ExitCode
									exitCode = &v
								} else if trMeta.ExitCodeSn != nil {
									v := *trMeta.ExitCodeSn
									exitCode = &v
								}
								if exitCode != nil && *exitCode != 0 {
									isErr = true
								}
								if trMeta.IsError != nil && *trMeta.IsError {
									isErr = true
								}
								if trMeta.DurationMs != nil && *trMeta.DurationMs >= 0 {
									v := *trMeta.DurationMs
									durMs = &v
								}
								subAgID = trMeta.AgentID
							}

							if tu, ok := toolByCallID[blk.ToolUseID]; ok {
								tu.result = &parsedToolResult{
									outputText: outText,
									outputByte: outBytes,
									isError:    isErr,
									exitCode:   exitCode,
									durationMs: durMs,
									ts:         ts,
									sourceRef:  ref,
									agentID:    subAgID,
								}
							}
						}

						if toolResultCount > 0 {
							if t := curTurnByDomain[domID]; t != nil && !ts.IsZero() && (t.endTS.IsZero() || ts.After(t.endTS)) {
								t.endTS = ts
							}
							if !ts.IsZero() {
								pendingReqAnchors[domID] = ts
							}
						} else if rec.Message != nil {
							promptText := extractHumanPromptText(rec.Message.Content)
							if cleaned := sourceutil.CleanTitleText(promptText); cleaned != "" && title == "" {
								title = cleaned
							}
							idx := len(turns) + 1
							refCopy := ref
							t := &parsedTurn{
								seq:        nextSeq(),
								turnID:     fmt.Sprintf("turn-%d", idx),
								spanID:     fmt.Sprintf("span-turn-%d", idx),
								domainID:   domID,
								promptText: promptText,
								startTS:    ts,
								endTS:      ts,
								sourceRef:  &refCopy,
							}
							turns = append(turns, t)
							curTurnByDomain[domID] = t
							if !ts.IsZero() {
								pendingReqAnchors[domID] = ts
							}
						}

					case "assistant":
						if rec.Message == nil {
							break
						}
						msgKey := rec.Message.ID
						if msgKey == "" {
							msgKey = rec.UUID
						}
						if msgKey == "" {
							msgKey = fmt.Sprintf("line-%d", lineNum)
						}

						ma, exists := assistantByKey[msgKey]
						if !exists {
							refCopy := ref
							turn := ensureTurn(domID, ts, &refCopy)
							anchorTS := pendingReqAnchors[domID]
							if anchorTS.IsZero() && !latestReqTS.IsZero() && domID == "root" {
								anchorTS = latestReqTS
							}
							ma = &mergedAssistant{
								seq:               nextSeq(),
								key:               msgKey,
								domainID:          domID,
								turnSpanID:        turn.spanID,
								turnID:            turn.turnID,
								fallbackModel:     latestReqMod,
								isSidechain:       rec.IsSidechain,
								agentID:           rec.AgentID,
								firstTS:           ts,
								lastTS:            ts,
								reqAnchorTS:       anchorTS,
								firstRef:          ref,
								lastRef:           ref,
								contextWindow:     latestCtxWin,
								toolUseIdxByID:    make(map[string]int),
								precedingToolByte: pendingToolBytes,
							}
							pendingToolBytes = 0
							delete(pendingReqAnchors, domID)
							assistants = append(assistants, ma)
							assistantByKey[msgKey] = ma
						}

						if !ts.IsZero() {
							if ma.firstTS.IsZero() || ts.Before(ma.firstTS) {
								ma.firstTS = ts
							}
							if ma.lastTS.IsZero() || ts.After(ma.lastTS) {
								ma.lastTS = ts
							}
							if t := curTurnByDomain[domID]; t != nil && (t.endTS.IsZero() || ts.After(t.endTS)) {
								t.endTS = ts
							}
						}
						ma.lastRef = ref

						if rec.Message.Model != "" {
							if rec.Message.Model != "<synthetic>" {
								ma.model = rec.Message.Model
								addModel(rec.Message.Model)
							} else if ma.model == "" {
								ma.model = rec.Message.Model
							}
						}
						if rec.Message.StopReason != "" {
							ma.stopReason = rec.Message.StopReason
						}
						if rec.IsApiErrorMessage {
							ma.isApiError = true
						}
						if rec.Error != "" {
							ma.errorCode = rec.Error
						} else if rec.APIError != "" && ma.errorCode == "" {
							ma.errorCode = rec.APIError
						}
						if rec.Message.Usage != nil {
							u := *rec.Message.Usage
							ma.usage = &u
						}

						for _, blk := range parseContentBlocks(rec.Message.Content) {
							switch blk.Type {
							case "text":
								if blk.Text != "" {
									ma.textParts = mergeStreamingText(ma.textParts, blk.Text)
								}
							case "thinking":
								if blk.Thinking != "" {
									ma.thinkingParts = mergeStreamingText(ma.thinkingParts, blk.Thinking)
								}
							case "tool_use":
								tu := &parsedToolUse{
									callID:    blk.ID,
									name:      blk.Name,
									inputRaw:  blk.Input,
									sourceRef: ref,
									asstTS:    ts,
									domainID:  domID,
								}
								if blk.ID != "" {
									if existingIdx, ok := ma.toolUseIdxByID[blk.ID]; ok {
										// Keep updated input while preserving any already-attached result.
										prev := ma.toolUses[existingIdx]
										tu.result = prev.result
										if prev.asstTS.After(tu.asstTS) {
											tu.asstTS = prev.asstTS
										}
										ma.toolUses[existingIdx] = tu
										toolByCallID[blk.ID] = tu
									} else {
										ma.toolUseIdxByID[blk.ID] = len(ma.toolUses)
										ma.toolUses = append(ma.toolUses, tu)
										toolByCallID[blk.ID] = tu
									}
								} else {
									ma.toolUses = append(ma.toolUses, tu)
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
			return nil, fmt.Errorf("claudecode: read %q: %w", path, readErr)
		}
	}

	title = sourceutil.CleanTitleText(title)
	if title == "" && lastPrompt != "" {
		title = sourceutil.CleanTitleText(lastPrompt)
	}
	if title != "" {
		titleOpts := opts
		if titleOpts.MaxPreviewRunes <= 0 || titleOpts.MaxPreviewRunes > 120 {
			titleOpts.MaxPreviewRunes = 120
		}
		title = sourceutil.NormalizeCommand(sourceutil.FormatPreview(title, titleOpts, redactionCounts))
	}

	// Ensure root clock domain has an origin if costStartTS was the only timestamp.
	if _, ok := domainFirstTS["root"]; !ok && !costStartTS.IsZero() {
		domainFirstTS["root"] = costStartTS
		domainLastTS["root"] = costStartTS
	}

	offsetOf := func(domID string, ts time.Time) *int64 {
		if ts.IsZero() {
			return nil
		}
		origin, ok := domainFirstTS[domID]
		if !ok || origin.IsZero() {
			return nil
		}
		d := ts.Sub(origin).Milliseconds()
		return &d
	}

	// Build ClockDomains.
	clockDomains := make([]ir.ClockDomain, 0, len(domainOrder))
	for _, domID := range domainOrder {
		kind := ir.ClockDomainRoot
		label := "Main session"
		if domID != "root" {
			kind = ir.ClockDomainSubagent
			label = "Subagent " + strings.TrimPrefix(domID, "subagent:")
		}
		var originISO string
		var extentMs *int64
		if first, ok := domainFirstTS[domID]; ok && !first.IsZero() {
			originISO = first.UTC().Format(time.RFC3339Nano)
			if last, ok2 := domainLastTS[domID]; ok2 && !last.IsZero() {
				ext := last.Sub(first).Milliseconds()
				if ext >= 0 {
					extentMs = &ext
				}
			}
		}
		if domID == "root" && (extentMs == nil || *extentMs == 0) && costDuration != nil && *costDuration > 0 {
			v := *costDuration
			extentMs = &v
		}
		clockDomains = append(clockDomains, ir.ClockDomain{
			ClockDomainID: domID,
			Kind:          kind,
			Label:         label,
			OriginWallISO: originISO,
			ExtentMs:      extentMs,
		})
	}

	// Discover sibling subagent files for parent->child links.
	var subagentSessionIDs []string
	if summary.ParentSessionID == "" {
		stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		subDir := filepath.Join(filepath.Dir(path), stem, "subagents")
		if subEntries, err := os.ReadDir(subDir); err == nil {
			for _, sub := range subEntries {
				if !sub.IsDir() && strings.HasPrefix(sub.Name(), "agent-") && strings.HasSuffix(sub.Name(), ".jsonl") {
					subStem := strings.TrimSuffix(sub.Name(), ".jsonl")
					subagentSessionIDs = append(subagentSessionIDs, canonicalID(stem+"/"+subStem))
				}
			}
			sort.Strings(subagentSessionIDs)
		}
	}

	// Build root session span.
	var spans []ir.TraceSpan
	var rootStartMs, rootEndMs, rootDurMs *int64
	var rootWallISO string
	if first, ok := domainFirstTS["root"]; ok && !first.IsZero() {
		rootStartMs = ir.Int64Ptr(0)
		rootWallISO = first.UTC().Format(time.RFC3339Nano)
		if last, ok2 := domainLastTS["root"]; ok2 && !last.IsZero() {
			d := last.Sub(first).Milliseconds()
			if d >= 0 {
				rootEndMs = ir.Int64Ptr(d)
				rootDurMs = ir.Int64Ptr(d)
			}
		}
	}
	if (rootDurMs == nil || *rootDurMs == 0) && costDuration != nil && *costDuration > 0 {
		v := *costDuration
		rootDurMs = &v
		if rootStartMs != nil {
			e := *rootStartMs + v
			rootEndMs = &e
		}
	}

	sessionOutcome := ir.OutcomeSucceeded
	if len(assistants) > 0 && assistants[len(assistants)-1].isApiError {
		sessionOutcome = ir.OutcomeFailed
	}

	spans = append(spans, ir.TraceSpan{
		SpanID:           "span-session",
		ClockDomainID:    "root",
		Kind:             ir.SpanSession,
		Label:            "Claude Code session",
		StartOffsetMs:    rootStartMs,
		EndOffsetMs:      rootEndMs,
		DurationMs:       rootDurMs,
		WallStartISO:     rootWallISO,
		Outcome:          sessionOutcome,
		StartObserved:    true,
		TerminalObserved: true,
	})

	// Group rounds and compactions under their enclosing turns in exact chronological
	// sequence order so spans obey Session -> Turn k -> Turn k's rounds/tools/compactions -> Turn k+1.
	type turnChild struct {
		seq        int
		assistant  *mergedAssistant
		compaction *parsedCompaction
	}
	type sessionEntry struct {
		seq        int
		turn       *parsedTurn
		compaction *parsedCompaction
	}

	turnSpanExists := make(map[string]bool, len(turns))
	sessionEntries := make([]sessionEntry, 0, len(turns)+len(compactions))
	for _, t := range turns {
		turnSpanExists[t.spanID] = true
		sessionEntries = append(sessionEntries, sessionEntry{
			seq:  t.seq,
			turn: t,
		})
	}

	childrenByTurn := make(map[string][]turnChild, len(turns))
	for i, ma := range assistants {
		ma.roundIdx = i
		childrenByTurn[ma.turnSpanID] = append(childrenByTurn[ma.turnSpanID], turnChild{
			seq:       ma.seq,
			assistant: ma,
		})
	}
	for i, pc := range compactions {
		pc.compIdx = i
		if turnSpanExists[pc.turnSpanID] {
			childrenByTurn[pc.turnSpanID] = append(childrenByTurn[pc.turnSpanID], turnChild{
				seq:        pc.seq,
				compaction: pc,
			})
		} else {
			pc.turnSpanID = "span-session"
			sessionEntries = append(sessionEntries, sessionEntry{
				seq:        pc.seq,
				compaction: pc,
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

	// Build TraceRounds, model round spans, thinking spans, error spans, tool_call spans,
	// and chronologically ordered native compaction spans.
	rounds := make([]ir.TraceRound, len(assistants))
	compactionMarkers := make([]ir.CompactionMarker, len(compactions))
	totalRounds := len(assistants)

	emitCompactionSpan := func(pc *parsedCompaction) {
		compNum := pc.compIdx + 1
		compID := fmt.Sprintf("compact-%d", compNum)
		compSpanID := fmt.Sprintf("span-compact-%d", compNum)
		targetRoundIdx := pc.afterRoundCount
		if targetRoundIdx >= totalRounds && totalRounds > 0 {
			targetRoundIdx = totalRounds - 1
		}

		cOff := offsetOf(pc.domainID, pc.ts)
		var cWall string
		if !pc.ts.IsZero() {
			cWall = pc.ts.UTC().Format(time.RFC3339Nano)
		}
		parentSpan := pc.turnSpanID
		if parentSpan == "" {
			parentSpan = "span-session"
		}
		var rPtr *int
		if totalRounds > 0 {
			rPtr = ir.IntPtr(targetRoundIdx)
		}
		refCopy := pc.sourceRef
		spans = append(spans, ir.TraceSpan{
			SpanID:           compSpanID,
			ParentSpanID:     parentSpan,
			ClockDomainID:    pc.domainID,
			Kind:             ir.SpanCompaction,
			Label:            fmt.Sprintf("Context compaction (%s)", pc.trigger),
			RoundIndex:       rPtr,
			StartOffsetMs:    cOff,
			EndOffsetMs:      cOff,
			DurationMs:       ir.Int64Ptr(0),
			WallStartISO:     cWall,
			Outcome:          ir.OutcomeSucceeded,
			StartObserved:    true,
			TerminalObserved: true,
			SourceRef:        &refCopy,
		})

		compactionMarkers[pc.compIdx] = ir.CompactionMarker{
			ID:              compID,
			RoundIndex:      targetRoundIdx,
			ClockDomainID:   pc.domainID,
			SpanID:          compSpanID,
			Source:          ir.CompactionNative,
			Confidence:      ir.ConfidenceExact,
			TriggerReason:   pc.trigger,
			EvidenceSpanIDs: []string{compSpanID},
		}
	}

	toolCounter := 0
	var totalToolOutputBytes int64
	sawUnreportedThinking := false

	emitAssistantRound := func(ma *mergedAssistant) {
		idx := ma.roundIdx
		roundSpanID := fmt.Sprintf("span-round-%d", idx+1)
		model := ma.model
		if model == "" || model == "<synthetic>" {
			if ma.fallbackModel != "" {
				model = ma.fallbackModel
			} else if len(models) > 0 {
				model = models[0]
			}
		}
		if model == "<synthetic>" {
			model = ""
		}

		// Normalize disjoint 4-lane token usage.
		lanes, occTokens, occBasis, cacheHitRate, conflicted, syntheticNoUsage := normalizeClaudeUsage(
			ma.usage, ma.isApiError, ma.model == "<synthetic>",
		)
		if conflicted {
			integrityIssues = append(integrityIssues, ir.IntegrityIssue{
				Code:   ir.IntegrityConflictingFact,
				SpanID: roundSpanID,
				Detail: "contradictory token usage counters in assistant message",
			})
		}
		if syntheticNoUsage {
			addGap(ir.GapTokenUsageUnreported, ir.GapScopeRound, roundSpanID,
				"synthetic or API error assistant response contains no billed provider usage")
		} else if lanes.Basis == ir.UsageProviderExact && lanes.ReasoningTokens == nil {
			sawUnreportedThinking = true
		}

		// Compute round timing from request anchor (or firstTS) to lastTS.
		startTS := ma.reqAnchorTS
		if startTS.IsZero() || (!ma.firstTS.IsZero() && startTS.After(ma.firstTS)) {
			startTS = ma.firstTS
		}
		endTS := ma.lastTS
		if endTS.IsZero() {
			endTS = startTS
		}
		sOff := offsetOf(ma.domainID, startTS)
		eOff := offsetOf(ma.domainID, endTS)
		var durMs *int64
		if sOff != nil && eOff != nil {
			d := *eOff - *sOff
			if d >= 0 {
				durMs = &d
			} else {
				integrityIssues = append(integrityIssues, ir.IntegrityIssue{
					Code:   ir.IntegrityNegativeDuration,
					SpanID: roundSpanID,
					Detail: fmt.Sprintf("assistant round duration %dms < 0", d),
				})
			}
		}

		var wallISO string
		if !startTS.IsZero() {
			wallISO = startTS.UTC().Format(time.RFC3339Nano)
		}

		roundOutcome := ir.OutcomeSucceeded
		if ma.isApiError || ma.errorCode != "" {
			roundOutcome = ir.OutcomeFailed
		}

		var textPreview string
		if len(ma.textParts) > 0 {
			textPreview = sourceutil.FormatPreview(strings.Join(ma.textParts, "\n"), opts, redactionCounts)
		}

		label := fmt.Sprintf("Model round %d", idx+1)
		if model != "" {
			label = fmt.Sprintf("Model round %d (%s)", idx+1, model)
		}

		lanesCopy := lanes
		firstRef := ma.firstRef
		spans = append(spans, ir.TraceSpan{
			SpanID:           roundSpanID,
			ParentSpanID:     ma.turnSpanID,
			ClockDomainID:    ma.domainID,
			Kind:             ir.SpanModelRound,
			Label:            label,
			RoundIndex:       ir.IntPtr(idx),
			StartOffsetMs:    sOff,
			EndOffsetMs:      eOff,
			DurationMs:       durMs,
			WallStartISO:     wallISO,
			Outcome:          roundOutcome,
			Usage:            &lanesCopy,
			TextPreview:      textPreview,
			StartObserved:    true,
			TerminalObserved: true,
			Conflicted:       conflicted,
			SourceRef:        &firstRef,
		})

		if len(ma.thinkingParts) > 0 {
			thinkPrev := sourceutil.FormatPreview(strings.Join(ma.thinkingParts, "\n"), opts, redactionCounts)
			spans = append(spans, ir.TraceSpan{
				SpanID:           fmt.Sprintf("span-thinking-%d", idx+1),
				ParentSpanID:     roundSpanID,
				ClockDomainID:    ma.domainID,
				Kind:             ir.SpanThinking,
				Label:            "Thinking",
				RoundIndex:       ir.IntPtr(idx),
				StartOffsetMs:    sOff,
				EndOffsetMs:      eOff,
				DurationMs:       durMs,
				WallStartISO:     wallISO,
				Outcome:          ir.OutcomeSucceeded,
				TextPreview:      thinkPrev,
				StartObserved:    true,
				TerminalObserved: true,
				SourceRef:        &firstRef,
			})
		}

		if ma.isApiError || ma.errorCode != "" {
			errLabel := "API error"
			if ma.errorCode != "" {
				errLabel = "API error: " + ma.errorCode
			}
			lastRef := ma.lastRef
			spans = append(spans, ir.TraceSpan{
				SpanID:           fmt.Sprintf("span-error-%d", idx+1),
				ParentSpanID:     roundSpanID,
				ClockDomainID:    ma.domainID,
				Kind:             ir.SpanErrorEvent,
				Label:            errLabel,
				RoundIndex:       ir.IntPtr(idx),
				StartOffsetMs:    eOff,
				EndOffsetMs:      eOff,
				DurationMs:       ir.Int64Ptr(0),
				WallStartISO:     wallISO,
				Outcome:          ir.OutcomeFailed,
				TextPreview:      textPreview,
				StartObserved:    true,
				TerminalObserved: true,
				SourceRef:        &lastRef,
			})
		}

		// Tool call spans for this round.
		toolSpanIDs := make([]string, 0, len(ma.toolUses))
		for _, tu := range ma.toolUses {
			toolCounter++
			toolSpanID := fmt.Sprintf("span-tool-%d", toolCounter)
			tu.spanID = toolSpanID
			tu.roundIdx = idx
			toolSpanIDs = append(toolSpanIDs, toolSpanID)

			cat := sourceutil.ClassifyToolCategory(tu.name)
			targetPath, lineRange, cmdSig, isVerify := extractClaudeToolInput(tu.name, cat, tu.inputRaw)
			argsStr := strings.TrimSpace(string(tu.inputRaw))
			argsBytes := int64(len(argsStr))

			tStartTS := tu.asstTS
			if tStartTS.IsZero() {
				tStartTS = ma.lastTS
			}
			tStartOff := offsetOf(tu.domainID, tStartTS)
			var tEndOff, tDurMs *int64
			var tWallISO string
			if !tStartTS.IsZero() {
				tWallISO = tStartTS.UTC().Format(time.RFC3339Nano)
			}

			srcRef := tu.sourceRef
			detail := &ir.ToolSpanDetail{
				ToolName:          tu.name,
				ToolCategory:      cat,
				CallID:            tu.callID,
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
			var subagentID string

			if tu.result != nil {
				termObserved = true
				totalToolOutputBytes += tu.result.outputByte
				detail.OutputBytes = ir.Int64Ptr(tu.result.outputByte)
				detail.OutputEstimatedTokens = ir.Int64Ptr(sourceutil.EstimatedTokens(tu.result.outputByte))
				detail.OutputHash = sourceutil.HashPrefix16(tu.result.outputText)
				detail.OutputPreview = sourceutil.FormatPreview(tu.result.outputText, opts, redactionCounts)
				detail.ExitCode = tu.result.exitCode
				detail.IsError = ir.BoolPtr(tu.result.isError)
				resRef := tu.result.sourceRef
				detail.ResultSourceRef = &resRef
				if tu.result.isError {
					outcome = ir.OutcomeFailed
					detail.ErrorKind = "tool_error"
				} else {
					outcome = ir.OutcomeSucceeded
				}
				if tu.result.agentID != "" {
					stem := strings.TrimSuffix(filepath.Base(path), ".jsonl")
					subagentID = canonicalID(stem + "/agent-" + tu.result.agentID)
				}

				if tu.result.durationMs != nil {
					v := *tu.result.durationMs
					tDurMs = &v
					if tStartOff != nil {
						e := *tStartOff + v
						tEndOff = &e
					}
				} else if !tu.result.ts.IsZero() && !tStartTS.IsZero() {
					tEndOff = offsetOf(tu.domainID, tu.result.ts)
					d := tu.result.ts.Sub(tStartTS).Milliseconds()
					if d >= 0 {
						tDurMs = &d
					} else {
						integrityIssues = append(integrityIssues, ir.IntegrityIssue{
							Code:   ir.IntegrityNegativeDuration,
							SpanID: toolSpanID,
							Detail: fmt.Sprintf("tool %s duration %dms < 0", tu.name, d),
						})
					}
				} else {
					addGap(ir.GapToolDurationUnmeasured, ir.GapScopeSpan, toolSpanID,
						"missing assistant or tool_result timestamp prevents tool duration measurement")
				}
			} else {
				integrityIssues = append(integrityIssues, ir.IntegrityIssue{
					Code:   ir.IntegrityUnresolvedTerminalSpan,
					SpanID: toolSpanID,
					Detail: fmt.Sprintf("tool_use %q (%s) has no paired tool_result", tu.callID, tu.name),
				})
				addGap(ir.GapToolDurationUnmeasured, ir.GapScopeSpan, toolSpanID,
					"unpaired tool_use has no terminal tool_result timestamp")
			}

			toolLabel := tu.name
			if targetPath != "" {
				toolLabel = tu.name + " " + filepath.Base(targetPath)
			} else if cmdSig != "" {
				toolLabel = tu.name + ": " + sourceutil.TruncatePreview(cmdSig, 48)
			}

			spans = append(spans, ir.TraceSpan{
				SpanID:            toolSpanID,
				ParentSpanID:      roundSpanID,
				ClockDomainID:     tu.domainID,
				Kind:              ir.SpanToolCall,
				Label:             toolLabel,
				RoundIndex:        ir.IntPtr(idx),
				StartOffsetMs:     tStartOff,
				EndOffsetMs:       tEndOff,
				DurationMs:        tDurMs,
				WallStartISO:      tWallISO,
				Outcome:           outcome,
				Tool:              detail,
				SubagentSessionID: subagentID,
				StartObserved:     true,
				TerminalObserved:  termObserved,
				SourceRef:         &srcRef,
			})
		}

		rounds[idx] = ir.TraceRound{
			RoundIndex:               idx,
			TurnID:                   ma.turnID,
			ClockDomainID:            ma.domainID,
			SpanID:                   roundSpanID,
			Model:                    model,
			StartOffsetMs:            sOff,
			DurationMs:               durMs,
			WallStartISO:             wallISO,
			Usage:                    lanes,
			ContextOccupancyTokens:   occTokens,
			ContextOccupancyBasis:    occBasis,
			ContextWindowLimitTokens: ma.contextWindow,
			CacheHitRate:             cacheHitRate,
			PrecedingToolOutputBytes: ma.precedingToolByte,
			ToolCallSpanIDs:          toolSpanIDs,
		}
	}

	for _, ent := range sessionEntries {
		if ent.compaction != nil {
			emitCompactionSpan(ent.compaction)
			continue
		}
		t := ent.turn
		sOff := offsetOf(t.domainID, t.startTS)
		eOff := offsetOf(t.domainID, t.endTS)
		var dur *int64
		if sOff != nil && eOff != nil {
			d := *eOff - *sOff
			if d >= 0 {
				dur = &d
			}
		}
		var wall string
		if !t.startTS.IsZero() {
			wall = t.startTS.UTC().Format(time.RFC3339Nano)
		}
		preview := ""
		if t.promptText != "" {
			preview = sourceutil.FormatPreview(t.promptText, opts, redactionCounts)
		}
		spans = append(spans, ir.TraceSpan{
			SpanID:           t.spanID,
			ParentSpanID:     "span-session",
			ClockDomainID:    t.domainID,
			Kind:             ir.SpanTurn,
			Label:            "Turn " + strings.TrimPrefix(t.turnID, "turn-"),
			StartOffsetMs:    sOff,
			EndOffsetMs:      eOff,
			DurationMs:       dur,
			WallStartISO:     wall,
			Outcome:          ir.OutcomeSucceeded,
			TextPreview:      preview,
			StartObserved:    true,
			TerminalObserved: true,
			SourceRef:        t.sourceRef,
		})

		for _, ch := range childrenByTurn[t.spanID] {
			if ch.compaction != nil {
				emitCompactionSpan(ch.compaction)
			} else if ch.assistant != nil {
				emitAssistantRound(ch.assistant)
			}
		}
	}

	// Compute context delta per clock domain across chronologically ordered rounds.
	prevOccByDomain := make(map[string]int64)
	for i := range rounds {
		if rounds[i].ContextOccupancyTokens != nil {
			if prev, ok := prevOccByDomain[rounds[i].ClockDomainID]; ok {
				d := *rounds[i].ContextOccupancyTokens - prev
				rounds[i].ContextDeltaTokens = &d
			}
			prevOccByDomain[rounds[i].ClockDomainID] = *rounds[i].ContextOccupancyTokens
		}
	}

	if sawUnreportedThinking {
		addGap(ir.GapThinkingTokensUnreported, ir.GapScopeSession, "",
			"Claude Code bundles thinking tokens inside output_tokens when output_tokens_details is null")
	}

	// Finalize native compaction markers with before/after occupancy and round links.
	for i, pc := range compactions {
		cm := &compactionMarkers[i]

		var beforeTokens *int64
		if pc.preTokens != nil {
			v := *pc.preTokens
			beforeTokens = &v
		} else if pc.afterRoundCount > 0 && pc.afterRoundCount-1 < len(rounds) {
			if prev := rounds[pc.afterRoundCount-1].ContextOccupancyTokens; prev != nil {
				v := *prev
				beforeTokens = &v
			}
		}

		var afterTokens *int64
		if pc.afterRoundCount < len(rounds) {
			if next := rounds[pc.afterRoundCount].ContextOccupancyTokens; next != nil {
				v := *next
				afterTokens = &v
			}
			if rounds[pc.afterRoundCount].CompactionMarkerID == "" {
				rounds[pc.afterRoundCount].CompactionMarkerID = cm.ID
			}
		}

		var dropTokens *int64
		var dropRatio *float64
		if beforeTokens != nil && afterTokens != nil {
			dt := *beforeTokens - *afterTokens
			dropTokens = &dt
			if *beforeTokens > 0 {
				dr := float64(dt) / float64(*beforeTokens)
				dropRatio = &dr
			}
		}

		cm.BeforeTokens = beforeTokens
		cm.AfterTokens = afterTokens
		cm.DropTokens = dropTokens
		cm.DropRatio = dropRatio
	}

	// Build session timestamps and totals.
	var startedISO, updatedISO string
	if first, ok := domainFirstTS["root"]; ok && !first.IsZero() {
		startedISO = first.UTC().Format(time.RFC3339Nano)
	}
	if last, ok := domainLastTS["root"]; ok && !last.IsZero() {
		updatedISO = last.UTC().Format(time.RFC3339Nano)
	} else if startedISO != "" {
		updatedISO = startedISO
	} else {
		updatedISO = info.ModTime().UTC().Format(time.RFC3339Nano)
		startedISO = updatedISO
	}
	if startedISO == "" {
		startedISO = updatedISO
	}

	integrity := ir.IntegrityConsistent
	if len(integrityIssues) > 0 {
		integrity = ir.IntegrityDegraded
	}

	if len(sidechainAgents) > 0 {
		for ag := range sidechainAgents {
			subID := canonicalID(nativeID + "/sidechain-" + ag)
			subagentSessionIDs = append(subagentSessionIDs, subID)
		}
		sort.Strings(subagentSessionIDs)
	}

	totals := computeBasicTotals(rounds, spans, totalToolOutputBytes)

	sessID := summary.ID
	if sessID == "" {
		sessID = canonicalID(nativeID)
	}

	if len(redactionCounts) == 0 {
		redactionCounts = nil
	}

	return &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              sessID,
			Agent:           ir.AgentClaudeCode,
			NativeSessionID: nativeID,
			Title:           title,
			CWD:             cwd,
			Models:          models,
			SourcePath:      path,
			SourceFormat:    ir.FormatJSONL,
			SourceSizeBytes: info.Size(),
			SourceMtimeUnix: info.ModTime().Unix(),
			StartedAtISO:    startedISO,
			UpdatedAtISO:    updatedISO,
			WallDurationMs:  rootDurMs,
			IsLiveCandidate: time.Since(info.ModTime()) < 5*time.Minute,
			RoundCount:      ir.IntPtr(len(rounds)),
			ToolCallCount:   ir.IntPtr(toolCounter),
			Integrity:       integrity,
			HeadlineHealth:  ir.HealthUnknown,
			ParentSessionID: summary.ParentSessionID,
		},
		IRVersion:          ir.IRVersion,
		ClockDomains:       clockDomains,
		Rounds:             rounds,
		Spans:              spans,
		Compactions:        compactionMarkers,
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

func normalizeClaudeUsage(
	u *rawUsage,
	isApiError bool,
	isSyntheticModel bool,
) (lanes ir.TokenLanes, occ *int64, occBasis ir.ContextOccupancyBasis, cacheHit *float64, conflicted bool, syntheticNoUsage bool) {
	if u == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, nil, false, isApiError || isSyntheticModel
	}

	zeroVal := func(p *int64) bool { return p == nil || *p == 0 }
	allZero := zeroVal(u.InputTokens) && zeroVal(u.OutputTokens) &&
		zeroVal(u.CacheReadInputTokens) && zeroVal(u.CacheCreationInputTokens)

	if (isApiError || isSyntheticModel) && allZero {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, nil, false, true
	}

	// Validate non-negative values.
	for _, p := range []*int64{u.InputTokens, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, nil, true, false
		}
	}

	copyPtr := func(p *int64) *int64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}

	lanes = ir.TokenLanes{
		Basis:               ir.UsageProviderExact,
		FreshInputTokens:    copyPtr(u.InputTokens),
		CacheReadTokens:     copyPtr(u.CacheReadInputTokens),
		CacheCreationTokens: copyPtr(u.CacheCreationInputTokens),
		OutputTokens:        copyPtr(u.OutputTokens),
		ReasoningTokens:     nil,
	}

	if u.OutputTokensDetails != nil {
		rPtr := u.OutputTokensDetails.ReasoningTokens
		if rPtr == nil {
			rPtr = u.OutputTokensDetails.ThinkingTokens
		}
		if rPtr != nil {
			if *rPtr < 0 || (u.OutputTokens != nil && *rPtr > *u.OutputTokens) {
				return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, nil, true, false
			}
			r := *rPtr
			lanes.ReasoningTokens = &r
			if u.OutputTokens != nil {
				out := *u.OutputTokens - r
				lanes.OutputTokens = &out
			}
		}
	}

	if lanes.FreshInputTokens == nil && lanes.CacheReadTokens == nil && lanes.CacheCreationTokens == nil {
		lanes.Basis = ir.UsageUnavailable
		return lanes, nil, ir.OccupancyUnavailable, nil, false, false
	}
	if lanes.FreshInputTokens == nil {
		lanes.Basis = ir.UsageProviderPartial
	}

	var sum int64
	if lanes.FreshInputTokens != nil {
		sum += *lanes.FreshInputTokens
	}
	if lanes.CacheReadTokens != nil {
		sum += *lanes.CacheReadTokens
	}
	if lanes.CacheCreationTokens != nil {
		sum += *lanes.CacheCreationTokens
	}
	occ = &sum
	occBasis = ir.OccupancyProviderMeasured

	if lanes.CacheReadTokens != nil && sum > 0 {
		rate := float64(*lanes.CacheReadTokens) / float64(sum)
		cacheHit = &rate
	}

	return lanes, occ, occBasis, cacheHit, false, false
}

func hasCompactionAtRoundCount(list []*parsedCompaction, roundCount int, domID string) bool {
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].domainID == domID && list[i].afterRoundCount == roundCount {
			return true
		}
	}
	return false
}

func mergeStreamingText(existing []string, next string) []string {
	if len(existing) == 0 {
		return []string{next}
	}
	last := existing[len(existing)-1]
	if last == next {
		return existing
	}
	if strings.HasPrefix(next, last) {
		existing[len(existing)-1] = next
		return existing
	}
	if strings.HasPrefix(last, next) {
		return existing
	}
	return append(existing, next)
}

func parseContentBlocks(raw json.RawMessage) []rawContentBlock {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil
	}
	var blocks []rawContentBlock
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil
	}
	return blocks
}

func extractHumanPromptText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	if trimmed[0] == '[' {
		var parts []string
		for _, blk := range parseContentBlocks(trimmed) {
			if blk.Type == "text" && strings.TrimSpace(blk.Text) != "" {
				parts = append(parts, strings.TrimSpace(blk.Text))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func extractToolResultText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
		return string(trimmed)
	}
	if trimmed[0] == '[' {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(trimmed, &blocks) == nil {
			var parts []string
			for _, b := range blocks {
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
	}
	return string(trimmed)
}

func extractClaudeToolInput(toolName string, cat ir.ToolCategory, raw json.RawMessage) (targetPath string, lineRange *[2]int, cmdSig string, isVerify bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil, "", false
	}
	var m map[string]any
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return "", nil, "", false
	}

	for _, k := range []string{"file_path", "path", "notebook_path", "target_file", "filename", "dir_path", "directory"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			targetPath = strings.TrimSpace(v)
			break
		}
	}

	startLine, hasStart := intFromAny(m, "start_line", "StartLine", "offset")
	endLine, hasEnd := intFromAny(m, "end_line", "EndLine")
	limit, hasLimit := intFromAny(m, "limit")
	if hasStart && hasEnd && endLine >= startLine {
		r := [2]int{startLine, endLine}
		lineRange = &r
	} else if hasStart && hasLimit && limit > 0 {
		r := [2]int{startLine, startLine + limit - 1}
		lineRange = &r
	}

	if cmd, ok := m["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		cmdSig = sourceutil.NormalizeCommand(cmd)
		if cat == ir.ToolShell || strings.EqualFold(toolName, "bash") || strings.EqualFold(toolName, "shell") {
			isVerify = sourceutil.IsVerificationCommand(cmd)
		}
	}
	return targetPath, lineRange, cmdSig, isVerify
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
		cacheHitNum, cacheHitDen                                  int64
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
			if u.CacheReadTokens != nil && r.ContextOccupancyTokens != nil && *r.ContextOccupancyTokens > 0 && r.ContextOccupancyBasis == ir.OccupancyProviderMeasured {
				cacheHitNum += *u.CacheReadTokens
				cacheHitDen += *r.ContextOccupancyTokens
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

	var overallCacheHit *float64
	if cacheHitDen > 0 {
		rate := float64(cacheHitNum) / float64(cacheHitDen)
		overallCacheHit = &rate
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
		OverallCacheHitRate:  overallCacheHit,
		PeakContextTokens:    peakCtx,
		PeakContextBasis:     peakBasis,
		SummedWorkMs:         summedWorkPtr,
		TotalToolOutputBytes: totalToolOutputBytes,
	}
}
