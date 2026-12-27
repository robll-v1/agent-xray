package tui

import (
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/hotspot"
	"agent-xray/internal/ir"
)

// hotspotMetric selects the pprof-style aggregation dimension in Tab 3 (Hotspots).
type hotspotMetric int

const (
	HotspotTime  hotspotMetric = iota // 按耗时 (Time)
	HotspotBytes                      // 按输出体积 (Bytes)
)

func nextHotspotMetric(cur hotspotMetric) hotspotMetric {
	if cur == HotspotTime {
		return HotspotBytes
	}
	return HotspotTime
}

func (hm hotspotMetric) label(zh bool) string {
	if zh {
		if hm == HotspotBytes {
			return "按输出体积 (Bytes)"
		}
		return "按耗时 (Time)"
	}
	if hm == HotspotBytes {
		return "Output Bytes"
	}
	return "Duration (Time)"
}

func (hm hotspotMetric) shortLabel(zh bool) string {
	if zh {
		if hm == HotspotBytes {
			return "体积"
		}
		return "耗时"
	}
	if hm == HotspotBytes {
		return "bytes"
	}
	return "time"
}

type hotspotRow struct {
	key          string
	kindTag      string
	frameLabel   string
	color        lipgloss.Color
	count        int
	flat         int64
	flatPct      float64 // ratio in [0, 1] for FormatPercent
	sumPct       float64 // ratio in [0, 1] for FormatPercent
	cum          int64
	cumPct       float64 // ratio in [0, 1] for FormatPercent
	sampleSpanID string
}

type hotspotProfile struct {
	metric   hotspotMetric
	total    int64
	measured bool
	rows     []hotspotRow
}

type touchedFileStat struct {
	path      string
	shortName string
	edits     int
	reads     int
}

type touchedFilesSummary struct {
	edited []touchedFileStat
	read   []touchedFileStat
}

// extractTouchedFiles aggregates edited and read file counts from session.Spans
// for the Tab 1 Human Story header (omitted cleanly when no file tools exist).
func extractTouchedFiles(sess *ir.TraceSession, maxEach int) touchedFilesSummary {
	if sess == nil || len(sess.Spans) == 0 {
		return touchedFilesSummary{}
	}
	editCounts := make(map[string]int)
	readCounts := make(map[string]int)
	for _, sp := range sess.Spans {
		if sp.Kind != ir.SpanToolCall || sp.Tool == nil {
			continue
		}
		p := strings.TrimSpace(cleanSingleLine(sp.Tool.TargetPath))
		if p == "" {
			continue
		}
		switch sp.Tool.ToolCategory {
		case ir.ToolWriteEdit:
			editCounts[p]++
		case ir.ToolRead:
			readCounts[p]++
		}
	}

	buildList := func(counts map[string]int, isEdit bool) []touchedFileStat {
		if len(counts) == 0 {
			return nil
		}
		list := make([]touchedFileStat, 0, len(counts))
		for p, c := range counts {
			st := touchedFileStat{
				path:      p,
				shortName: filepath.Base(strings.ReplaceAll(strings.TrimRight(p, "/\\"), `\`, "/")),
			}
			if st.shortName == "" || st.shortName == "." || st.shortName == "/" {
				st.shortName = hotspot.ShortPath(p)
			}
			if isEdit {
				st.edits = c
			} else {
				st.reads = c
			}
			list = append(list, st)
		}
		sort.SliceStable(list, func(i, j int) bool {
			ci, cj := list[i].reads, list[j].reads
			if isEdit {
				ci, cj = list[i].edits, list[j].edits
			}
			if ci != cj {
				return ci > cj
			}
			return list[i].path < list[j].path
		})
		if maxEach > 0 && len(list) > maxEach {
			list = list[:maxEach]
		}
		baseSeen := make(map[string]int, len(list))
		for _, item := range list {
			baseSeen[item.shortName]++
		}
		for i := range list {
			if baseSeen[list[i].shortName] > 1 {
				list[i].shortName = hotspot.ShortPath(list[i].path)
			}
		}
		return list
	}

	return touchedFilesSummary{
		edited: buildList(editCounts, true),
		read:   buildList(readCounts, false),
	}
}

func hotspotCategoryVisual(category string) (kindTag string, color lipgloss.Color) {
	switch category {
	case "llm":
		return "llm", ColorFreshInput
	case "shell":
		return "sh ", ColorCacheBreak
	case "read":
		return "rd ", ColorFreshInput
	case "write":
		return "wr ", ColorCacheWrite
	case "search":
		return "src", ColorCacheRead
	case "compaction":
		return "cmp", ColorCompaction
	case "wait":
		return "wt ", ColorWait
	case "subagent":
		return "sub", ColorCacheWrite
	case "web":
		return "web", ColorFreshInput
	case "mcp":
		return "mcp", ColorOutput
	case "prep":
		return "prp", ColorEstimated
	case "aux":
		return "aux", ColorOutput
	default:
		return "tl ", ColorEstimated
	}
}

// buildHotspotProfile delegates directly to internal/hotspot.Build so TUI Tab 3
// maintains 100% single-source-of-truth parity with CLI `top` and HTML export.
func buildHotspotProfile(sess *ir.TraceSession, metric hotspotMetric, limit int) hotspotProfile {
	prof := hotspotProfile{metric: metric}
	if sess == nil {
		return prof
	}

	hm := hotspot.MetricTime
	if metric == HotspotBytes {
		hm = hotspot.MetricBytes
	}
	hp := hotspot.Build(sess, hm)
	prof.total = hp.Total
	prof.measured = hp.Measured && hp.Total > 0
	if !prof.measured || len(hp.Rows) == 0 {
		return prof
	}

	n := len(hp.Rows)
	if limit > 0 && n > limit {
		n = limit
	}
	rows := make([]hotspotRow, 0, n)
	for i := 0; i < n; i++ {
		fr := hp.Rows[i]
		tag, col := hotspotCategoryVisual(fr.Category)
		rows = append(rows, hotspotRow{
			key:          fr.Key,
			kindTag:      tag,
			frameLabel:   cleanSingleLine(fr.Label),
			color:        col,
			count:        fr.Count,
			flat:         fr.Flat,
			flatPct:      fr.FlatPct / 100.0,
			sumPct:       fr.SumPct / 100.0,
			cum:          fr.Cum,
			cumPct:       fr.CumPct / 100.0,
			sampleSpanID: fr.SampleSpanID,
		})
	}
	prof.rows = rows
	return prof
}
