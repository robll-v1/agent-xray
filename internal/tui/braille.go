package tui

import (
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"agent-xray/internal/ir"
)

// Unicode Braille Patterns (U+2800..U+28FF) encode a 2x4 sub-pixel matrix per terminal cell:
//
//	sx=0 (left)   sx=1 (right)
//	sy=0: 0x01    sy=0: 0x08
//	sy=1: 0x02    sy=1: 0x10
//	sy=2: 0x04    sy=2: 0x20
//	sy=3: 0x40    sy=3: 0x80
var brailleDotBit = [2][4]uint8{
	{0x01, 0x02, 0x04, 0x40},
	{0x08, 0x10, 0x20, 0x80},
}

// brailleTone classifies the semantic foreground ink of a Braille cell.
type brailleTone uint8

const (
	toneNone brailleTone = iota
	toneCacheHeavy
	toneFreshHeavy
	toneEstimated
	toneUnavailable
	toneSelected
	toneSeriesA
	toneSeriesB
)

// brailleCanvas is a 2x4 sub-pixel Unicode Braille drawing surface.
// Dimensions are measured in terminal cells (cellW x cellH), providing
// (cellW*2) horizontal by (cellH*4) vertical sub-pixel resolution.
type brailleCanvas struct {
	cellW int
	cellH int
	masks []uint8       // len = cellW * cellH
	tones []brailleTone // len = cellW * cellH
}

func newBrailleCanvas(cellW, cellH int) *brailleCanvas {
	if cellW < 1 {
		cellW = 1
	}
	if cellH < 1 {
		cellH = 1
	}
	n := cellW * cellH
	return &brailleCanvas{
		cellW: cellW,
		cellH: cellH,
		masks: make([]uint8, n),
		tones: make([]brailleTone, n),
	}
}

func (c *brailleCanvas) pxWidth() int  { return c.cellW * 2 }
func (c *brailleCanvas) pxHeight() int { return c.cellH * 4 }

// setDot turns on sub-pixel (px, py) where px in [0, cellW*2) and py in [0, cellH*4) (0 = top).
func (c *brailleCanvas) setDot(px, py int, tone brailleTone) {
	if px < 0 || px >= c.cellW*2 || py < 0 || py >= c.cellH*4 {
		return
	}
	cx := px >> 1
	cy := py >> 2
	sx := px & 1
	sy := py & 3
	idx := cy*c.cellW + cx
	c.masks[idx] |= brailleDotBit[sx][sy]
	// Priority: toneSelected > measured/series > toneEstimated > toneUnavailable > toneNone.
	if tonePriority(tone) >= tonePriority(c.tones[idx]) {
		c.tones[idx] = tone
	}
}

func tonePriority(t brailleTone) int {
	switch t {
	case toneSelected:
		return 5
	case toneCacheHeavy, toneFreshHeavy, toneSeriesA, toneSeriesB:
		return 4
	case toneEstimated:
		return 3
	case toneUnavailable:
		return 2
	default:
		return 0
	}
}

// fillColumn fills sub-column px vertically from pyTop down to the bottom of the canvas (pxHeight-1).
func (c *brailleCanvas) fillColumn(px, pyTop int, tone brailleTone) {
	bottom := c.pxHeight() - 1
	if pyTop < 0 {
		pyTop = 0
	}
	if pyTop > bottom {
		pyTop = bottom
	}
	for py := pyTop; py <= bottom; py++ {
		c.setDot(px, py, tone)
	}
}

// strokeSegment connects two adjacent sub-column heights smoothly so steep rises
// and compaction cliffs stay continuous without broken gaps.
func (c *brailleCanvas) strokeSegment(px, y0, y1 int, tone brailleTone) {
	lo, hi := y0, y1
	if lo > hi {
		lo, hi = hi, lo
	}
	for py := lo; py <= hi; py++ {
		c.setDot(px, py, tone)
	}
}

func (c *brailleCanvas) styleForTone(tone brailleTone, t Theme) lipgloss.Style {
	switch tone {
	case toneSelected:
		return t.Primary
	case toneCacheHeavy:
		return t.LaneCacheRead
	case toneFreshHeavy:
		return t.LaneFresh
	case toneEstimated:
		return t.LaneEstimated
	case toneUnavailable:
		return t.LaneUnknown
	case toneSeriesA:
		return t.LaneFresh
	case toneSeriesB:
		return t.LaneOutput
	default:
		return t.Muted
	}
}

// renderRow renders terminal row cy in [0, cellH) with run-length batched ANSI styles
// so output stays compact and flicker-free. Empty cells render as ASCII spaces.
func (c *brailleCanvas) renderRow(cy int, t Theme) string {
	if cy < 0 || cy >= c.cellH {
		return ""
	}
	var sb strings.Builder
	var runBuf strings.Builder
	var curTone brailleTone
	inRun := false

	flush := func() {
		if !inRun || runBuf.Len() == 0 {
			return
		}
		if curTone == toneNone {
			sb.WriteString(runBuf.String())
		} else {
			sb.WriteString(c.styleForTone(curTone, t).Render(runBuf.String()))
		}
		runBuf.Reset()
		inRun = false
	}

	rowOffset := cy * c.cellW
	for cx := 0; cx < c.cellW; cx++ {
		mask := c.masks[rowOffset+cx]
		var ch rune
		var tone brailleTone
		if mask == 0 {
			ch = ' '
			tone = toneNone
		} else {
			ch = rune(0x2800 + int(mask))
			tone = c.tones[rowOffset+cx]
		}
		if inRun && tone != curTone {
			flush()
		}
		if !inRun {
			curTone = tone
			inRun = true
		}
		runBuf.WriteRune(ch)
	}
	flush()
	return sb.String()
}

// roundBrailleTone picks the semantic ink for a TraceRound:
// - OccupancyUnavailable / nil -> toneUnavailable
// - OccupancyRuntimeEstimated (e.g. Kiro) -> toneEstimated (calm slate)
// - Provider measured cache-heavy (hit >= 50% or cache_read >= fresh+write) -> toneCacheHeavy (soft muted emerald)
// - Provider measured fresh-heavy -> toneFreshHeavy (cool ice)
func roundBrailleTone(r ir.TraceRound) brailleTone {
	if r.ContextOccupancyTokens == nil || r.ContextOccupancyBasis == ir.OccupancyUnavailable {
		return toneUnavailable
	}
	if r.ContextOccupancyBasis == ir.OccupancyRuntimeEstimated {
		return toneEstimated
	}
	if r.CacheHitRate != nil {
		if *r.CacheHitRate >= 0.50 {
			return toneCacheHeavy
		}
		return toneFreshHeavy
	}
	var cr, fr, cw int64
	if r.Usage.CacheReadTokens != nil && *r.Usage.CacheReadTokens > 0 {
		cr = *r.Usage.CacheReadTokens
	}
	if r.Usage.FreshInputTokens != nil && *r.Usage.FreshInputTokens > 0 {
		fr = *r.Usage.FreshInputTokens
	}
	if r.Usage.CacheCreationTokens != nil && *r.Usage.CacheCreationTokens > 0 {
		cw = *r.Usage.CacheCreationTokens
	}
	if cr > 0 && cr >= fr+cw {
		return toneCacheHeavy
	}
	return toneFreshHeavy
}

// brailleSample represents one sub-column in the resampled ECG curve.
type brailleSample struct {
	valid    bool
	value    int64
	tone     brailleTone
	roundIdx int // representative round index in sess.Rounds
}

// braillePlotResult holds the rendered Braille canvas plus per-cell metadata
// for pin placement, cursor alignment, and mouse hit-testing.
type braillePlotResult struct {
	canvas      *brailleCanvas
	cellW       int
	cellH       int
	selectedCol int
	downsampled bool
	cellBuckets []ecgBucket
	cellHasComp []bool
	cellHasBrk  []bool
}

// buildECGBraillePlot resamples the entire session across all (plotW * 2) sub-columns
// and draws a silky-smooth filled area + continuous contour Braille curve.
func buildECGBraillePlot(
	rounds []ir.TraceRound,
	plotW, chartRows int,
	yMax int64,
	selectedRoundIdx int,
	compByRound map[int]ir.CompactionMarker,
	breakByRound map[int]ir.CacheBreakMarker,
) braillePlotResult {
	if plotW < 1 {
		plotW = 1
	}
	if chartRows < 1 {
		chartRows = 1
	}
	if yMax < 1 {
		yMax = 1
	}

	canvas := newBrailleCanvas(plotW, chartRows)
	n := len(rounds)
	if n == 0 {
		return braillePlotResult{canvas: canvas, cellW: plotW, cellH: chartRows}
	}

	selIdx := clampInt(selectedRoundIdx, 0, n-1)
	pxW := canvas.pxWidth()
	pxH := canvas.pxHeight()

	samples := make([]brailleSample, pxW)
	cellBuckets := make([]ecgBucket, plotW)
	cellHasComp := make([]bool, plotW)
	cellHasBrk := make([]bool, plotW)
	downsampled := n > pxW

	roundHasComp := func(r ir.TraceRound) bool {
		if _, ok := compByRound[r.RoundIndex]; ok {
			return true
		}
		return r.CompactionMarkerID != ""
	}
	roundHasBrk := func(r ir.TraceRound) bool {
		if _, ok := breakByRound[r.RoundIndex]; ok {
			return true
		}
		return r.CacheBreakMarkerID != ""
	}

	// Map every round cleanly onto sub-columns [0, pxW-1].
	if n == 1 {
		// Single-round session: draw a clean crisp 4-subpixel plateau on the left (up to pxW).
		r := rounds[0]
		spanPx := minInt(pxW, 6)
		for px := 0; px < spanPx; px++ {
			if r.ContextOccupancyTokens != nil && r.ContextOccupancyBasis != ir.OccupancyUnavailable {
				samples[px] = brailleSample{
					valid:    true,
					value:    *r.ContextOccupancyTokens,
					tone:     roundBrailleTone(r),
					roundIdx: 0,
				}
			} else {
				samples[px] = brailleSample{valid: false, tone: toneUnavailable, roundIdx: 0}
			}
		}
		if roundHasComp(r) {
			cellHasComp[0] = true
		}
		if roundHasBrk(r) {
			cellHasBrk[0] = true
		}
		for cx := 0; cx < plotW; cx++ {
			cellBuckets[cx] = ecgBucket{
				startIdx:  0,
				endIdx:    1,
				peakIdx:   0,
				peakRound: r,
				hasComp:   cx == 0 && cellHasComp[0],
				hasBreak:  cx == 0 && cellHasBrk[0],
			}
		}
	} else if n > pxW {
		// Dense session (> 2*plotW rounds, e.g. 500 rounds): peak-preserving sub-column aggregation
		// across the entire session so zero rounds are dropped and peaks/cliffs stay razor-sharp.
		for px := 0; px < pxW; px++ {
			rStart := px * n / pxW
			rEnd := (px + 1) * n / pxW
			if rEnd <= rStart {
				rEnd = minInt(n, rStart+1)
			}
			peakIdx := rStart
			peakVal := int64(-1)
			hasValid := false
			cx := px >> 1
			for ri := rStart; ri < rEnd; ri++ {
				r := rounds[ri]
				if r.ContextOccupancyTokens != nil && r.ContextOccupancyBasis != ir.OccupancyUnavailable {
					if !hasValid || *r.ContextOccupancyTokens > peakVal {
						peakVal = *r.ContextOccupancyTokens
						peakIdx = ri
						hasValid = true
					}
				}
				if roundHasComp(r) {
					cellHasComp[cx] = true
				}
				if roundHasBrk(r) {
					cellHasBrk[cx] = true
				}
			}
			samples[px] = brailleSample{
				valid:    hasValid,
				value:    maxInt64(0, peakVal),
				tone:     roundBrailleTone(rounds[peakIdx]),
				roundIdx: peakIdx,
			}
		}
		for cx := 0; cx < plotW; cx++ {
			bStart := cx * n / plotW
			bEnd := (cx + 1) * n / plotW
			if bEnd <= bStart {
				bEnd = minInt(n, bStart+1)
			}
			peakIdx := bStart
			peakVal := int64(-1)
			for ri := bStart; ri < bEnd; ri++ {
				r := rounds[ri]
				if r.ContextOccupancyTokens != nil && *r.ContextOccupancyTokens > peakVal {
					peakVal = *r.ContextOccupancyTokens
					peakIdx = ri
				}
			}
			cellBuckets[cx] = ecgBucket{
				startIdx:  bStart,
				endIdx:    bEnd,
				peakIdx:   peakIdx,
				peakRound: rounds[peakIdx],
				hasComp:   cellHasComp[cx],
				hasBreak:  cellHasBrk[cx],
			}
		}
	} else {
		// Smooth continuous interpolation across all pxW sub-columns (2 <= n <= pxW, including 189 rounds!).
		for px := 0; px < pxW; px++ {
			pos := float64(px) * float64(n-1) / float64(maxInt(1, pxW-1))
			lo := int(math.Floor(pos))
			hi := int(math.Ceil(pos))
			if lo < 0 {
				lo = 0
			}
			if hi >= n {
				hi = n - 1
			}
			frac := pos - float64(lo)
			nearest := lo
			if frac >= 0.5 {
				nearest = hi
			}

			rLo := rounds[lo]
			rHi := rounds[hi]
			loValid := rLo.ContextOccupancyTokens != nil && rLo.ContextOccupancyBasis != ir.OccupancyUnavailable
			hiValid := rHi.ContextOccupancyTokens != nil && rHi.ContextOccupancyBasis != ir.OccupancyUnavailable

			switch {
			case loValid && hiValid:
				v := float64(*rLo.ContextOccupancyTokens)*(1.0-frac) + float64(*rHi.ContextOccupancyTokens)*frac
				// Use tone of the nearest round so cache-break emerald->ice transitions snap cleanly.
				samples[px] = brailleSample{
					valid:    true,
					value:    int64(math.Round(v)),
					tone:     roundBrailleTone(rounds[nearest]),
					roundIdx: nearest,
				}
			case loValid && frac < 0.5:
				samples[px] = brailleSample{
					valid:    true,
					value:    *rLo.ContextOccupancyTokens,
					tone:     roundBrailleTone(rLo),
					roundIdx: lo,
				}
			case hiValid && frac >= 0.5:
				samples[px] = brailleSample{
					valid:    true,
					value:    *rHi.ContextOccupancyTokens,
					tone:     roundBrailleTone(rHi),
					roundIdx: hi,
				}
			default:
				samples[px] = brailleSample{
					valid:    false,
					tone:     toneUnavailable,
					roundIdx: nearest,
				}
			}
		}

		// Place exact compaction ↓ and cache-break × pins at each round's exact cell column.
		for i, r := range rounds {
			px := int(math.Round(float64(i) * float64(pxW-1) / float64(n-1)))
			cx := clampInt(px>>1, 0, plotW-1)
			if roundHasComp(r) {
				cellHasComp[cx] = true
			}
			if roundHasBrk(r) {
				cellHasBrk[cx] = true
			}
		}

		// Build per-cell bucket metadata for click hit-testing & range summaries.
		for cx := 0; cx < plotW; cx++ {
			pxL := cx * 2
			pxR := minInt(pxW-1, cx*2+1)
			rA := samples[pxL].roundIdx
			rB := samples[pxR].roundIdx
			if rA > rB {
				rA, rB = rB, rA
			}
			bStart := rA
			bEnd := minInt(n, rB+1)
			peakIdx := bStart
			peakVal := int64(-1)
			for ri := bStart; ri < bEnd; ri++ {
				if rounds[ri].ContextOccupancyTokens != nil && *rounds[ri].ContextOccupancyTokens > peakVal {
					peakVal = *rounds[ri].ContextOccupancyTokens
					peakIdx = ri
				}
			}
			cellBuckets[cx] = ecgBucket{
				startIdx:  bStart,
				endIdx:    bEnd,
				peakIdx:   peakIdx,
				peakRound: rounds[peakIdx],
				hasComp:   cellHasComp[cx],
				hasBreak:  cellHasBrk[cx],
			}
		}
	}

	// Map selected round index to its exact terminal cell column.
	selectedCol := 0
	if n > 1 {
		if n > pxW {
			selectedCol = clampInt(selIdx*plotW/n, 0, plotW-1)
		} else {
			selPx := int(math.Round(float64(selIdx) * float64(pxW-1) / float64(n-1)))
			selectedCol = clampInt(selPx>>1, 0, plotW-1)
		}
	}

	// Plot filled Braille area + continuous contour segments onto canvas.
	prevValid := false
	prevPy := pxH - 1
	for px := 0; px < pxW; px++ {
		s := samples[px]
		cx := px >> 1
		isSelectedCell := cx == selectedCol

		if !s.valid {
			// Epistemic honesty: unavailable rounds show only a quiet baseline dot (never a fake zero bar).
			if s.tone == toneUnavailable {
				dotTone := toneUnavailable
				if isSelectedCell {
					dotTone = toneSelected
				}
				canvas.setDot(px, pxH-1, dotTone)
			}
			prevValid = false
			continue
		}

		tone := s.tone
		if isSelectedCell {
			tone = toneSelected
		}

		frac := float64(s.value) / float64(yMax)
		if frac > 1.0 {
			frac = 1.0
		}
		if frac < 0 {
			frac = 0
		}
		// Map value in [0, yMax] to vertical sub-pixel [0 (top) .. pxH-1 (bottom)].
		pyTop := pxH - 1 - int(math.Round(frac*float64(pxH-1)))
		if s.value == 0 {
			// Explicitly reported 0 renders only the bottom hairline dot.
			canvas.setDot(px, pxH-1, tone)
		} else {
			canvas.fillColumn(px, pyTop, tone)
			if prevValid && absInt(pyTop-prevPy) > 1 {
				canvas.strokeSegment(px, prevPy, pyTop, tone)
			}
		}
		prevValid = true
		prevPy = pyTop
	}

	return braillePlotResult{
		canvas:      canvas,
		cellW:       plotW,
		cellH:       chartRows,
		selectedCol: selectedCol,
		downsampled: downsampled,
		cellBuckets: cellBuckets,
		cellHasComp: cellHasComp,
		cellHasBrk:  cellHasBrk,
	}
}

// renderDualBrailleSparklines renders two ultra-crisp 1-row (2x4 sub-pixel) Braille sparkline
// curves for Tab 4 Diff comparison, visually distinguishing measured, runtime_estimated, and nil points.
func renderDualBrailleSparklines(points []ir.DiffECGPoint, width int, t Theme) (string, string, int64) {
	if width < 1 {
		width = 1
	}
	var maxOcc int64
	for _, p := range points {
		if p.OccupancyA != nil && *p.OccupancyA > maxOcc {
			maxOcc = *p.OccupancyA
		}
		if p.OccupancyB != nil && *p.OccupancyB > maxOcc {
			maxOcc = *p.OccupancyB
		}
	}
	if maxOcc <= 0 {
		maxOcc = 1
	}

	cA := newBrailleCanvas(width, 1)
	cB := newBrailleCanvas(width, 1)
	pxW := cA.pxWidth()
	pxH := cA.pxHeight() // 4 vertical sub-pixels per row

	n := len(points)
	if n == 0 {
		return cA.renderRow(0, t), cB.renderRow(0, t), maxOcc
	}

	plotSeries := func(c *brailleCanvas, getVal func(ir.DiffECGPoint) (*int64, ir.ContextOccupancyBasis), measuredTone brailleTone) {
		for px := 0; px < pxW; px++ {
			var idx int
			if n == 1 {
				if px >= minInt(pxW, 4) {
					continue
				}
				idx = 0
			} else {
				idx = int(math.Round(float64(px) * float64(n-1) / float64(maxInt(1, pxW-1))))
				idx = clampInt(idx, 0, n-1)
			}
			val, basis := getVal(points[idx])
			if val == nil || basis == ir.OccupancyUnavailable {
				c.setDot(px, pxH-1, toneUnavailable)
				continue
			}
			tone := measuredTone
			if basis == ir.OccupancyRuntimeEstimated {
				tone = toneEstimated
			}
			frac := float64(*val) / float64(maxOcc)
			if frac > 1.0 {
				frac = 1.0
			}
			if frac < 0 {
				frac = 0
			}
			pyTop := pxH - 1 - int(math.Round(frac*float64(pxH-1)))
			c.fillColumn(px, pyTop, tone)
		}
	}

	plotSeries(cA, func(p ir.DiffECGPoint) (*int64, ir.ContextOccupancyBasis) {
		return p.OccupancyA, p.BasisA
	}, toneSeriesA)
	plotSeries(cB, func(p ir.DiffECGPoint) (*int64, ir.ContextOccupancyBasis) {
		return p.OccupancyB, p.BasisB
	}, toneSeriesB)

	return cA.renderRow(0, t), cB.renderRow(0, t), maxOcc
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
