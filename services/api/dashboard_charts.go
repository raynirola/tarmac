// Metric charts: the tiles on a service's page, sparklines on project cards, and the
// SVG-and-HTML chart both draw, with the number formats their axes and tooltips use.
// dashboard.js adds the hover crosshair and tooltip.

package main

import (
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"
)

// tile is one metric: its latest complete step as a headline, and the range's history.
type tile struct {
	Label, Value, Note string
	Avg, Peak          string // over the range, beside the value
	Chart              template.HTML
}

// metricRange is a span of history the metrics show, in points of one step each.
type metricRange struct {
	Key, Label, Over string
	Span, Step       time.Duration
}

// metricRanges are the spans a service's page offers, the first being the default.
var metricRanges = []metricRange{
	{"1h", "1h", "the last hour", time.Hour, time.Minute},
	{"6h", "6h", "the last 6 hours", 6 * time.Hour, 5 * time.Minute},
	{"1d", "1d", "the last day", 24 * time.Hour, 15 * time.Minute},
	{"7d", "7d", "the last 7 days", 7 * 24 * time.Hour, 2 * time.Hour},
}

// metricRangeFor is the range whose Key is key, or the default one.
func metricRangeFor(key string) metricRange {
	rng := metricRanges[0]
	for _, m := range metricRanges {
		if m.Key == key {
			rng = m
		}
	}
	return rng
}

// metricTiles charts each metric; the HTTP ones only when an app is among the services.
func metricTiles(http bool, points []MetricPoint, rng metricRange) []tile {
	perMin := rng.Step.Minutes() // requests and errors are totals per step; show them per minute
	series := []struct {
		label, unit string
		get         func(MetricPoint) float64
		format      func(float64) string
		http        bool
		missing     func(MetricPoint) bool // a gap, not a zero
	}{
		{"CPU", "%", func(p MetricPoint) float64 { return p.CPU }, func(v float64) string { return fmtSmall(v, 0.1, "%.1f%%") }, false, unsampled},
		{"Memory", " MB", func(p MetricPoint) float64 { return p.MemoryMB }, func(v float64) string { return fmt.Sprintf("%.0f MB", v) }, false, unsampled},
		{"Requests / min", "", func(p MetricPoint) float64 { return float64(p.Requests) / perMin }, func(v float64) string { return fmtSmall(v, 0.01, "") }, true, nil},
		{"p95 latency", " ms", func(p MetricPoint) float64 { return p.P95MS }, func(v float64) string { return fmt.Sprintf("%.0f ms", v) }, true,
			func(p MetricPoint) bool { return p.Requests == 0 }},
		{"5xx / min", "", func(p MetricPoint) float64 { return float64(p.Errors) / perMin }, func(v float64) string { return fmtSmall(v, 0.01, "") }, true, nil},
	}
	if len(points) > 2 {
		points = points[:len(points)-1] // the current step is still filling up
	}
	var tiles []tile
	for _, m := range series {
		if m.http && !http {
			continue
		}
		values, missing := make([]float64, len(points)), make([]bool, len(points))
		for i, p := range points {
			values[i], missing[i] = m.get(p), m.missing != nil && m.missing(p)
		}
		t := tile{Label: m.label, Value: "–"}
		if st, ok := summarize(values, missing); ok {
			t.Value, t.Avg, t.Peak = m.format(st.latest), m.format(st.avg), m.format(st.peak)
		}
		t.Chart = chart(chartSpec{Label: m.label, Over: rng.Over, Unit: m.unit, Full: true, Missing: missing}, points, values, m.format)
		tiles = append(tiles, t)
	}
	return tiles
}

// sparkline is a compact chart: no axes, for project cards and summary tiles.
func sparkline(label, over string, points []MetricPoint, values []float64, format func(float64) string) template.HTML {
	return chart(chartSpec{Label: label, Over: over}, points, values, format)
}

// unsampled reports whether no container reported CPU and memory in p's step.
func unsampled(p MetricPoint) bool { return !p.Sampled }

// chartSpec is what a chart shows besides its values: what it measures, over what
// span, and how it's drawn.
type chartSpec struct {
	Label, Over, Unit string
	Full              bool   // with gridlines and axes
	Static            bool   // no hover or focus, e.g. inside a card that's a link
	Missing           []bool // steps with no data: gaps in the line, not zeros
}

// gap reports whether step i has no data.
func (spec chartSpec) gap(i int) bool { return spec.Missing != nil && spec.Missing[i] }

// seriesStats sums up the steps of a series that have data.
type seriesStats struct{ latest, avg, peak float64 }

// summarize reads the points that have data; ok is false when none do.
func summarize(values []float64, missing []bool) (st seriesStats, ok bool) {
	n, sum := 0, 0.0
	for i, v := range values {
		if missing != nil && missing[i] {
			continue
		}
		n, sum, st.latest, st.peak = n+1, sum+v, v, max(st.peak, v)
	}
	if n == 0 {
		return st, false
	}
	st.avg = sum / float64(n)
	return st, true
}

// chart draws one metric over time: a 2px line over a 10% wash of the same hue, an end
// dot on the latest value and, when Full, hairline gridlines at clean ticks with a y
// axis on the right and times below. One series, so the tile's title names it and
// there's no legend. The SVG stretches to its box (coordinates are percentages), so
// text, dots and the hover layer are HTML on top and never distort; dashboard.js
// adds a crosshair and tooltip from data-ys and data-tips, on hover and arrow keys.
// It returns nothing for fewer than two values, or when points and values differ in
// length.
func chart(spec chartSpec, points []MetricPoint, values []float64, format func(float64) string) template.HTML {
	n := len(values)
	if n < 2 || len(points) != n {
		return ""
	}
	st, hasData := summarize(values, spec.Missing)
	f := newChartFrame(spec, points, st.peak)
	tr := traceChart(f, spec, values, format)
	label := fmt.Sprintf("%s over %s: no data", spec.Label, spec.Over)
	if hasData {
		label = fmt.Sprintf("%s over %s: latest %s, average %s, peak %s", spec.Label, spec.Over, format(st.latest), format(st.avg), format(st.peak))
	}
	var b strings.Builder
	writeChartPlot(&b, spec, f, tr, label)
	if spec.Full {
		writeChartAxes(&b, spec, f)
	}
	b.WriteString(`</div>`)
	return template.HTML(b.String())
}

// chartFrame maps a chart's steps and values to its box, in percentages: x from 0 at
// the first step to 100 at the last, y from 100 at zero to 0 at ceil.
type chartFrame struct {
	points []MetricPoint
	ceil   float64
	layout string // how the axis and tooltips write a step's time
}

// newChartFrame frames points for spec. A Full chart's top is a clean tick above peak;
// a compact one fills its height, with room for the stroke.
func newChartFrame(spec chartSpec, points []MetricPoint, peak float64) chartFrame {
	f := chartFrame{points: points, ceil: niceCeil(peak), layout: "15:04"}
	if !spec.Full {
		f.ceil = max(peak, 1e-9) * 1.08 // fill the height, with room for the stroke
		if peak == 0 {
			f.ceil = 1
		}
	}
	if n := len(points); points[n-1].T-points[0].T > 86400 {
		f.layout = "Jan 2 15:04"
	}
	return f
}

// x is step i's horizontal position.
func (f chartFrame) x(i int) float64 { return float64(i) * 100 / float64(len(f.points)-1) }

// y is value v's vertical position.
func (f chartFrame) y(v float64) float64 { return 100 - v/f.ceil*100 }

// when writes step i's time.
func (f chartFrame) when(i int) string {
	return time.Unix(f.points[i].T, 0).UTC().Format(f.layout)
}

// chartTrace is a series as drawn: the line and its fill as SVG paths, each step's y
// ("-" for a gap) and tooltip, and the last step with data (-1 when none has).
type chartTrace struct {
	line, area string
	ys         []string
	tips       [][2]string
	last       int
}

// traceChart draws values in frame f. The line and its fill break at gaps: one smooth
// subpath per run of points with data (a run of one draws as a dot, from the round cap).
func traceChart(f chartFrame, spec chartSpec, values []float64, format func(float64) string) chartTrace {
	n := len(values)
	var line, area strings.Builder
	tr := chartTrace{ys: make([]string, n), tips: make([][2]string, n), last: -1}
	var run [][2]float64
	flush := func() {
		if len(run) == 0 {
			return
		}
		curve := monotone(run)
		line.WriteString(curve)
		if len(run) == 1 {
			fmt.Fprintf(&line, "L%.2f,%.2f ", run[0][0], run[0][1])
		}
		fmt.Fprintf(&area, "%sL%.2f,100 L%.2f,100 Z ", curve, run[len(run)-1][0], run[0][0])
		run = run[:0]
	}
	for i, v := range values {
		if spec.gap(i) {
			tr.ys[i], tr.tips[i] = "-", [2]string{f.when(i) + " UTC", "No data"}
			flush()
			continue
		}
		run = append(run, [2]float64{f.x(i), f.y(v)})
		tr.ys[i] = strconv.FormatFloat(f.y(v), 'f', 2, 64)
		tr.tips[i] = [2]string{f.when(i) + " UTC", format(v)}
		tr.last = i
	}
	flush()
	tr.line, tr.area = line.String(), area.String()
	return tr
}

// writeChartPlot writes the chart's opening tags and its plot: the SVG line and fill,
// gridlines when Full, and the end dot. The caller closes the outer div.
func writeChartPlot(b *strings.Builder, spec chartSpec, f chartFrame, tr chartTrace, label string) {
	esc := template.HTMLEscapeString
	class := "chart compact"
	if spec.Full {
		class = "chart"
	}
	if spec.Static {
		fmt.Fprintf(b, `<div class="%s"><div class="plot static" role="img" aria-label="%s">`, class, esc(label))
	} else {
		tipJSON, _ := json.Marshal(tr.tips)
		fmt.Fprintf(b, `<div class="%s"><div class="plot" tabindex="0" role="img" aria-label="%s" data-ys="%s" data-tips="%s">`,
			class, esc(label), strings.Join(tr.ys, ","), esc(string(tipJSON)))
	}
	b.WriteString(`<svg viewBox="0 0 100 100" preserveAspectRatio="none" aria-hidden="true">`)
	if spec.Full {
		for _, gy := range []float64{0, 50, 100} {
			fmt.Fprintf(b, `<line class="grid" x1="0" x2="100" y1="%g" y2="%g"/>`, gy, gy)
		}
	}
	fmt.Fprintf(b, `<path class="area" d="%s"/><path class="line" d="%s"/></svg>`, tr.area, tr.line)
	if tr.last >= 0 {
		fmt.Fprintf(b, `<span class="end" style="left:%g%%;top:%s%%"></span>`, f.x(tr.last), tr.ys[tr.last])
	}
	b.WriteString(`</div>`)
}

// writeChartAxes writes a Full chart's y axis (its top, half of it and zero) and four
// times along the x axis.
func writeChartAxes(b *strings.Builder, spec chartSpec, f chartFrame) {
	esc := template.HTMLEscapeString
	n := len(f.points)
	b.WriteString(`<div class="yaxis" aria-hidden="true">`)
	for _, t := range []float64{f.ceil, f.ceil / 2, 0} {
		fmt.Fprintf(b, `<span style="top:%g%%">%s</span>`, f.y(t), esc(fmtNum(t)+spec.Unit))
	}
	b.WriteString(`</div><div class="xaxis" aria-hidden="true">`)
	for k, i := range []int{0, (n - 1) / 3, 2 * (n - 1) / 3, n - 1} {
		fmt.Fprintf(b, `<span class="x%d" style="left:%g%%">%s</span>`, k, f.x(i), esc(f.when(i)))
	}
	b.WriteString(`</div>`)
}

// monotone is a smooth SVG path through points (x increasing) that never overshoots
// them, so a quiet zero stays at zero next to a spike: Fritsch-Carlson tangents, as
// cubic Béziers with control points a third of the way along each segment.
func monotone(pts [][2]float64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "M%.2f,%.2f ", pts[0][0], pts[0][1])
	n := len(pts)
	if n < 2 {
		return b.String()
	}
	slope := make([]float64, n-1) // of each segment
	for i := range slope {
		slope[i] = (pts[i+1][1] - pts[i][1]) / (pts[i+1][0] - pts[i][0])
	}
	tangent := make([]float64, n)
	tangent[0], tangent[n-1] = slope[0], slope[n-2]
	for i := 1; i < n-1; i++ {
		a, c := slope[i-1], slope[i]
		if a*c <= 0 {
			continue // a peak, trough or flat: level off
		}
		h0, h1 := pts[i][0]-pts[i-1][0], pts[i+1][0]-pts[i][0]
		p := (a*h1 + c*h0) / (h0 + h1)
		tangent[i] = math.Copysign(min(math.Abs(a), math.Abs(c), math.Abs(p)/2)*2, a)
	}
	for i := 0; i < n-1; i++ {
		dx := (pts[i+1][0] - pts[i][0]) / 3
		fmt.Fprintf(&b, "C%.2f,%.2f %.2f,%.2f %.2f,%.2f ", pts[i][0]+dx, pts[i][1]+tangent[i]*dx,
			pts[i+1][0]-dx, pts[i+1][1]-tangent[i+1]*dx, pts[i+1][0], pts[i+1][1])
	}
	return b.String()
}

// niceCeil rounds a peak up to a clean axis top (1, 2, 3, 4, 5, 6 or 8 times a power of
// ten), so ticks at it, half of it and zero read as round numbers.
func niceCeil(v float64) float64 {
	if v <= 0 {
		return 1
	}
	exp := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 3, 4, 5, 6, 8, 10} {
		if v <= m*exp*(1+1e-9) {
			return m * exp
		}
	}
	return 10 * exp
}

// fmtNum writes a number with up to three significant digits: 0.04, 1.5, 120, 12.9k.
func fmtNum(v float64) string {
	switch {
	case v >= 1e6:
		return strconv.FormatFloat(roundSig(v/1e6, 3), 'f', -1, 64) + "M"
	case v >= 1e3:
		return strconv.FormatFloat(roundSig(v/1e3, 3), 'f', -1, 64) + "k"
	}
	return strconv.FormatFloat(roundSig(v, 3), 'f', -1, 64)
}

// fmtSmall shows a value under floor as "<floor" (an average of 0.00563 requests a
// minute reads as "<0.01"), otherwise with layout, or fmtNum when layout is empty.
func fmtSmall(v, floor float64, layout string) string {
	unit := ""
	if strings.HasSuffix(layout, "%%") {
		unit = "%"
	}
	if v > 0 && v < floor {
		return "<" + strconv.FormatFloat(floor, 'f', -1, 64) + unit
	}
	if layout == "" {
		return fmtNum(v)
	}
	return fmt.Sprintf(layout, v)
}

// roundSig rounds v to digits significant digits.
func roundSig(v float64, digits int) float64 {
	if v == 0 {
		return 0
	}
	p := math.Pow(10, float64(digits)-math.Ceil(math.Log10(math.Abs(v))))
	return math.Round(v*p) / p
}
