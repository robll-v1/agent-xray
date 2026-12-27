// Command agent-xray is a strictly offline, read-only local diagnostic studio
// (Bubble Tea TUI + CLI + zero-JS offline HTML exporter) for local coding agent
// sessions across Astra CLI, Codex CLI, Antigravity, Claude Code, and Kiro CLI.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"agent-xray/internal/adapters"
	"agent-xray/internal/adapters/registry"
	"agent-xray/internal/adapters/sourceutil"
	"agent-xray/internal/diagnostics"
	"agent-xray/internal/diff"
	"agent-xray/internal/export"
	"agent-xray/internal/handoff"
	"agent-xray/internal/hotspot"
	"agent-xray/internal/index"
	"agent-xray/internal/ir"
	"agent-xray/internal/redact"
	"agent-xray/internal/tailer"
	"agent-xray/internal/tui"
)

const appVersion = "0.1.0"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runTUI(nil, stdout, stderr)
	}

	switch args[0] {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "agent-xray %s (pure-Go offline read-only)\n", appVersion)
		return 0
	case "tui":
		return runTUI(args[1:], stdout, stderr)
	case "inspect":
		return runInspect(args[1:], stdout, stderr)
	case "top":
		return runTop(args[1:], stdout, stderr)
	case "handoff":
		return runHandoff(args[1:], stdout, stderr)
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	case "export":
		return runExport(args[1:], stdout, stderr)
	case "smoke":
		return runSmoke(args[1:], stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "-") {
			return runTUI(args, stdout, stderr)
		}
		fmt.Fprintf(stderr, "agent-xray: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `Agent X-Ray — Strictly Offline, Read-Only Coding Agent Diagnostic Studio

Usage:
  agent-xray [tui] [--agent <kind>] [--lang zh|en] [--dir <kind=path>]... [--no-redact]
  agent-xray inspect <id|path> [--lang zh|en] [--json] [--no-redact] [--mask-home] [--dir <kind=path>]...
  agent-xray top <id|path> [--metric time|bytes] [--limit N] [--folded] [--lang zh|en] [--json] [--no-redact] [--mask-home] [--dir <kind=path>]...
  agent-xray handoff <id|path> [--copy] [--lang zh|en] [--no-redact] [--mask-home] [--dir <kind=path>]...
  agent-xray diff <idA> <idB> [--align progress|round] [--lang zh|en] [--json] [--no-redact] [--dir <kind=path>]...
  agent-xray export <id|path> -o <out.html> [--lang zh|en] [--no-redact] [--mask-home] [--dir <kind=path>]...
  agent-xray smoke [--limit N] [--json] [--dir <kind=path>]...

Flags:
  --agent <kind>       Filter initial TUI agent (astra|codex|antigravity|claude_code|kiro)
  --lang <zh|en>       Output/UI language: zh (default, Chinese) or en (English)
  --dir <kind=path>    Override local discovery root for an agent kind (repeatable)
  --no-redact          Disable secret redaction (redaction is ON by default)
  --mask-home          Mask user home directory prefix with ~
  --metric <mode>      Hotspot metric for top: time (default) or bytes
  --folded             Emit Brendan Gregg folded stacks for flamegraph.pl / speedscope (top)
  --copy               Copy generated Markdown handoff brief to system clipboard (handoff)
  --align <mode>       Diff alignment mode: progress (default) or round
  --limit <N>          Max rows for top (default 20) or sessions per agent for smoke (default 5; 0 = all)
  --json               Emit strict RFC-8259 JSON output
  -o <out.html>        Output path for standalone zero-JS offline HTML export
  -h, --help           Show help
  -v, --version        Show version
`)
}

func parseLangFlag(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "zh":
		return "zh", nil
	case "en":
		return "en", nil
	default:
		return "", fmt.Errorf("invalid --lang %q (expected zh or en)", raw)
	}
}

func parseMetricFlag(raw string) (hotspot.Metric, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(hotspot.MetricTime):
		return hotspot.MetricTime, nil
	case string(hotspot.MetricBytes):
		return hotspot.MetricBytes, nil
	default:
		return "", fmt.Errorf("invalid --metric %q (expected time or bytes)", raw)
	}
}

// dirOverrideList collects repeatable --dir <kind=path> CLI flags.
type dirOverrideList struct {
	overrides map[ir.AgentKind][]string
	homeDir   string
}

func (d *dirOverrideList) String() string {
	if d == nil || len(d.overrides) == 0 {
		return ""
	}
	var parts []string
	for k, roots := range d.overrides {
		for _, r := range roots {
			parts = append(parts, fmt.Sprintf("%s=%s", k, r))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (d *dirOverrideList) Set(val string) error {
	val = strings.TrimSpace(val)
	if val == "" {
		return errors.New("empty --dir value; expected <kind>=<path>")
	}
	if d.overrides == nil {
		d.overrides = make(map[ir.AgentKind][]string)
	}
	if eq := strings.IndexByte(val, '='); eq > 0 {
		rawKind := val[:eq]
		rawPath := strings.TrimSpace(val[eq+1:])
		if rawPath == "" {
			return fmt.Errorf("empty path in --dir %q; expected <kind>=<path>", val)
		}
		kind, ok := registry.ParseAgentKind(rawKind)
		if !ok {
			return fmt.Errorf("unknown agent kind %q in --dir %q (expected astra|codex|antigravity|claude_code|kiro)", rawKind, val)
		}
		d.overrides[kind] = append(d.overrides[kind], rawPath)
		return nil
	}

	// Convenience fallback: if a plain existing directory is passed without '=',
	// treat it as an isolated home root containing agent subdirectories.
	info, err := os.Stat(val)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("invalid --dir %q: expected <kind>=<path>", val)
	}
	d.homeDir = val
	return nil
}

// reorderFlagsFirst moves CLI flags (and their values) ahead of positional args
// so Go's stdlib flag.FlagSet accepts flags both before and after positional args.
func reorderFlagsFirst(args []string, valueFlags map[string]bool) []string {
	var flagsPart []string
	var posPart []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posPart = append(posPart, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagsPart = append(flagsPart, arg)
			if strings.Contains(arg, "=") {
				continue
			}
			name := strings.TrimLeft(arg, "-")
			if valueFlags[name] && i+1 < len(args) {
				i++
				flagsPart = append(flagsPart, args[i])
			}
			continue
		}
		posPart = append(posPart, arg)
	}
	return append(flagsPart, posPart...)
}

func resolveHomeDir(override string) string {
	if strings.TrimSpace(override) != "" {
		return filepath.Clean(override)
	}
	if h := strings.TrimSpace(os.Getenv("HOME")); h != "" {
		return filepath.Clean(h)
	}
	h, _ := os.UserHomeDir()
	return filepath.Clean(h)
}

func newStoreAndBackend(homeDir string, opts adapters.ParseOptions, overrides map[ir.AgentKind][]string) (*index.Store, *tuiBackend) {
	store := index.NewStore(
		registry.DefaultAdapters(),
		homeDir,
		makeAnalyzeAndRedactFn(homeDir),
		opts,
		overrides,
	)
	backend := &tuiBackend{
		store:   store,
		homeDir: homeDir,
	}
	return store, backend
}

// makeAnalyzeAndRedactFn runs deterministic diagnostics and guarantees full
// internal/redact coverage across all session previews and finding text when
// Redacted is enabled.
func makeAnalyzeAndRedactFn(homeDir string) func(*ir.TraceSession) {
	return func(sess *ir.TraceSession) {
		if sess == nil {
			return
		}
		diagnostics.Analyze(sess)
		if sess.Redacted {
			applySessionRedaction(sess, redact.Options{
				RedactSecrets: true,
				MaskHomeDir:   false,
				HomeDir:       homeDir,
			})
		}
	}
}

func applySessionRedaction(sess *ir.TraceSession, opts redact.Options) {
	if sess == nil || (!opts.RedactSecrets && !opts.MaskHomeDir) {
		return
	}
	mergeCounts := func(dst, src map[string]int) map[string]int {
		if len(src) == 0 {
			return dst
		}
		if dst == nil {
			dst = make(map[string]int, len(src))
		}
		for k, v := range src {
			dst[k] += v
		}
		return dst
	}
	mask := func(s string) string {
		if s == "" {
			return s
		}
		out, counts := redact.Text(s, opts)
		sess.RedactionCounts = mergeCounts(sess.RedactionCounts, counts)
		return out
	}

	sess.Title = mask(sess.Title)
	for i := range sess.Spans {
		sp := &sess.Spans[i]
		sp.Label = mask(sp.Label)
		sp.TextPreview = mask(sp.TextPreview)
		if sp.Tool != nil {
			sp.Tool.ArgsPreview = mask(sp.Tool.ArgsPreview)
			sp.Tool.OutputPreview = mask(sp.Tool.OutputPreview)
			sp.Tool.CommandSignature = mask(sp.Tool.CommandSignature)
		}
	}
	for i := range sess.Findings {
		f := &sess.Findings[i]
		f.Title = mask(f.Title)
		f.Summary = mask(f.Summary)
		f.RemediationHint = mask(f.RemediationHint)
	}
}

// cloneSessionWithRedaction returns a display copy of sess with home paths (and
// secrets when enabled) masked across all path and text fields without mutating
// the cached TraceSession held in index.Store (preserving live SourcePath for
// TUI ReadPayload / WatchSession).
func cloneSessionWithRedaction(sess *ir.TraceSession, opts redact.Options) *ir.TraceSession {
	if sess == nil || (!opts.RedactSecrets && !opts.MaskHomeDir) {
		return sess
	}
	cp := *sess
	if len(sess.RedactionCounts) > 0 {
		cp.RedactionCounts = make(map[string]int, len(sess.RedactionCounts))
		for k, v := range sess.RedactionCounts {
			cp.RedactionCounts[k] = v
		}
	}

	mergeCounts := func(src map[string]int) {
		if len(src) == 0 {
			return
		}
		if cp.RedactionCounts == nil {
			cp.RedactionCounts = make(map[string]int, len(src))
		}
		for k, v := range src {
			cp.RedactionCounts[k] += v
		}
	}
	mask := func(s string) string {
		if s == "" {
			return s
		}
		out, counts := redact.Text(s, opts)
		mergeCounts(counts)
		return out
	}
	cloneRef := func(ref *ir.SourceByteRef) *ir.SourceByteRef {
		if ref == nil {
			return nil
		}
		r := *ref
		r.FilePath = mask(r.FilePath)
		return &r
	}

	cp.Title = mask(cp.Title)
	cp.CWD = mask(cp.CWD)
	cp.SourcePath = mask(cp.SourcePath)

	if len(sess.Spans) > 0 {
		cp.Spans = make([]ir.TraceSpan, len(sess.Spans))
		for i, sp := range sess.Spans {
			sp.Label = mask(sp.Label)
			sp.TextPreview = mask(sp.TextPreview)
			sp.SourceRef = cloneRef(sp.SourceRef)
			if sp.Tool != nil {
				td := *sp.Tool
				td.TargetPath = mask(td.TargetPath)
				td.CommandSignature = mask(td.CommandSignature)
				td.ArgsPreview = mask(td.ArgsPreview)
				td.OutputPreview = mask(td.OutputPreview)
				td.ErrorKind = mask(td.ErrorKind)
				td.SourceRef = cloneRef(td.SourceRef)
				td.ResultSourceRef = cloneRef(td.ResultSourceRef)
				sp.Tool = &td
			}
			cp.Spans[i] = sp
		}
	}

	if len(sess.Findings) > 0 {
		cp.Findings = make([]ir.DiagnosticFinding, len(sess.Findings))
		for i, f := range sess.Findings {
			f.Title = mask(f.Title)
			f.Summary = mask(f.Summary)
			f.RemediationHint = mask(f.RemediationHint)
			if len(f.Metrics) > 0 {
				f.Metrics = maskAnyMap(f.Metrics, mask)
			}
			cp.Findings[i] = f
		}
	}

	if len(sess.IntegrityIssues) > 0 {
		cp.IntegrityIssues = make([]ir.IntegrityIssue, len(sess.IntegrityIssues))
		for i, issue := range sess.IntegrityIssues {
			issue.Detail = mask(issue.Detail)
			cp.IntegrityIssues[i] = issue
		}
	}

	if len(sess.CoverageGaps) > 0 {
		cp.CoverageGaps = make([]ir.CoverageGap, len(sess.CoverageGaps))
		for i, gap := range sess.CoverageGaps {
			gap.Reason = mask(gap.Reason)
			cp.CoverageGaps[i] = gap
		}
	}

	if opts.RedactSecrets {
		cp.Redacted = true
	}
	return &cp
}

func maskAnyMap(m map[string]any, mask func(string) string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = maskAnyValue(v, mask)
	}
	return out
}

func maskAnyValue(v any, mask func(string) string) any {
	switch x := v.(type) {
	case string:
		return mask(x)
	case []string:
		cp := make([]string, len(x))
		for i, s := range x {
			cp[i] = mask(s)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = maskAnyValue(item, mask)
		}
		return cp
	case map[string]any:
		return maskAnyMap(x, mask)
	default:
		return v
	}
}

// tuiBackend implements tui.Backend using local read-only index, sourceutil,
// redact, diff, export, and tailer packages.
type tuiBackend struct {
	store   *index.Store
	homeDir string
	lang    string
}

func (b *tuiBackend) effectiveLang() string {
	if b != nil && strings.EqualFold(strings.TrimSpace(b.lang), "en") {
		return "en"
	}
	return "zh"
}

var (
	_ tui.Backend         = (*tuiBackend)(nil)
	_ tui.HandoffExporter = (*tuiBackend)(nil)
)

// clipboardWriter copies text to the local system clipboard. Swapped in unit tests.
var clipboardWriter = writeClipboard

type clipboardCandidate struct {
	bin        string
	args       []string
	captureErr bool
}

func clipboardCandidates() []clipboardCandidate {
	if runtime.GOOS == "darwin" {
		return []clipboardCandidate{
			{bin: "pbcopy", captureErr: true},
			{bin: "wl-copy"},
			{bin: "xclip", args: []string{"-selection", "clipboard"}},
		}
	}
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" {
		return []clipboardCandidate{
			{bin: "wl-copy"},
			{bin: "xclip", args: []string{"-selection", "clipboard"}},
			{bin: "pbcopy", captureErr: true},
		}
	}
	return []clipboardCandidate{
		{bin: "xclip", args: []string{"-selection", "clipboard"}},
		{bin: "wl-copy"},
		{bin: "pbcopy", captureErr: true},
	}
}

func writeClipboard(text string) error {
	var lastErr error
	foundAny := false
	for _, cand := range clipboardCandidates() {
		binPath, err := exec.LookPath(cand.bin)
		if err != nil {
			continue
		}
		foundAny = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, binPath, cand.args...)
		cmd.Stdin = strings.NewReader(text)
		var errBuf bytes.Buffer
		if cand.captureErr {
			cmd.Stderr = &errBuf
		}
		runErr := cmd.Run()
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		cancel()
		if runErr == nil {
			return nil
		}
		if timedOut {
			lastErr = fmt.Errorf("clipboard command %q timed out", cand.bin)
			continue
		}
		detail := strings.TrimSpace(errBuf.String())
		if detail != "" {
			lastErr = fmt.Errorf("clipboard command %q failed: %v (%s)", cand.bin, runErr, detail)
		} else {
			lastErr = fmt.Errorf("clipboard command %q failed: %w", cand.bin, runErr)
		}
	}
	if !foundAny {
		return errors.New("clipboard unavailable: none of pbcopy, xclip, or wl-copy found in PATH")
	}
	return lastErr
}

func countLines(s string) int {
	trimmed := strings.TrimRight(s, "\n")
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "\n") + 1
}

func (b *tuiBackend) ListSessions(ctx context.Context) ([]ir.TraceSessionSummary, error) {
	summaries, errs := b.store.DiscoverAll(ctx)
	if len(summaries) == 0 && len(errs) > 0 {
		var msgs []string
		for _, e := range errs {
			msgs = append(msgs, e.Error())
		}
		return nil, errors.New(strings.Join(msgs, "; "))
	}
	return summaries, nil
}

func (b *tuiBackend) LoadSession(ctx context.Context, summary ir.TraceSessionSummary, opts adapters.ParseOptions) (*ir.TraceSession, error) {
	return b.store.LoadSession(ctx, summary, opts)
}

func (b *tuiBackend) ReadPayload(_ context.Context, ref ir.SourceByteRef, opts adapters.ParseOptions, maxBytes int64) (*adapters.SourceWindow, error) {
	var redactFn func(string) (string, map[string]int)
	if opts.Redact || opts.MaskHomeDir {
		rOpts := redact.Options{
			RedactSecrets: opts.Redact,
			MaskHomeDir:   opts.MaskHomeDir,
			HomeDir:       b.homeDir,
		}
		redactFn = func(s string) (string, map[string]int) {
			return redact.Text(s, rOpts)
		}
	}
	return sourceutil.ReadSourceWindow(ref, b.store.AllowedRoots(), maxBytes, redactFn)
}

func (b *tuiBackend) CompareSessions(a, bSess *ir.TraceSession, alignMode string) *ir.SessionDiffReport {
	return diff.Compare(a, bSess, alignMode)
}

func (b *tuiBackend) ExportHTML(session *ir.TraceSession, opts adapters.ParseOptions) (string, error) {
	if session == nil {
		return "", errors.New("cannot export nil session")
	}
	safeID := sanitizeFilenameComponent(session.NativeSessionID)
	if safeID == "" {
		safeID = sanitizeFilenameComponent(session.ID)
	}
	if safeID == "" {
		safeID = "session"
	}
	name := fmt.Sprintf("agent-xray-%s-%s.html", safeID, time.Now().UTC().Format("20060102-150405"))
	outPath := filepath.Join(os.TempDir(), name)

	rOpts := redact.Options{
		RedactSecrets: opts.Redact,
		MaskHomeDir:   opts.MaskHomeDir,
		HomeDir:       b.homeDir,
	}
	if err := export.WriteHTMLFileWithOptions(session, outPath, export.RenderOptions{
		Redact: rOpts,
		Lang:   b.effectiveLang(),
	}); err != nil {
		return "", err
	}
	return outPath, nil
}

func (b *tuiBackend) CopyHandoff(session *ir.TraceSession, opts adapters.ParseOptions, lang string) (int, error) {
	if session == nil {
		return 0, errors.New("cannot generate handoff brief for nil session")
	}
	effectiveLang := strings.TrimSpace(lang)
	if effectiveLang == "" {
		effectiveLang = b.effectiveLang()
	}
	homeDir := ""
	if b != nil {
		homeDir = b.homeDir
	}
	redactOpts := redact.Options{
		RedactSecrets: opts.Redact,
		MaskHomeDir:   opts.MaskHomeDir,
		HomeDir:       homeDir,
	}
	brief := handoff.Generate(session, handoff.Options{
		Redact: redactOpts,
		Lang:   effectiveLang,
	})
	if strings.TrimSpace(brief) == "" {
		return 0, errors.New("generated handoff brief is empty")
	}
	if clipboardWriter == nil {
		return 0, errors.New("clipboard writer is not configured")
	}
	if err := clipboardWriter(brief); err != nil {
		return 0, err
	}
	return countLines(brief), nil
}

func (b *tuiBackend) WatchSession(ctx context.Context, summary ir.TraceSessionSummary, opts adapters.ParseOptions) (<-chan tui.WatchEvent, error) {
	if summary.SourcePath == "" {
		return nil, errors.New("session has no local source path to watch")
	}
	rawCh, err := tailer.Watch(ctx, summary.SourcePath, tailer.DefaultOptions())
	if err != nil {
		return nil, err
	}

	out := make(chan tui.WatchEvent, 16)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-rawCh:
				if !ok {
					return
				}
				msg := tui.WatchEvent{
					LiveState: ev.LiveState,
					Err:       ev.Err,
				}
				if ev.Reparse && ev.LiveState != tailer.StateClosed {
					sess, lerr := b.store.LoadSession(ctx, summary, opts)
					if lerr != nil {
						if errors.Is(lerr, context.Canceled) || errors.Is(lerr, context.DeadlineExceeded) {
							return
						}
						msg.Err = lerr
					} else {
						msg.Session = sess
					}
				}
				select {
				case out <- msg:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

func sanitizeFilenameComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

// ---------------------------------------------------------------------------
// Subcommand: tui
// ---------------------------------------------------------------------------

func runTUI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var agentFlag string
	var langFlag string
	var noRedact bool
	var dirs dirOverrideList
	fs.StringVar(&agentFlag, "agent", "", "Filter initial agent (astra|codex|antigravity|claude_code|kiro)")
	fs.StringVar(&langFlag, "lang", "zh", "UI language: zh (default) or en")
	fs.Var(&dirs, "dir", "Override discovery root for an agent kind (<kind=path>, repeatable)")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction (default: enabled)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray [tui] [--agent <kind>] [--lang zh|en] [--dir <kind=path>]... [--no-redact]")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{"agent": true, "lang": true, "dir": true})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	lang, err := parseLangFlag(langFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray: %v\n", err)
		return 2
	}

	var initialAgent ir.AgentKind
	if strings.TrimSpace(agentFlag) != "" {
		parsed, ok := registry.ParseAgentKind(agentFlag)
		if !ok {
			fmt.Fprintf(stderr, "agent-xray: unknown --agent %q (expected astra|codex|antigravity|claude_code|kiro)\n", agentFlag)
			return 2
		}
		initialAgent = parsed
	}

	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	homeDir := resolveHomeDir(dirs.homeDir)

	_, backend := newStoreAndBackend(homeDir, opts, dirs.overrides)
	backend.lang = lang
	prog := tui.NewProgramWithOptions(backend, tui.Options{
		InitialAgent: initialAgent,
		Redact:       !noRedact,
		Lang:         lang,
	})
	if _, err := prog.Run(); err != nil {
		fmt.Fprintf(stderr, "agent-xray: TUI error: %v\n", err)
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// Subcommand: inspect
// ---------------------------------------------------------------------------

func runInspect(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	var noRedact bool
	var maskHome bool
	var langFlag string
	var dirs dirOverrideList
	fs.BoolVar(&asJSON, "json", false, "Emit strict JSON representation of the analyzed TraceSession")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction")
	fs.BoolVar(&maskHome, "mask-home", false, "Mask user home directory prefix with ~")
	fs.StringVar(&langFlag, "lang", "zh", "Text output language: zh (default) or en")
	fs.Var(&dirs, "dir", "Override discovery root (<kind=path>, repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray inspect <id|path> [--lang zh|en] [--json] [--no-redact] [--mask-home] [--dir <kind=path>]...")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{"dir": true, "lang": true})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	lang, err := parseLangFlag(langFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray inspect: %v\n", err)
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "agent-xray inspect: expected exactly 1 argument <id|path>")
		return 2
	}

	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	opts.MaskHomeDir = maskHome
	homeDir := resolveHomeDir(dirs.homeDir)
	store, _ := newStoreAndBackend(homeDir, opts, dirs.overrides)

	ctx := context.Background()
	summary, err := store.ResolveSessionContext(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray inspect: %v\n", err)
		return 1
	}
	sess, err := store.LoadSession(ctx, summary, opts)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray inspect: load %s: %v\n", summary.ID, err)
		return 1
	}
	if nans := checkSessionFinite(sess); nans > 0 {
		fmt.Fprintf(stderr, "agent-xray inspect: detected %d non-finite float(s) in session %s\n", nans, sess.ID)
		return 1
	}

	displaySess := sess
	if maskHome {
		displaySess = cloneSessionWithRedaction(sess, redact.Options{
			RedactSecrets: !noRedact,
			MaskHomeDir:   true,
			HomeDir:       homeDir,
		})
	}

	if asJSON {
		if err := writeStrictJSON(stdout, displaySess); err != nil {
			fmt.Fprintf(stderr, "agent-xray inspect: marshal json: %v\n", err)
			return 1
		}
		return 0
	}

	printInspectSummary(stdout, displaySess, lang)
	return 0
}

func printInspectSummary(w io.Writer, s *ir.TraceSession, lang string) {
	if lang == "en" {
		printInspectSummaryEN(w, s)
		return
	}
	printInspectSummaryZH(w, s)
}

func printInspectSummaryZH(w io.Writer, s *ir.TraceSession) {
	fmt.Fprintln(w, "══ 会话诊断概览 ══════════════════════════════════════════════════")
	fmt.Fprintf(w, "  会话 ID : %s (%s)\n", s.ID, s.Agent.DisplayName())
	if s.Title != "" {
		fmt.Fprintf(w, "  标题    : %s\n", s.Title)
	}
	fmt.Fprintf(w, "  来源    : %s (%s, %s)\n", s.SourcePath, s.SourceFormat, fmtBytes(s.SourceSizeBytes))
	if len(s.Models) > 0 {
		fmt.Fprintf(w, "  模型    : %s\n", strings.Join(s.Models, ", "))
	}
	redactText := "关"
	if s.Redacted {
		redactText = "开"
	}
	fmt.Fprintf(w, "  状态    : %s (%s)  ·  完整性: %s (%s)  ·  脱敏: %s\n",
		healthZH(s.HeadlineHealth), s.HeadlineHealth,
		integrityZH(s.Integrity), s.Integrity,
		redactText,
	)
	fmt.Fprintf(w, "  耗时    : %s  ·  轮次: %s  ·  工具调用: %s  ·  工具输出: %s\n",
		fmtDurationPtr(s.WallDurationMs),
		fmtIntPtr(s.RoundCount),
		fmtIntPtr(s.ToolCallCount),
		fmtBytes(s.Totals.TotalToolOutputBytes),
	)

	fmt.Fprintln(w)
	fmt.Fprintln(w, "── 计费 Token 车道（严格互斥，“—” 表示未采集） ──")
	peakStr := fmtTokensPtr(s.Totals.PeakContextTokens)
	if s.Totals.PeakContextTokens != nil && s.Totals.PeakContextBasis == ir.OccupancyRuntimeEstimated {
		peakStr = "~" + peakStr + " (运行时估算 runtime_estimated)"
	}
	laneRows := [][]string{
		{"新输入 (Fresh Input)", fmtLane(s.Totals.BilledUsage.FreshInput)},
		{"缓存读取 (Cache Read)", fmtLane(s.Totals.BilledUsage.CacheRead)},
		{"缓存写入 (Cache Write)", fmtLane(s.Totals.BilledUsage.CacheCreation)},
		{"模型输出 (Output)", fmtLane(s.Totals.BilledUsage.Output)},
		{"思考推理 (Reasoning)", fmtLane(s.Totals.BilledUsage.Reasoning)},
		{"缓存命中率", fmtPctPtr(s.Totals.OverallCacheHitRate)},
		{"峰值上下文", peakStr},
		{"上下文压缩", fmt.Sprintf("%d 次", len(s.Compactions))},
		{"缓存断裂", fmt.Sprintf("%d 次", len(s.CacheBreaks))},
	}
	writeAlignedTable(w, laneRows, "  ", 4)

	fmt.Fprintln(w)
	if len(s.Findings) > 0 {
		fmt.Fprintf(w, "── 诊断发现 (%d) ──\n", len(s.Findings))
		for i, f := range s.Findings {
			if i > 0 {
				fmt.Fprintln(w)
			}
			fmt.Fprintf(w, "  [%s] %s [%s]\n", severityZH(f.Severity), f.Title, f.RuleID)
			fmt.Fprintf(w, "        %s\n", f.Summary)
			if f.RemediationHint != "" {
				fmt.Fprintf(w, "        建议：%s\n", f.RemediationHint)
			}
		}
	} else {
		fmt.Fprintln(w, "── 诊断发现 (0) ──")
		fmt.Fprintln(w, "  已评估规则未触发任何告警。")
	}

	if len(s.RuleStatuses) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "── 规则覆盖矩阵 ──")
		rows := make([][]string, 0, len(s.RuleStatuses)+1)
		rows = append(rows, []string{"规则", "状态", "详情"})
		for _, rs := range s.RuleStatuses {
			extra := fmt.Sprintf("发现=%d", rs.FindingCount)
			if len(rs.MissingGaps) > 0 {
				var g []string
				for _, code := range rs.MissingGaps {
					g = append(g, string(code))
				}
				extra = "缺口=" + strings.Join(g, ",")
			}
			rows = append(rows, []string{
				ruleLabelZH(rs.RuleID),
				ruleStatusZH(rs.Status),
				extra,
			})
		}
		writeAlignedTable(w, rows, "  ", 3)
	}

	if len(s.CoverageGaps) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "── 覆盖缺口 (%d) ──\n", len(s.CoverageGaps))
		for _, g := range s.CoverageGaps {
			fmt.Fprintf(w, "  - [%s] (%s): %s\n", g.Code, gapScopeZH(g.Scope), g.Reason)
		}
	}
}

func printInspectSummaryEN(w io.Writer, s *ir.TraceSession) {
	fmt.Fprintf(w, "Session : %s (%s)\n", s.ID, s.Agent.DisplayName())
	if s.Title != "" {
		fmt.Fprintf(w, "Title   : %s\n", s.Title)
	}
	fmt.Fprintf(w, "Source  : %s (%s, %s)\n", s.SourcePath, s.SourceFormat, fmtBytes(s.SourceSizeBytes))
	if len(s.Models) > 0 {
		fmt.Fprintf(w, "Models  : %s\n", strings.Join(s.Models, ", "))
	}
	fmt.Fprintf(w, "Health  : %s | Integrity: %s | Redacted: %t\n", s.HeadlineHealth, s.Integrity, s.Redacted)
	fmt.Fprintf(w, "Wall    : %s | Rounds: %s | Tool Calls: %s | Tool Output: %s\n",
		fmtDurationPtr(s.WallDurationMs),
		fmtIntPtr(s.RoundCount),
		fmtIntPtr(s.ToolCallCount),
		fmtBytes(s.Totals.TotalToolOutputBytes),
	)
	fmt.Fprintln(w)

	fmt.Fprintln(w, "Billed Token Lanes (strictly disjoint; '—' = unmeasured):")
	peakStr := fmtTokensPtr(s.Totals.PeakContextTokens)
	if s.Totals.PeakContextTokens != nil && s.Totals.PeakContextBasis == ir.OccupancyRuntimeEstimated {
		peakStr = "~" + peakStr + " (runtime_estimated)"
	}
	laneRows := [][]string{
		{"Fresh Input", fmtLane(s.Totals.BilledUsage.FreshInput)},
		{"Cache Read", fmtLane(s.Totals.BilledUsage.CacheRead)},
		{"Cache Write", fmtLane(s.Totals.BilledUsage.CacheCreation)},
		{"Output", fmtLane(s.Totals.BilledUsage.Output)},
		{"Reasoning", fmtLane(s.Totals.BilledUsage.Reasoning)},
		{"Cache Hit %", fmtPctPtr(s.Totals.OverallCacheHitRate)},
		{"Peak Context", peakStr},
		{"Compactions", fmt.Sprintf("%d", len(s.Compactions))},
		{"Cache Breaks", fmt.Sprintf("%d", len(s.CacheBreaks))},
	}
	writeAlignedTable(w, laneRows, "  ", 4)

	if len(s.Findings) > 0 {
		fmt.Fprintf(w, "\nDiagnostic Findings (%d):\n", len(s.Findings))
		for _, f := range s.Findings {
			fmt.Fprintf(w, "  [%s] %s (%s): %s\n", strings.ToUpper(string(f.Severity)), f.Title, f.RuleID, f.Summary)
		}
	} else {
		fmt.Fprintln(w, "\nDiagnostic Findings: none")
	}

	if len(s.RuleStatuses) > 0 {
		fmt.Fprintln(w, "\nRule Coverage Matrix:")
		rows := make([][]string, 0, len(s.RuleStatuses))
		for _, rs := range s.RuleStatuses {
			extra := fmt.Sprintf("findings=%d", rs.FindingCount)
			if len(rs.MissingGaps) > 0 {
				var g []string
				for _, code := range rs.MissingGaps {
					g = append(g, string(code))
				}
				extra = "gaps=" + strings.Join(g, ",")
			}
			rows = append(rows, []string{string(rs.RuleID), string(rs.Status), extra})
		}
		writeAlignedTable(w, rows, "  ", 3)
	}

	if len(s.CoverageGaps) > 0 {
		fmt.Fprintf(w, "\nCoverage Gaps (%d):\n", len(s.CoverageGaps))
		for _, g := range s.CoverageGaps {
			fmt.Fprintf(w, "  - %s (%s): %s\n", g.Code, g.Scope, g.Reason)
		}
	}
}

// ---------------------------------------------------------------------------
// Subcommand: top
// ---------------------------------------------------------------------------

func runTop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var metricFlag string
	var limit int
	var folded bool
	var langFlag string
	var asJSON bool
	var noRedact bool
	var maskHome bool
	var dirs dirOverrideList
	fs.StringVar(&metricFlag, "metric", string(hotspot.MetricTime), "Hotspot metric: time (default) or bytes")
	fs.IntVar(&limit, "limit", 20, "Max hotspot rows to display in table mode (0 = all)")
	fs.BoolVar(&folded, "folded", false, "Emit Brendan Gregg folded stacks for flamegraph.pl / speedscope")
	fs.StringVar(&langFlag, "lang", "zh", "Text output language: zh (default) or en")
	fs.BoolVar(&asJSON, "json", false, "Emit strict JSON hotspot.Profile")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction")
	fs.BoolVar(&maskHome, "mask-home", false, "Mask user home directory prefix with ~")
	fs.Var(&dirs, "dir", "Override discovery root (<kind=path>, repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray top <id|path> [--metric time|bytes] [--limit N] [--folded] [--lang zh|en] [--json] [--no-redact] [--mask-home] [--dir <kind=path>]...")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{
		"metric": true,
		"limit":  true,
		"lang":   true,
		"dir":    true,
	})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	lang, err := parseLangFlag(langFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray top: %v\n", err)
		return 2
	}
	metric, err := parseMetricFlag(metricFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray top: %v\n", err)
		return 2
	}
	if limit < 0 {
		fmt.Fprintf(stderr, "agent-xray top: invalid --limit %d (must be >= 0)\n", limit)
		return 2
	}
	if folded && asJSON {
		fmt.Fprintln(stderr, "agent-xray top: --folded and --json cannot be used together")
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "agent-xray top: expected exactly 1 argument <id|path>")
		return 2
	}

	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	opts.MaskHomeDir = maskHome
	homeDir := resolveHomeDir(dirs.homeDir)
	store, _ := newStoreAndBackend(homeDir, opts, dirs.overrides)

	ctx := context.Background()
	summary, err := store.ResolveSessionContext(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray top: %v\n", err)
		return 1
	}
	sess, err := store.LoadSession(ctx, summary, opts)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray top: load %s: %v\n", summary.ID, err)
		return 1
	}

	displaySess := sess
	if maskHome {
		displaySess = cloneSessionWithRedaction(sess, redact.Options{
			RedactSecrets: !noRedact,
			MaskHomeDir:   true,
			HomeDir:       homeDir,
		})
	}

	if folded {
		out := hotspot.FormatFolded(displaySess, metric)
		if out != "" {
			_, _ = io.WriteString(stdout, out)
		}
		return 0
	}

	prof := hotspot.Build(displaySess, metric)
	if asJSON {
		if err := writeStrictJSON(stdout, prof); err != nil {
			fmt.Fprintf(stderr, "agent-xray top: marshal json: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintln(stdout, hotspot.FormatTopTable(prof, limit, lang))
	return 0
}

// ---------------------------------------------------------------------------
// Subcommand: handoff
// ---------------------------------------------------------------------------

func runHandoff(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("handoff", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var copyClip bool
	var langFlag string
	var noRedact bool
	var maskHome bool
	var dirs dirOverrideList
	fs.BoolVar(&copyClip, "copy", false, "Also copy generated Markdown brief to system clipboard")
	fs.StringVar(&langFlag, "lang", "zh", "Brief language: zh (default) or en")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction")
	fs.BoolVar(&maskHome, "mask-home", false, "Mask user home directory prefix with ~")
	fs.Var(&dirs, "dir", "Override discovery root (<kind=path>, repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray handoff <id|path> [--copy] [--lang zh|en] [--no-redact] [--mask-home] [--dir <kind=path>]...")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{
		"lang": true,
		"dir":  true,
	})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	lang, err := parseLangFlag(langFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray handoff: %v\n", err)
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "agent-xray handoff: expected exactly 1 argument <id|path>")
		return 2
	}

	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	opts.MaskHomeDir = maskHome
	homeDir := resolveHomeDir(dirs.homeDir)
	store, _ := newStoreAndBackend(homeDir, opts, dirs.overrides)

	ctx := context.Background()
	summary, err := store.ResolveSessionContext(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray handoff: %v\n", err)
		return 1
	}
	sess, err := store.LoadSession(ctx, summary, opts)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray handoff: load %s: %v\n", summary.ID, err)
		return 1
	}

	redactOpts := redact.Options{
		RedactSecrets: !noRedact,
		MaskHomeDir:   maskHome,
		HomeDir:       homeDir,
	}
	brief := handoff.Generate(sess, handoff.Options{
		Redact: redactOpts,
		Lang:   lang,
	})
	if brief != "" && !strings.HasSuffix(brief, "\n") {
		brief += "\n"
	}
	if _, err := io.WriteString(stdout, brief); err != nil {
		fmt.Fprintf(stderr, "agent-xray handoff: write stdout: %v\n", err)
		return 1
	}

	if copyClip {
		if clipboardWriter == nil {
			fmt.Fprintln(stderr, "agent-xray handoff: clipboard writer is not configured")
			return 1
		}
		if err := clipboardWriter(brief); err != nil {
			fmt.Fprintf(stderr, "agent-xray handoff: copy to clipboard: %v\n", err)
			return 1
		}
		lines := countLines(brief)
		if lang == "en" {
			fmt.Fprintf(stderr, "Copied handoff brief to clipboard (%d lines)\n", lines)
		} else {
			fmt.Fprintf(stderr, "已复制交接摘要到剪贴板（%d 行）\n", lines)
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// Subcommand: diff
// ---------------------------------------------------------------------------

func runDiff(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var alignMode string
	var langFlag string
	var asJSON bool
	var noRedact bool
	var dirs dirOverrideList
	fs.StringVar(&alignMode, "align", "progress", "ECG alignment mode: progress or round")
	fs.StringVar(&langFlag, "lang", "zh", "Text output language: zh (default) or en")
	fs.BoolVar(&asJSON, "json", false, "Emit strict JSON SessionDiffReport")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction")
	fs.Var(&dirs, "dir", "Override discovery root (<kind=path>, repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray diff <idA> <idB> [--align progress|round] [--lang zh|en] [--json] [--no-redact] [--dir <kind=path>]...")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{"align": true, "lang": true, "dir": true})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	lang, err := parseLangFlag(langFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray diff: %v\n", err)
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "agent-xray diff: expected exactly 2 arguments <idA> <idB>")
		return 2
	}
	alignMode = strings.ToLower(strings.TrimSpace(alignMode))
	if alignMode != "progress" && alignMode != "round" {
		fmt.Fprintf(stderr, "agent-xray diff: invalid --align %q (expected progress or round)\n", alignMode)
		return 2
	}

	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	homeDir := resolveHomeDir(dirs.homeDir)
	store, _ := newStoreAndBackend(homeDir, opts, dirs.overrides)
	ctx := context.Background()

	sumA, err := store.ResolveSessionContext(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray diff: resolve A (%q): %v\n", fs.Arg(0), err)
		return 1
	}
	sumB, err := store.ResolveSessionContext(ctx, fs.Arg(1))
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray diff: resolve B (%q): %v\n", fs.Arg(1), err)
		return 1
	}

	sessA, err := store.LoadSession(ctx, sumA, opts)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray diff: load A (%s): %v\n", sumA.ID, err)
		return 1
	}
	sessB, err := store.LoadSession(ctx, sumB, opts)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray diff: load B (%s): %v\n", sumB.ID, err)
		return 1
	}

	report := diff.Compare(sessA, sessB, alignMode)
	if asJSON {
		if err := writeStrictJSON(stdout, report); err != nil {
			fmt.Fprintf(stderr, "agent-xray diff: marshal json: %v\n", err)
			return 1
		}
		return 0
	}

	printDiffReport(stdout, report, alignMode, lang)
	return 0
}

func printDiffReport(w io.Writer, r *ir.SessionDiffReport, alignMode, lang string) {
	if lang == "en" {
		printDiffReportEN(w, r, alignMode)
		return
	}
	printDiffReportZH(w, r, alignMode)
}

func printDiffReportZH(w io.Writer, r *ir.SessionDiffReport, alignMode string) {
	alignZH := "按进度对齐 (progress)"
	if alignMode == "round" {
		alignZH = "按轮次对齐 (round)"
	}

	fmt.Fprintln(w, "══ 会话横向对比 ══════════════════════════════════════════════════")
	fmt.Fprintf(w, "  基线 A : %s (%s)\n", r.SessionA.ID, r.SessionA.Agent.DisplayName())
	fmt.Fprintf(w, "  目标 B : %s (%s)\n", r.SessionB.ID, r.SessionB.Agent.DisplayName())
	fmt.Fprintf(w, "  对齐   : %s\n", alignZH)

	fmt.Fprintln(w)
	fmt.Fprintln(w, "── 核心指标对比 ──")
	metricRows := make([][]string, 0, len(r.Metrics)+1)
	metricRows = append(metricRows, []string{"指标", "基线 A", "目标 B", "变化量", "变化率", "可比性"})
	for _, m := range r.Metrics {
		metricRows = append(metricRows, []string{
			diffMetricLabelZH(m.Key, m.Label),
			fmtDiffVal(m.ValueA, m.Unit),
			fmtDiffVal(m.ValueB, m.Unit),
			fmtDiffSigned(m.Delta, m.Unit),
			fmtDiffPct(m.DeltaPct),
			fmt.Sprintf("[%s]", comparabilityZH(m.Comparability)),
		})
	}
	writeAlignedTable(w, metricRows, "  ", 3)

	if len(r.ToolCategoryDeltas) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "── 工具类别变化 ──")
		toolRows := make([][]string, 0, len(r.ToolCategoryDeltas)+1)
		toolRows = append(toolRows, []string{"工具类别", "A 次数", "B 次数", "次数变化", "A 输出体积", "B 输出体积", "体积变化"})
		for _, tc := range r.ToolCategoryDeltas {
			toolRows = append(toolRows, []string{
				toolCategoryZH(tc.Category),
				fmt.Sprintf("%d", tc.CallsA),
				fmt.Sprintf("%d", tc.CallsB),
				fmt.Sprintf("%+d", tc.DeltaCalls),
				fmtBytes(tc.BytesA),
				fmtBytes(tc.BytesB),
				fmtSignedBytes(tc.DeltaBytes),
			})
		}
		writeAlignedTable(w, toolRows, "  ", 3)
	}

	if len(r.FileTouches) > 0 {
		limit := len(r.FileTouches)
		if limit > 15 {
			limit = 15
		}
		fmt.Fprintln(w)
		fmt.Fprintf(w, "── 高频触及文件（展示 %d/%d）──\n", limit, len(r.FileTouches))
		fileRows := make([][]string, 0, limit+1)
		fileRows = append(fileRows, []string{"文件路径", "共有", "A(读/改)", "B(读/改)"})
		for _, ft := range r.FileTouches[:limit] {
			both := "否"
			if ft.InBoth {
				both = "是"
			}
			fileRows = append(fileRows, []string{
				ft.Path,
				both,
				fmt.Sprintf("%d/%d", ft.ReadsA, ft.EditsA),
				fmt.Sprintf("%d/%d", ft.ReadsB, ft.EditsB),
			})
		}
		writeAlignedTable(w, fileRows, "  ", 3)
	}

	if len(r.SharedCoverageGaps) > 0 || len(r.OnlyAGaps) > 0 || len(r.OnlyBGaps) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "── 覆盖缺口差异 ──")
		if len(r.SharedCoverageGaps) > 0 {
			fmt.Fprintf(w, "  共有缺口 : %s\n", joinGapCodes(r.SharedCoverageGaps))
		}
		if len(r.OnlyAGaps) > 0 {
			fmt.Fprintf(w, "  仅 A 缺口: %s\n", joinGapCodes(r.OnlyAGaps))
		}
		if len(r.OnlyBGaps) > 0 {
			fmt.Fprintf(w, "  仅 B 缺口: %s\n", joinGapCodes(r.OnlyBGaps))
		}
	}
}

func printDiffReportEN(w io.Writer, r *ir.SessionDiffReport, alignMode string) {
	fmt.Fprintf(w, "Baseline A : %s (%s)\n", r.SessionA.ID, r.SessionA.Agent.DisplayName())
	fmt.Fprintf(w, "Target   B : %s (%s)\n", r.SessionB.ID, r.SessionB.Agent.DisplayName())
	fmt.Fprintf(w, "Alignment  : %s\n\n", alignMode)

	metricRows := make([][]string, 0, len(r.Metrics)+1)
	metricRows = append(metricRows, []string{"METRIC", "BASELINE A", "TARGET B", "DELTA", "DELTA %", "COMPARABILITY"})
	for _, m := range r.Metrics {
		metricRows = append(metricRows, []string{
			m.Label,
			fmtDiffVal(m.ValueA, m.Unit),
			fmtDiffVal(m.ValueB, m.Unit),
			fmtDiffSigned(m.Delta, m.Unit),
			fmtDiffPct(m.DeltaPct),
			fmt.Sprintf("[%s]", m.Comparability),
		})
	}
	writeAlignedTable(w, metricRows, "", 3)

	if len(r.ToolCategoryDeltas) > 0 {
		fmt.Fprintln(w, "\nTool Category Deltas:")
		toolRows := make([][]string, 0, len(r.ToolCategoryDeltas)+1)
		toolRows = append(toolRows, []string{"CATEGORY", "CALLS A", "CALLS B", "DELTA", "BYTES A", "BYTES B", "DELTA BYTES"})
		for _, tc := range r.ToolCategoryDeltas {
			toolRows = append(toolRows, []string{
				string(tc.Category),
				fmt.Sprintf("%d", tc.CallsA),
				fmt.Sprintf("%d", tc.CallsB),
				fmt.Sprintf("%+d", tc.DeltaCalls),
				fmtBytes(tc.BytesA),
				fmtBytes(tc.BytesB),
				fmtSignedBytes(tc.DeltaBytes),
			})
		}
		writeAlignedTable(w, toolRows, "  ", 3)
	}

	if len(r.FileTouches) > 0 {
		limit := len(r.FileTouches)
		if limit > 15 {
			limit = 15
		}
		fmt.Fprintf(w, "\nTop File Touches (showing %d/%d):\n", limit, len(r.FileTouches))
		fileRows := make([][]string, 0, limit+1)
		fileRows = append(fileRows, []string{"PATH", "BOTH", "A(R/E)", "B(R/E)"})
		for _, ft := range r.FileTouches[:limit] {
			both := "no"
			if ft.InBoth {
				both = "yes"
			}
			fileRows = append(fileRows, []string{
				ft.Path,
				both,
				fmt.Sprintf("%d/%d", ft.ReadsA, ft.EditsA),
				fmt.Sprintf("%d/%d", ft.ReadsB, ft.EditsB),
			})
		}
		writeAlignedTable(w, fileRows, "  ", 3)
	}
}

// ---------------------------------------------------------------------------
// Subcommand: export
// ---------------------------------------------------------------------------

func runExport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var outPath string
	var langFlag string
	var noRedact bool
	var maskHome bool
	var dirs dirOverrideList
	fs.StringVar(&outPath, "o", "", "Output HTML file path (required)")
	fs.StringVar(&outPath, "out", "", "Output HTML file path (alias for -o)")
	fs.StringVar(&langFlag, "lang", "zh", "Report language: zh (default) or en")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction")
	fs.BoolVar(&maskHome, "mask-home", false, "Mask user home directory prefix with ~")
	fs.Var(&dirs, "dir", "Override discovery root (<kind=path>, repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray export <id|path> -o <out.html> [--lang zh|en] [--no-redact] [--mask-home] [--dir <kind=path>]...")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{"o": true, "out": true, "lang": true, "dir": true})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	lang, err := parseLangFlag(langFlag)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray export: %v\n", err)
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "agent-xray export: expected exactly 1 argument <id|path>")
		return 2
	}
	if strings.TrimSpace(outPath) == "" {
		fmt.Fprintln(stderr, "agent-xray export: missing required flag -o <out.html>")
		return 2
	}

	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	opts.MaskHomeDir = maskHome
	homeDir := resolveHomeDir(dirs.homeDir)
	store, _ := newStoreAndBackend(homeDir, opts, dirs.overrides)
	ctx := context.Background()

	summary, err := store.ResolveSessionContext(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray export: %v\n", err)
		return 1
	}
	sess, err := store.LoadSession(ctx, summary, opts)
	if err != nil {
		fmt.Fprintf(stderr, "agent-xray export: load %s: %v\n", summary.ID, err)
		return 1
	}

	rOpts := redact.Options{
		RedactSecrets: !noRedact,
		MaskHomeDir:   maskHome,
		HomeDir:       homeDir,
	}
	if err := export.WriteHTMLFileWithOptions(sess, outPath, export.RenderOptions{
		Redact: rOpts,
		Lang:   lang,
	}); err != nil {
		fmt.Fprintf(stderr, "agent-xray export: %v\n", err)
		return 1
	}

	var sizeBytes int64
	if info, err := os.Stat(outPath); err == nil {
		sizeBytes = info.Size()
	}
	if lang == "en" {
		fmt.Fprintf(stdout, "Exported %s -> %s (%s, redacted=%t, lang=%s)\n", sess.ID, outPath, fmtBytes(sizeBytes), !noRedact, lang)
	} else {
		redactState := "开"
		if noRedact {
			redactState = "关"
		}
		fmt.Fprintf(stdout, "已导出离线报告：%s -> %s（%s，脱敏=%s，语言=%s）\n", sess.ID, outPath, fmtBytes(sizeBytes), redactState, lang)
	}
	return 0
}

// ---------------------------------------------------------------------------
// Subcommand: smoke
// ---------------------------------------------------------------------------

type smokeAgentReport struct {
	Agent      ir.AgentKind `json:"agent"`
	Discovered int          `json:"discovered"`
	Parsed     int          `json:"parsed"`
	DiscoverMs float64      `json:"discover_ms"`
	ParseMs    float64      `json:"parse_ms"`
	TotalMs    float64      `json:"total_ms"`
	Rounds     int          `json:"rounds"`
	ToolCalls  int          `json:"tool_calls"`
	Findings   int          `json:"findings"`
	ErrorCount int          `json:"error_count"`
	Panics     int          `json:"panics"`
	NaNCount   int          `json:"nan_count"`
	Errors     []string     `json:"errors,omitempty"`
}

type smokeReport struct {
	Timestamp       string             `json:"timestamp"`
	LimitPerAgent   int                `json:"limit_per_agent"`
	Redacted        bool               `json:"redacted"`
	DurationMs      float64            `json:"duration_ms"`
	RSSMB           float64            `json:"rss_mb"`
	HeapAllocMB     float64            `json:"heap_alloc_mb"`
	LRUCapacity     int                `json:"lru_capacity"`
	LRULen          int                `json:"lru_len"`
	TotalDiscovered int                `json:"total_discovered"`
	TotalParsed     int                `json:"total_parsed"`
	TotalErrors     int                `json:"total_errors"`
	TotalPanics     int                `json:"total_panics"`
	TotalNaN        int                `json:"total_nan"`
	ZeroCrash       bool               `json:"zero_crash"`
	Agents          []smokeAgentReport `json:"agents"`
}

func runSmoke(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("smoke", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var limit int
	var asJSON bool
	var noRedact bool
	var dirs dirOverrideList
	fs.IntVar(&limit, "limit", 5, "Max sessions to parse per agent (0 = parse all)")
	fs.BoolVar(&asJSON, "json", false, "Emit strict JSON smoke report")
	fs.BoolVar(&noRedact, "no-redact", false, "Disable secret redaction")
	fs.Var(&dirs, "dir", "Override discovery root (<kind=path>, repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(stdout, "Usage: agent-xray smoke [--limit N] [--json] [--no-redact] [--dir <kind=path>]...")
		fs.SetOutput(stdout)
		fs.PrintDefaults()
	}

	reordered := reorderFlagsFirst(args, map[string]bool{"limit": true, "dir": true})
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	startAll := time.Now()
	opts := adapters.DefaultParseOptions()
	opts.Redact = !noRedact
	homeDir := resolveHomeDir(dirs.homeDir)
	adapterList := registry.DefaultAdapters()
	store := index.NewStore(adapterList, homeDir, makeAnalyzeAndRedactFn(homeDir), opts, dirs.overrides)

	ctx := context.Background()
	report := smokeReport{
		Timestamp:     time.Now().UTC().Format(time.RFC3339),
		LimitPerAgent: limit,
		Redacted:      opts.Redact,
		LRUCapacity:   store.CacheCapacity(),
		Agents:        make([]smokeAgentReport, 0, len(adapterList)),
	}

	for _, adapter := range adapterList {
		kind := adapter.Kind()
		ar := smokeAgentReport{Agent: kind}
		roots := store.RootsFor(kind)

		dStart := time.Now()
		sums, dErr, dPanic := safeDiscover(adapter, roots, opts)
		ar.DiscoverMs = round2(float64(time.Since(dStart).Microseconds()) / 1000.0)
		if dPanic != "" {
			ar.Panics++
			ar.ErrorCount++
			ar.Errors = append(ar.Errors, "discover panic: "+dPanic)
		}
		if dErr != nil {
			ar.ErrorCount++
			ar.Errors = append(ar.Errors, "discover: "+dErr.Error())
		}
		ar.Discovered = len(sums)

		// Sort newest first so sampling covers the freshest real sessions.
		sort.SliceStable(sums, func(i, j int) bool {
			ti := sums[i].UpdatedAtISO
			if ti == "" {
				ti = sums[i].StartedAtISO
			}
			tj := sums[j].UpdatedAtISO
			if tj == "" {
				tj = sums[j].StartedAtISO
			}
			if ti != tj {
				return ti > tj
			}
			return sums[i].SourceMtimeUnix > sums[j].SourceMtimeUnix
		})

		toParse := sums
		if limit > 0 && len(toParse) > limit {
			toParse = toParse[:limit]
		}

		pStart := time.Now()
		for _, sum := range toParse {
			if sum.Agent == "" {
				sum.Agent = kind
			}
			sess, pErr, pPanic := safeLoad(ctx, store, sum, opts)
			if pPanic != "" {
				ar.Panics++
				ar.ErrorCount++
				ar.Errors = append(ar.Errors, fmt.Sprintf("parse panic (%s): %s", sum.ID, pPanic))
				continue
			}
			if pErr != nil {
				ar.ErrorCount++
				ar.Errors = append(ar.Errors, fmt.Sprintf("parse (%s): %v", sum.ID, pErr))
				continue
			}
			ar.Parsed++
			ar.Rounds += len(sess.Rounds)
			if sess.ToolCallCount != nil {
				ar.ToolCalls += *sess.ToolCallCount
			}
			ar.Findings += len(sess.Findings)
			if nans := checkSessionFinite(sess); nans > 0 {
				ar.NaNCount += nans
				ar.ErrorCount++
				ar.Errors = append(ar.Errors, fmt.Sprintf("non-finite float (%s): %d", sum.ID, nans))
			}
		}
		ar.ParseMs = round2(float64(time.Since(pStart).Microseconds()) / 1000.0)
		ar.TotalMs = round2(ar.DiscoverMs + ar.ParseMs)

		report.TotalDiscovered += ar.Discovered
		report.TotalParsed += ar.Parsed
		report.TotalErrors += ar.ErrorCount
		report.TotalPanics += ar.Panics
		report.TotalNaN += ar.NaNCount
		report.Agents = append(report.Agents, ar)
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	report.DurationMs = round2(float64(time.Since(startAll).Microseconds()) / 1000.0)
	report.RSSMB = round2(getMaxRSSMB())
	report.HeapAllocMB = round2(float64(ms.HeapAlloc) / (1024.0 * 1024.0))
	report.LRULen = store.CacheLen()
	report.ZeroCrash = report.TotalPanics == 0 && report.TotalNaN == 0

	if asJSON {
		if err := writeStrictJSON(stdout, report); err != nil {
			fmt.Fprintf(stderr, "agent-xray smoke: marshal json: %v\n", err)
			return 1
		}
	} else {
		printSmokeReport(stdout, report)
	}

	if report.TotalPanics > 0 || report.TotalNaN > 0 {
		return 1
	}
	return 0
}

func safeDiscover(a adapters.Adapter, roots []string, opts adapters.ParseOptions) (sums []ir.TraceSessionSummary, err error, panicMsg string) {
	defer func() {
		if r := recover(); r != nil {
			panicMsg = fmt.Sprint(r)
		}
	}()
	sums, err = a.Discover(roots, opts)
	return sums, err, ""
}

func safeLoad(ctx context.Context, store *index.Store, sum ir.TraceSessionSummary, opts adapters.ParseOptions) (sess *ir.TraceSession, err error, panicMsg string) {
	defer func() {
		if r := recover(); r != nil {
			panicMsg = fmt.Sprint(r)
		}
	}()
	sess, err = store.LoadSession(ctx, sum, opts)
	return sess, err, ""
}

func printSmokeReport(w io.Writer, r smokeReport) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "AGENT\tDISCOVERED\tPARSED\tDISCOVER MS\tPARSE MS\tROUNDS\tTOOLS\tFINDINGS\tERRORS\tPANICS")
	for _, a := range r.Agents {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%.1f\t%.1f\t%d\t%d\t%d\t%d\t%d\n",
			a.Agent, a.Discovered, a.Parsed, a.DiscoverMs, a.ParseMs,
			a.Rounds, a.ToolCalls, a.Findings, a.ErrorCount, a.Panics,
		)
	}
	_ = tw.Flush()
	fmt.Fprintf(w, "\nTotal: discovered=%d parsed=%d duration=%.1fms rss=%.2fMiB heap=%.2fMiB lru=%d/%d zero_crash=%t nan=%d\n",
		r.TotalDiscovered, r.TotalParsed, r.DurationMs, r.RSSMB, r.HeapAllocMB,
		r.LRULen, r.LRUCapacity, r.ZeroCrash, r.TotalNaN,
	)
}

// ---------------------------------------------------------------------------
// Strict JSON & Epistemic Formatters
// ---------------------------------------------------------------------------

func writeStrictJSON(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

func checkSessionFinite(s *ir.TraceSession) int {
	if s == nil {
		return 0
	}
	bad := 0
	checkFloatPtr := func(p *float64) {
		if p != nil && (math.IsNaN(*p) || math.IsInf(*p, 0)) {
			bad++
		}
	}
	checkFloat := func(v float64) {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			bad++
		}
	}
	checkFloatPtr(s.Totals.OverallCacheHitRate)
	for i := range s.Rounds {
		checkFloatPtr(s.Rounds[i].CacheHitRate)
	}
	for i := range s.Compactions {
		checkFloatPtr(s.Compactions[i].DropRatio)
	}
	for i := range s.CacheBreaks {
		checkFloatPtr(s.CacheBreaks[i].PrevCacheHitRate)
		checkFloatPtr(s.CacheBreaks[i].CurrCacheHitRate)
		checkFloat(s.CacheBreaks[i].DropRatio)
	}
	for i := range s.Findings {
		bad += countNonFiniteAny(s.Findings[i].Metrics)
	}
	return bad
}

func countNonFiniteAny(v any) int {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 1
		}
	case *float64:
		if x != nil && (math.IsNaN(*x) || math.IsInf(*x, 0)) {
			return 1
		}
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return 1
		}
	case map[string]any:
		n := 0
		for _, val := range x {
			n += countNonFiniteAny(val)
		}
		return n
	case []any:
		n := 0
		for _, val := range x {
			n += countNonFiniteAny(val)
		}
		return n
	}
	return 0
}

func round2(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}

func fmtIntPtr(p *int) string {
	if p == nil {
		return "—"
	}
	return fmt.Sprintf("%d", *p)
}

func fmtTokensPtr(p *int64) string {
	if p == nil {
		return "—"
	}
	return fmtTokens(*p)
}

func fmtTokens(n int64) string {
	abs := n
	sign := ""
	if abs < 0 {
		sign = "-"
		abs = -abs
	}
	switch {
	case abs >= 1_000_000:
		return fmt.Sprintf("%s%.2fM", sign, float64(abs)/1_000_000.0)
	case abs >= 1_000:
		return fmt.Sprintf("%s%.1fk", sign, float64(abs)/1_000.0)
	default:
		return fmt.Sprintf("%s%d", sign, abs)
	}
}

func fmtLane(l ir.LaneSubtotal) string {
	if l.Sum == nil {
		if l.Observed > 0 {
			return fmt.Sprintf("— (0/%d)", l.Observed)
		}
		return "—"
	}
	prefix := ""
	if l.IsLowerBound {
		prefix = "≥"
	}
	if l.Observed > 0 && l.Reported < l.Observed {
		return fmt.Sprintf("%s%s (%d/%d)", prefix, fmtTokens(*l.Sum), l.Reported, l.Observed)
	}
	return prefix + fmtTokens(*l.Sum)
}

func fmtPctPtr(p *float64) string {
	if p == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *p*100.0)
}

func fmtDurationPtr(ms *int64) string {
	if ms == nil {
		return "—"
	}
	v := *ms
	if v < 1000 {
		return fmt.Sprintf("%dms", v)
	}
	if v < 60_000 {
		return fmt.Sprintf("%.1fs", float64(v)/1000.0)
	}
	return fmt.Sprintf("%dm%02ds", v/60_000, (v%60_000)/1000)
}

func fmtBytes(b int64) string {
	abs := float64(b)
	sign := ""
	if abs < 0 {
		sign = "-"
		abs = -abs
	}
	switch {
	case abs >= 1024*1024*1024:
		return fmt.Sprintf("%s%.2f GiB", sign, abs/(1024*1024*1024))
	case abs >= 1024*1024:
		return fmt.Sprintf("%s%.2f MiB", sign, abs/(1024*1024))
	case abs >= 1024:
		return fmt.Sprintf("%s%.1f KiB", sign, abs/1024)
	default:
		return fmt.Sprintf("%s%d B", sign, int64(abs))
	}
}

func fmtSignedBytes(b int64) string {
	if b > 0 {
		return "+" + fmtBytes(b)
	}
	return fmtBytes(b)
}

func fmtDiffVal(p *float64, unit string) string {
	if p == nil {
		return "—"
	}
	v := *p
	switch unit {
	case "%":
		// internal/diff already stores percentage metrics in 0..100 percentage points.
		return fmt.Sprintf("%.1f%%", v)
	case "ms":
		ms := int64(math.Round(v))
		return fmtDurationPtr(&ms)
	case "B":
		return fmtBytes(int64(math.Round(v)))
	case "tok":
		return fmtTokens(int64(math.Round(v)))
	default:
		if math.Abs(v-math.Round(v)) < 1e-6 {
			return fmt.Sprintf("%.0f%s", v, unit)
		}
		return fmt.Sprintf("%.2f%s", v, unit)
	}
}

func fmtDiffSigned(p *float64, unit string) string {
	if p == nil {
		return "—"
	}
	if unit == "%" {
		return fmt.Sprintf("%+.1fpp", *p)
	}
	s := fmtDiffVal(p, unit)
	if *p > 0 && !strings.HasPrefix(s, "+") {
		return "+" + s
	}
	return s
}

func fmtDiffPct(p *float64) string {
	if p == nil {
		return "—"
	}
	// internal/diff already stores DeltaPct in 0..100 percentage points.
	return fmt.Sprintf("%+.1f%%", *p)
}

// ---------------------------------------------------------------------------
// CJK-aware CLI table alignment & Chinese localization helpers
// ---------------------------------------------------------------------------

func runeDisplayWidth(r rune) int {
	if r < 32 || r == 0x7f {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		(r >= 0xFF00 && r <= 0xFF60) || (r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFFE0 && r <= 0xFFE6) {
		return 2
	}
	return 1
}

func stringDisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeDisplayWidth(r)
	}
	return w
}

func padDisplayRight(s string, target int) string {
	w := stringDisplayWidth(s)
	if w >= target {
		return s
	}
	return s + strings.Repeat(" ", target-w)
}

func writeAlignedTable(w io.Writer, rows [][]string, indent string, gap int) {
	if len(rows) == 0 {
		return
	}
	maxCols := 0
	for _, r := range rows {
		if len(r) > maxCols {
			maxCols = len(r)
		}
	}
	widths := make([]int, maxCols)
	for _, r := range rows {
		for c, cell := range r {
			if cw := stringDisplayWidth(cell); cw > widths[c] {
				widths[c] = cw
			}
		}
	}
	sep := strings.Repeat(" ", max(1, gap))
	for _, r := range rows {
		var b strings.Builder
		b.WriteString(indent)
		for c, cell := range r {
			if c > 0 {
				b.WriteString(sep)
			}
			if c < len(r)-1 {
				b.WriteString(padDisplayRight(cell, widths[c]))
			} else {
				b.WriteString(cell)
			}
		}
		b.WriteByte('\n')
		_, _ = io.WriteString(w, b.String())
	}
}

func healthZH(h ir.HeadlineHealth) string {
	switch h {
	case ir.HealthCritical:
		return "严重"
	case ir.HealthWarning:
		return "警告"
	case ir.HealthHealthy:
		return "健康"
	default:
		return "未知"
	}
}

func integrityZH(i ir.IntegrityLevel) string {
	switch i {
	case ir.IntegrityConsistent:
		return "一致"
	case ir.IntegrityDegraded:
		return "降级"
	default:
		return "未知"
	}
}

func severityZH(s ir.Severity) string {
	switch s {
	case ir.SeverityCritical:
		return "严重"
	case ir.SeverityWarning:
		return "警告"
	case ir.SeverityInfo:
		return "提示"
	default:
		return strings.ToUpper(string(s))
	}
}

func ruleLabelZH(id ir.DiagnosticRuleID) string {
	name := ""
	switch id {
	case ir.RuleCompactionThrashing:
		name = "压缩抖动"
	case ir.RuleCacheBreakCascade:
		name = "缓存断裂级联"
	case ir.RuleLargeToolOutputAssassin:
		name = "大工具输出刺客"
	case ir.RuleDuplicateFileRead:
		name = "重复读取未改文件"
	case ir.RulePostCompactionAmnesiaReread:
		name = "压缩后失忆重读"
	case ir.RuleRepeatedIdenticalCommand:
		name = "重复执行相同命令"
	case ir.RulePatchSpiral:
		name = "补丁螺旋修改"
	case ir.RuleRetryStorm:
		name = "重试风暴"
	}
	if name == "" {
		return string(id)
	}
	return fmt.Sprintf("%s (%s)", name, id)
}

func ruleStatusZH(st ir.RuleStatus) string {
	switch st {
	case ir.RuleStatusRan:
		return "已执行 (ran)"
	case ir.RuleStatusSkippedCoverageGap:
		return "缺口跳过 (skipped_coverage_gap)"
	case ir.RuleStatusPartialCoverage:
		return "部分覆盖 (partial_coverage)"
	default:
		return string(st)
	}
}

func gapScopeZH(sc ir.CoverageGapScope) string {
	switch sc {
	case ir.GapScopeSession:
		return "会话级"
	case ir.GapScopeRound:
		return "轮次级"
	case ir.GapScopeSpan:
		return "Span 级"
	default:
		return string(sc)
	}
}

func diffMetricLabelZH(key, fallback string) string {
	switch key {
	case "wall_duration_ms":
		return "总耗时"
	case "summed_work_ms":
		return "累计工作耗时"
	case "peak_overlap":
		return "峰值并发重叠"
	case "round_count":
		return "模型轮次"
	case "retry_rounds":
		return "重试轮次"
	case "fresh_input_tokens":
		return "新输入 Token"
	case "cache_read_tokens":
		return "缓存读取 Token"
	case "cache_creation_tokens":
		return "缓存写入 Token"
	case "output_tokens":
		return "输出 Token"
	case "reasoning_tokens":
		return "思考 Token"
	case "cache_hit_rate":
		return "缓存命中率"
	case "peak_context_tokens":
		return "峰值上下文"
	case "compactions":
		return "上下文压缩"
	case "cache_breaks":
		return "缓存断裂"
	case "tool_calls":
		return "工具调用次数"
	case "tool_error_rate":
		return "工具错误率"
	case "tool_output_bytes":
		return "工具输出体积"
	case "critical_findings":
		return "严重告警数"
	case "warning_findings":
		return "警告告警数"
	default:
		return fallback
	}
}

func comparabilityZH(c ir.Comparability) string {
	switch c {
	case ir.ComparabilityExact:
		return "精确"
	case ir.ComparabilityLowerBound:
		return "下界"
	case ir.ComparabilityIncomparableGap:
		return "缺口不可比"
	default:
		return string(c)
	}
}

func toolCategoryZH(c ir.ToolCategory) string {
	switch c {
	case ir.ToolRead:
		return "读取 (read)"
	case ir.ToolWriteEdit:
		return "编辑 (write_edit)"
	case ir.ToolShell:
		return "命令 (shell)"
	case ir.ToolSearch:
		return "搜索 (search)"
	case ir.ToolWeb:
		return "网页 (web)"
	case ir.ToolSubagent:
		return "子代理 (subagent)"
	case ir.ToolMCP:
		return "MCP (mcp)"
	case ir.ToolOther:
		return "其他 (other)"
	default:
		return string(c)
	}
}

func joinGapCodes(codes []ir.CoverageGapCode) string {
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, string(c))
	}
	return strings.Join(parts, ", ")
}
