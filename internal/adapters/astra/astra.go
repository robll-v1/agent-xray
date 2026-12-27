// Package astra implements the strictly read-only Agent X-Ray adapter for Astra CLI.
package astra

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

// Adapter discovers and parses Astra CLI local session journals and sidecars read-only.
type Adapter struct{}

// New returns a new read-only Astra CLI adapter.
func New() adapters.Adapter {
	return &Adapter{}
}

// Kind returns ir.AgentAstra.
func (a *Adapter) Kind() ir.AgentKind {
	return ir.AgentAstra
}

// DefaultRoots returns the default Astra CLI sessions directory under homeDir.
func (a *Adapter) DefaultRoots(homeDir string) []string {
	if strings.TrimSpace(homeDir) == "" {
		return nil
	}
	return []string{filepath.Join(homeDir, ".astra", "sessions")}
}

// Discover scans Astra roots for primary session journals (<uuid>.jsonl), skipping sidecars,
// and enriches summaries with fast header reads and optional workspace.yaml metadata.
func (a *Adapter) Discover(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
	type fileItem struct {
		path string
		info os.FileInfo
	}
	seenPaths := make(map[string]struct{})
	var files []fileItem

	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if isPrimaryJournalPath(root) {
				files = append(files, fileItem{path: filepath.Clean(root), info: info})
			}
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				base := d.Name()
				if base == "file_checkpoints" || base == "step_checkpoints" || base == "explain_analyze" {
					return filepath.SkipDir
				}
				// Skip per-session sidecar directories (<sessions>/<uuid>/) during walk;
				// workspace.yaml is read directly by discoverFile for each <uuid>.jsonl.
				if path != root && filepath.Base(filepath.Dir(path)) == "sessions" && base != "v1" && base != "users" && base != "sessions" {
					return filepath.SkipDir
				}
				return nil
			}
			if !isPrimaryJournalPath(path) {
				return nil
			}
			clean := filepath.Clean(path)
			if _, dup := seenPaths[clean]; dup {
				return nil
			}
			seenPaths[clean] = struct{}{}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			files = append(files, fileItem{path: clean, info: fi})
			return nil
		})
	}

	summaries := make([]ir.TraceSessionSummary, 0, len(files))
	if len(files) <= 8 {
		for _, item := range files {
			if sum, ok := a.discoverFile(item.path, item.info, opts); ok {
				summaries = append(summaries, sum)
			}
		}
	} else {
		workers := 8
		if len(files) < workers {
			workers = len(files)
		}
		results := make([]ir.TraceSessionSummary, len(files))
		valid := make([]bool, len(files))
		jobs := make(chan int, len(files))
		for i := range files {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if sum, ok := a.discoverFile(files[idx].path, files[idx].info, opts); ok {
						results[idx] = sum
						valid[idx] = true
					}
				}
			}()
		}
		wg.Wait()
		for i, ok := range valid {
			if ok {
				summaries = append(summaries, results[i])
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

func isPrimaryJournalPath(path string) bool {
	if !strings.HasSuffix(path, ".jsonl") {
		return false
	}
	base := filepath.Base(path)
	switch base {
	case "step_events.jsonl", "conversation_log.jsonl", "stream_events.jsonl":
		return false
	}
	// If this file sits inside a per-session sidecar dir (<parent>.jsonl exists alongside parent dir), skip it.
	parentDir := filepath.Dir(path)
	grandParent := filepath.Dir(parentDir)
	parentName := filepath.Base(parentDir)
	if parentName != "" && parentName != "sessions" && grandParent != parentDir {
		siblingJournal := filepath.Join(grandParent, parentName+".jsonl")
		if fi, err := os.Stat(siblingJournal); err == nil && !fi.IsDir() {
			return false
		}
	}
	return true
}

type workspaceMeta struct {
	SessionID       string
	CWD             string
	GitBranch       string
	Model           string
	ParentSessionID string
	CreatedAt       string
	UpdatedAt       string
	Status          string
}

func readWorkspaceYAML(sessionDir string) workspaceMeta {
	var meta workspaceMeta
	f, err := os.Open(filepath.Join(sessionDir, "workspace.yaml"))
	if err != nil {
		return meta
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 16*1024)
	for {
		lineBytes, err := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			line := strings.TrimRight(string(lineBytes), "\r\n")
			if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "#") {
				if idx := strings.IndexByte(line, ':'); idx > 0 {
					key := strings.TrimSpace(line[:idx])
					val := strings.TrimSpace(line[idx+1:])
					val = strings.Trim(val, `"'`)
					if val == "null" || val == "~" {
						val = ""
					}
					switch key {
					case "session_id":
						meta.SessionID = val
					case "cwd":
						meta.CWD = val
					case "git_branch":
						meta.GitBranch = val
					case "model":
						meta.Model = val
					case "parent_session_id":
						meta.ParentSessionID = val
					case "created_at":
						meta.CreatedAt = val
					case "updated_at":
						meta.UpdatedAt = val
					case "status":
						meta.Status = val
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return meta
}

type journalHeaderLine struct {
	Type      string `json:"type"`
	TS        string `json:"ts"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	UserInput string `json:"user_input"`
	Metadata  struct {
		RequestKey struct {
			CanonicalCWD string `json:"canonical_cwd"`
		} `json:"request_key"`
		RuntimeFeedback struct {
			Identity struct {
				ModelID string `json:"model_id"`
			} `json:"identity"`
		} `json:"runtime_feedback"`
	} `json:"metadata"`
	TranscriptItem *struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	} `json:"transcript_item"`
}

func (a *Adapter) discoverFile(path string, fi os.FileInfo, opts adapters.ParseOptions) (ir.TraceSessionSummary, bool) {
	nativeID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	sessionDir := strings.TrimSuffix(path, ".jsonl")
	ws := readWorkspaceYAML(sessionDir)
	if ws.SessionID != "" {
		nativeID = ws.SessionID
	}

	var startedISO, updatedISO, title, cwd string
	var models []string
	if ws.CWD != "" {
		cwd = canonicalizePath(ws.CWD, "")
	}
	if ws.Model != "" {
		models = appendUniqueString(models, ws.Model)
	}
	if ws.CreatedAt != "" {
		startedISO = ws.CreatedAt
	}
	if ws.UpdatedAt != "" {
		updatedISO = ws.UpdatedAt
	}

	reachedEOF := false
	lastHeaderTS := ""
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		reader := bufio.NewReaderSize(f, 8*1024)
		const maxScanLines = 32
		var scanBytes int64
		const maxScanBytes = 64 * 1024
		for i := 0; i < maxScanLines && scanBytes < maxScanBytes; i++ {
			line, readErr := reader.ReadBytes('\n')
			if len(line) > 0 {
				scanBytes += int64(len(line))
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					prefix := trimmed
					if len(prefix) > 128 {
						prefix = prefix[:128]
					}
					// Skip parsing huge context_assembly_recorded lines during fast Discover header scan.
					if bytes.Contains(prefix, []byte(`"context_assembly_recorded"`)) {
						if readErr == io.EOF {
							reachedEOF = true
							break
						}
						if readErr != nil {
							break
						}
						continue
					}
					var hdr journalHeaderLine
					if json.Unmarshal(trimmed, &hdr) == nil {
						if hdr.SessionID != "" {
							nativeID = hdr.SessionID
						}
						if hdr.TS != "" {
							if startedISO == "" {
								startedISO = hdr.TS
							}
							lastHeaderTS = hdr.TS
						}
						if hdr.Model != "" {
							models = appendUniqueString(models, hdr.Model)
						}
						if hdr.Metadata.RuntimeFeedback.Identity.ModelID != "" {
							models = appendUniqueString(models, hdr.Metadata.RuntimeFeedback.Identity.ModelID)
						}
						if cwd == "" && hdr.Metadata.RequestKey.CanonicalCWD != "" {
							cwd = canonicalizePath(hdr.Metadata.RequestKey.CanonicalCWD, "")
						}
						if title == "" {
							if strings.TrimSpace(hdr.UserInput) != "" {
								title = makeTitle(hdr.UserInput, opts, nil)
							} else if hdr.TranscriptItem != nil && hdr.TranscriptItem.Message.Role == "user" && strings.TrimSpace(hdr.TranscriptItem.Message.Content) != "" {
								title = makeTitle(hdr.TranscriptItem.Message.Content, opts, nil)
							}
						}
						if startedISO != "" && title != "" && len(models) > 0 && cwd != "" {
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
	var wallDur *int64
	if t0, ok0 := parseTimestamp(startedISO); ok0 {
		if t1, ok1 := parseTimestamp(updatedISO); ok1 && !t1.Before(t0) {
			d := t1.Sub(t0).Milliseconds()
			wallDur = &d
		}
	}

	parentID := ""
	if ws.ParentSessionID != "" {
		parentID = "astra:" + ws.ParentSessionID
	}

	return ir.TraceSessionSummary{
		ID:              "astra:" + nativeID,
		Agent:           ir.AgentAstra,
		NativeSessionID: nativeID,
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
		IsLiveCandidate: time.Since(mtime) < 5*time.Minute,
		Integrity:       ir.IntegrityUnknown,
		HeadlineHealth:  ir.HealthUnknown,
		ParentSessionID: parentID,
	}, true
}

// --- Full Parse structs ---

type journalLine struct {
	Type                string `json:"type"`
	TS                  string `json:"ts"`
	SessionID           string `json:"session_id"`
	Turn                int    `json:"turn"`
	Round               int    `json:"round"`
	Model               string `json:"model"`
	UserInput           string `json:"user_input"`
	AssistantOutput     string `json:"assistant_output"`
	DurationMs          *int64 `json:"duration_ms"`
	TTFTMs              *int64 `json:"ttft_ms"`
	ContextMs           *int64 `json:"context_ms"`
	TotalLLMMs          *int64 `json:"total_llm_ms"`
	TotalToolMs         *int64 `json:"total_tool_ms"`
	LLMRounds           *int   `json:"llm_rounds"`
	TokensIn            *int64 `json:"tokens_in"`
	FreshInputTokens    *int64 `json:"fresh_input_tokens"`
	CacheReadTokens     *int64 `json:"cache_read_tokens"`
	CacheCreationTokens *int64 `json:"cache_creation_tokens"`
	TokensOut           *int64 `json:"tokens_out"`
	OutputTokens        *int64 `json:"output_tokens"`
	BudgetUsed          *int64 `json:"budget_used"`
	Error               string `json:"error"`
	Reason              string `json:"reason"`
	Trigger             string `json:"trigger"`
	TokensSaved         *int64 `json:"tokens_saved"`
	BeforeTokens        *int64 `json:"before_tokens"`
	AfterTokens         *int64 `json:"after_tokens"`

	ToolCalls []astraToolCall `json:"tool_calls"`

	ProducerScope *struct {
		RunID   string `json:"run_id"`
		AgentID string `json:"agent_id"`
	} `json:"producer_scope"`

	ContextAssemblyTrace *struct {
		TurnID          string `json:"turn_id"`
		RequestIdentity *struct {
			RequestID string `json:"request_id"`
			Round     int    `json:"round"`
			Attempt   int    `json:"attempt"`
		} `json:"request_identity"`
		TokenBudget *struct {
			TotalUsed            *int64 `json:"total_used"`
			MaxTokens            *int64 `json:"max_tokens"`
			CompressionTriggered bool   `json:"compression_triggered"`
			UsageSource          string `json:"usage_source"`
		} `json:"token_budget"`
	} `json:"context_assembly_trace"`

	TranscriptItem *struct {
		AgentID string `json:"agent_id"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	} `json:"transcript_item"`

	Metadata *struct {
		TurnID     string `json:"turn_id"`
		RequestKey *struct {
			CanonicalCWD string `json:"canonical_cwd"`
		} `json:"request_key"`
		RuntimeFeedback *struct {
			Identity *struct {
				AgentID string `json:"agent_id"`
				ModelID string `json:"model_id"`
			} `json:"identity"`
			Context *struct {
				EstimatedInputTokens     *int64 `json:"estimated_input_tokens"`
				EffectiveInputLimit      *int64 `json:"effective_input_limit_tokens"`
				ModelContextWindowTokens *int64 `json:"model_context_window_tokens"`
				CompactionTier           string `json:"compaction_tier"`
			} `json:"context"`
			Progress *struct {
				SessionTurn       int `json:"session_turn"`
				AgenticRoundIndex int `json:"agentic_round_index"`
				LLMRoundsDone     int `json:"llm_rounds_completed"`
			} `json:"progress"`
		} `json:"runtime_feedback"`
	} `json:"metadata"`
}

type astraToolCall struct {
	ToolCallID    string `json:"tool_call_id"`
	Name          string `json:"name"`
	OK            *bool  `json:"ok"`
	Ms            *int64 `json:"ms"`
	InputBytes    *int64 `json:"input_bytes"`
	OutputBytes   *int64 `json:"output_bytes"`
	ArgsFull      string `json:"args_full"`
	ResultFull    string `json:"result_full"`
	ResultPreview string `json:"result_preview"`
	Disposition   string `json:"disposition"`
	Error         string `json:"error"`
	ErrorKind     string `json:"error_kind"`
}

type stepEventLine struct {
	EventType string `json:"event_type"`
	Payload   struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
		CreatedAt int64  `json:"created_at"`
		Payload   struct {
			Kind             string   `json:"kind"`
			Pressure         *float64 `json:"pressure"`
			ResultsCompacted *int     `json:"results_compacted"`
			TokensSaved      *int64   `json:"tokens_saved"`
			BeforeTokens     *int64   `json:"before_tokens"`
			AfterTokens      *int64   `json:"after_tokens"`
			TraceContext     *struct {
				RoundIndex  int `json:"round_index"`
				VisibleTurn int `json:"visible_turn"`
			} `json:"trace_context"`
		} `json:"payload"`
	} `json:"payload"`
}

type cslLine struct {
	Type string `json:"type"`
	Seq  int    `json:"seq"`
	Turn int    `json:"turn"`
}

type explainAnalyzeArtifact struct {
	Events []explainAnalyzeEvent `json:"events"`
}

type explainAnalyzeEvent struct {
	Kind       string `json:"kind"`
	EventType  string `json:"event_type"`
	Turn       int    `json:"turn"`
	Round      int    `json:"round"`
	Model      string `json:"model"`
	TS         string `json:"ts"`
	DurationMs *int64 `json:"duration_ms"`
	TokenUsage *struct {
		Basis               string `json:"basis"`
		FreshInputTokens    *int64 `json:"fresh_input_tokens"`
		CacheReadTokens     *int64 `json:"cache_read_tokens"`
		CacheCreationTokens *int64 `json:"cache_creation_tokens"`
		OutputTokens        *int64 `json:"output_tokens"`
		MeasuredInputTokens *int64 `json:"measured_input_tokens"`
	} `json:"token_usage"`
}

type assemblyEstimate struct {
	totalUsed            *int64
	maxTokens            *int64
	compressionTriggered bool
	sourceRef            *ir.SourceByteRef
}

// Parse performs a full read-only parse of an Astra CLI session journal and its optional sidecars.
func (a *Adapter) Parse(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	journalPath := summary.SourcePath
	if strings.TrimSpace(journalPath) == "" {
		return nil, fmt.Errorf("astra: empty source path")
	}
	fi, err := os.Stat(journalPath)
	if err != nil {
		return nil, fmt.Errorf("astra: stat %q: %w", journalPath, err)
	}

	sessionDir := strings.TrimSuffix(journalPath, ".jsonl")
	ws := readWorkspaceYAML(sessionDir)

	nativeID := summary.NativeSessionID
	if nativeID == "" {
		if ws.SessionID != "" {
			nativeID = ws.SessionID
		} else {
			nativeID = strings.TrimSuffix(filepath.Base(journalPath), ".jsonl")
		}
	}
	sessID := summary.ID
	if sessID == "" {
		sessID = "astra:" + nativeID
	}

	redactCounts := make(map[string]int)
	cwd := summary.CWD
	if cwd == "" && ws.CWD != "" {
		cwd = canonicalizePath(ws.CWD, "")
	}
	parentSessionID := summary.ParentSessionID
	if parentSessionID == "" && ws.ParentSessionID != "" {
		parentSessionID = "astra:" + ws.ParentSessionID
	}
	title := makeTitle(summary.Title, opts, nil)
	var models []string
	for _, m := range summary.Models {
		models = appendUniqueString(models, m)
	}
	if ws.Model != "" {
		models = appendUniqueString(models, ws.Model)
	}

	f, err := os.Open(journalPath)
	if err != nil {
		return nil, fmt.Errorf("astra: open %q: %w", journalPath, err)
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
		subagentIDs     []string
		toolCallCount   int
		hasPerRound     bool
		sawTTFT         bool
		sawPartialUsage bool

		// Context occupancy estimates keyed by turn number, plus latest fallback.
		turnAssembly          = make(map[int]assemblyEstimate)
		latestEst             *int64
		latestMaxCtx          *int64
		turnToRound           = make(map[int]int)
		turnSpanIDByRound     = make(map[int]string)
		turnSpanIDByTurn      = make(map[int]string)
		llmRoundSpanIdxByTurn = make(map[int][]int)
		latestTurnSpanID      string
		pendingOutB           int64
		compactionSeq         int
		spanSeq               int
	)

	nextSpanID := func(prefix string) string {
		spanSeq++
		return fmt.Sprintf("astra-%s-%d", prefix, spanSeq)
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

	// Pre-scan optional explain_analyze/*.json so per-round data replaces turn aggregates cleanly.
	eaRoundsByTurn := loadExplainAnalyzeByTurn(filepath.Join(sessionDir, "explain_analyze"))

	// Track journal lines first pass (streaming line-by-line without holding whole file in RAM).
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
				FilePath:   journalPath,
				LineStart:  lineNum,
				ByteOffset: byteOffset,
				ByteLength: int64(len(trimmed)),
			}
			byteOffset += rawLen

			if len(bytes.TrimSpace(trimmed)) > 0 {
				var ev journalLine
				if uErr := json.Unmarshal(trimmed, &ev); uErr != nil {
					integrityIssues = append(integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityMalformedLine,
						Detail: fmt.Sprintf("journal line %d: %v", lineNum, uErr),
					})
				} else {
					if ev.SessionID != "" && summary.NativeSessionID == "" {
						nativeID = ev.SessionID
						if summary.ID == "" {
							sessID = "astra:" + nativeID
						}
					}
					evTime, evTimeOK := parseTimestamp(ev.TS)
					if evTimeOK {
						recordTime(evTime)
					}
					if ev.Model != "" {
						models = appendUniqueString(models, ev.Model)
					}
					if ev.ProducerScope != nil && ev.ProducerScope.AgentID != "" && ev.ProducerScope.AgentID != nativeID {
						subagentIDs = appendUniqueString(subagentIDs, "astra:"+ev.ProducerScope.AgentID)
					}

					switch ev.Type {
					case "permission_audit":
						if cwd == "" && ev.Metadata != nil && ev.Metadata.RequestKey != nil && ev.Metadata.RequestKey.CanonicalCWD != "" {
							cwd = canonicalizePath(ev.Metadata.RequestKey.CanonicalCWD, "")
						}

					case "transcript_item":
						if ev.TranscriptItem != nil {
							if title == "" && ev.TranscriptItem.Message.Role == "user" && strings.TrimSpace(ev.TranscriptItem.Message.Content) != "" {
								title = makeTitle(ev.TranscriptItem.Message.Content, opts, redactCounts)
							}
						}

					case "context_assembly_recorded":
						if ev.ContextAssemblyTrace != nil && ev.ContextAssemblyTrace.TokenBudget != nil {
							tb := ev.ContextAssemblyTrace.TokenBudget
							est := assemblyEstimate{
								totalUsed:            tb.TotalUsed,
								maxTokens:            tb.MaxTokens,
								compressionTriggered: tb.CompressionTriggered,
								sourceRef:            ref,
							}
							if ev.Turn > 0 {
								turnAssembly[ev.Turn] = est
							}
							if tb.TotalUsed != nil && *tb.TotalUsed > 0 {
								v := *tb.TotalUsed
								latestEst = &v
							}
							if tb.MaxTokens != nil && *tb.MaxTokens > 0 {
								v := *tb.MaxTokens
								latestMaxCtx = &v
							}
						}

					case "pipeline_feedback":
						if ev.Metadata != nil && ev.Metadata.RuntimeFeedback != nil {
							rf := ev.Metadata.RuntimeFeedback
							if rf.Identity != nil && rf.Identity.ModelID != "" {
								models = appendUniqueString(models, rf.Identity.ModelID)
							}
							if rf.Context != nil {
								if rf.Context.EstimatedInputTokens != nil && *rf.Context.EstimatedInputTokens > 0 {
									v := *rf.Context.EstimatedInputTokens
									latestEst = &v
									turnKey := ev.Turn
									if turnKey == 0 && rf.Progress != nil {
										turnKey = rf.Progress.SessionTurn
									}
									if turnKey > 0 {
										if existing, ok := turnAssembly[turnKey]; !ok || existing.totalUsed == nil {
											existing.totalUsed = &v
											turnAssembly[turnKey] = existing
										}
									}
								}
								if rf.Context.ModelContextWindowTokens != nil && *rf.Context.ModelContextWindowTokens > 0 {
									v := *rf.Context.ModelContextWindowTokens
									latestMaxCtx = &v
								} else if rf.Context.EffectiveInputLimit != nil && *rf.Context.EffectiveInputLimit > 0 && latestMaxCtx == nil {
									v := *rf.Context.EffectiveInputLimit
									latestMaxCtx = &v
								}
							}
						}

					case "llm_round":
						hasPerRound = true
						roundIdx := len(rounds)
						roundSpanID := nextSpanID("round")
						lanes, occ, occBasis, conflicted := buildAstraUsage(
							firstPtr(ev.TokensIn, ev.FreshInputTokens),
							ev.CacheReadTokens,
							ev.CacheCreationTokens,
							firstPtr(ev.TokensOut, ev.OutputTokens),
							nil,
						)
						if lanes.Basis == ir.UsageProviderPartial {
							sawPartialUsage = true
						}
						if conflicted {
							integrityIssues = append(integrityIssues, ir.IntegrityIssue{
								Code:   ir.IntegrityConflictingFact,
								SpanID: roundSpanID,
								Detail: fmt.Sprintf("negative token count on llm_round line %d", lineNum),
							})
						}
						startOff := offsetMs(evTime, evTimeOK)
						var endOff, durMs *int64
						if ev.DurationMs != nil {
							if *ev.DurationMs < 0 {
								integrityIssues = append(integrityIssues, ir.IntegrityIssue{
									Code:   ir.IntegrityNegativeDuration,
									SpanID: roundSpanID,
									Detail: fmt.Sprintf("negative duration_ms %d", *ev.DurationMs),
								})
							} else {
								d := *ev.DurationMs
								durMs = &d
								if startOff != nil {
									e := *startOff + d
									endOff = &e
								}
							}
						}
						rSpan := ir.TraceSpan{
							SpanID:           roundSpanID,
							ParentSpanID:     turnSpanIDByTurn[ev.Turn],
							ClockDomainID:    "root",
							Kind:             ir.SpanModelRound,
							Label:            fmt.Sprintf("Round %d (%s)", roundIdx+1, ev.Model),
							RoundIndex:       ir.IntPtr(roundIdx),
							StartOffsetMs:    startOff,
							EndOffsetMs:      endOff,
							DurationMs:       durMs,
							WallStartISO:     ev.TS,
							Outcome:          ir.OutcomeSucceeded,
							Usage:            &lanes,
							StartObserved:    startOff != nil,
							TerminalObserved: true,
							Conflicted:       conflicted,
							SourceRef:        ref,
						}
						spans = append(spans, rSpan)
						if ev.Turn > 0 {
							llmRoundSpanIdxByTurn[ev.Turn] = append(llmRoundSpanIdxByTurn[ev.Turn], len(spans)-1)
						}
						rounds = append(rounds, ir.TraceRound{
							RoundIndex:               roundIdx,
							TurnID:                   turnIDStr(ev.Turn),
							ClockDomainID:            "root",
							SpanID:                   roundSpanID,
							Model:                    ev.Model,
							StartOffsetMs:            startOff,
							DurationMs:               durMs,
							WallStartISO:             ev.TS,
							Usage:                    lanes,
							ContextOccupancyTokens:   occ,
							ContextOccupancyBasis:    occBasis,
							ContextWindowLimitTokens: copyInt64Ptr(latestMaxCtx),
							PrecedingToolOutputBytes: pendingOutB,
						})
						pendingOutB = 0
						if ev.Turn > 0 {
							turnToRound[ev.Turn] = roundIdx
						}

					case "turn", "turn_error":
						if title == "" && strings.TrimSpace(ev.UserInput) != "" {
							title = makeTitle(ev.UserInput, opts, redactCounts)
						}
						if ev.TTFTMs != nil {
							sawTTFT = true
						}
						turnSpanID := nextSpanID("turn")
						outcome := ir.OutcomeSucceeded
						if ev.Type == "turn_error" {
							outcome = ir.OutcomeFailed
						}

						var startOff, endOff, durMs *int64
						if ev.DurationMs != nil {
							if *ev.DurationMs < 0 {
								integrityIssues = append(integrityIssues, ir.IntegrityIssue{
									Code:   ir.IntegrityNegativeDuration,
									SpanID: turnSpanID,
									Detail: fmt.Sprintf("negative turn duration_ms %d", *ev.DurationMs),
								})
							} else {
								d := *ev.DurationMs
								durMs = &d
							}
						}
						if evTimeOK {
							endVal := evTime.Sub(originTime).Milliseconds()
							endOff = &endVal
							if durMs != nil {
								s := endVal - *durMs
								if s < 0 {
									s = 0
								}
								startOff = &s
							} else {
								s := endVal
								startOff = &s
							}
						}

						// Determine context assembly estimate for this turn.
						var estTotal *int64
						var maxCtx *int64
						var compressionAE *assemblyEstimate
						if ae, ok := turnAssembly[ev.Turn]; ok {
							estTotal = ae.totalUsed
							maxCtx = ae.maxTokens
							if ae.compressionTriggered {
								aeCopy := ae
								compressionAE = &aeCopy
							}
						}
						if estTotal == nil {
							if ev.BudgetUsed != nil && *ev.BudgetUsed > 0 {
								v := *ev.BudgetUsed
								estTotal = &v
							} else if latestEst != nil {
								estTotal = copyInt64Ptr(latestEst)
							}
						}
						if maxCtx == nil {
							maxCtx = copyInt64Ptr(latestMaxCtx)
						}

						lanes, occ, occBasis, conflicted := buildAstraUsage(
							firstPtr(ev.TokensIn, ev.FreshInputTokens),
							ev.CacheReadTokens,
							ev.CacheCreationTokens,
							firstPtr(ev.TokensOut, ev.OutputTokens),
							estTotal,
						)
						if lanes.Basis == ir.UsageProviderPartial {
							sawPartialUsage = true
						}

						roundIdx := len(rounds)
						roundSpanID := nextSpanID("round")
						if conflicted {
							integrityIssues = append(integrityIssues, ir.IntegrityIssue{
								Code:   ir.IntegrityConflictingFact,
								SpanID: roundSpanID,
								Detail: fmt.Sprintf("negative token count on %s line %d", ev.Type, lineNum),
							})
						}

						// Emit Turn span FIRST (strictly before any child compaction/round/tool spans).
						// If prior llm_round spans were already emitted for this turn, insert the Turn
						// span directly before the first llm_round and attach their ParentSpanIDs.
						turnRoundIndex := roundIdx
						if prevRound, already := turnToRound[ev.Turn]; already && ev.Turn > 0 {
							turnRoundIndex = prevRound
						}
						turnLabel := fmt.Sprintf("Turn %d", ev.Turn)
						if ev.Turn == 0 {
							turnLabel = fmt.Sprintf("Turn %d", turnRoundIndex+1)
						}
						turnSpan := ir.TraceSpan{
							SpanID:           turnSpanID,
							ClockDomainID:    "root",
							Kind:             ir.SpanTurn,
							Label:            turnLabel,
							RoundIndex:       ir.IntPtr(turnRoundIndex),
							StartOffsetMs:    startOff,
							EndOffsetMs:      endOff,
							DurationMs:       durMs,
							WallStartISO:     ev.TS,
							Outcome:          outcome,
							TextPreview:      makePreview(ev.UserInput, opts, redactCounts),
							StartObserved:    startOff != nil,
							TerminalObserved: true,
							SourceRef:        ref,
						}
						if priorIdxs := llmRoundSpanIdxByTurn[ev.Turn]; ev.Turn > 0 && len(priorIdxs) > 0 {
							insertPos := priorIdxs[0]
							spans = append(spans, ir.TraceSpan{})
							copy(spans[insertPos+1:], spans[insertPos:])
							spans[insertPos] = turnSpan
							for tk, idxs := range llmRoundSpanIdxByTurn {
								for j := range idxs {
									if idxs[j] >= insertPos {
										idxs[j]++
									}
								}
								llmRoundSpanIdxByTurn[tk] = idxs
							}
							for _, idx := range llmRoundSpanIdxByTurn[ev.Turn] {
								spans[idx].ParentSpanID = turnSpanID
								if spans[idx].RoundIndex != nil {
									turnSpanIDByRound[*spans[idx].RoundIndex] = turnSpanID
								}
							}
						} else {
							spans = append(spans, turnSpan)
						}
						if ev.Turn > 0 {
							turnSpanIDByTurn[ev.Turn] = turnSpanID
						}
						latestTurnSpanID = turnSpanID

						// Emit assembly compaction child span AFTER its parent Turn span.
						if compressionAE != nil {
							compactionSeq++
							cSpanID := nextSpanID("compact")
							cID := fmt.Sprintf("astra-comp-%d", compactionSeq)
							cRoundIdx := turnRoundIndex
							spans = append(spans, ir.TraceSpan{
								SpanID:           cSpanID,
								ParentSpanID:     turnSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanCompaction,
								Label:            "Context compression triggered",
								RoundIndex:       ir.IntPtr(cRoundIdx),
								StartOffsetMs:    startOff,
								EndOffsetMs:      startOff,
								DurationMs:       nil,
								WallStartISO:     ev.TS,
								Outcome:          ir.OutcomeSucceeded,
								StartObserved:    startOff != nil,
								TerminalObserved: true,
								SourceRef:        compressionAE.sourceRef,
							})
							compactions = append(compactions, ir.CompactionMarker{
								ID:            cID,
								RoundIndex:    cRoundIdx,
								ClockDomainID: "root",
								SpanID:        cSpanID,
								Source:        ir.CompactionNative,
								Confidence:    ir.ConfidenceExact,
								TriggerReason: "context_assembly_compression_triggered",
							})
						}

						// Emit ModelRound span(s) BEFORE tool calls so every SpanToolCall appears
						// strictly after its actual parent SpanModelRound with zero dangling ParentSpanIDs.
						var toolParentSpanID string
						var toolRoundIdx int
						var isEAOrNewRound bool

						if eaEvents, hasEA := eaRoundsByTurn[ev.Turn]; hasEA && len(eaEvents) > 0 {
							hasPerRound = true
							isEAOrNewRound = true
							for _, ea := range eaEvents {
								appendExplainAnalyzeRound(ea, originTime, hasOrigin, turnSpanID, &rounds, &spans, &models, nextSpanID, &pendingOutB)
								turnSpanIDByRound[len(rounds)-1] = turnSpanID
							}
							if len(rounds) > 0 {
								toolRoundIdx = len(rounds) - 1
								toolParentSpanID = rounds[toolRoundIdx].SpanID
							}
							if ev.Turn > 0 {
								turnToRound[ev.Turn] = toolRoundIdx
							}
							delete(eaRoundsByTurn, ev.Turn)
						} else if prevRound, alreadyHasRound := turnToRound[ev.Turn]; !alreadyHasRound || ev.Turn == 0 {
							isEAOrNewRound = true
							roundLabel := fmt.Sprintf("Round %d", roundIdx+1)
							if ev.Model != "" {
								roundLabel = fmt.Sprintf("Round %d (%s)", roundIdx+1, ev.Model)
							}
							rDur := durMs
							if ev.TotalLLMMs != nil && *ev.TotalLLMMs >= 0 {
								v := *ev.TotalLLMMs
								rDur = &v
							}
							spans = append(spans, ir.TraceSpan{
								SpanID:           roundSpanID,
								ParentSpanID:     turnSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanModelRound,
								Label:            roundLabel,
								RoundIndex:       ir.IntPtr(roundIdx),
								StartOffsetMs:    startOff,
								EndOffsetMs:      endOff,
								DurationMs:       rDur,
								WallStartISO:     ev.TS,
								Outcome:          outcome,
								Usage:            &lanes,
								TextPreview:      makePreview(ev.AssistantOutput, opts, redactCounts),
								StartObserved:    startOff != nil,
								TerminalObserved: true,
								Conflicted:       conflicted,
								SourceRef:        ref,
							})
							rounds = append(rounds, ir.TraceRound{
								RoundIndex:               roundIdx,
								TurnID:                   turnIDStr(ev.Turn),
								ClockDomainID:            "root",
								SpanID:                   roundSpanID,
								Model:                    ev.Model,
								StartOffsetMs:            startOff,
								DurationMs:               rDur,
								WallStartISO:             ev.TS,
								Usage:                    lanes,
								ContextOccupancyTokens:   occ,
								ContextOccupancyBasis:    occBasis,
								ContextWindowLimitTokens: maxCtx,
								PrecedingToolOutputBytes: pendingOutB,
								HadRetry:                 ev.Type == "turn_error",
							})
							if ev.Turn > 0 {
								turnToRound[ev.Turn] = roundIdx
							}
							turnSpanIDByRound[roundIdx] = turnSpanID
							toolRoundIdx = roundIdx
							toolParentSpanID = roundSpanID
						} else {
							toolRoundIdx = prevRound
							if prevRound >= 0 && prevRound < len(rounds) {
								toolParentSpanID = rounds[prevRound].SpanID
							} else {
								toolParentSpanID = turnSpanID
							}
							turnSpanIDByRound[prevRound] = turnSpanID
						}

						// Build tool call spans strictly AFTER their owning ModelRound span.
						var turnToolIDs []string
						var turnToolOutBytes int64
						for _, tc := range ev.ToolCalls {
							toolCallCount++
							tSpanID := nextSpanID("tool")
							turnToolIDs = append(turnToolIDs, tSpanID)

							cat := classifyToolCategory(tc.Name)
							targetPath, lineRange, cmdSig, isVerify := extractToolArgsMetadata(tc.ArgsFull, cat, cwd)

							var argsBytes *int64
							if tc.InputBytes != nil {
								v := *tc.InputBytes
								argsBytes = &v
							} else if tc.ArgsFull != "" {
								v := int64(len(tc.ArgsFull))
								argsBytes = &v
							}

							var outBytes *int64
							if tc.OutputBytes != nil {
								v := *tc.OutputBytes
								outBytes = &v
							} else if tc.ResultFull != "" {
								v := int64(len(tc.ResultFull))
								outBytes = &v
							} else if tc.ResultPreview != "" {
								v := int64(len(tc.ResultPreview))
								outBytes = &v
							}

							var outEst *int64
							if outBytes != nil {
								v := estimatedTokensFromBytes(*outBytes)
								outEst = &v
								turnToolOutBytes += *outBytes
							}

							var isErr *bool
							tOutcome := ir.OutcomeUnknown
							if tc.OK != nil {
								errFlag := !*tc.OK
								isErr = &errFlag
								if *tc.OK {
									tOutcome = ir.OutcomeSucceeded
								} else {
									tOutcome = ir.OutcomeFailed
								}
							} else if tc.Error != "" || tc.ErrorKind != "" {
								isErr = ir.BoolPtr(true)
								tOutcome = ir.OutcomeFailed
							}

							var tDur *int64
							if tc.Ms != nil {
								if *tc.Ms < 0 {
									integrityIssues = append(integrityIssues, ir.IntegrityIssue{
										Code:   ir.IntegrityNegativeDuration,
										SpanID: tSpanID,
										Detail: fmt.Sprintf("negative tool ms %d", *tc.Ms),
									})
								} else {
									d := *tc.Ms
									tDur = &d
								}
							}

							rawOut := tc.ResultFull
							if rawOut == "" {
								rawOut = tc.ResultPreview
							}
							outPreviewSrc := tc.ResultPreview
							if outPreviewSrc == "" {
								outPreviewSrc = tc.ResultFull
							}
							if outPreviewSrc == "" && tc.Error != "" {
								outPreviewSrc = tc.Error
							}

							detail := &ir.ToolSpanDetail{
								ToolName:              tc.Name,
								ToolCategory:          cat,
								CallID:                tc.ToolCallID,
								TargetPath:            targetPath,
								TargetLineRange:       lineRange,
								CommandSignature:      cmdSig,
								IsVerificationCmd:     isVerify,
								ArgsBytes:             argsBytes,
								OutputBytes:           outBytes,
								OutputEstimatedTokens: outEst,
								ArgsHash:              hashPrefix16(tc.ArgsFull),
								OutputHash:            hashPrefix16(rawOut),
								ArgsPreview:           makePreview(tc.ArgsFull, opts, redactCounts),
								OutputPreview:         makePreview(outPreviewSrc, opts, redactCounts),
								IsError:               isErr,
								ErrorKind:             tc.ErrorKind,
								SourceRef:             ref,
							}

							label := tc.Name
							if targetPath != "" {
								label = fmt.Sprintf("%s %s", tc.Name, filepath.Base(targetPath))
							} else if cmdSig != "" {
								label = fmt.Sprintf("%s: %s", tc.Name, makePreview(cmdSig, adapters.ParseOptions{Redact: opts.Redact, MaskHomeDir: opts.MaskHomeDir, MaxPreviewRunes: 48}, redactCounts))
							}

							spans = append(spans, ir.TraceSpan{
								SpanID:           tSpanID,
								ParentSpanID:     toolParentSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanToolCall,
								Label:            label,
								RoundIndex:       ir.IntPtr(toolRoundIdx),
								StartOffsetMs:    nil, // Astra turn journals do not record per-tool start_offset_ms
								EndOffsetMs:      nil,
								DurationMs:       tDur,
								Outcome:          tOutcome,
								Tool:             detail,
								StartObserved:    false,
								TerminalObserved: true,
								SourceRef:        ref,
							})
						}

						if len(turnToolIDs) > 0 && toolRoundIdx >= 0 && toolRoundIdx < len(rounds) {
							rounds[toolRoundIdx].ToolCallSpanIDs = append(rounds[toolRoundIdx].ToolCallSpanIDs, turnToolIDs...)
						}
						if isEAOrNewRound {
							pendingOutB = turnToolOutBytes
						} else {
							pendingOutB += turnToolOutBytes
						}

						if ev.Type == "turn_error" && ev.Error != "" {
							spans = append(spans, ir.TraceSpan{
								SpanID:           nextSpanID("err"),
								ParentSpanID:     turnSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanErrorEvent,
								Label:            "Turn error",
								RoundIndex:       ir.IntPtr(toolRoundIdx),
								StartOffsetMs:    endOff,
								EndOffsetMs:      endOff,
								WallStartISO:     ev.TS,
								Outcome:          ir.OutcomeFailed,
								TextPreview:      makePreview(ev.Error, opts, redactCounts),
								StartObserved:    endOff != nil,
								TerminalObserved: true,
								SourceRef:        ref,
							})
						}

					case "compact", "compaction_retry":
						compactionSeq++
						cSpanID := nextSpanID("compact")
						cID := fmt.Sprintf("astra-comp-%d", compactionSeq)
						rIdx := len(rounds)
						if rIdx > 0 {
							rIdx = len(rounds) - 1
						}
						cOutcome := ir.OutcomeSucceeded
						if ev.Type == "compaction_retry" {
							cOutcome = ir.OutcomeRetried
						}
						cOff := offsetMs(evTime, evTimeOK)
						cParent := turnSpanIDByRound[rIdx]
						if cParent == "" {
							cParent = latestTurnSpanID
						}
						spans = append(spans, ir.TraceSpan{
							SpanID:           cSpanID,
							ParentSpanID:     cParent,
							ClockDomainID:    "root",
							Kind:             ir.SpanCompaction,
							Label:            "Compaction (" + ev.Type + ")",
							RoundIndex:       ir.IntPtr(rIdx),
							StartOffsetMs:    cOff,
							EndOffsetMs:      cOff,
							WallStartISO:     ev.TS,
							Outcome:          cOutcome,
							StartObserved:    cOff != nil,
							TerminalObserved: true,
							SourceRef:        ref,
						})
						reason := ev.Trigger
						if reason == "" {
							reason = ev.Reason
						}
						if reason == "" {
							reason = ev.Type
						}
						compactions = append(compactions, ir.CompactionMarker{
							ID:            cID,
							RoundIndex:    rIdx,
							ClockDomainID: "root",
							SpanID:        cSpanID,
							Source:        ir.CompactionNative,
							Confidence:    ir.ConfidenceExact,
							BeforeTokens:  copyInt64Ptr(ev.BeforeTokens),
							AfterTokens:   copyInt64Ptr(ev.AfterTokens),
							DropTokens:    copyInt64Ptr(ev.TokensSaved),
							TriggerReason: reason,
						})

					case "interruption_recorded":
						iOff := offsetMs(evTime, evTimeOK)
						spans = append(spans, ir.TraceSpan{
							SpanID:           nextSpanID("interrupt"),
							ClockDomainID:    "root",
							Kind:             ir.SpanErrorEvent,
							Label:            "Interrupted",
							StartOffsetMs:    iOff,
							EndOffsetMs:      iOff,
							WallStartISO:     ev.TS,
							Outcome:          ir.OutcomeInterrupted,
							TextPreview:      makePreview(ev.Reason, opts, redactCounts),
							StartObserved:    iOff != nil,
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

	// Join sidecar 1: step_events.jsonl (CompactionFired).
	compactionsByRound := make(map[int]bool)
	for _, cm := range compactions {
		compactionsByRound[cm.RoundIndex] = true
	}
	parseStepEvents(filepath.Join(sessionDir, "step_events.jsonl"), originTime, hasOrigin, turnToRound, turnSpanIDByRound, len(rounds), &spans, &compactions, compactionsByRound, &compactionSeq, nextSpanID, &integrityIssues)

	// Join sidecar 2: conversation_log.jsonl (CSL snapshot with seq > 0).
	parseCSL(filepath.Join(sessionDir, "conversation_log.jsonl"), turnToRound, turnSpanIDByRound, len(rounds), &spans, &compactions, compactionsByRound, &compactionSeq, nextSpanID, &integrityIssues)

	// Keep compaction markers in chronological round order.
	sort.SliceStable(compactions, func(i, j int) bool {
		return compactions[i].RoundIndex < compactions[j].RoundIndex
	})

	// Join any remaining explain_analyze events whose turn wasn't present in the journal.
	if len(eaRoundsByTurn) > 0 {
		var turnKeys []int
		for k := range eaRoundsByTurn {
			turnKeys = append(turnKeys, k)
		}
		sort.Ints(turnKeys)
		for _, k := range turnKeys {
			for _, ea := range eaRoundsByTurn[k] {
				hasPerRound = true
				appendExplainAnalyzeRound(ea, originTime, hasOrigin, "", &rounds, &spans, &models, nextSpanID, &pendingOutB)
			}
		}
	}

	// Backfill compaction before/after/drop metrics and link rounds -> CompactionMarkerID.
	for i := range compactions {
		cm := &compactions[i]
		if cm.RoundIndex >= 0 && cm.RoundIndex < len(rounds) {
			if rounds[cm.RoundIndex].CompactionMarkerID == "" {
				rounds[cm.RoundIndex].CompactionMarkerID = cm.ID
			}
			if cm.BeforeTokens == nil && cm.RoundIndex > 0 && rounds[cm.RoundIndex-1].ContextOccupancyTokens != nil {
				cm.BeforeTokens = copyInt64Ptr(rounds[cm.RoundIndex-1].ContextOccupancyTokens)
			} else if cm.BeforeTokens == nil && rounds[cm.RoundIndex].ContextOccupancyTokens != nil {
				cm.BeforeTokens = copyInt64Ptr(rounds[cm.RoundIndex].ContextOccupancyTokens)
			}
			if cm.AfterTokens == nil && cm.RoundIndex+1 < len(rounds) && rounds[cm.RoundIndex+1].ContextOccupancyTokens != nil {
				cm.AfterTokens = copyInt64Ptr(rounds[cm.RoundIndex+1].ContextOccupancyTokens)
			}
		}
		if cm.BeforeTokens != nil && cm.AfterTokens != nil && *cm.BeforeTokens > 0 {
			drop := *cm.BeforeTokens - *cm.AfterTokens
			if cm.DropTokens == nil {
				cm.DropTokens = &drop
			}
			if cm.DropRatio == nil {
				ratio := float64(drop) / float64(*cm.BeforeTokens)
				cm.DropRatio = &ratio
			}
		}
	}

	// Coverage gaps.
	if !hasPerRound {
		addGap(&gaps, seenGaps, ir.GapPerRoundSplitUnreported, ir.GapScopeSession, "", "Astra turn-only journal has no llm_round or explain_analyze per-round split")
	}
	addGap(&gaps, seenGaps, ir.GapThinkingTokensUnreported, ir.GapScopeSession, "", "Astra journal does not report a separate reasoning_tokens lane")
	if sawPartialUsage {
		addGap(&gaps, seenGaps, ir.GapCacheWriteLaneUnreported, ir.GapScopeSession, "", "Provider omitted fresh input and/or cache_creation token lanes on turn records")
	}
	if !sawTTFT && len(rounds) > 0 {
		addGap(&gaps, seenGaps, ir.GapFirstTokenLatencyUnmeasured, ir.GapScopeSession, "", "ttft_ms absent on Astra turn events")
	}
	if !hasOrigin {
		addGap(&gaps, seenGaps, ir.GapWallClockMissing, ir.GapScopeSession, "", "No parseable RFC3339 timestamps found in Astra journal")
	}

	// Finalize session summary metadata.
	mtime := fi.ModTime().UTC()
	startedISO := summary.StartedAtISO
	updatedISO := summary.UpdatedAtISO
	var wallDur *int64
	if hasOrigin {
		startedISO = originTime.Format(time.RFC3339Nano)
		if hasLastTime {
			updatedISO = lastTime.Format(time.RFC3339Nano)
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
	clockDomains := []ir.ClockDomain{
		{
			ClockDomainID: "root",
			Kind:          ir.ClockDomainRoot,
			Label:         "main",
			OriginWallISO: startedISO,
			ExtentMs:      extentMs,
		},
	}

	integrity := ir.IntegrityConsistent
	if len(integrityIssues) > 0 {
		integrity = ir.IntegrityDegraded
	}
	var outRedactCounts map[string]int
	if len(redactCounts) > 0 {
		outRedactCounts = redactCounts
	}

	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              sessID,
			Agent:           ir.AgentAstra,
			NativeSessionID: nativeID,
			Title:           title,
			CWD:             cwd,
			Models:          models,
			SourcePath:      journalPath,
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
		IRVersion:          ir.IRVersion,
		ClockDomains:       clockDomains,
		Rounds:             rounds,
		Spans:              spans,
		Compactions:        compactions,
		CoverageGaps:       gaps,
		IntegrityIssues:    integrityIssues,
		SubagentSessionIDs: subagentIDs,
		Redacted:           opts.Redact,
		RedactionCounts:    outRedactCounts,
	}
	return sess, nil
}

func buildAstraUsage(freshIn, cacheRead, cacheCreate, outTok, estOccupancy *int64) (ir.TokenLanes, *int64, ir.ContextOccupancyBasis, bool) {
	for _, p := range []*int64{freshIn, cacheRead, cacheCreate, outTok} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, true
		}
	}

	lanes := ir.TokenLanes{
		FreshInputTokens:    copyInt64Ptr(freshIn),
		CacheReadTokens:     copyInt64Ptr(cacheRead),
		CacheCreationTokens: copyInt64Ptr(cacheCreate),
		OutputTokens:        copyInt64Ptr(outTok),
		ReasoningTokens:     nil,
	}

	switch {
	case freshIn != nil && cacheCreate != nil && outTok != nil:
		lanes.Basis = ir.UsageProviderExact
		occ := *freshIn + *cacheCreate
		if cacheRead != nil {
			occ += *cacheRead
		}
		return lanes, &occ, ir.OccupancyProviderMeasured, false

	case freshIn != nil || cacheRead != nil || cacheCreate != nil || outTok != nil:
		// Kimi quirk: tokens_in and cache_creation_tokens are absent -> MUST remain nil,
		// Basis = UsageProviderPartial, and ContextOccupancyTokens falls back to runtime estimate.
		lanes.Basis = ir.UsageProviderPartial
		if estOccupancy != nil && *estOccupancy > 0 {
			v := *estOccupancy
			return lanes, &v, ir.OccupancyRuntimeEstimated, false
		}
		return lanes, nil, ir.OccupancyUnavailable, false

	default:
		lanes.Basis = ir.UsageUnavailable
		if estOccupancy != nil && *estOccupancy > 0 {
			v := *estOccupancy
			return lanes, &v, ir.OccupancyRuntimeEstimated, false
		}
		return lanes, nil, ir.OccupancyUnavailable, false
	}
}

func parseStepEvents(
	path string,
	originTime time.Time,
	hasOrigin bool,
	turnToRound map[int]int,
	turnSpanIDByRound map[int]string,
	roundCount int,
	spans *[]ir.TraceSpan,
	compactions *[]ir.CompactionMarker,
	compactionsByRound map[int]bool,
	compactionSeq *int,
	nextSpanID func(string) string,
	integrityIssues *[]ir.IntegrityIssue,
) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 32*1024)
	var byteOffset int64
	lineNum := 0

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineNum++
			rawLen := int64(len(lineBytes))
			trimmed := bytes.TrimRight(lineBytes, "\r\n")
			ref := &ir.SourceByteRef{
				FilePath:   path,
				LineStart:  lineNum,
				ByteOffset: byteOffset,
				ByteLength: int64(len(trimmed)),
			}
			byteOffset += rawLen

			if len(bytes.TrimSpace(trimmed)) > 0 {
				var se stepEventLine
				if uErr := json.Unmarshal(trimmed, &se); uErr != nil {
					*integrityIssues = append(*integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityMalformedLine,
						Detail: fmt.Sprintf("step_events line %d: %v", lineNum, uErr),
					})
				} else {
					et := se.Payload.EventType
					if et == "" {
						et = se.EventType
					}
					if et == "CompactionFired" {
						rIdx := 0
						if tc := se.Payload.Payload.TraceContext; tc != nil {
							if mapped, ok := turnToRound[tc.VisibleTurn]; ok {
								rIdx = mapped
							} else if tc.RoundIndex >= 0 && tc.RoundIndex < roundCount {
								rIdx = tc.RoundIndex
							} else if roundCount > 0 {
								rIdx = roundCount - 1
							}
						} else if roundCount > 0 {
							rIdx = roundCount - 1
						}
						*compactionSeq++
						cSpanID := nextSpanID("compact")
						cID := fmt.Sprintf("astra-comp-%d", *compactionSeq)

						var off *int64
						wallISO := ""
						if t, ok := parseEpochTime(se.Payload.CreatedAt); ok {
							wallISO = t.Format(time.RFC3339)
							if hasOrigin {
								v := t.Sub(originTime).Milliseconds()
								if v >= 0 {
									off = &v
								}
							}
						}
						reason := se.Payload.Payload.Kind
						if reason == "" {
							reason = "CompactionFired"
						}
						insertSpanChronologicallyByRound(spans, ir.TraceSpan{
							SpanID:           cSpanID,
							ParentSpanID:     turnSpanIDByRound[rIdx],
							ClockDomainID:    "root",
							Kind:             ir.SpanCompaction,
							Label:            "CompactionFired (" + reason + ")",
							RoundIndex:       ir.IntPtr(rIdx),
							StartOffsetMs:    off,
							EndOffsetMs:      off,
							WallStartISO:     wallISO,
							Outcome:          ir.OutcomeSucceeded,
							StartObserved:    off != nil,
							TerminalObserved: true,
							SourceRef:        ref,
						})
						*compactions = append(*compactions, ir.CompactionMarker{
							ID:            cID,
							RoundIndex:    rIdx,
							ClockDomainID: "root",
							SpanID:        cSpanID,
							Source:        ir.CompactionNative,
							Confidence:    ir.ConfidenceExact,
							BeforeTokens:  copyInt64Ptr(se.Payload.Payload.BeforeTokens),
							AfterTokens:   copyInt64Ptr(se.Payload.Payload.AfterTokens),
							DropTokens:    copyInt64Ptr(se.Payload.Payload.TokensSaved),
							TriggerReason: reason,
						})
						compactionsByRound[rIdx] = true
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}
}

func parseCSL(
	path string,
	turnToRound map[int]int,
	turnSpanIDByRound map[int]string,
	roundCount int,
	spans *[]ir.TraceSpan,
	compactions *[]ir.CompactionMarker,
	compactionsByRound map[int]bool,
	compactionSeq *int,
	nextSpanID func(string) string,
	integrityIssues *[]ir.IntegrityIssue,
) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 32*1024)
	var byteOffset int64
	lineNum := 0

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineNum++
			rawLen := int64(len(lineBytes))
			trimmed := bytes.TrimRight(lineBytes, "\r\n")
			ref := &ir.SourceByteRef{
				FilePath:   path,
				LineStart:  lineNum,
				ByteOffset: byteOffset,
				ByteLength: int64(len(trimmed)),
			}
			byteOffset += rawLen

			if len(bytes.TrimSpace(trimmed)) > 0 {
				var csl cslLine
				if uErr := json.Unmarshal(trimmed, &csl); uErr != nil {
					*integrityIssues = append(*integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityMalformedLine,
						Detail: fmt.Sprintf("conversation_log line %d: %v", lineNum, uErr),
					})
				} else if csl.Type == "snapshot" && csl.Seq > 0 {
					rIdx := 0
					if mapped, ok := turnToRound[csl.Turn]; ok {
						rIdx = mapped
					} else if roundCount > 0 {
						rIdx = roundCount - 1
					}
					if compactionsByRound[rIdx] {
						continue
					}
					*compactionSeq++
					cSpanID := nextSpanID("compact")
					cID := fmt.Sprintf("astra-comp-%d", *compactionSeq)
					insertSpanChronologicallyByRound(spans, ir.TraceSpan{
						SpanID:           cSpanID,
						ParentSpanID:     turnSpanIDByRound[rIdx],
						ClockDomainID:    "root",
						Kind:             ir.SpanCompaction,
						Label:            fmt.Sprintf("CSL Snapshot Fold (seq=%d)", csl.Seq),
						RoundIndex:       ir.IntPtr(rIdx),
						Outcome:          ir.OutcomeSucceeded,
						StartObserved:    false,
						TerminalObserved: true,
						SourceRef:        ref,
					})
					*compactions = append(*compactions, ir.CompactionMarker{
						ID:            cID,
						RoundIndex:    rIdx,
						ClockDomainID: "root",
						SpanID:        cSpanID,
						Source:        ir.CompactionNative,
						Confidence:    ir.ConfidenceHigh,
						TriggerReason: "csl_snapshot_fold",
					})
					compactionsByRound[rIdx] = true
				}
			}
		}
		if readErr != nil {
			break
		}
	}
}

type loadedExplainEvent struct {
	ev       explainAnalyzeEvent
	filePath string
	fileSize int64
}

func loadExplainAnalyzeByTurn(dir string) map[int][]loadedExplainEvent {
	out := make(map[int][]loadedExplainEvent)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	var jsonFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			jsonFiles = append(jsonFiles, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(jsonFiles)

	for _, path := range jsonFiles {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, 8*1024*1024))
		_ = f.Close()
		if readErr != nil || len(data) == 0 {
			continue
		}
		var art explainAnalyzeArtifact
		if err := json.Unmarshal(data, &art); err != nil {
			var list []explainAnalyzeEvent
			if err2 := json.Unmarshal(data, &list); err2 == nil {
				art.Events = list
			} else {
				continue
			}
		}
		for _, ev := range art.Events {
			kind := strings.ToLower(ev.Kind)
			if kind == "" {
				kind = strings.ToLower(ev.EventType)
			}
			if kind != "llm_round" && kind != "model_round" && kind != "provider_request" {
				continue
			}
			out[ev.Turn] = append(out[ev.Turn], loadedExplainEvent{
				ev:       ev,
				filePath: path,
				fileSize: int64(len(data)),
			})
		}
	}
	return out
}

func appendExplainAnalyzeRound(
	loaded loadedExplainEvent,
	originTime time.Time,
	hasOrigin bool,
	parentSpanID string,
	rounds *[]ir.TraceRound,
	spans *[]ir.TraceSpan,
	models *[]string,
	nextSpanID func(string) string,
	pendingOutB *int64,
) {
	ev := loaded.ev
	if ev.Model != "" {
		*models = appendUniqueString(*models, ev.Model)
	}
	lanes := ir.TokenLanes{Basis: ir.UsageUnavailable}
	var occ *int64
	occBasis := ir.OccupancyUnavailable
	if tu := ev.TokenUsage; tu != nil {
		basis := ir.UsageProviderPartial
		switch strings.ToLower(tu.Basis) {
		case "provider_exact":
			basis = ir.UsageProviderExact
		case "runtime_estimated":
			basis = ir.UsageRuntimeEstimated
		case "unavailable":
			basis = ir.UsageUnavailable
		}
		lanes = ir.TokenLanes{
			Basis:               basis,
			FreshInputTokens:    copyInt64Ptr(tu.FreshInputTokens),
			CacheReadTokens:     copyInt64Ptr(tu.CacheReadTokens),
			CacheCreationTokens: copyInt64Ptr(tu.CacheCreationTokens),
			OutputTokens:        copyInt64Ptr(tu.OutputTokens),
			MeasuredInputTokens: copyInt64Ptr(tu.MeasuredInputTokens),
		}
		if basis == ir.UsageProviderExact && tu.FreshInputTokens != nil {
			v := *tu.FreshInputTokens
			if tu.CacheReadTokens != nil {
				v += *tu.CacheReadTokens
			}
			if tu.CacheCreationTokens != nil {
				v += *tu.CacheCreationTokens
			}
			occ = &v
			occBasis = ir.OccupancyProviderMeasured
		} else if tu.MeasuredInputTokens != nil {
			v := *tu.MeasuredInputTokens
			occ = &v
			occBasis = ir.OccupancyProviderMeasured
		}
	}
	var startOff *int64
	if t, ok := parseTimestamp(ev.TS); ok && hasOrigin {
		v := t.Sub(originTime).Milliseconds()
		if v >= 0 {
			startOff = &v
		}
	}
	rIdx := len(*rounds)
	rSpanID := nextSpanID("ea-round")
	label := fmt.Sprintf("Explain Round %d", rIdx+1)
	if ev.Model != "" {
		label = fmt.Sprintf("Explain Round %d (%s)", rIdx+1, ev.Model)
	}
	*spans = append(*spans, ir.TraceSpan{
		SpanID:           rSpanID,
		ParentSpanID:     parentSpanID,
		ClockDomainID:    "root",
		Kind:             ir.SpanModelRound,
		Label:            label,
		RoundIndex:       ir.IntPtr(rIdx),
		StartOffsetMs:    startOff,
		DurationMs:       copyInt64Ptr(ev.DurationMs),
		WallStartISO:     ev.TS,
		Outcome:          ir.OutcomeSucceeded,
		Usage:            &lanes,
		StartObserved:    startOff != nil,
		TerminalObserved: true,
		SourceRef: &ir.SourceByteRef{
			FilePath:   loaded.filePath,
			LineStart:  1,
			ByteOffset: 0,
			ByteLength: loaded.fileSize,
		},
	})
	*rounds = append(*rounds, ir.TraceRound{
		RoundIndex:               rIdx,
		TurnID:                   turnIDStr(ev.Turn),
		ClockDomainID:            "root",
		SpanID:                   rSpanID,
		Model:                    ev.Model,
		StartOffsetMs:            startOff,
		DurationMs:               copyInt64Ptr(ev.DurationMs),
		WallStartISO:             ev.TS,
		Usage:                    lanes,
		ContextOccupancyTokens:   occ,
		ContextOccupancyBasis:    occBasis,
		PrecedingToolOutputBytes: *pendingOutB,
	})
	*pendingOutB = 0
}

func insertSpanChronologicallyByRound(spans *[]ir.TraceSpan, span ir.TraceSpan) {
	s := *spans
	if span.RoundIndex == nil {
		*spans = append(s, span)
		return
	}
	targetRound := *span.RoundIndex
	insertAt := len(s)
	for i := range s {
		if s[i].RoundIndex != nil && *s[i].RoundIndex > targetRound {
			insertAt = i
			break
		}
	}
	s = append(s, ir.TraceSpan{})
	copy(s[insertAt+1:], s[insertAt:])
	s[insertAt] = span
	*spans = s
}

func firstPtr(a, b *int64) *int64 {
	if a != nil {
		return a
	}
	return b
}

func copyInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func turnIDStr(turn int) string {
	if turn <= 0 {
		return ""
	}
	return "turn-" + strconv.Itoa(turn)
}
