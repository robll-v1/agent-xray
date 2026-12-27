package export

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-xray/internal/diagnostics"
	"agent-xray/internal/ir"
	"agent-xray/internal/redact"
	"agent-xray/internal/tokens"
)

func buildRichTestSession() (*ir.TraceSession, string, string) {
	secret := "sk-proj-FAKE1234567890abcdef1234567890"
	xss := `<script>alert("xss-中文")</script><img src=x onerror=alert(1)>`

	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:              "sess-html-1",
			Agent:           ir.AgentCodex,
			NativeSessionID: "native-123",
			Title:           "排查上下文压缩 " + xss + " key=" + secret,
			CWD:             "/Users/alice/work/my project",
			Models:          []string{"gpt-5"},
			WallDurationMs:  ir.Int64Ptr(12_500),
			Integrity:       ir.IntegrityConsistent,
		},
		CoverageGaps: []ir.CoverageGap{
			{Code: ir.GapCacheWriteLaneUnreported, Scope: ir.GapScopeSession, Reason: "OpenAI omits cache_write lane"},
		},
		Rounds: []ir.TraceRound{
			{
				RoundIndex:               0,
				ClockDomainID:            "root",
				SpanID:                   "r0",
				Model:                    "gpt-5",
				Usage:                    tokens.NormalizeDisjoint(ir.Int64Ptr(10_000), ir.Int64Ptr(70_000), ir.Int64Ptr(5_000), ir.Int64Ptr(1_000), nil, ir.UsageProviderExact),
				ContextWindowLimitTokens: ir.Int64Ptr(128_000),
			},
			{
				RoundIndex:               1,
				ClockDomainID:            "root",
				SpanID:                   "r1",
				Model:                    "gpt-5",
				Usage:                    tokens.NormalizeDisjoint(ir.Int64Ptr(5_000), ir.Int64Ptr(20_000), ir.Int64Ptr(2_000), ir.Int64Ptr(800), nil, ir.UsageProviderExact),
				ContextWindowLimitTokens: ir.Int64Ptr(128_000),
			},
			{
				RoundIndex:               2,
				ClockDomainID:            "root",
				SpanID:                   "r2",
				Model:                    "gpt-5",
				Usage:                    ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextOccupancyTokens:   ir.Int64Ptr(42_000),
				ContextOccupancyBasis:    ir.OccupancyRuntimeEstimated,
				ContextWindowLimitTokens: ir.Int64Ptr(128_000),
			},
			{
				// Unmeasured gap round -> hatched bar in SVG.
				RoundIndex:               3,
				ClockDomainID:            "root",
				SpanID:                   "r3",
				Model:                    "gpt-5",
				Usage:                    ir.TokenLanes{Basis: ir.UsageUnavailable},
				ContextWindowLimitTokens: ir.Int64Ptr(128_000),
			},
		},
		Spans: []ir.TraceSpan{
			{
				SpanID:        "tc-1",
				ClockDomainID: "root",
				Kind:          ir.SpanToolCall,
				RoundIndex:    ir.IntPtr(0),
				DurationMs:    ir.Int64Ptr(420),
				Outcome:       ir.OutcomeSucceeded,
				Tool: &ir.ToolSpanDetail{
					ToolName:      "bash",
					ToolCategory:  ir.ToolShell,
					OutputBytes:   ir.Int64Ptr(40 * 1024),
					OutputPreview: "中文日志输出 Bearer secret_token_1234567890 " + xss + " /Users/alice/secret.env",
				},
			},
		},
	}

	diagnostics.Analyze(sess)
	return sess, secret, xss
}

func TestRenderHTMLDefaultChineseSecurityRedactionAndSVG(t *testing.T) {
	sess, secret, _ := buildRichTestSession()
	opts := redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"}

	// Default RenderHTML defaults to Chinese ("zh").
	rawHTML, err := RenderHTML(sess, opts)
	if err != nil {
		t.Fatalf("RenderHTML failed: %v", err)
	}
	doc := string(rawHTML)

	// 1. Strict CSP, zh-CN lang attribute, and ZERO JavaScript!
	wantCSP := `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">`
	if !strings.Contains(doc, wantCSP) {
		t.Fatalf("missing strict CSP header")
	}
	if !strings.Contains(doc, `<html lang="zh-CN">`) {
		t.Fatalf("expected <html lang=\"zh-CN\"> in default Chinese HTML")
	}
	if strings.Contains(strings.ToLower(doc), "<script") {
		t.Fatalf("raw <script tag found in exported HTML!")
	}
	if !strings.Contains(doc, "&lt;script&gt;alert(&#34;xss-中文&#34;)&lt;/script&gt;") {
		t.Fatalf("expected CJK XSS payload to be properly HTML-escaped")
	}

	// 2. Redaction guarantees: zero raw secrets or home dir leaks.
	for _, leak := range []string{secret, "secret_token_1234567890", "/Users/alice"} {
		if strings.Contains(doc, leak) {
			t.Fatalf("unredacted secret/path %q leaked into HTML export", leak)
		}
	}

	// 3. Required Chinese headings, KPI labels, badges, and canonical technical IDs.
	if len(sess.CoverageGaps) == 0 {
		t.Fatalf("expected at least 1 coverage gap")
	}
	for _, want := range []string{
		"上下文心电图 (Context ECG)",
		"压缩与缓存断裂台账",
		"诊断发现",
		"规则覆盖矩阵",
		"时间轴摘要",
		"总耗时 / 工作耗时",
		"计费输入车道",
		"计费输出 / 思考",
		"缓存命中率",
		"峰值上下文",
		"压缩 / 缓存断裂",
		fmt.Sprintf("覆盖缺口 (%d)", len(sess.CoverageGaps)),
		"已脱敏:",
		string(ir.GapCacheWriteLaneUnreported),
		string(ir.RuleCompactionThrashing),
		string(ir.RuleLargeToolOutputAssassin),
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("expected Chinese HTML export to contain %q", want)
		}
	}

	// 4. Embedded inline SVG Context ECG elements in Chinese.
	for _, svgPart := range []string{
		"<svg ",
		`id="unmeasured-hatch"`,
		`fill="url(#unmeasured-hatch)"`,
		`stroke-dasharray="6,4"`,
		"100% 上限",
		"75% 警戒",
		"缓存读取",
		"未采集缺口",
		"上下文压缩",
		"缓存断裂",
	} {
		if !strings.Contains(doc, svgPart) {
			t.Errorf("expected Chinese SVG element/label %q in exported HTML", svgPart)
		}
	}

	// 5. WriteHTMLFile writes cleanly to a path containing spaces.
	outPath := filepath.Join(t.TempDir(), "sub dir", "中文 报告 snapshot.html")
	if err := WriteHTMLFile(sess, outPath, opts); err != nil {
		t.Fatalf("WriteHTMLFile failed: %v", err)
	}
	diskBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read back written HTML: %v", err)
	}
	if string(diskBytes) != doc {
		t.Fatalf("written HTML differs from RenderHTML output")
	}
}

func TestRenderHTMLWithOptionsEnglishMode(t *testing.T) {
	sess, secret, _ := buildRichTestSession()
	rOpts := redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"}
	opts := RenderOptions{Redact: rOpts, Lang: "en"}

	rawHTML, err := RenderHTMLWithOptions(sess, opts)
	if err != nil {
		t.Fatalf("RenderHTMLWithOptions(en) failed: %v", err)
	}
	doc := string(rawHTML)

	if !strings.Contains(doc, `<html lang="en">`) {
		t.Fatalf("expected <html lang=\"en\"> in English mode")
	}
	if strings.Contains(strings.ToLower(doc), "<script") {
		t.Fatalf("raw <script tag found in English HTML!")
	}
	if strings.Contains(doc, secret) || strings.Contains(doc, "/Users/alice") {
		t.Fatalf("secret or home path leaked into English HTML")
	}

	for _, want := range []string{
		"Context ECG (Stacked Disjoint Token Lanes)",
		"Compaction &amp; Cache Break Ledger",
		"Diagnostic Findings",
		"Rule Coverage Matrix",
		"Timeline &amp; Tool Calls",
		"Wall / Work Time",
		"Billed Input Lanes",
		"Billed Output / Reasoning",
		"Prompt Cache Hit",
		"Peak Context Occupancy",
		"Compactions / Breaks",
		fmt.Sprintf("Coverage Gaps Detected (%d)", len(sess.CoverageGaps)),
		"Redacted:",
		"100% limit",
		"75% warn",
		"Cache Read",
		"Unmeasured Gap",
		"Compaction",
		string(ir.GapCacheWriteLaneUnreported),
		string(ir.RuleCompactionThrashing),
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("expected English HTML export to contain %q", want)
		}
	}

	outPath := filepath.Join(t.TempDir(), "report-en.html")
	if err := WriteHTMLFileWithOptions(sess, outPath, opts); err != nil {
		t.Fatalf("WriteHTMLFileWithOptions(en) failed: %v", err)
	}
	diskBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read back en HTML: %v", err)
	}
	if string(diskBytes) != doc {
		t.Fatalf("WriteHTMLFileWithOptions(en) output differs from RenderHTMLWithOptions(en)")
	}
}

func TestRenderHTMLKiroNilMetricsNeverShowZeroOrNaN(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:        "kiro-empty-tokens",
			Agent:     ir.AgentKiro,
			Integrity: ir.IntegrityConsistent,
		},
		CoverageGaps: []ir.CoverageGap{
			{Code: ir.GapTokenUsageUnreported, Scope: ir.GapScopeSession, Reason: "Kiro hardcoded 0"},
		},
	}
	diagnostics.Analyze(sess)

	for _, lang := range []string{"zh", "en"} {
		raw, err := RenderHTMLWithOptions(sess, RenderOptions{Redact: redact.DefaultOptions(), Lang: lang})
		if err != nil {
			t.Fatalf("RenderHTMLWithOptions(%s) failed: %v", lang, err)
		}
		doc := string(raw)
		if strings.Contains(doc, "NaN") || strings.Contains(doc, "Inf") {
			t.Fatalf("[%s] found NaN or Inf in HTML output", lang)
		}
		if !strings.Contains(doc, "skipped_coverage_gap") {
			t.Fatalf("[%s] expected Rule Coverage Matrix to preserve canonical skipped_coverage_gap", lang)
		}
		if !strings.Contains(doc, "token_usage_unreported") {
			t.Fatalf("[%s] expected Coverage Gaps banner to preserve canonical token_usage_unreported", lang)
		}
	}
}

func TestRenderHTMLPreRedactedCountsAndBilledInputLanes(t *testing.T) {
	// Case 1: Session already redacted by adapter/CLI with RedactionCounts + all 3 disjoint input lanes.
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:        "pre-redacted-1",
			Agent:     ir.AgentClaudeCode,
			Title:     "修复缓存断裂 (synthetic key=[REDACTED:API_KEY])",
			CWD:       "/Users/alice/work/repo",
			Integrity: ir.IntegrityConsistent,
		},
		Redacted: true,
		RedactionCounts: map[string]int{
			"api_key": 2,
			"bearer":  1,
		},
		Totals: ir.SessionTotals{
			BilledUsage: ir.BilledUsageTotals{
				FreshInput:    ir.LaneSubtotal{Sum: ir.Int64Ptr(319_000), Reported: 10, Observed: 10},
				CacheRead:     ir.LaneSubtotal{Sum: ir.Int64Ptr(887_000), Reported: 10, Observed: 10},
				CacheCreation: ir.LaneSubtotal{Sum: ir.Int64Ptr(149_000), Reported: 10, Observed: 10},
				Output:        ir.LaneSubtotal{Sum: ir.Int64Ptr(25_000), Reported: 10, Observed: 10},
			},
		},
	}

	opts := redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"}

	// Default Chinese mode: 3 pre-redacted + 1 home_dir from CWD = 4 items.
	rawZH, err := RenderHTML(sess, opts)
	if err != nil {
		t.Fatalf("RenderHTML(zh) failed: %v", err)
	}
	docZH := string(rawZH)
	if !strings.Contains(docZH, "已脱敏: 4 项") {
		t.Fatalf("expected '已脱敏: 4 项' including session.RedactionCounts + CWD home_dir, got doc snippet:\n%s", docZH[:min(len(docZH), 1400)])
	}

	// English mode parity: Redacted: 4 item(s).
	rawEN, err := RenderHTMLWithOptions(sess, RenderOptions{Redact: opts, Lang: "en"})
	if err != nil {
		t.Fatalf("RenderHTMLWithOptions(en) failed: %v", err)
	}
	docEN := string(rawEN)
	if !strings.Contains(docEN, "Redacted: 4 item(s)") {
		t.Fatalf("expected 'Redacted: 4 item(s)' in English mode, got doc snippet:\n%s", docEN[:min(len(docEN), 1400)])
	}

	// Billed Input Lanes KPI must sum all 3 disjoint lanes: 319K + 887K + 149K = 1,355,000 => 1.35M in both zh & en.
	wantTotal := fmtTokens(319_000 + 887_000 + 149_000)
	for name, doc := range map[string]string{"zh": docZH, "en": docEN} {
		if !strings.Contains(doc, `<div class="kpi-val mono">`+wantTotal+`</div>`) {
			t.Fatalf("[%s] expected Billed Input Lanes KPI to display 3-lane sum %q", name, wantTotal)
		}
	}

	// Case 2: CacheCreation unreported (nil) => lower-bound ≥ prefix matching TUI formatBilledInputKPI.
	partial := *sess
	partial.Totals.BilledUsage.CacheCreation = ir.LaneSubtotal{Sum: nil, Reported: 0, Observed: 10}
	rawPartial, err := RenderHTML(&partial, opts)
	if err != nil {
		t.Fatalf("RenderHTML partial failed: %v", err)
	}
	wantPartial := "≥" + fmtTokens(319_000+887_000)
	if !strings.Contains(string(rawPartial), `<div class="kpi-val mono">`+wantPartial+`</div>`) {
		t.Fatalf("expected lower-bound Billed Input Lanes KPI %q when CacheCreation is nil", wantPartial)
	}
}

func TestRenderHTMLWithOptionsEmptyLangDefaultsToZHAndRedactionOff(t *testing.T) {
	sess := &ir.TraceSession{
		TraceSessionSummary: ir.TraceSessionSummary{
			ID:        "empty-rounds-1",
			Agent:     ir.AgentAstra,
			Title:     "空白会话 <测试>",
			Integrity: ir.IntegrityConsistent,
		},
	}

	rawZH, err := RenderHTMLWithOptions(sess, RenderOptions{
		Redact: redact.Options{RedactSecrets: false, MaskHomeDir: false},
		Lang:   "",
	})
	if err != nil {
		t.Fatalf("RenderHTMLWithOptions(empty lang) failed: %v", err)
	}
	docZH := string(rawZH)
	for _, want := range []string{
		`<html lang="zh-CN">`,
		"空白会话 &lt;测试&gt;",
		"脱敏: 关闭",
		"该会话未记录模型轮次",
	} {
		if !strings.Contains(docZH, want) {
			t.Errorf("expected default-zh empty session HTML to contain %q", want)
		}
	}

	rawEN, err := RenderHTMLWithOptions(sess, RenderOptions{
		Redact: redact.Options{RedactSecrets: false, MaskHomeDir: false},
		Lang:   "en",
	})
	if err != nil {
		t.Fatalf("RenderHTMLWithOptions(en) failed: %v", err)
	}
	docEN := string(rawEN)
	for _, want := range []string{
		`<html lang="en">`,
		"Redaction: OFF",
		"No model rounds recorded in session",
	} {
		if !strings.Contains(docEN, want) {
			t.Errorf("expected en empty session HTML to contain %q", want)
		}
	}
}

func TestRenderHTMLStoryTopFilesAndHotspotsCraft(t *testing.T) {
	sess, secret, _ := buildRichTestSession()
	// Add model round + read/edit tool spans to populate Story, Top Touched Files, and Time/Bytes Hotspots.
	sess.Spans = append(sess.Spans,
		ir.TraceSpan{
			SpanID:        "r0",
			ClockDomainID: "root",
			Kind:          ir.SpanModelRound,
			RoundIndex:    ir.IntPtr(0),
			StartOffsetMs: ir.Int64Ptr(0),
			EndOffsetMs:   ir.Int64Ptr(2_400),
			DurationMs:    ir.Int64Ptr(2_400),
			Outcome:       ir.OutcomeSucceeded,
		},
		ir.TraceSpan{
			SpanID:        "tc-read-1",
			ParentSpanID:  "r0",
			ClockDomainID: "root",
			Kind:          ir.SpanToolCall,
			RoundIndex:    ir.IntPtr(0),
			StartOffsetMs: ir.Int64Ptr(2_400),
			EndOffsetMs:   ir.Int64Ptr(2_600),
			DurationMs:    ir.Int64Ptr(200),
			Outcome:       ir.OutcomeSucceeded,
			Tool: &ir.ToolSpanDetail{
				ToolName:     "Read",
				ToolCategory: ir.ToolRead,
				TargetPath:   "/Users/alice/work/repo/pkg/engine/state.go",
				OutputBytes:  ir.Int64Ptr(18 * 1024),
			},
		},
		ir.TraceSpan{
			SpanID:        "tc-edit-1",
			ParentSpanID:  "r0",
			ClockDomainID: "root",
			Kind:          ir.SpanToolCall,
			RoundIndex:    ir.IntPtr(0),
			StartOffsetMs: ir.Int64Ptr(2_600),
			EndOffsetMs:   ir.Int64Ptr(2_900),
			DurationMs:    ir.Int64Ptr(300),
			Outcome:       ir.OutcomeSucceeded,
			Tool: &ir.ToolSpanDetail{
				ToolName:     "Edit",
				ToolCategory: ir.ToolWriteEdit,
				TargetPath:   "/Users/alice/work/repo/pkg/engine/worker.go",
				OutputBytes:  ir.Int64Ptr(96),
			},
		},
	)
	diagnostics.Analyze(sess)

	opts := redact.Options{RedactSecrets: true, MaskHomeDir: true, HomeDir: "/Users/alice"}

	rawZH, err := RenderHTML(sess, opts)
	if err != nil {
		t.Fatalf("RenderHTML(zh) failed: %v", err)
	}
	docZH := string(rawZH)

	for _, forbidden := range []string{"<script", "ZgotmplZ", "NaN", "Inf", secret, "/Users/alice"} {
		if strings.Contains(docZH, forbidden) {
			t.Fatalf("ZH HTML contains forbidden token %q", forbidden)
		}
	}
	for _, want := range []string{
		"会话故事与活跃耗时",
		"高频触达文件",
		"性能与体积热点 (pprof)",
		"耗时热点 (Time)",
		"输出体积热点 (Bytes)",
		"engine/worker.go",
		"engine/state.go",
		"llm:gpt-5",
		"rd:engine/state.go",
		"wr:engine/worker.go",
		`class="bar-fill bar-time"`,
		`class="bar-fill bar-bytes"`,
		`style="width: 100.0%"`,
	} {
		if !strings.Contains(docZH, want) {
			t.Errorf("expected ZH HTML to contain %q", want)
		}
	}

	rawEN, err := RenderHTMLWithOptions(sess, RenderOptions{Redact: opts, Lang: "en"})
	if err != nil {
		t.Fatalf("RenderHTMLWithOptions(en) failed: %v", err)
	}
	docEN := string(rawEN)
	for _, forbidden := range []string{"<script", "ZgotmplZ", "NaN", "Inf", secret, "/Users/alice"} {
		if strings.Contains(docEN, forbidden) {
			t.Fatalf("EN HTML contains forbidden token %q", forbidden)
		}
	}
	for _, want := range []string{
		"Session Story &amp; Active Time",
		"Top Touched Files",
		"pprof Hotspot Breakdown",
		"Time Hotspots (Time)",
		"Output Bloat Hotspots (Bytes)",
		"engine/worker.go",
		"llm:gpt-5",
	} {
		if !strings.Contains(docEN, want) {
			t.Errorf("expected EN HTML to contain %q", want)
		}
	}
}
