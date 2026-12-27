// Package codex implements the strictly read-only Agent X-Ray adapter for Codex CLI.
package codex

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

// Adapter discovers and parses Codex CLI rollouts (.jsonl and .jsonl.zst) and read-only SQLite metadata.
type Adapter struct{}

// New returns a new read-only Codex CLI adapter.
func New() adapters.Adapter {
	return &Adapter{}
}

// Kind returns ir.AgentCodex.
func (a *Adapter) Kind() ir.AgentKind {
	return ir.AgentCodex
}

// DefaultRoots returns the default Codex CLI root directory under homeDir.
func (a *Adapter) DefaultRoots(homeDir string) []string {
	if strings.TrimSpace(homeDir) == "" {
		return nil
	}
	return []string{filepath.Join(homeDir, ".codex")}
}

var rolloutUUIDRe = regexp.MustCompile(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl(?:\.zst)?$`)

func extractThreadIDFromFilename(path string) string {
	base := filepath.Base(path)
	if m := rolloutUUIDRe.FindStringSubmatch(base); len(m) == 2 {
		return m[1]
	}
	stem := strings.TrimSuffix(base, ".zst")
	stem = strings.TrimSuffix(stem, ".jsonl")
	return stem
}

type subagentSource struct {
	Subagent *struct {
		ThreadSpawn *struct {
			ParentThreadID string `json:"parent_thread_id"`
			Depth          int    `json:"depth"`
			AgentPath      string `json:"agent_path"`
			AgentNickname  string `json:"agent_nickname"`
			AgentRole      string `json:"agent_role"`
		} `json:"thread_spawn"`
	} `json:"subagent"`
}

func parseParentFromSourceRaw(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	// If it's a JSON string (e.g. from SQLite TEXT column), unquote once if it contains JSON object.
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err == nil {
			str = strings.TrimSpace(str)
			if strings.HasPrefix(str, "{") {
				trimmed = []byte(str)
			} else {
				return ""
			}
		}
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var src subagentSource
	if err := json.Unmarshal(trimmed, &src); err == nil && src.Subagent != nil && src.Subagent.ThreadSpawn != nil {
		return strings.TrimSpace(src.Subagent.ThreadSpawn.ParentThreadID)
	}
	return ""
}

// Discover reads <root>/state_5.sqlite (strictly read-only) when present and walks
// <root>/sessions/**/*.jsonl (and *.jsonl.zst when opts.IncludeZst), cleanly deduplicating
// by thread ID and rollout path. Falls back seamlessly to filesystem scan if SQLite is absent or corrupt.
func (a *Adapter) Discover(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
	byThreadID := make(map[string]ir.TraceSessionSummary)
	seenPaths := make(map[string]struct{})

	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if isCodexRolloutPath(root, opts.IncludeZst) {
				if sum, ok := a.discoverFile(root, info, opts); ok {
					byThreadID[sum.NativeSessionID] = sum
					seenPaths[filepath.Clean(root)] = struct{}{}
				}
			}
			continue
		}

		// Step 1: Fast read-only query on state_5.sqlite if available.
		dbPath := filepath.Join(root, "state_5.sqlite")
		a.discoverFromSQLite(root, dbPath, opts, byThreadID, seenPaths)

		// Step 2: Filesystem scan of sessions/ (and archived_sessions/), or root itself if flat.
		var scanDirs []string
		sessionsDir := filepath.Join(root, "sessions")
		if fi, err := os.Stat(sessionsDir); err == nil && fi.IsDir() {
			scanDirs = append(scanDirs, sessionsDir)
		}
		archivedDir := filepath.Join(root, "archived_sessions")
		if fi, err := os.Stat(archivedDir); err == nil && fi.IsDir() {
			scanDirs = append(scanDirs, archivedDir)
		}
		if len(scanDirs) == 0 {
			scanDirs = append(scanDirs, root)
		}

		for _, dir := range scanDirs {
			_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return nil
				}
				if !isCodexRolloutPath(path, opts.IncludeZst) {
					return nil
				}
				clean := filepath.Clean(path)
				if _, dup := seenPaths[clean]; dup {
					return nil
				}
				fi, err := d.Info()
				if err != nil {
					return nil
				}
				if sum, ok := a.discoverFile(clean, fi, opts); ok {
					seenPaths[clean] = struct{}{}
					if existing, exists := byThreadID[sum.NativeSessionID]; exists {
						// Prefer existing SQLite-enriched metadata unless missing.
						if existing.Title == "" {
							existing.Title = sum.Title
						}
						if existing.CWD == "" {
							existing.CWD = sum.CWD
						}
						if len(existing.Models) == 0 {
							existing.Models = sum.Models
						}
						if existing.ParentSessionID == "" {
							existing.ParentSessionID = sum.ParentSessionID
						}
						byThreadID[sum.NativeSessionID] = existing
					} else {
						byThreadID[sum.NativeSessionID] = sum
					}
				}
				return nil
			})
		}
	}

	summaries := make([]ir.TraceSessionSummary, 0, len(byThreadID))
	for _, s := range byThreadID {
		summaries = append(summaries, s)
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].SourceMtimeUnix != summaries[j].SourceMtimeUnix {
			return summaries[i].SourceMtimeUnix > summaries[j].SourceMtimeUnix
		}
		return summaries[i].ID < summaries[j].ID
	})
	return summaries, nil
}

func isCodexRolloutPath(path string, includeZst bool) bool {
	base := filepath.Base(path)
	if base == "history.jsonl" || base == "session_index.jsonl" {
		return false
	}
	if strings.HasSuffix(base, ".jsonl") {
		return true
	}
	if includeZst && strings.HasSuffix(base, ".jsonl.zst") {
		return true
	}
	return false
}

func (a *Adapter) discoverFromSQLite(
	root, dbPath string,
	opts adapters.ParseOptions,
	byThreadID map[string]ir.TraceSessionSummary,
	seenPaths map[string]struct{},
) {
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return
	}
	defer db.Close()

	// Optional thread_spawn_edges table.
	childToParent := make(map[string]string)
	if edgeCols, err := sqliteTableColumns(db, "thread_spawn_edges"); err == nil && edgeCols["parent_thread_id"] && edgeCols["child_thread_id"] {
		if rows, err := db.Query("SELECT parent_thread_id, child_thread_id FROM thread_spawn_edges"); err == nil {
			for rows.Next() {
				var parentID, childID sql.NullString
				if rows.Scan(&parentID, &childID) == nil && parentID.String != "" && childID.String != "" {
					childToParent[childID.String] = parentID.String
				}
			}
			_ = rows.Close()
		}
	}

	cols, err := sqliteTableColumns(db, "threads")
	if err != nil || !cols["id"] || !cols["rollout_path"] {
		return
	}

	selCol := func(name, fallback string) string {
		if cols[name] {
			return name
		}
		return fallback
	}
	selSubstr := func(name string) string {
		if cols[name] {
			return "substr(" + name + ", 1, 512)"
		}
		return "''"
	}
	query := fmt.Sprintf(
		"SELECT id, rollout_path, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM threads",
		selCol("created_at", "0"),
		selCol("updated_at", "0"),
		selCol("created_at_ms", "0"),
		selCol("updated_at_ms", "0"),
		selCol("source", "''"),
		selCol("model", "''"),
		selCol("cwd", "''"),
		selSubstr("title"),
		selSubstr("first_user_message"),
		selCol("attached_thread_parent_id", "''"),
	)

	rows, err := db.Query(query)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id, rolloutPath                     sql.NullString
			createdAt, updatedAt                sql.NullInt64
			createdAtMs, updatedAtMs            sql.NullInt64
			source, model, cwd, title, firstMsg sql.NullString
			attachedParent                      sql.NullString
		)
		if err := rows.Scan(&id, &rolloutPath, &createdAt, &updatedAt, &createdAtMs, &updatedAtMs, &source, &model, &cwd, &title, &firstMsg, &attachedParent); err != nil {
			continue
		}
		tid := strings.TrimSpace(id.String)
		rp := strings.TrimSpace(rolloutPath.String)
		if tid == "" || rp == "" {
			continue
		}
		if !filepath.IsAbs(rp) {
			rp = filepath.Join(root, rp)
		}
		rp = filepath.Clean(rp)

		fi, statErr := os.Stat(rp)
		if statErr != nil {
			// Check if rollout was compressed to .zst after SQLite row was written.
			if opts.IncludeZst && strings.HasSuffix(rp, ".jsonl") {
				if fiZ, zErr := os.Stat(rp + ".zst"); zErr == nil {
					rp = rp + ".zst"
					fi = fiZ
					statErr = nil
				}
			}
		}
		if statErr != nil || fi.IsDir() {
			continue
		}
		if strings.HasSuffix(rp, ".jsonl.zst") && !opts.IncludeZst {
			continue
		}

		format := ir.FormatJSONL
		if strings.HasSuffix(rp, ".jsonl.zst") {
			format = ir.FormatJSONLZst
		}

		titleText := makeTitle(title.String, opts, nil)
		if titleText == "" {
			titleText = makeTitle(firstMsg.String, opts, nil)
		}

		var models []string
		if m := strings.TrimSpace(model.String); m != "" {
			models = append(models, m)
		}

		tStart, okStart := parseEpochMsOrSec(createdAtMs.Int64, createdAt.Int64)
		tEnd, okEnd := parseEpochMsOrSec(updatedAtMs.Int64, updatedAt.Int64)
		mtime := fi.ModTime().UTC()
		if !okEnd {
			tEnd = mtime
			okEnd = true
		}
		if !okStart {
			tStart = mtime
			okStart = true
		}
		var wallDur *int64
		if okStart && okEnd && !tEnd.Before(tStart) {
			d := tEnd.Sub(tStart).Milliseconds()
			wallDur = &d
		}

		parentNative := childToParent[tid]
		if parentNative == "" && strings.TrimSpace(source.String) != "" {
			parentNative = parseParentFromSourceRaw([]byte(source.String))
		}
		if parentNative == "" {
			parentNative = strings.TrimSpace(attachedParent.String)
		}
		parentID := ""
		if parentNative != "" {
			parentID = "codex:" + parentNative
		}

		seenPaths[rp] = struct{}{}
		byThreadID[tid] = ir.TraceSessionSummary{
			ID:              "codex:" + tid,
			Agent:           ir.AgentCodex,
			NativeSessionID: tid,
			Title:           titleText,
			CWD:             canonicalizePath(cwd.String, ""),
			Models:          models,
			SourcePath:      rp,
			SourceFormat:    format,
			SourceSizeBytes: fi.Size(),
			SourceMtimeUnix: mtime.Unix(),
			StartedAtISO:    tStart.Format(time.RFC3339Nano),
			UpdatedAtISO:    tEnd.Format(time.RFC3339Nano),
			WallDurationMs:  wallDur,
			IsLiveCandidate: time.Since(mtime) < 5*time.Minute,
			Integrity:       ir.IntegrityUnknown,
			HeadlineHealth:  ir.HealthUnknown,
			ParentSessionID: parentID,
		}
	}
}

func openRolloutStream(path string) (io.Reader, func(), ir.SourceFormat, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, ir.FormatJSONL, err
	}
	if strings.HasSuffix(path, ".zst") {
		dec, err := zstd.NewReader(f)
		if err != nil {
			_ = f.Close()
			return nil, nil, ir.FormatJSONLZst, err
		}
		return dec, func() {
			dec.Close()
			_ = f.Close()
		}, ir.FormatJSONLZst, nil
	}
	return f, func() { _ = f.Close() }, ir.FormatJSONL, nil
}

type rolloutHeaderEnvelope struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

func (a *Adapter) discoverFile(path string, fi os.FileInfo, opts adapters.ParseOptions) (ir.TraceSessionSummary, bool) {
	stream, cleanup, format, err := openRolloutStream(path)
	if err != nil {
		return ir.TraceSessionSummary{}, false
	}
	defer cleanup()

	nativeID := extractThreadIDFromFilename(path)
	var cwd, startedISO, updatedISO, lastHeaderTS, title, parentNative string
	var models []string
	reachedEOF := false

	reader := bufio.NewReaderSize(stream, 32*1024)
	const maxLines = 96
	var scanBytes int64
	const maxScanBytes = 512 * 1024

	for i := 0; i < maxLines && scanBytes < maxScanBytes; i++ {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			scanBytes += int64(len(line))
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var env rolloutHeaderEnvelope
				if json.Unmarshal(trimmed, &env) == nil {
					if env.Timestamp != "" {
						if startedISO == "" {
							startedISO = env.Timestamp
						}
						lastHeaderTS = env.Timestamp
					}
					switch env.Type {
					case "session_meta":
						var sm struct {
							ID        string          `json:"id"`
							SessionID string          `json:"session_id"`
							CWD       string          `json:"cwd"`
							Timestamp string          `json:"timestamp"`
							Source    json.RawMessage `json:"source"`
						}
						if json.Unmarshal(env.Payload, &sm) == nil {
							if sm.ID != "" {
								nativeID = sm.ID
							} else if sm.SessionID != "" {
								nativeID = sm.SessionID
							}
							if sm.CWD != "" {
								cwd = canonicalizePath(sm.CWD, "")
							}
							if sm.Timestamp != "" && startedISO == "" {
								startedISO = sm.Timestamp
							}
							if p := parseParentFromSourceRaw(sm.Source); p != "" {
								parentNative = p
							}
						}
					case "turn_context":
						var tc struct {
							Model string `json:"model"`
							CWD   string `json:"cwd"`
						}
						if json.Unmarshal(env.Payload, &tc) == nil {
							if tc.Model != "" {
								models = appendUniqueString(models, tc.Model)
							}
							if cwd == "" && tc.CWD != "" {
								cwd = canonicalizePath(tc.CWD, "")
							}
						}
					case "token_usage_record":
						var tur struct {
							Model string `json:"model"`
						}
						if json.Unmarshal(env.Payload, &tur) == nil && tur.Model != "" {
							models = appendUniqueString(models, tur.Model)
						}
					case "response_item":
						if title == "" {
							var ri struct {
								Type    string `json:"type"`
								Role    string `json:"role"`
								Content []struct {
									Text string `json:"text"`
								} `json:"content"`
							}
							if json.Unmarshal(env.Payload, &ri) == nil && ri.Type == "message" && ri.Role == "user" {
								var sb strings.Builder
								for _, c := range ri.Content {
									sb.WriteString(c.Text)
								}
								if cleaned := makeTitle(sb.String(), opts, nil); cleaned != "" {
									title = cleaned
								}
							}
						}
					case "event_msg":
						var em struct {
							Type    string `json:"type"`
							Message string `json:"message"`
							Item    *struct {
								Type    string `json:"type"`
								Content []struct {
									Text string `json:"text"`
								} `json:"content"`
							} `json:"item"`
						}
						if json.Unmarshal(env.Payload, &em) == nil && title == "" {
							if em.Type == "item_completed" && em.Item != nil && strings.EqualFold(em.Item.Type, "UserMessage") {
								var sb strings.Builder
								for _, c := range em.Item.Content {
									sb.WriteString(c.Text)
								}
								if cleaned := makeTitle(sb.String(), opts, nil); cleaned != "" {
									title = cleaned
								}
							} else if em.Type == "user_message" && strings.TrimSpace(em.Message) != "" {
								if cleaned := makeTitle(em.Message, opts, nil); cleaned != "" {
									title = cleaned
								}
							}
						}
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

	mtime := fi.ModTime().UTC()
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
	if parentNative != "" {
		parentID = "codex:" + parentNative
	}
	return ir.TraceSessionSummary{
		ID:              "codex:" + nativeID,
		Agent:           ir.AgentCodex,
		NativeSessionID: nativeID,
		Title:           title,
		CWD:             cwd,
		Models:          models,
		SourcePath:      path,
		SourceFormat:    format,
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

// --- Full Parse types ---

type rawCodexUsage struct {
	InputTokens           *int64 `json:"input_tokens"`
	CachedInputTokens     *int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens *int64 `json:"cache_write_input_tokens"`
	OutputTokens          *int64 `json:"output_tokens"`
	ReasoningOutputTokens *int64 `json:"reasoning_output_tokens"`
	TotalTokens           *int64 `json:"total_tokens"`
}

type usageSig struct {
	valid  bool
	in     int64
	cached int64
	out    int64
	reason int64
	total  int64
}

func makeUsageSig(u *rawCodexUsage) usageSig {
	if u == nil {
		return usageSig{}
	}
	val := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	return usageSig{
		valid:  true,
		in:     val(u.InputTokens),
		cached: val(u.CachedInputTokens),
		out:    val(u.OutputTokens),
		reason: val(u.ReasoningOutputTokens),
		total:  val(u.TotalTokens),
	}
}

// normalizeCodexInclusive converts Codex inclusive token counters into strictly disjoint IR TokenLanes.
// Invariant: cached_input_tokens <= input_tokens, reasoning_output_tokens <= output_tokens, all >= 0.
// On violation, returns conflicted=true with all lanes cleared to nil.
func normalizeCodexInclusive(u *rawCodexUsage) (ir.TokenLanes, *int64, ir.ContextOccupancyBasis, bool) {
	if u == nil {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, false
	}
	for _, p := range []*int64{u.InputTokens, u.CachedInputTokens, u.CacheWriteInputTokens, u.OutputTokens, u.ReasoningOutputTokens, u.TotalTokens} {
		if p != nil && *p < 0 {
			return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, true
		}
	}
	if u.InputTokens != nil && u.CachedInputTokens != nil && *u.CachedInputTokens > *u.InputTokens {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, true
	}
	if u.OutputTokens != nil && u.ReasoningOutputTokens != nil && *u.ReasoningOutputTokens > *u.OutputTokens {
		return ir.TokenLanes{Basis: ir.UsageUnavailable}, nil, ir.OccupancyUnavailable, true
	}

	var freshIn, cacheRead, cacheCreate, visOut, reasoning *int64
	if u.InputTokens != nil {
		if u.CachedInputTokens != nil {
			f := *u.InputTokens - *u.CachedInputTokens
			freshIn = &f
			cacheRead = copyInt64Ptr(u.CachedInputTokens)
		} else {
			// Cannot safely separate fresh vs cached if cached is unreported.
			freshIn = nil
		}
	} else if u.CachedInputTokens != nil {
		cacheRead = copyInt64Ptr(u.CachedInputTokens)
	}

	cacheCreate = copyInt64Ptr(u.CacheWriteInputTokens)

	if u.OutputTokens != nil {
		if u.ReasoningOutputTokens != nil {
			o := *u.OutputTokens - *u.ReasoningOutputTokens
			visOut = &o
			reasoning = copyInt64Ptr(u.ReasoningOutputTokens)
		} else {
			visOut = copyInt64Ptr(u.OutputTokens)
		}
	} else if u.ReasoningOutputTokens != nil {
		reasoning = copyInt64Ptr(u.ReasoningOutputTokens)
	}

	basis := ir.UsageUnavailable
	switch {
	case freshIn != nil && cacheRead != nil && visOut != nil:
		if cacheCreate != nil {
			basis = ir.UsageProviderExact
		} else {
			basis = ir.UsageProviderPartial
		}
	case freshIn != nil || cacheRead != nil || cacheCreate != nil || visOut != nil || reasoning != nil:
		basis = ir.UsageProviderPartial
	}

	var occ *int64
	occBasis := ir.OccupancyUnavailable
	if u.InputTokens != nil {
		occ = copyInt64Ptr(u.InputTokens)
		occBasis = ir.OccupancyProviderMeasured
	}

	return ir.TokenLanes{
		Basis:               basis,
		FreshInputTokens:    freshIn,
		CacheReadTokens:     cacheRead,
		CacheCreationTokens: cacheCreate,
		OutputTokens:        visOut,
		ReasoningTokens:     reasoning,
	}, occ, occBasis, false
}

type codexDuration struct {
	Secs  int64 `json:"secs"`
	Nanos int64 `json:"nanos"`
}

type codexItemCompleted struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	// CommandExecution / commandExecution
	Command         json.RawMessage `json:"command"`
	CWD             string          `json:"cwd"`
	Status          string          `json:"status"`
	ExitCodeSnake   *int            `json:"exit_code"`
	ExitCodeCamel   *int            `json:"exitCode"`
	DurationSnake   *codexDuration  `json:"duration"`
	DurationMsCamel *int64          `json:"durationMs"`
	DurationMsSnake *int64          `json:"duration_ms"`
	AggOutputSnake  string          `json:"aggregated_output"`
	AggOutputCamel  string          `json:"aggregatedOutput"`
	// McpToolCall / mcpToolCall
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Result    json.RawMessage `json:"result"`
	// FileChange / fileChange
	Changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
		Diff string `json:"diff"`
	} `json:"changes"`
	// CollabAgentToolCall / collabAgentToolCall
	SenderSnake    string   `json:"sender_thread_id"`
	SenderCamel    string   `json:"senderThreadId"`
	ReceiversSnake []string `json:"receiver_thread_ids"`
	ReceiversCamel []string `json:"receiverThreadIds"`
	// SubAgentActivity
	AgentThreadSnake string `json:"agent_thread_id"`
	AgentThreadCamel string `json:"agentThreadId"`
	AgentPathSnake   string `json:"agent_path"`
	AgentPathCamel   string `json:"agentPath"`
	// Reasoning / UserMessage / AgentMessage
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	SummaryText []string `json:"summary_text"`
}

func (it *codexItemCompleted) exitCode() *int {
	if it.ExitCodeSnake != nil {
		return copyIntPtr(it.ExitCodeSnake)
	}
	return copyIntPtr(it.ExitCodeCamel)
}

func (it *codexItemCompleted) aggOutput() string {
	if it.AggOutputSnake != "" {
		return it.AggOutputSnake
	}
	return it.AggOutputCamel
}

func (it *codexItemCompleted) durationMs() *int64 {
	if it.DurationMsCamel != nil {
		return copyInt64Ptr(it.DurationMsCamel)
	}
	if it.DurationMsSnake != nil {
		return copyInt64Ptr(it.DurationMsSnake)
	}
	if it.DurationSnake != nil {
		ms := it.DurationSnake.Secs*1000 + it.DurationSnake.Nanos/1_000_000
		return &ms
	}
	return nil
}

func (it *codexItemCompleted) commandString() string {
	trimmed := bytes.TrimSpace(it.Command)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '[' {
		var parts []string
		if json.Unmarshal(trimmed, &parts) == nil {
			return strings.Join(parts, " ")
		}
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	return string(trimmed)
}

func extractOutputRawText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	}
	if trimmed[0] == '[' {
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(trimmed, &parts) == nil {
			var sb strings.Builder
			for i, p := range parts {
				if i > 0 && p.Text != "" {
					sb.WriteByte('\n')
				}
				sb.WriteString(p.Text)
			}
			if sb.Len() > 0 {
				return sb.String()
			}
		}
	}
	return string(trimmed)
}

type pendingTool struct {
	spanIdx       int
	callID        string
	toolName      string
	category      ir.ToolCategory
	callTime      time.Time
	hasCallTime   bool
	matchedItem   bool
	matchedOutput bool
}

// Parse performs a full streaming read-only parse of a Codex rollout (.jsonl or .jsonl.zst).
func (a *Adapter) Parse(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	rolloutPath := summary.SourcePath
	if strings.TrimSpace(rolloutPath) == "" {
		return nil, fmt.Errorf("codex: empty source path")
	}
	fi, err := os.Stat(rolloutPath)
	if err != nil {
		return nil, fmt.Errorf("codex: stat %q: %w", rolloutPath, err)
	}

	stream, cleanup, format, err := openRolloutStream(rolloutPath)
	if err != nil {
		return nil, fmt.Errorf("codex: open %q: %w", rolloutPath, err)
	}
	defer cleanup()

	nativeID := summary.NativeSessionID
	if nativeID == "" {
		nativeID = extractThreadIDFromFilename(rolloutPath)
	}
	sessID := summary.ID
	if sessID == "" {
		sessID = "codex:" + nativeID
	}

	redactCounts := make(map[string]int)
	cwd := summary.CWD
	title := makeTitle(summary.Title, opts, nil)
	parentSessionID := summary.ParentSessionID
	var models []string
	for _, m := range summary.Models {
		models = appendUniqueString(models, m)
	}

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

		currentTurnSpanIdx   = -1
		currentTurnSpanID    string
		currentTurnID        string
		currentModel         string
		currentContextWindow *int64
		toolCallCount        int
		sawTTFT              bool
		spanSeq              int
		compactionSeq        int

		// Round deduplication across token_usage_record and event_msg:token_count.
		seenResponseIDs      = make(map[string]bool)
		seenThreadTotals     = make(map[usageSig]bool)
		sawTokenUsageRecord  bool
		lastTokenCountTotal  usageSig
		lastRoundRawUsageSig usageSig
		lastCompactionRound  = -1

		// Dual-layer tool pairing.
		pendingByCallID    = make(map[string]*pendingTool)
		pendingToolsOrder  []*pendingTool
		pendingToolOutByte int64
	)

	nextSpanID := func(prefix string) string {
		spanSeq++
		return fmt.Sprintf("codex-%s-%d", prefix, spanSeq)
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

	attachToolToLatestRound := func(spanID string) {
		if len(rounds) > 0 {
			last := &rounds[len(rounds)-1]
			last.ToolCallSpanIDs = append(last.ToolCallSpanIDs, spanID)
		}
	}

	emitRound := func(rawUsage *rawCodexUsage, model string, turnID string, evTime time.Time, evTimeOK bool, tsStr string, ref *ir.SourceByteRef) {
		if model == "" {
			model = currentModel
		} else {
			currentModel = model
			models = appendUniqueString(models, model)
		}
		if turnID == "" {
			turnID = currentTurnID
		}
		lanes, occ, occBasis, conflicted := normalizeCodexInclusive(rawUsage)
		roundIdx := len(rounds)
		rSpanID := nextSpanID("round")
		if conflicted {
			integrityIssues = append(integrityIssues, ir.IntegrityIssue{
				Code:   ir.IntegrityConflictingFact,
				SpanID: rSpanID,
				Detail: fmt.Sprintf("conflicting inclusive token counters at line %d", ref.LineStart),
			})
		}

		startOff := offsetMs(evTime, evTimeOK)
		label := fmt.Sprintf("Round %d", roundIdx+1)
		if model != "" {
			label = fmt.Sprintf("Round %d (%s)", roundIdx+1, model)
		}
		spans = append(spans, ir.TraceSpan{
			SpanID:           rSpanID,
			ParentSpanID:     currentTurnSpanID,
			ClockDomainID:    "root",
			Kind:             ir.SpanModelRound,
			Label:            label,
			RoundIndex:       ir.IntPtr(roundIdx),
			StartOffsetMs:    startOff,
			EndOffsetMs:      startOff,
			DurationMs:       nil,
			WallStartISO:     tsStr,
			Outcome:          ir.OutcomeSucceeded,
			Usage:            &lanes,
			StartObserved:    startOff != nil,
			TerminalObserved: true,
			Conflicted:       conflicted,
			SourceRef:        ref,
		})
		rounds = append(rounds, ir.TraceRound{
			RoundIndex:               roundIdx,
			TurnID:                   turnID,
			ClockDomainID:            "root",
			SpanID:                   rSpanID,
			Model:                    model,
			StartOffsetMs:            startOff,
			DurationMs:               nil,
			WallStartISO:             tsStr,
			Usage:                    lanes,
			ContextOccupancyTokens:   occ,
			ContextOccupancyBasis:    occBasis,
			ContextWindowLimitTokens: copyInt64Ptr(currentContextWindow),
			PrecedingToolOutputBytes: pendingToolOutByte,
		})
		pendingToolOutByte = 0
		lastRoundRawUsageSig = makeUsageSig(rawUsage)
	}

	reader := bufio.NewReaderSize(stream, 128*1024)
	var byteOffset int64
	lineNum := 0

	for {
		lineBytes, readErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			lineNum++
			rawLen := int64(len(lineBytes))
			trimmed := bytes.TrimRight(lineBytes, "\r\n")
			ref := &ir.SourceByteRef{
				FilePath:   rolloutPath,
				LineStart:  lineNum,
				ByteOffset: byteOffset,
				ByteLength: int64(len(trimmed)),
			}
			byteOffset += rawLen

			if len(bytes.TrimSpace(trimmed)) > 0 {
				var env rolloutHeaderEnvelope
				if uErr := json.Unmarshal(trimmed, &env); uErr != nil {
					integrityIssues = append(integrityIssues, ir.IntegrityIssue{
						Code:   ir.IntegrityMalformedLine,
						Detail: fmt.Sprintf("rollout line %d: %v", lineNum, uErr),
					})
				} else {
					evTime, evTimeOK := parseTimestamp(env.Timestamp)
					if evTimeOK {
						recordTime(evTime)
					}

					switch env.Type {
					case "session_meta":
						var sm struct {
							ID        string          `json:"id"`
							SessionID string          `json:"session_id"`
							CWD       string          `json:"cwd"`
							Timestamp string          `json:"timestamp"`
							Source    json.RawMessage `json:"source"`
						}
						if json.Unmarshal(env.Payload, &sm) == nil {
							if summary.NativeSessionID == "" {
								if sm.ID != "" {
									nativeID = sm.ID
								} else if sm.SessionID != "" {
									nativeID = sm.SessionID
								}
								if summary.ID == "" {
									sessID = "codex:" + nativeID
								}
							}
							if cwd == "" && sm.CWD != "" {
								cwd = canonicalizePath(sm.CWD, "")
							}
							if t, ok := parseTimestamp(sm.Timestamp); ok {
								recordTime(t)
							}
							if p := parseParentFromSourceRaw(sm.Source); p != "" && parentSessionID == "" {
								parentSessionID = "codex:" + p
							}
						}

					case "turn_context":
						var tc struct {
							TurnID string `json:"turn_id"`
							Model  string `json:"model"`
							CWD    string `json:"cwd"`
						}
						if json.Unmarshal(env.Payload, &tc) == nil {
							if tc.Model != "" {
								currentModel = tc.Model
								models = appendUniqueString(models, tc.Model)
							}
							if cwd == "" && tc.CWD != "" {
								cwd = canonicalizePath(tc.CWD, "")
							}
							if tc.TurnID != "" && currentTurnID == "" {
								currentTurnID = tc.TurnID
							}
						}

					case "token_usage_record":
						var tur struct {
							TurnID           string         `json:"turn_id"`
							ResponseID       string         `json:"response_id"`
							Model            string         `json:"model"`
							Usage            *rawCodexUsage `json:"usage"`
							ThreadTokenUsage *rawCodexUsage `json:"thread_token_usage"`
						}
						if json.Unmarshal(env.Payload, &tur) == nil && tur.Usage != nil {
							sawTokenUsageRecord = true
							if tur.ResponseID != "" {
								if seenResponseIDs[tur.ResponseID] {
									break
								}
								seenResponseIDs[tur.ResponseID] = true
							}
							if tur.ThreadTokenUsage != nil {
								seenThreadTotals[makeUsageSig(tur.ThreadTokenUsage)] = true
							}
							emitRound(tur.Usage, tur.Model, tur.TurnID, evTime, evTimeOK, env.Timestamp, ref)
						}

					case "compacted":
						var comp struct {
							WindowNumber           int    `json:"window_number"`
							Message                string `json:"message"`
							LatestTokenUsageRecord *struct {
								Usage *rawCodexUsage `json:"usage"`
							} `json:"latest_token_usage_record"`
						}
						_ = json.Unmarshal(env.Payload, &comp)
						compactionSeq++
						cSpanID := nextSpanID("compact")
						cID := fmt.Sprintf("codex-comp-%d", compactionSeq)
						rIdx := len(rounds)
						if rIdx > 0 {
							rIdx = len(rounds) - 1
						}
						var beforeTok *int64
						if comp.LatestTokenUsageRecord != nil && comp.LatestTokenUsageRecord.Usage != nil && comp.LatestTokenUsageRecord.Usage.InputTokens != nil {
							beforeTok = copyInt64Ptr(comp.LatestTokenUsageRecord.Usage.InputTokens)
						}
						cOff := offsetMs(evTime, evTimeOK)
						spans = append(spans, ir.TraceSpan{
							SpanID:           cSpanID,
							ParentSpanID:     currentTurnSpanID,
							ClockDomainID:    "root",
							Kind:             ir.SpanCompaction,
							Label:            fmt.Sprintf("Compacted (window %d)", comp.WindowNumber),
							RoundIndex:       ir.IntPtr(rIdx),
							StartOffsetMs:    cOff,
							EndOffsetMs:      cOff,
							WallStartISO:     env.Timestamp,
							Outcome:          ir.OutcomeSucceeded,
							TextPreview:      makePreview(comp.Message, opts, redactCounts),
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
							TriggerReason: "codex_compacted",
						})
						lastCompactionRound = rIdx

					case "response_item":
						var ri struct {
							Type      string          `json:"type"`
							ID        string          `json:"id"`
							CallID    string          `json:"call_id"`
							Name      string          `json:"name"`
							Namespace string          `json:"namespace"`
							Input     string          `json:"input"`
							Arguments string          `json:"arguments"`
							Output    json.RawMessage `json:"output"`
							Role      string          `json:"role"`
							Content   []struct {
								Text string `json:"text"`
							} `json:"content"`
						}
						if json.Unmarshal(env.Payload, &ri) != nil {
							break
						}
						switch ri.Type {
						case "custom_tool_call", "function_call":
							toolCallCount++
							tSpanID := nextSpanID("tool")
							name := ri.Name
							if ri.Namespace != "" && name != "" && !strings.Contains(name, ri.Namespace) {
								name = ri.Namespace + "." + name
							}
							rawArgs := ri.Input
							if rawArgs == "" {
								rawArgs = ri.Arguments
							}
							cat := classifyToolCategory(name)
							targetPath, lineRange, cmdSig, isVerify := extractToolArgsMetadata(name, rawArgs, cat, cwd)
							argsBytes := int64(len(rawArgs))

							var roundPtr *int
							if len(rounds) > 0 {
								roundPtr = ir.IntPtr(len(rounds) - 1)
							}
							startOff := offsetMs(evTime, evTimeOK)
							label := name
							if targetPath != "" {
								label = fmt.Sprintf("%s %s", name, filepath.Base(targetPath))
							} else if cmdSig != "" {
								label = fmt.Sprintf("%s: %s", name, makePreview(cmdSig, adapters.ParseOptions{Redact: opts.Redact, MaskHomeDir: opts.MaskHomeDir, MaxPreviewRunes: 48}, redactCounts))
							}
							spans = append(spans, ir.TraceSpan{
								SpanID:           tSpanID,
								ParentSpanID:     currentTurnSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanToolCall,
								Label:            label,
								RoundIndex:       roundPtr,
								StartOffsetMs:    startOff,
								EndOffsetMs:      nil,
								DurationMs:       nil,
								WallStartISO:     env.Timestamp,
								Outcome:          ir.OutcomeUnknown,
								StartObserved:    startOff != nil,
								TerminalObserved: false,
								SourceRef:        ref,
								Tool: &ir.ToolSpanDetail{
									ToolName:          name,
									ToolCategory:      cat,
									CallID:            ri.CallID,
									TargetPath:        targetPath,
									TargetLineRange:   lineRange,
									CommandSignature:  cmdSig,
									IsVerificationCmd: isVerify,
									ArgsBytes:         &argsBytes,
									ArgsHash:          hashPrefix16(rawArgs),
									ArgsPreview:       makePreview(rawArgs, opts, redactCounts),
									SourceRef:         ref,
								},
							})
							pt := &pendingTool{
								spanIdx:     len(spans) - 1,
								callID:      ri.CallID,
								toolName:    name,
								category:    cat,
								callTime:    evTime,
								hasCallTime: evTimeOK,
							}
							if ri.CallID != "" {
								pendingByCallID[ri.CallID] = pt
							}
							pendingToolsOrder = append(pendingToolsOrder, pt)
							attachToolToLatestRound(tSpanID)

						case "custom_tool_call_output", "function_call_output":
							outText := extractOutputRawText(ri.Output)
							outBytes := int64(len(outText))
							outEst := estimatedTokensFromBytes(outBytes)
							pendingToolOutByte += outBytes

							if pt, ok := pendingByCallID[ri.CallID]; ok {
								pt.matchedOutput = true
								sp := &spans[pt.spanIdx]
								sp.TerminalObserved = true
								if sp.Outcome == ir.OutcomeUnknown {
									sp.Outcome = ir.OutcomeSucceeded
								}
								if sp.Tool != nil {
									sp.Tool.OutputBytes = &outBytes
									sp.Tool.OutputEstimatedTokens = &outEst
									sp.Tool.OutputHash = hashPrefix16(outText)
									sp.Tool.OutputPreview = makePreview(outText, opts, redactCounts)
									sp.Tool.ResultSourceRef = ref
									if sp.Tool.IsError == nil {
										sp.Tool.IsError = ir.BoolPtr(false)
									}
								}
								if evTimeOK {
									if sp.EndOffsetMs == nil {
										sp.EndOffsetMs = offsetMs(evTime, true)
									}
									if sp.DurationMs == nil && pt.hasCallTime {
										d := evTime.Sub(pt.callTime).Milliseconds()
										if d < 0 {
											integrityIssues = append(integrityIssues, ir.IntegrityIssue{
												Code:   ir.IntegrityNegativeDuration,
												SpanID: sp.SpanID,
												Detail: fmt.Sprintf("negative tool call duration %dms for %s", d, ri.CallID),
											})
										} else {
											sp.DurationMs = &d
										}
									}
								}
							}

						case "message":
							if ri.Role == "user" && title == "" {
								var sb strings.Builder
								for _, c := range ri.Content {
									sb.WriteString(c.Text)
								}
								if s := strings.TrimSpace(sb.String()); s != "" {
									title = makeTitle(s, opts, redactCounts)
								}
							}
						}

					case "event_msg":
						var em struct {
							Type            string `json:"type"`
							TurnID          string `json:"turn_id"`
							Message         string `json:"message"`
							ModelContextWin *int64 `json:"model_context_window"`
							DurationMs      *int64 `json:"duration_ms"`
							TTFTMs          *int64 `json:"time_to_first_token_ms"`
							Reason          string `json:"reason"`
							StartedAtMs     *int64 `json:"started_at_ms"`
							CompletedAtMs   *int64 `json:"completed_at_ms"`
							Error           *struct {
								Message string `json:"message"`
							} `json:"error"`
							Info *struct {
								LastTokenUsage     *rawCodexUsage `json:"last_token_usage"`
								TotalTokenUsage    *rawCodexUsage `json:"total_token_usage"`
								ModelContextWindow *int64         `json:"model_context_window"`
							} `json:"info"`
							Item *codexItemCompleted `json:"item"`
						}
						if json.Unmarshal(env.Payload, &em) != nil {
							break
						}
						switch em.Type {
						case "user_message":
							if title == "" && strings.TrimSpace(em.Message) != "" {
								title = makeTitle(em.Message, opts, redactCounts)
							}
						case "task_started":
							if em.ModelContextWin != nil && *em.ModelContextWin > 0 {
								currentContextWindow = copyInt64Ptr(em.ModelContextWin)
							}
							tSpanID := nextSpanID("turn")
							currentTurnSpanID = tSpanID
							currentTurnID = em.TurnID
							startOff := offsetMs(evTime, evTimeOK)
							spans = append(spans, ir.TraceSpan{
								SpanID:           tSpanID,
								ClockDomainID:    "root",
								Kind:             ir.SpanTurn,
								Label:            "Turn " + em.TurnID,
								StartOffsetMs:    startOff,
								WallStartISO:     env.Timestamp,
								Outcome:          ir.OutcomeUnknown,
								StartObserved:    startOff != nil,
								TerminalObserved: false,
								SourceRef:        ref,
							})
							currentTurnSpanIdx = len(spans) - 1

						case "task_complete", "turn_aborted":
							if em.TTFTMs != nil {
								sawTTFT = true
							}
							outcome := ir.OutcomeSucceeded
							if em.Type == "turn_aborted" {
								outcome = ir.OutcomeInterrupted
							} else if em.Error != nil && em.Error.Message != "" {
								outcome = ir.OutcomeFailed
							}
							if currentTurnSpanIdx >= 0 && currentTurnSpanIdx < len(spans) {
								sp := &spans[currentTurnSpanIdx]
								sp.TerminalObserved = true
								sp.Outcome = outcome
								sp.EndOffsetMs = offsetMs(evTime, evTimeOK)
								if em.DurationMs != nil {
									if *em.DurationMs < 0 {
										integrityIssues = append(integrityIssues, ir.IntegrityIssue{
											Code:   ir.IntegrityNegativeDuration,
											SpanID: sp.SpanID,
											Detail: fmt.Sprintf("negative task duration_ms %d", *em.DurationMs),
										})
									} else {
										sp.DurationMs = copyInt64Ptr(em.DurationMs)
									}
								} else if sp.StartOffsetMs != nil && sp.EndOffsetMs != nil && *sp.EndOffsetMs >= *sp.StartOffsetMs {
									d := *sp.EndOffsetMs - *sp.StartOffsetMs
									sp.DurationMs = &d
								}
							}
							if em.Error != nil && em.Error.Message != "" {
								eOff := offsetMs(evTime, evTimeOK)
								spans = append(spans, ir.TraceSpan{
									SpanID:           nextSpanID("err"),
									ParentSpanID:     currentTurnSpanID,
									ClockDomainID:    "root",
									Kind:             ir.SpanErrorEvent,
									Label:            "Task error",
									StartOffsetMs:    eOff,
									EndOffsetMs:      eOff,
									WallStartISO:     env.Timestamp,
									Outcome:          ir.OutcomeFailed,
									TextPreview:      makePreview(em.Error.Message, opts, redactCounts),
									StartObserved:    eOff != nil,
									TerminalObserved: true,
									SourceRef:        ref,
								})
							}
							currentTurnSpanIdx = -1
							currentTurnSpanID = ""

						case "token_count":
							if em.Info == nil {
								break
							}
							if em.Info.ModelContextWindow != nil && *em.Info.ModelContextWindow > 0 {
								currentContextWindow = copyInt64Ptr(em.Info.ModelContextWindow)
								if len(rounds) > 0 && rounds[len(rounds)-1].ContextWindowLimitTokens == nil {
									rounds[len(rounds)-1].ContextWindowLimitTokens = copyInt64Ptr(currentContextWindow)
								}
							}
							if em.Info.LastTokenUsage == nil {
								break
							}
							totSig := makeUsageSig(em.Info.TotalTokenUsage)
							lastSig := makeUsageSig(em.Info.LastTokenUsage)
							// Skip duplicate event_msg:token_count when already recorded via token_usage_record
							// or repeated with identical cumulative total_token_usage.
							if totSig.valid && totSig == lastTokenCountTotal {
								break
							}
							if sawTokenUsageRecord {
								if totSig.valid && seenThreadTotals[totSig] {
									lastTokenCountTotal = totSig
									break
								}
								if lastSig.valid && lastSig == lastRoundRawUsageSig {
									if totSig.valid {
										lastTokenCountTotal = totSig
									}
									break
								}
							}
							if totSig.valid {
								lastTokenCountTotal = totSig
							}
							emitRound(em.Info.LastTokenUsage, currentModel, em.TurnID, evTime, evTimeOK, env.Timestamp, ref)

						case "item_completed":
							if em.Item == nil {
								break
							}
							it := em.Item
							normType := strings.ToLower(it.Type)

							// Compute start/end/duration from item_completed metadata.
							var itemStartOff, itemEndOff, itemDur *int64
							if em.StartedAtMs != nil && *em.StartedAtMs > 0 {
								t := time.UnixMilli(*em.StartedAtMs).UTC()
								recordTime(t)
								itemStartOff = offsetMs(t, true)
							}
							if em.CompletedAtMs != nil && *em.CompletedAtMs > 0 {
								t := time.UnixMilli(*em.CompletedAtMs).UTC()
								recordTime(t)
								itemEndOff = offsetMs(t, true)
							}
							itemDur = it.durationMs()
							if itemDur == nil && em.StartedAtMs != nil && em.CompletedAtMs != nil {
								d := *em.CompletedAtMs - *em.StartedAtMs
								if d >= 0 {
									itemDur = &d
								}
							}

							switch normType {
							case "contextcompaction":
								rIdx := len(rounds)
								if rIdx > 0 {
									rIdx = len(rounds) - 1
								}
								// Dedupe if top-level compacted event just occurred at the same round.
								if lastCompactionRound == rIdx && len(compactions) > 0 {
									break
								}
								compactionSeq++
								cSpanID := nextSpanID("compact")
								cID := fmt.Sprintf("codex-comp-%d", compactionSeq)
								cOff := itemStartOff
								if cOff == nil {
									cOff = offsetMs(evTime, evTimeOK)
								}
								spans = append(spans, ir.TraceSpan{
									SpanID:           cSpanID,
									ParentSpanID:     currentTurnSpanID,
									ClockDomainID:    "root",
									Kind:             ir.SpanCompaction,
									Label:            "ContextCompaction",
									RoundIndex:       ir.IntPtr(rIdx),
									StartOffsetMs:    cOff,
									EndOffsetMs:      itemEndOff,
									DurationMs:       itemDur,
									WallStartISO:     env.Timestamp,
									Outcome:          ir.OutcomeSucceeded,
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
									TriggerReason: "context_compaction",
								})
								lastCompactionRound = rIdx

							case "commandexecution", "mcptoolcall", "filechange", "collabagenttoolcall":
								var toolName string
								var cat ir.ToolCategory
								var targetPath, cmdSig, rawArgs, rawOut string
								var isVerify bool
								var exitCode = it.exitCode()
								var isErr *bool

								switch normType {
								case "commandexecution":
									toolName = "exec"
									cat = ir.ToolShell
									rawArgs = it.commandString()
									cmdSig = normalizeCommand(rawArgs)
									isVerify = isVerificationCommand(cmdSig)
									rawOut = it.aggOutput()
									if exitCode != nil {
										errFlag := *exitCode != 0
										isErr = &errFlag
									} else if strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error") {
										isErr = ir.BoolPtr(true)
									} else {
										isErr = ir.BoolPtr(false)
									}

								case "mcptoolcall":
									toolName = "mcp__" + it.Server + "__" + it.Tool
									if it.Server == "" {
										toolName = it.Tool
									}
									if toolName == "" {
										toolName = "McpToolCall"
									}
									cat = ir.ToolMCP
									rawArgs = string(it.Arguments)
									rawOut = string(it.Result)
									var resObj struct {
										IsErrorCamel *bool `json:"isError"`
										IsErrorSnake *bool `json:"is_error"`
									}
									if json.Unmarshal(it.Result, &resObj) == nil {
										if resObj.IsErrorCamel != nil {
											isErr = resObj.IsErrorCamel
										} else if resObj.IsErrorSnake != nil {
											isErr = resObj.IsErrorSnake
										}
									}
									if isErr == nil {
										f := strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error")
										isErr = &f
									}

								case "filechange":
									toolName = "FileChange"
									cat = ir.ToolWriteEdit
									if len(it.Changes) > 0 {
										targetPath = canonicalizePath(it.Changes[0].Path, cwd)
										var sb strings.Builder
										for _, ch := range it.Changes {
											sb.WriteString(ch.Kind)
											sb.WriteByte(' ')
											sb.WriteString(ch.Path)
											sb.WriteByte('\n')
											sb.WriteString(ch.Diff)
										}
										rawArgs = sb.String()
									}
									f := strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error")
									isErr = &f

								case "collabagenttoolcall":
									toolName = it.Tool
									if toolName == "" {
										toolName = "CollabAgentToolCall"
									}
									cat = ir.ToolSubagent
									for _, rid := range append(it.ReceiversSnake, it.ReceiversCamel...) {
										if rid != "" && rid != nativeID {
											subagentIDs = appendUniqueString(subagentIDs, "codex:"+rid)
										}
									}
									f := strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error")
									isErr = &f
								}

								// Try to pair with an existing Layer 1 response_item tool call first!
								matched := matchPendingTool(it.ID, cat, toolName, pendingByCallID, pendingToolsOrder)
								if matched != nil {
									matched.matchedItem = true
									sp := &spans[matched.spanIdx]
									sp.TerminalObserved = true
									if itemStartOff != nil {
										sp.StartOffsetMs = itemStartOff
										sp.StartObserved = true
									}
									if itemEndOff != nil {
										sp.EndOffsetMs = itemEndOff
									}
									if itemDur != nil {
										if *itemDur < 0 {
											integrityIssues = append(integrityIssues, ir.IntegrityIssue{
												Code:   ir.IntegrityNegativeDuration,
												SpanID: sp.SpanID,
												Detail: fmt.Sprintf("negative item_completed duration %dms", *itemDur),
											})
										} else {
											sp.DurationMs = itemDur
										}
									}
									if isErr != nil && *isErr {
										sp.Outcome = ir.OutcomeFailed
									} else if sp.Outcome == ir.OutcomeUnknown {
										sp.Outcome = ir.OutcomeSucceeded
									}
									if sp.Tool != nil {
										if exitCode != nil {
											sp.Tool.ExitCode = exitCode
										}
										if isErr != nil {
											sp.Tool.IsError = isErr
										}
										if sp.Tool.TargetPath == "" && targetPath != "" {
											sp.Tool.TargetPath = targetPath
										}
										if sp.Tool.CommandSignature == "" && cmdSig != "" {
											sp.Tool.CommandSignature = cmdSig
											sp.Tool.IsVerificationCmd = isVerify
										}
										if sp.Tool.OutputBytes == nil && rawOut != "" {
											ob := int64(len(rawOut))
											oe := estimatedTokensFromBytes(ob)
											sp.Tool.OutputBytes = &ob
											sp.Tool.OutputEstimatedTokens = &oe
											sp.Tool.OutputHash = hashPrefix16(rawOut)
											sp.Tool.OutputPreview = makePreview(rawOut, opts, redactCounts)
										}
										if sp.Tool.ResultSourceRef == nil {
											sp.Tool.ResultSourceRef = ref
										}
									}
								} else {
									// Standalone item_completed without preceding response_item call.
									toolCallCount++
									tSpanID := nextSpanID("tool")
									var roundPtr *int
									if len(rounds) > 0 {
										roundPtr = ir.IntPtr(len(rounds) - 1)
									}
									var argsB *int64
									if rawArgs != "" {
										v := int64(len(rawArgs))
										argsB = &v
									}
									var outB, outEst *int64
									if rawOut != "" {
										v := int64(len(rawOut))
										e := estimatedTokensFromBytes(v)
										outB = &v
										outEst = &e
										pendingToolOutByte += v
									}
									outcome := ir.OutcomeSucceeded
									if isErr != nil && *isErr {
										outcome = ir.OutcomeFailed
									}
									if itemStartOff == nil {
										itemStartOff = offsetMs(evTime, evTimeOK)
									}
									if itemDur != nil && *itemDur < 0 {
										integrityIssues = append(integrityIssues, ir.IntegrityIssue{
											Code:   ir.IntegrityNegativeDuration,
											SpanID: tSpanID,
											Detail: fmt.Sprintf("negative item_completed duration %dms", *itemDur),
										})
										itemDur = nil
									}
									label := toolName
									if targetPath != "" {
										label = fmt.Sprintf("%s %s", toolName, filepath.Base(targetPath))
									} else if cmdSig != "" {
										label = fmt.Sprintf("%s: %s", toolName, makePreview(cmdSig, adapters.ParseOptions{Redact: opts.Redact, MaskHomeDir: opts.MaskHomeDir, MaxPreviewRunes: 48}, redactCounts))
									}
									spans = append(spans, ir.TraceSpan{
										SpanID:           tSpanID,
										ParentSpanID:     currentTurnSpanID,
										ClockDomainID:    "root",
										Kind:             ir.SpanToolCall,
										Label:            label,
										RoundIndex:       roundPtr,
										StartOffsetMs:    itemStartOff,
										EndOffsetMs:      itemEndOff,
										DurationMs:       itemDur,
										WallStartISO:     env.Timestamp,
										Outcome:          outcome,
										StartObserved:    itemStartOff != nil,
										TerminalObserved: true,
										SourceRef:        ref,
										Tool: &ir.ToolSpanDetail{
											ToolName:              toolName,
											ToolCategory:          cat,
											CallID:                it.ID,
											TargetPath:            targetPath,
											CommandSignature:      cmdSig,
											IsVerificationCmd:     isVerify,
											ExitCode:              exitCode,
											ArgsBytes:             argsB,
											OutputBytes:           outB,
											OutputEstimatedTokens: outEst,
											ArgsHash:              hashPrefix16(rawArgs),
											OutputHash:            hashPrefix16(rawOut),
											ArgsPreview:           makePreview(rawArgs, opts, redactCounts),
											OutputPreview:         makePreview(rawOut, opts, redactCounts),
											IsError:               isErr,
											SourceRef:             ref,
										},
									})
									attachToolToLatestRound(tSpanID)
								}

							case "subagentactivity":
								subID := it.AgentThreadSnake
								if subID == "" {
									subID = it.AgentThreadCamel
								}
								if subID != "" && subID != nativeID {
									subagentIDs = appendUniqueString(subagentIDs, "codex:"+subID)
								}
								if subID != "" {
									sOff := itemStartOff
									if sOff == nil {
										sOff = offsetMs(evTime, evTimeOK)
									}
									label := "Subagent " + subID
									if p := it.AgentPathSnake; p != "" {
										label = "Subagent " + p
									} else if p := it.AgentPathCamel; p != "" {
										label = "Subagent " + p
									}
									spans = append(spans, ir.TraceSpan{
										SpanID:            nextSpanID("subagent"),
										ParentSpanID:      currentTurnSpanID,
										ClockDomainID:     "root",
										Kind:              ir.SpanSubagent,
										Label:             label,
										StartOffsetMs:     sOff,
										EndOffsetMs:       itemEndOff,
										DurationMs:        itemDur,
										WallStartISO:      env.Timestamp,
										Outcome:           ir.OutcomeSucceeded,
										SubagentSessionID: "codex:" + subID,
										StartObserved:     sOff != nil,
										TerminalObserved:  true,
										SourceRef:         ref,
									})
								}

							case "usermessage":
								if title == "" {
									var sb strings.Builder
									for _, c := range it.Content {
										sb.WriteString(c.Text)
									}
									if s := strings.TrimSpace(sb.String()); s != "" {
										title = makeTitle(s, opts, redactCounts)
									}
								}

							case "reasoning":
								summaryText := strings.Join(it.SummaryText, "\n")
								if itemDur != nil || summaryText != "" {
									var roundPtr *int
									if len(rounds) > 0 {
										roundPtr = ir.IntPtr(len(rounds) - 1)
									}
									spans = append(spans, ir.TraceSpan{
										SpanID:           nextSpanID("think"),
										ParentSpanID:     currentTurnSpanID,
										ClockDomainID:    "root",
										Kind:             ir.SpanThinking,
										Label:            "Reasoning",
										RoundIndex:       roundPtr,
										StartOffsetMs:    itemStartOff,
										EndOffsetMs:      itemEndOff,
										DurationMs:       itemDur,
										WallStartISO:     env.Timestamp,
										Outcome:          ir.OutcomeSucceeded,
										TextPreview:      makePreview(summaryText, opts, redactCounts),
										StartObserved:    itemStartOff != nil,
										TerminalObserved: true,
										SourceRef:        ref,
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
			integrityIssues = append(integrityIssues, ir.IntegrityIssue{
				Code:   ir.IntegrityMalformedLine,
				Detail: fmt.Sprintf("stream read error at line %d: %v", lineNum, readErr),
			})
			break
		}
	}

	// Optional read-only enrichment from sibling state_5.sqlite (spawn edges & title).
	enrichFromSiblingSQLite(rolloutPath, nativeID, opts, &title, &parentSessionID, &subagentIDs, redactCounts)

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

	// Coverage gaps.
	addGap(&gaps, seenGaps, ir.GapRetryBackoffUnmeasured, ir.GapScopeSession, "", "Codex rollout JSONL does not emit explicit HTTP retry backoff spans")
	addGap(&gaps, seenGaps, ir.GapApprovalWaitUnmeasured, ir.GapScopeSession, "", "Codex rollout JSONL does not emit explicit approval wait intervals")
	if !sawTTFT && len(rounds) > 0 {
		addGap(&gaps, seenGaps, ir.GapFirstTokenLatencyUnmeasured, ir.GapScopeSession, "", "Per-round TTFT is absent in Codex rollouts")
	}
	if !hasOrigin {
		addGap(&gaps, seenGaps, ir.GapWallClockMissing, ir.GapScopeSession, "", "No parseable timestamps found in Codex rollout")
	}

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
			Agent:           ir.AgentCodex,
			NativeSessionID: nativeID,
			Title:           title,
			CWD:             cwd,
			Models:          models,
			SourcePath:      rolloutPath,
			SourceFormat:    format,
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

func matchPendingTool(
	itemID string,
	cat ir.ToolCategory,
	toolName string,
	byCallID map[string]*pendingTool,
	order []*pendingTool,
) *pendingTool {
	if itemID != "" {
		if pt, ok := byCallID[itemID]; ok && !pt.matchedItem {
			return pt
		}
	}
	// Fallback: oldest unmatched Layer 1 call in compatible category (handles exec-<uuid> vs call_<hex>).
	for _, pt := range order {
		if pt.matchedItem {
			continue
		}
		if pt.category == cat {
			return pt
		}
		if cat == ir.ToolMCP && strings.Contains(strings.ToLower(pt.toolName), strings.ToLower(toolName)) {
			return pt
		}
	}
	return nil
}

func enrichFromSiblingSQLite(
	rolloutPath, nativeID string,
	opts adapters.ParseOptions,
	title *string,
	parentSessionID *string,
	subagentIDs *[]string,
	redactCounts map[string]int,
) {
	if nativeID == "" {
		return
	}
	dir := filepath.Dir(rolloutPath)
	var dbPath string
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "state_5.sqlite")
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
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return
	}
	defer db.Close()

	if edgeCols, err := sqliteTableColumns(db, "thread_spawn_edges"); err == nil && edgeCols["parent_thread_id"] && edgeCols["child_thread_id"] {
		if *parentSessionID == "" {
			var pID sql.NullString
			if db.QueryRow("SELECT parent_thread_id FROM thread_spawn_edges WHERE child_thread_id = ? LIMIT 1", nativeID).Scan(&pID) == nil && pID.String != "" {
				*parentSessionID = "codex:" + pID.String
			}
		}
		if rows, err := db.Query("SELECT child_thread_id FROM thread_spawn_edges WHERE parent_thread_id = ?", nativeID); err == nil {
			for rows.Next() {
				var cID sql.NullString
				if rows.Scan(&cID) == nil && cID.String != "" && cID.String != nativeID {
					*subagentIDs = appendUniqueString(*subagentIDs, "codex:"+cID.String)
				}
			}
			_ = rows.Close()
		}
	}
	if *title == "" {
		if cols, err := sqliteTableColumns(db, "threads"); err == nil && cols["id"] && cols["title"] {
			var t sql.NullString
			if db.QueryRow("SELECT title FROM threads WHERE id = ? LIMIT 1", nativeID).Scan(&t) == nil && strings.TrimSpace(t.String) != "" {
				*title = makeTitle(t.String, opts, redactCounts)
			}
		}
	}
}
