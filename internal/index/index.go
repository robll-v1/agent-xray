// Package index implements a two-tier read-only session discovery index and
// bounded LRU cache of fully parsed and analyzed TraceSession objects.
package index

import (
	"bufio"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

// DefaultLRUCapacity bounds the number of full *ir.TraceSession graphs kept in RAM
// to keep steady-state memory usage around ~20-30 MB even with 1,700+ local sessions.
const DefaultLRUCapacity = 16

// AdapterError reports a non-fatal discovery error from a single agent adapter
// so discovery across the remaining agents still succeeds.
type AdapterError struct {
	Agent ir.AgentKind `json:"agent"`
	Err   error        `json:"-"`
	Msg   string       `json:"error"`
}

func (e AdapterError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("%s: %s", e.Agent, e.Msg)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Agent, e.Err)
	}
	return string(e.Agent)
}

func (e AdapterError) Unwrap() error {
	return e.Err
}

type summaryCacheKey struct {
	sourcePath string
	mtimeUnix  int64
	sizeBytes  int64
}

type fileSig struct {
	mtimeNano int64
	sizeBytes int64
	hasStat   bool
}

type lruKey struct {
	agent           ir.AgentKind
	sourcePath      string
	redact          bool
	maskHomeDir     bool
	maxPreviewRunes int
	includeZst      bool
}

type lruEntry struct {
	key  lruKey
	sig  fileSig
	sess *ir.TraceSession
}

type inflightKey struct {
	lru lruKey
	sig fileSig
}

type inflightCall struct {
	done chan struct{}
	sess *ir.TraceSession
	err  error
}

// Store coordinates read-only multi-agent discovery, (sourcePath, mtime, size)
// summary caching, and a bounded LRU cache of full analyzed sessions.
type Store struct {
	adapters      []adapters.Adapter
	adapterByKind map[ir.AgentKind]adapters.Adapter
	homeDir       string
	analyzeFn     func(*ir.TraceSession)
	defaultOpts   adapters.ParseOptions
	rootOverrides map[ir.AgentKind][]string

	mu              sync.Mutex
	maxCacheEntries int
	lruList         *list.List
	lruMap          map[lruKey]*list.Element
	inflight        map[inflightKey]*inflightCall

	summaryCache    map[summaryCacheKey]ir.TraceSessionSummary
	summaryPathKeys map[string]summaryCacheKey
	latestSummaries []ir.TraceSessionSummary
	discoveredOnce  bool

	extraAllowedRoots []string
}

// NewStore creates a new read-only session index and bounded LRU store.
func NewStore(
	adaptersList []adapters.Adapter,
	homeDir string,
	analyzeFn func(*ir.TraceSession),
	opts adapters.ParseOptions,
	rootOverrides map[ir.AgentKind][]string,
) *Store {
	if opts.MaxPreviewRunes <= 0 {
		opts.MaxPreviewRunes = adapters.DefaultParseOptions().MaxPreviewRunes
	}
	copiedAdapters := make([]adapters.Adapter, 0, len(adaptersList))
	byKind := make(map[ir.AgentKind]adapters.Adapter, len(adaptersList))
	for _, a := range adaptersList {
		if a == nil {
			continue
		}
		copiedAdapters = append(copiedAdapters, a)
		byKind[a.Kind()] = a
	}

	copiedOverrides := make(map[ir.AgentKind][]string, len(rootOverrides))
	for k, roots := range rootOverrides {
		if len(roots) == 0 {
			continue
		}
		cp := make([]string, 0, len(roots))
		for _, r := range roots {
			r = expandHome(strings.TrimSpace(r), homeDir)
			if r != "" {
				cp = append(cp, filepath.Clean(r))
			}
		}
		if len(cp) > 0 {
			copiedOverrides[k] = cp
		}
	}

	return &Store{
		adapters:        copiedAdapters,
		adapterByKind:   byKind,
		homeDir:         homeDir,
		analyzeFn:       analyzeFn,
		defaultOpts:     opts,
		rootOverrides:   copiedOverrides,
		maxCacheEntries: DefaultLRUCapacity,
		lruList:         list.New(),
		lruMap:          make(map[lruKey]*list.Element, DefaultLRUCapacity),
		inflight:        make(map[inflightKey]*inflightCall),
		summaryCache:    make(map[summaryCacheKey]ir.TraceSessionSummary),
		summaryPathKeys: make(map[string]summaryCacheKey),
	}
}

// SetLRUCapacity adjusts the bounded LRU cache capacity, evicting excess
// least-recently-used entries immediately. Values <= 0 reset to DefaultLRUCapacity.
func (s *Store) SetLRUCapacity(capacity int) {
	if capacity <= 0 {
		capacity = DefaultLRUCapacity
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxCacheEntries = capacity
	s.evictLocked()
}

// CacheCapacity returns the configured LRU capacity.
func (s *Store) CacheCapacity() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxCacheEntries
}

// CacheLen returns the current number of cached full sessions.
func (s *Store) CacheLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lruList.Len()
}

// DefaultParseOptions returns the store's configured ParseOptions.
func (s *Store) DefaultParseOptions() adapters.ParseOptions {
	return s.defaultOpts
}

// RootsFor returns the active discovery roots for a single agent kind.
func (s *Store) RootsFor(kind ir.AgentKind) []string {
	if roots, ok := s.rootOverrides[kind]; ok && len(roots) > 0 {
		out := make([]string, len(roots))
		copy(out, roots)
		return out
	}
	adapter, ok := s.adapterByKind[kind]
	if !ok {
		return nil
	}
	raw := adapter.DefaultRoots(s.homeDir)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		r = expandHome(strings.TrimSpace(r), s.homeDir)
		if r != "" {
			out = append(out, filepath.Clean(r))
		}
	}
	return out
}

// AllowedRoots returns the deduplicated union of all active adapter roots
// (plus any explicitly resolved local direct-file roots) for path-confined reads.
func (s *Store) AllowedRoots() []string {
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(r string) {
		r = expandHome(strings.TrimSpace(r), s.homeDir)
		if r == "" {
			return
		}
		cleaned := filepath.Clean(r)
		if abs, err := filepath.Abs(cleaned); err == nil {
			cleaned = abs
		}
		if _, exists := seen[cleaned]; !exists {
			seen[cleaned] = struct{}{}
			roots = append(roots, cleaned)
		}
	}

	for _, a := range s.adapters {
		for _, r := range s.RootsFor(a.Kind()) {
			addRoot(r)
		}
	}
	for _, listRoots := range s.rootOverrides {
		for _, r := range listRoots {
			addRoot(r)
		}
	}

	s.mu.Lock()
	extras := append([]string(nil), s.extraAllowedRoots...)
	s.mu.Unlock()
	for _, r := range extras {
		addRoot(r)
	}

	sort.Strings(roots)
	return roots
}

// DiscoverAll performs fast two-tier discovery across all registered adapters
// concurrently, merges and sorts summaries newest-first, and caches summary
// entries keyed by (sourcePath, mtime, size).
func (s *Store) DiscoverAll(ctx context.Context) ([]ir.TraceSessionSummary, []AdapterError) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, []AdapterError{{Err: err, Msg: err.Error()}}
	}

	type discoverResult struct {
		agent     ir.AgentKind
		summaries []ir.TraceSessionSummary
		err       error
	}

	results := make([]discoverResult, len(s.adapters))
	var wg sync.WaitGroup
	for i, adapter := range s.adapters {
		wg.Add(1)
		go func(idx int, a adapters.Adapter) {
			defer wg.Done()
			if err := ctx.Err(); err != nil {
				results[idx] = discoverResult{agent: a.Kind(), err: err}
				return
			}
			roots := s.RootsFor(a.Kind())
			sums, err := a.Discover(roots, s.defaultOpts)
			results[idx] = discoverResult{
				agent:     a.Kind(),
				summaries: sums,
				err:       err,
			}
		}(i, adapter)
	}
	wg.Wait()

	var errs []AdapterError
	merged := make([]ir.TraceSessionSummary, 0, 128)
	seen := make(map[string]struct{}, 128)

	for _, res := range results {
		if res.err != nil {
			errs = append(errs, AdapterError{
				Agent: res.agent,
				Err:   res.err,
				Msg:   res.err.Error(),
			})
		}
		for _, sum := range res.summaries {
			if sum.Agent == "" {
				sum.Agent = res.agent
			}
			sum = s.enrichStatMetadata(sum)
			dedupKey := summaryDedupKey(sum)
			if _, ok := seen[dedupKey]; ok {
				continue
			}
			seen[dedupKey] = struct{}{}
			merged = append(merged, sum)
		}
	}

	// Apply summary cache keyed by (sourcePath, mtime, size).
	s.mu.Lock()
	for i, sum := range merged {
		merged[i] = s.mergeAndCacheSummaryLocked(sum)
	}
	sortSummariesNewestFirst(merged)
	s.latestSummaries = make([]ir.TraceSessionSummary, len(merged))
	copy(s.latestSummaries, merged)
	s.discoveredOnce = true
	s.mu.Unlock()

	sort.Slice(errs, func(i, j int) bool {
		return string(errs[i].Agent) < string(errs[j].Agent)
	})

	return merged, errs
}

// Summaries returns a copy of the most recently discovered session summaries.
func (s *Store) Summaries() []ir.TraceSessionSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ir.TraceSessionSummary, len(s.latestSummaries))
	copy(out, s.latestSummaries)
	return out
}

// LoadSession lazily loads, parses, analyzes, and LRU-caches the full
// TraceSession for summary. If the file's (mtime, size) changed on disk since
// caching, it automatically invalidates and re-parses.
func (s *Store) LoadSession(
	ctx context.Context,
	summary ir.TraceSessionSummary,
	opts adapters.ParseOptions,
) (*ir.TraceSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.MaxPreviewRunes <= 0 {
		opts.MaxPreviewRunes = s.defaultOpts.MaxPreviewRunes
	}

	summary = s.enrichStatMetadata(summary)
	adapter, ok := s.adapterByKind[summary.Agent]
	if !ok {
		return nil, fmt.Errorf("no adapter registered for agent %q", summary.Agent)
	}

	sig := currentFileSig(summary)
	key := lruKey{
		agent:           summary.Agent,
		sourcePath:      cleanPathKey(summary.SourcePath, summary.ID),
		redact:          opts.Redact,
		maskHomeDir:     opts.MaskHomeDir,
		maxPreviewRunes: opts.MaxPreviewRunes,
		includeZst:      opts.IncludeZst,
	}
	ikey := inflightKey{lru: key, sig: sig}

	s.mu.Lock()
	if elem, exists := s.lruMap[key]; exists {
		entry := elem.Value.(*lruEntry)
		if entry.sig == sig {
			s.lruList.MoveToFront(elem)
			sess := entry.sess
			s.mu.Unlock()
			return sess, nil
		}
	}

	// Coalesce concurrent loads for the exact same (key, sig).
	if call, waiting := s.inflight[ikey]; waiting {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.sess, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	call := &inflightCall{done: make(chan struct{})}
	s.inflight[ikey] = call
	s.mu.Unlock()

	// Perform read-only parse + deterministic analysis outside the store lock.
	sess, err := adapter.Parse(summary, opts)
	if err == nil && sess == nil {
		err = fmt.Errorf("adapter %s returned nil session for %s", summary.Agent, summary.SourcePath)
	}
	if err == nil {
		if sess.Agent == "" {
			sess.Agent = summary.Agent
		}
		if sess.ID == "" {
			sess.ID = summary.ID
		}
		if sess.SourcePath == "" {
			sess.SourcePath = summary.SourcePath
		}
		if sess.SourceMtimeUnix == 0 {
			sess.SourceMtimeUnix = summary.SourceMtimeUnix
		}
		if sess.SourceSizeBytes == 0 {
			sess.SourceSizeBytes = summary.SourceSizeBytes
		}
		if sess.IRVersion == 0 {
			sess.IRVersion = ir.IRVersion
		}
		if s.analyzeFn != nil {
			s.analyzeFn(sess)
		}
	}

	s.mu.Lock()
	delete(s.inflight, ikey)
	if err == nil {
		// Re-check file signature after parse; still cache under the parsed sig.
		if elem, exists := s.lruMap[key]; exists {
			entry := elem.Value.(*lruEntry)
			entry.sig = sig
			entry.sess = sess
			s.lruList.MoveToFront(elem)
		} else {
			elem := s.lruList.PushFront(&lruEntry{
				key:  key,
				sig:  sig,
				sess: sess,
			})
			s.lruMap[key] = elem
			s.evictLocked()
		}
		s.updateCachedSummaryFromSessionLocked(sess.TraceSessionSummary)
	}
	call.sess = sess
	call.err = err
	close(call.done)
	s.mu.Unlock()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return sess, err
}

// ResolveSession resolves an exact session ID, unique ID prefix, or direct
// local file/directory path into a TraceSessionSummary.
func (s *Store) ResolveSession(idOrPath string) (ir.TraceSessionSummary, error) {
	return s.ResolveSessionContext(context.Background(), idOrPath)
}

// ResolveSessionContext is like ResolveSession but honors context cancellation.
func (s *Store) ResolveSessionContext(ctx context.Context, idOrPath string) (ir.TraceSessionSummary, error) {
	query := strings.TrimSpace(idOrPath)
	if query == "" {
		return ir.TraceSessionSummary{}, errors.New("session id or path is empty")
	}

	// 1. Check if query points to an existing local file or directory path.
	expanded := expandHome(query, s.homeDir)
	if info, err := os.Stat(expanded); err == nil {
		absPath, absErr := filepath.Abs(expanded)
		if absErr != nil {
			absPath = filepath.Clean(expanded)
		}
		if sum, ok := s.findByPath(ctx, absPath); ok {
			return sum, nil
		}
		sum, err := s.resolveDirectPath(absPath, info)
		if err != nil {
			return ir.TraceSessionSummary{}, err
		}
		s.addExtraAllowedRoot(absPath, info.IsDir())
		return sum, nil
	}

	// 2. Ensure discovery has run at least once so ID/prefix lookup works.
	summaries := s.ensureDiscovered(ctx)

	// 3. Exact ID or NativeSessionID match.
	for _, sum := range summaries {
		if sum.ID == query || (sum.NativeSessionID != "" && sum.NativeSessionID == query) {
			return sum, nil
		}
	}

	// 4. Case-sensitive prefix match on ID or NativeSessionID.
	var matches []ir.TraceSessionSummary
	for _, sum := range summaries {
		if strings.HasPrefix(sum.ID, query) || (sum.NativeSessionID != "" && strings.HasPrefix(sum.NativeSessionID, query)) {
			matches = append(matches, sum)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return ir.TraceSessionSummary{}, ambiguousMatchError(query, matches)
	}

	// 5. Case-insensitive prefix match fallback.
	lower := strings.ToLower(query)
	for _, sum := range summaries {
		if strings.HasPrefix(strings.ToLower(sum.ID), lower) ||
			(sum.NativeSessionID != "" && strings.HasPrefix(strings.ToLower(sum.NativeSessionID), lower)) {
			matches = append(matches, sum)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return ir.TraceSessionSummary{}, ambiguousMatchError(query, matches)
	}

	return ir.TraceSessionSummary{}, fmt.Errorf("session %q not found", idOrPath)
}

func (s *Store) ensureDiscovered(ctx context.Context) []ir.TraceSessionSummary {
	s.mu.Lock()
	done := s.discoveredOnce
	existing := make([]ir.TraceSessionSummary, len(s.latestSummaries))
	copy(existing, s.latestSummaries)
	s.mu.Unlock()
	if done {
		return existing
	}
	sums, _ := s.DiscoverAll(ctx)
	return sums
}

func (s *Store) findByPath(ctx context.Context, absPath string) (ir.TraceSessionSummary, bool) {
	resolved := canonicalPath(absPath)
	s.mu.Lock()
	done := s.discoveredOnce
	existing := make([]ir.TraceSessionSummary, len(s.latestSummaries))
	copy(existing, s.latestSummaries)
	s.mu.Unlock()

	if sum, ok := matchSummaryByPath(existing, resolved); ok {
		return sum, true
	}
	if !done {
		sums, _ := s.DiscoverAll(ctx)
		if sum, ok := matchSummaryByPath(sums, resolved); ok {
			return sum, true
		}
	}
	return ir.TraceSessionSummary{}, false
}

func matchSummaryByPath(summaries []ir.TraceSessionSummary, resolved string) (ir.TraceSessionSummary, bool) {
	for _, sum := range summaries {
		if sum.SourcePath == "" {
			continue
		}
		if canonicalPath(sum.SourcePath) == resolved {
			return sum, true
		}
	}
	return ir.TraceSessionSummary{}, false
}

func (s *Store) addExtraAllowedRoot(absPath string, isDir bool) {
	root := absPath
	if !isDir {
		root = filepath.Dir(absPath)
	}
	root = filepath.Clean(root)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.extraAllowedRoots {
		if existing == root {
			return
		}
	}
	s.extraAllowedRoots = append(s.extraAllowedRoots, root)
}

func (s *Store) resolveDirectPath(absPath string, info os.FileInfo) (ir.TraceSessionSummary, error) {
	// If it's a directory, check if any adapter can discover sessions inside it directly.
	if info.IsDir() {
		// Check known session directory patterns first (Kiro Format B, Antigravity).
		if _, err := os.Stat(filepath.Join(absPath, "messages.jsonl")); err == nil {
			if _, ok := s.adapterByKind[ir.AgentKiro]; ok {
				return s.buildDirectSummary(ir.AgentKiro, absPath, ir.FormatDir, info), nil
			}
		}
		if _, err := os.Stat(filepath.Join(absPath, "transcript_full.jsonl")); err == nil {
			if _, ok := s.adapterByKind[ir.AgentAntigravity]; ok {
				p := filepath.Join(absPath, "transcript_full.jsonl")
				fi, _ := os.Stat(p)
				return s.buildDirectSummary(ir.AgentAntigravity, p, ir.FormatJSONL, fi), nil
			}
		}
		if _, err := os.Stat(filepath.Join(absPath, "transcript.jsonl")); err == nil {
			if _, ok := s.adapterByKind[ir.AgentAntigravity]; ok {
				p := filepath.Join(absPath, "transcript.jsonl")
				fi, _ := os.Stat(p)
				return s.buildDirectSummary(ir.AgentAntigravity, p, ir.FormatJSONL, fi), nil
			}
		}
		for _, a := range s.adapters {
			if sums, err := a.Discover([]string{absPath}, s.defaultOpts); err == nil && len(sums) == 1 {
				return s.enrichStatMetadata(sums[0]), nil
			}
		}
		return ir.TraceSessionSummary{}, fmt.Errorf("directory %q is not a recognized session directory", absPath)
	}

	kind := s.detectAgentKindForFile(absPath)
	if kind == "" {
		return ir.TraceSessionSummary{}, fmt.Errorf("cannot determine agent format for file %q", absPath)
	}
	if _, ok := s.adapterByKind[kind]; !ok {
		return ir.TraceSessionSummary{}, fmt.Errorf("detected agent %q for %q, but no adapter is registered", kind, absPath)
	}

	format := detectSourceFormat(absPath)
	return s.buildDirectSummary(kind, absPath, format, info), nil
}

func (s *Store) buildDirectSummary(kind ir.AgentKind, absPath string, format ir.SourceFormat, info os.FileInfo) ir.TraceSessionSummary {
	base := filepath.Base(absPath)
	nativeID := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(base, ".zst"), ".jsonl"), ".json")
	if nativeID == "" {
		nativeID = base
	}
	var sizeBytes int64
	var mtimeUnix int64
	var updatedISO string
	if info != nil {
		if !info.IsDir() {
			sizeBytes = info.Size()
		}
		mtimeUnix = info.ModTime().Unix()
		updatedISO = info.ModTime().UTC().Format(time.RFC3339)
	}
	return ir.TraceSessionSummary{
		ID:              fmt.Sprintf("%s:%s", kind, nativeID),
		Agent:           kind,
		NativeSessionID: nativeID,
		Title:           nativeID,
		SourcePath:      absPath,
		SourceFormat:    format,
		SourceSizeBytes: sizeBytes,
		SourceMtimeUnix: mtimeUnix,
		UpdatedAtISO:    updatedISO,
		Integrity:       ir.IntegrityUnknown,
		HeadlineHealth:  ir.HealthUnknown,
	}
}

func (s *Store) detectAgentKindForFile(absPath string) ir.AgentKind {
	lowerPath := strings.ToLower(filepath.ToSlash(absPath))

	// 1. Check compressed zstd first (only Codex uses .jsonl.zst).
	if strings.HasSuffix(lowerPath, ".jsonl.zst") {
		return ir.AgentCodex
	}

	// 2. Peek first ~16 KiB strictly read-only for schema fingerprints.
	if head := readFileHead(absPath, 16*1024); head != "" {
		if kind := sniffAgentFromContent(head, lowerPath); kind != "" {
			return kind
		}
	}

	// 3. Path-based heuristics fallback.
	switch {
	case strings.Contains(lowerPath, "/.codex/") || strings.Contains(filepath.Base(lowerPath), "rollout-"):
		return ir.AgentCodex
	case strings.Contains(lowerPath, "/.astra/"):
		return ir.AgentAstra
	case strings.Contains(lowerPath, "/.gemini/antigravity/") ||
		strings.HasSuffix(lowerPath, "/transcript_full.jsonl") ||
		strings.HasSuffix(lowerPath, "/transcript.jsonl"):
		return ir.AgentAntigravity
	case strings.Contains(lowerPath, "/.claude/"):
		return ir.AgentClaudeCode
	case strings.Contains(lowerPath, "/.kiro/") || strings.HasSuffix(lowerPath, "/messages.jsonl"):
		return ir.AgentKiro
	}

	// 4. If only one adapter is registered (e.g., unit test store), use it.
	if len(s.adapters) == 1 {
		return s.adapters[0].Kind()
	}
	return ""
}

func sniffAgentFromContent(head string, lowerPath string) ir.AgentKind {
	// Antigravity transcript markers.
	if strings.Contains(head, `"PLANNER_RESPONSE"`) ||
		strings.Contains(head, `"USER_INPUT"`) ||
		strings.Contains(head, `"type":"CHECKPOINT"`) ||
		strings.Contains(head, `"type": "CHECKPOINT"`) {
		return ir.AgentAntigravity
	}
	// Codex rollout markers.
	if strings.Contains(head, `"session_meta"`) ||
		strings.Contains(head, `"response_item"`) ||
		strings.Contains(head, `"last_token_usage"`) ||
		strings.Contains(head, `"token_usage_record"`) ||
		strings.Contains(head, `"event_msg"`) {
		return ir.AgentCodex
	}
	// Kiro Format A / Format B markers.
	if strings.Contains(head, `"context_usage_percentage"`) ||
		strings.Contains(head, `"turn_duration"`) ||
		strings.Contains(head, `"pending_interaction"`) ||
		strings.Contains(head, `"toolCallId"`) ||
		strings.Contains(head, `"session_metadata"`) ||
		strings.Contains(head, `"AssistantMessage"`) ||
		strings.Contains(head, `"rts_model_state"`) ||
		strings.Contains(head, `"user_turn_metadatas"`) {
		return ir.AgentKiro
	}
	// Astra journal markers.
	if strings.Contains(head, `"session_start"`) ||
		strings.Contains(head, `"context_assembly_trace"`) ||
		strings.Contains(head, `"compression_triggered"`) ||
		strings.Contains(head, `"CompactionFired"`) ||
		strings.Contains(head, `"tokens_in"`) {
		return ir.AgentAstra
	}
	// Claude Code JSONL markers.
	if strings.Contains(head, `"isSidechain"`) ||
		strings.Contains(head, `"compact_boundary"`) ||
		strings.Contains(head, `"cache_read_input_tokens"`) ||
		strings.Contains(head, `"cache_creation_input_tokens"`) ||
		strings.Contains(head, `"api-request"`) ||
		strings.Contains(head, `"cost-state"`) ||
		strings.Contains(head, `"isApiErrorMessage"`) ||
		(strings.Contains(head, `"sessionId"`) && strings.Contains(head, `"message"`)) {
		return ir.AgentClaudeCode
	}
	// Check paired Kiro .json sibling if file is .jsonl with Kiro events.
	if strings.HasSuffix(lowerPath, ".jsonl") {
		jsonPair := strings.TrimSuffix(lowerPath, ".jsonl") + ".json"
		if _, err := os.Stat(jsonPair); err == nil {
			return ir.AgentKiro
		}
	}
	return ""
}

func readFileHead(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	r := bufio.NewReader(io.LimitReader(f, maxBytes))
	buf, err := io.ReadAll(r)
	if err != nil && len(buf) == 0 {
		return ""
	}
	return string(buf)
}

func detectSourceFormat(path string) ir.SourceFormat {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".jsonl.zst"):
		return ir.FormatJSONLZst
	case strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".db"):
		return ir.FormatSQLite
	case strings.HasSuffix(lower, ".json"):
		if _, err := os.Stat(strings.TrimSuffix(path, filepath.Ext(path)) + ".jsonl"); err == nil {
			return ir.FormatJSONPair
		}
		return ir.FormatJSONPair
	default:
		return ir.FormatJSONL
	}
}

func (s *Store) enrichStatMetadata(sum ir.TraceSessionSummary) ir.TraceSessionSummary {
	if sum.SourcePath == "" {
		return sum
	}
	info, err := os.Stat(sum.SourcePath)
	if err != nil {
		return sum
	}
	if !info.IsDir() {
		sum.SourceSizeBytes = info.Size()
		sum.SourceMtimeUnix = info.ModTime().Unix()
		if sum.UpdatedAtISO == "" && sum.StartedAtISO == "" {
			sum.UpdatedAtISO = info.ModTime().UTC().Format(time.RFC3339)
		}
	} else {
		if sum.SourceMtimeUnix == 0 {
			sum.SourceMtimeUnix = info.ModTime().Unix()
		}
		if sum.UpdatedAtISO == "" && sum.StartedAtISO == "" {
			sum.UpdatedAtISO = info.ModTime().UTC().Format(time.RFC3339)
		}
	}
	return sum
}

func (s *Store) mergeAndCacheSummaryLocked(fresh ir.TraceSessionSummary) ir.TraceSessionSummary {
	pathKey := cleanPathKey(fresh.SourcePath, fresh.ID)
	key := summaryCacheKey{
		sourcePath: pathKey,
		mtimeUnix:  fresh.SourceMtimeUnix,
		sizeBytes:  fresh.SourceSizeBytes,
	}

	if cached, ok := s.summaryCache[key]; ok {
		merged := mergeSummaryEnrichment(fresh, cached)
		s.summaryCache[key] = merged
		s.summaryPathKeys[pathKey] = key
		return merged
	}

	// Evict previous (mtime, size) key for the same sourcePath to prevent unbounded growth.
	if oldKey, existed := s.summaryPathKeys[pathKey]; existed && oldKey != key {
		delete(s.summaryCache, oldKey)
	}
	s.summaryCache[key] = fresh
	s.summaryPathKeys[pathKey] = key
	return fresh
}

func (s *Store) updateCachedSummaryFromSessionLocked(enriched ir.TraceSessionSummary) {
	pathKey := cleanPathKey(enriched.SourcePath, enriched.ID)
	key := summaryCacheKey{
		sourcePath: pathKey,
		mtimeUnix:  enriched.SourceMtimeUnix,
		sizeBytes:  enriched.SourceSizeBytes,
	}
	if oldKey, existed := s.summaryPathKeys[pathKey]; existed && oldKey != key {
		delete(s.summaryCache, oldKey)
	}
	s.summaryCache[key] = enriched
	s.summaryPathKeys[pathKey] = key

	for i := range s.latestSummaries {
		if s.latestSummaries[i].ID == enriched.ID && s.latestSummaries[i].Agent == enriched.Agent {
			s.latestSummaries[i] = mergeSummaryEnrichment(s.latestSummaries[i], enriched)
			break
		}
	}
}

func mergeSummaryEnrichment(fresh, cached ir.TraceSessionSummary) ir.TraceSessionSummary {
	out := fresh
	if out.Title == "" {
		out.Title = cached.Title
	}
	if out.CWD == "" {
		out.CWD = cached.CWD
	}
	if len(out.Models) == 0 && len(cached.Models) > 0 {
		out.Models = append([]string(nil), cached.Models...)
	}
	if out.StartedAtISO == "" {
		out.StartedAtISO = cached.StartedAtISO
	}
	if out.UpdatedAtISO == "" {
		out.UpdatedAtISO = cached.UpdatedAtISO
	}
	if out.WallDurationMs == nil && cached.WallDurationMs != nil {
		out.WallDurationMs = ir.Int64Ptr(*cached.WallDurationMs)
	}
	if out.RoundCount == nil && cached.RoundCount != nil {
		out.RoundCount = ir.IntPtr(*cached.RoundCount)
	}
	if out.ToolCallCount == nil && cached.ToolCallCount != nil {
		out.ToolCallCount = ir.IntPtr(*cached.ToolCallCount)
	}
	if (out.Integrity == "" || out.Integrity == ir.IntegrityUnknown) && cached.Integrity != "" {
		out.Integrity = cached.Integrity
	}
	if (out.HeadlineHealth == "" || out.HeadlineHealth == ir.HealthUnknown) && cached.HeadlineHealth != "" {
		out.HeadlineHealth = cached.HeadlineHealth
	}
	if out.ParentSessionID == "" {
		out.ParentSessionID = cached.ParentSessionID
	}
	return out
}

func (s *Store) evictLocked() {
	for s.lruList.Len() > s.maxCacheEntries {
		back := s.lruList.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*lruEntry)
		delete(s.lruMap, entry.key)
		s.lruList.Remove(back)
	}
}

func currentFileSig(sum ir.TraceSessionSummary) fileSig {
	if sum.SourcePath != "" {
		if info, err := os.Stat(sum.SourcePath); err == nil {
			if !info.IsDir() {
				return fileSig{
					mtimeNano: info.ModTime().UnixNano(),
					sizeBytes: info.Size(),
					hasStat:   true,
				}
			}
			// For directory-backed sessions (e.g. Kiro Format B), fold direct child files.
			maxMtime := info.ModTime().UnixNano()
			var totalSize int64
			if entries, derr := os.ReadDir(sum.SourcePath); derr == nil {
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					if fi, ferr := e.Info(); ferr == nil {
						totalSize += fi.Size()
						if mt := fi.ModTime().UnixNano(); mt > maxMtime {
							maxMtime = mt
						}
					}
				}
			}
			return fileSig{
				mtimeNano: maxMtime,
				sizeBytes: totalSize,
				hasStat:   true,
			}
		}
	}
	return fileSig{
		mtimeNano: sum.SourceMtimeUnix * int64(time.Second),
		sizeBytes: sum.SourceSizeBytes,
		hasStat:   false,
	}
}

func sortSummariesNewestFirst(summaries []ir.TraceSessionSummary) {
	sort.SliceStable(summaries, func(i, j int) bool {
		ti, oki := summarySortTime(summaries[i])
		tj, okj := summarySortTime(summaries[j])
		if oki && okj {
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
		} else if oki != okj {
			return oki
		}
		si := summarySortString(summaries[i])
		sj := summarySortString(summaries[j])
		if si != sj {
			return si > sj
		}
		if summaries[i].SourceMtimeUnix != summaries[j].SourceMtimeUnix {
			return summaries[i].SourceMtimeUnix > summaries[j].SourceMtimeUnix
		}
		if summaries[i].ID != summaries[j].ID {
			return summaries[i].ID < summaries[j].ID
		}
		return summaries[i].SourcePath < summaries[j].SourcePath
	})
}

func summarySortTime(sum ir.TraceSessionSummary) (time.Time, bool) {
	for _, raw := range []string{sum.UpdatedAtISO, sum.StartedAtISO} {
		if t, ok := parseTimestamp(raw); ok {
			return t, true
		}
	}
	if sum.SourceMtimeUnix > 0 {
		return time.Unix(sum.SourceMtimeUnix, 0).UTC(), true
	}
	return time.Time{}, false
}

func summarySortString(sum ir.TraceSessionSummary) string {
	if sum.UpdatedAtISO != "" {
		return sum.UpdatedAtISO
	}
	return sum.StartedAtISO
}

func parseTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func summaryDedupKey(sum ir.TraceSessionSummary) string {
	if sum.SourcePath != "" {
		return string(sum.Agent) + "|" + cleanPathKey(sum.SourcePath, sum.ID)
	}
	return string(sum.Agent) + "|" + sum.ID
}

func cleanPathKey(sourcePath, fallbackID string) string {
	if sourcePath == "" {
		return fallbackID
	}
	return filepath.Clean(sourcePath)
}

func canonicalPath(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(cleaned); err == nil {
		return abs
	}
	return cleaned
}

func expandHome(p, homeDir string) string {
	if p == "" || homeDir == "" {
		return p
	}
	if p == "~" {
		return homeDir
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(homeDir, p[2:])
	}
	return p
}

func ambiguousMatchError(query string, matches []ir.TraceSessionSummary) error {
	limit := len(matches)
	if limit > 5 {
		limit = 5
	}
	ids := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		ids = append(ids, matches[i].ID)
	}
	suffix := ""
	if len(matches) > limit {
		suffix = fmt.Sprintf(" (+%d more)", len(matches)-limit)
	}
	return fmt.Errorf("ambiguous session prefix %q matches %d sessions: %s%s", query, len(matches), strings.Join(ids, ", "), suffix)
}
