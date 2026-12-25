package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-xray/internal/adapters"
	"agent-xray/internal/ir"
)

type fakeAdapter struct {
	kind         ir.AgentKind
	defaultRoots []string
	discoverFn   func(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error)
	parseFn      func(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error)

	discoverCalls atomic.Int64
	parseCalls    atomic.Int64
}

func (f *fakeAdapter) Kind() ir.AgentKind { return f.kind }

func (f *fakeAdapter) DefaultRoots(homeDir string) []string {
	if len(f.defaultRoots) > 0 {
		return f.defaultRoots
	}
	return []string{filepath.Join(homeDir, "."+string(f.kind))}
}

func (f *fakeAdapter) Discover(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
	f.discoverCalls.Add(1)
	if f.discoverFn != nil {
		return f.discoverFn(roots, opts)
	}
	return nil, nil
}

func (f *fakeAdapter) Parse(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	f.parseCalls.Add(1)
	if f.parseFn != nil {
		return f.parseFn(summary, opts)
	}
	return &ir.TraceSession{
		TraceSessionSummary: summary,
		IRVersion:           ir.IRVersion,
	}, nil
}

func TestDiscoverAllMergesSortsAndCachesSummaries(t *testing.T) {
	tmp := t.TempDir()
	f1 := filepath.Join(tmp, "s1.jsonl")
	f2 := filepath.Join(tmp, "s2.jsonl")
	f3 := filepath.Join(tmp, "s3.jsonl")
	for _, p := range []string{f1, f2, f3} {
		if err := os.WriteFile(p, []byte("{\"type\":\"turn\"}\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	aCodex := &fakeAdapter{
		kind: ir.AgentCodex,
		discoverFn: func(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
			return []ir.TraceSessionSummary{
				{
					ID:           "codex:old",
					Agent:        ir.AgentCodex,
					SourcePath:   f1,
					StartedAtISO: "2026-01-01T10:00:00Z",
					UpdatedAtISO: "2026-01-01T10:05:00Z",
				},
				{
					ID:           "codex:newest",
					Agent:        ir.AgentCodex,
					SourcePath:   f2,
					StartedAtISO: "2026-01-03T10:00:00Z",
					UpdatedAtISO: "2026-01-03T12:00:00Z",
				},
			}, nil
		},
	}
	aAstra := &fakeAdapter{
		kind: ir.AgentAstra,
		discoverFn: func(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
			return []ir.TraceSessionSummary{
				{
					ID:           "astra:mid",
					Agent:        ir.AgentAstra,
					SourcePath:   f3,
					StartedAtISO: "2026-01-02T09:00:00Z",
				},
			}, nil
		},
	}
	aBroken := &fakeAdapter{
		kind: ir.AgentKiro,
		discoverFn: func(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
			return nil, errors.New("permission denied")
		},
	}

	analyzeCalls := 0
	store := NewStore(
		[]adapters.Adapter{aCodex, aAstra, aBroken},
		tmp,
		func(sess *ir.TraceSession) {
			analyzeCalls++
			sess.HeadlineHealth = ir.HealthWarning
			sess.RoundCount = ir.IntPtr(7)
		},
		adapters.DefaultParseOptions(),
		nil,
	)

	sums, errs := store.DiscoverAll(context.Background())
	if len(errs) != 1 || errs[0].Agent != ir.AgentKiro {
		t.Fatalf("expected 1 kiro error, got %+v", errs)
	}
	if len(sums) != 3 {
		t.Fatalf("expected 3 summaries, got %d", len(sums))
	}
	gotOrder := []string{sums[0].ID, sums[1].ID, sums[2].ID}
	wantOrder := []string{"codex:newest", "astra:mid", "codex:old"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("order mismatch: got %v, want %v", gotOrder, wantOrder)
		}
	}

	// Load one session so its summary becomes enriched and cached by (sourcePath, mtime, size).
	sess, err := store.LoadSession(context.Background(), sums[0], adapters.DefaultParseOptions())
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if analyzeCalls != 1 || sess.HeadlineHealth != ir.HealthWarning {
		t.Fatalf("expected analyzeFn to run once and set HealthWarning, got calls=%d health=%s", analyzeCalls, sess.HeadlineHealth)
	}

	// Second DiscoverAll with unchanged (mtime, size) should preserve enriched summary metadata.
	sums2, _ := store.DiscoverAll(context.Background())
	if sums2[0].HeadlineHealth != ir.HealthWarning || sums2[0].RoundCount == nil || *sums2[0].RoundCount != 7 {
		t.Fatalf("expected summary cache to preserve enriched fields, got %+v", sums2[0])
	}

	// Mutating f2 changes (mtime, size), invalidating summary cache on next DiscoverAll.
	if err := os.WriteFile(f2, []byte("{\"type\":\"turn\"}\n{\"type\":\"turn2\"}\n"), 0o644); err != nil {
		t.Fatalf("rewrite f2: %v", err)
	}
	sums3, _ := store.DiscoverAll(context.Background())
	if sums3[0].HeadlineHealth == ir.HealthWarning {
		t.Fatalf("expected modified file to invalidate summary cache, got %+v", sums3[0])
	}
}

func TestLRUEvictionAndMtimeSizeInvalidation(t *testing.T) {
	tmp := t.TempDir()
	files := make([]string, 4)
	for i := 0; i < 4; i++ {
		p := filepath.Join(tmp, fmt.Sprintf("sess-%d.jsonl", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("{\"id\":%d}\n", i)), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		files[i] = p
	}

	var parsedIDs []string
	var mu sync.Mutex
	ad := &fakeAdapter{
		kind: ir.AgentCodex,
		parseFn: func(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
			mu.Lock()
			parsedIDs = append(parsedIDs, summary.ID)
			mu.Unlock()
			return &ir.TraceSession{
				TraceSessionSummary: summary,
				IRVersion:           ir.IRVersion,
			}, nil
		},
	}

	store := NewStore([]adapters.Adapter{ad}, tmp, nil, adapters.DefaultParseOptions(), nil)
	store.SetLRUCapacity(2)
	opts := adapters.DefaultParseOptions()
	ctx := context.Background()

	mkSum := func(i int) ir.TraceSessionSummary {
		return ir.TraceSessionSummary{
			ID:         fmt.Sprintf("codex:%d", i),
			Agent:      ir.AgentCodex,
			SourcePath: files[i],
		}
	}

	// Load 0, then 1 -> cache holds [1, 0].
	if _, err := store.LoadSession(ctx, mkSum(0), opts); err != nil {
		t.Fatalf("load 0: %v", err)
	}
	if _, err := store.LoadSession(ctx, mkSum(1), opts); err != nil {
		t.Fatalf("load 1: %v", err)
	}
	if store.CacheLen() != 2 {
		t.Fatalf("expected cache len 2, got %d", store.CacheLen())
	}

	// Touch 0 -> cache hit, order becomes [0, 1].
	if _, err := store.LoadSession(ctx, mkSum(0), opts); err != nil {
		t.Fatalf("reload 0: %v", err)
	}
	if ad.parseCalls.Load() != 2 {
		t.Fatalf("expected cache hit for 0 (total parses 2), got %d", ad.parseCalls.Load())
	}

	// Load 2 -> evicts LRU entry 1, cache holds [2, 0].
	if _, err := store.LoadSession(ctx, mkSum(2), opts); err != nil {
		t.Fatalf("load 2: %v", err)
	}
	if store.CacheLen() != 2 || ad.parseCalls.Load() != 3 {
		t.Fatalf("expected len=2 parses=3, got len=%d parses=%d", store.CacheLen(), ad.parseCalls.Load())
	}

	// 0 should still be cached (no new parse).
	if _, err := store.LoadSession(ctx, mkSum(0), opts); err != nil {
		t.Fatalf("reload 0 after eviction: %v", err)
	}
	if ad.parseCalls.Load() != 3 {
		t.Fatalf("expected 0 still cached, got parses=%d", ad.parseCalls.Load())
	}

	// 1 was evicted, so loading 1 must re-parse (evicting 2).
	if _, err := store.LoadSession(ctx, mkSum(1), opts); err != nil {
		t.Fatalf("reload 1 after eviction: %v", err)
	}
	if ad.parseCalls.Load() != 4 {
		t.Fatalf("expected 1 to re-parse, got parses=%d", ad.parseCalls.Load())
	}

	// Append to file 0 -> size changes -> must invalidate cache and re-parse!
	f, err := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString("{\"extra\":true}\n"); err != nil {
		_ = f.Close()
		t.Fatalf("append: %v", err)
	}
	_ = f.Close()

	if _, err := store.LoadSession(ctx, mkSum(0), opts); err != nil {
		t.Fatalf("reload 0 after size change: %v", err)
	}
	if ad.parseCalls.Load() != 5 {
		t.Fatalf("expected size change to invalidate cache (parses=5), got %d", ad.parseCalls.Load())
	}

	// Same size, only mtime changed -> must also invalidate cache!
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(files[0], future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if _, err := store.LoadSession(ctx, mkSum(0), opts); err != nil {
		t.Fatalf("reload 0 after mtime change: %v", err)
	}
	if ad.parseCalls.Load() != 6 {
		t.Fatalf("expected mtime change to invalidate cache (parses=6), got %d", ad.parseCalls.Load())
	}

	// Toggling Redact option must NOT collide with redacted cache entry.
	noRedact := opts
	noRedact.Redact = false
	if _, err := store.LoadSession(ctx, mkSum(0), noRedact); err != nil {
		t.Fatalf("load 0 noRedact: %v", err)
	}
	if ad.parseCalls.Load() != 7 {
		t.Fatalf("expected different Redact option to re-parse (parses=7), got %d", ad.parseCalls.Load())
	}
}

func TestResolveSessionExactPrefixAndDirectPath(t *testing.T) {
	tmp := t.TempDir()
	directCodex := filepath.Join(tmp, "external-trace.jsonl")
	if err := os.WriteFile(directCodex, []byte(`{"type":"session_meta","payload":{"id":"abc"}}`+"\n"), 0o644); err != nil {
		t.Fatalf("write direct codex: %v", err)
	}
	knownFile := filepath.Join(tmp, "known.jsonl")
	if err := os.WriteFile(knownFile, []byte(`{"type":"session_meta"}`+"\n"), 0o644); err != nil {
		t.Fatalf("write known: %v", err)
	}

	aCodex := &fakeAdapter{
		kind: ir.AgentCodex,
		discoverFn: func(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
			return []ir.TraceSessionSummary{
				{ID: "codex:1111aaaa", NativeSessionID: "1111aaaa", Agent: ir.AgentCodex, SourcePath: knownFile},
				{ID: "codex:1111bbbb", NativeSessionID: "1111bbbb", Agent: ir.AgentCodex, SourcePath: filepath.Join(tmp, "b.jsonl")},
				{ID: "codex:9999unique", NativeSessionID: "9999unique", Agent: ir.AgentCodex, SourcePath: filepath.Join(tmp, "u.jsonl")},
			}, nil
		},
	}
	aClaude := &fakeAdapter{kind: ir.AgentClaudeCode}

	overrideRoot := filepath.Join(tmp, "custom-codex")
	store := NewStore(
		[]adapters.Adapter{aCodex, aClaude},
		tmp,
		nil,
		adapters.DefaultParseOptions(),
		map[ir.AgentKind][]string{
			ir.AgentCodex: {overrideRoot},
		},
	)

	// AllowedRoots contains overrideRoot + claude default root (and NOT codex default root).
	roots := store.AllowedRoots()
	hasOverride := false
	hasClaude := false
	for _, r := range roots {
		if r == overrideRoot {
			hasOverride = true
		}
		if r == filepath.Join(tmp, "."+string(ir.AgentClaudeCode)) {
			hasClaude = true
		}
	}
	if !hasOverride || !hasClaude {
		t.Fatalf("unexpected AllowedRoots: %v", roots)
	}

	// Exact ID match.
	s, err := store.ResolveSession("codex:9999unique")
	if err != nil || s.ID != "codex:9999unique" {
		t.Fatalf("exact match failed: %+v err=%v", s, err)
	}

	// Unique prefix match (on NativeSessionID too).
	s, err = store.ResolveSession("9999u")
	if err != nil || s.ID != "codex:9999unique" {
		t.Fatalf("unique prefix match failed: %+v err=%v", s, err)
	}

	// Ambiguous prefix match returns error.
	if _, err := store.ResolveSession("codex:1111"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous error, got %v", err)
	}

	// Direct known path returns discovered summary.
	s, err = store.ResolveSession(knownFile)
	if err != nil || s.ID != "codex:1111aaaa" {
		t.Fatalf("known file path match failed: %+v err=%v", s, err)
	}

	// Direct external local file path auto-detects agent via header sniffing and adds its dir to AllowedRoots.
	s, err = store.ResolveSession(directCodex)
	if err != nil {
		t.Fatalf("direct external file failed: %v", err)
	}
	if s.Agent != ir.AgentCodex || s.SourcePath != directCodex {
		t.Fatalf("unexpected direct summary: %+v", s)
	}
}

func TestStoreConcurrencyRaceSafe(t *testing.T) {
	tmp := t.TempDir()
	files := make([]string, 8)
	for i := range files {
		p := filepath.Join(tmp, fmt.Sprintf("race-%d.jsonl", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("{\"i\":%d}\n", i)), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		files[i] = p
	}

	ad := &fakeAdapter{
		kind: ir.AgentCodex,
		discoverFn: func(roots []string, opts adapters.ParseOptions) ([]ir.TraceSessionSummary, error) {
			out := make([]ir.TraceSessionSummary, len(files))
			for i, p := range files {
				out[i] = ir.TraceSessionSummary{
					ID:         fmt.Sprintf("codex:race-%d", i),
					Agent:      ir.AgentCodex,
					SourcePath: p,
				}
			}
			return out, nil
		},
		parseFn: func(summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
			time.Sleep(2 * time.Millisecond)
			return &ir.TraceSession{
				TraceSessionSummary: summary,
				IRVersion:           ir.IRVersion,
			}, nil
		},
	}

	store := NewStore(
		[]adapters.Adapter{ad},
		tmp,
		func(sess *ir.TraceSession) {
			sess.HeadlineHealth = ir.HealthHealthy
		},
		adapters.DefaultParseOptions(),
		nil,
	)
	store.SetLRUCapacity(4)

	ctx := context.Background()
	sums, errs := store.DiscoverAll(ctx)
	if len(errs) != 0 || len(sums) != len(files) {
		t.Fatalf("initial discover failed: len=%d errs=%v", len(sums), errs)
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 0; step < 15; step++ {
				if step%5 == 0 {
					_, _ = store.DiscoverAll(ctx)
				}
				target := sums[(id+step)%len(sums)]
				sess, err := store.LoadSession(ctx, target, adapters.DefaultParseOptions())
				if err != nil {
					t.Errorf("LoadSession error: %v", err)
					return
				}
				if sess == nil || sess.ID != target.ID {
					t.Errorf("unexpected session %+v for target %s", sess, target.ID)
					return
				}
				if step%7 == 0 {
					_, _ = store.ResolveSession(target.ID)
					_ = store.AllowedRoots()
				}
			}
		}(g)
	}
	wg.Wait()

	if store.CacheLen() > 4 {
		t.Fatalf("LRU capacity violated: len=%d > 4", store.CacheLen())
	}
}
