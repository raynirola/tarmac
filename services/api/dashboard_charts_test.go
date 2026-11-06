// Tests for the metric charts and their number formats (dashboard_charts.go).

package main

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

// TestNiceCeilAndFmtNum checks the charts' axis rounding (to 1, 2, 3, 4, 5 or 8 times a
// power of ten) and their short number format (12.9k, 2.5M).
func TestNiceCeilAndFmtNum(t *testing.T) {
	for in, want := range map[float64]float64{0: 1, 0.04: 0.04, 0.23: 0.3, 7: 8, 94: 100, 120: 200, 1000: 1000} {
		if got := niceCeil(in); math.Abs(got-want) > 1e-9 {
			t.Errorf("niceCeil(%v) = %v, want %v", in, got, want)
		}
	}
	for in, want := range map[float64]string{0: "0", 0.00563: "0.00563", 1.5: "1.5", 120: "120", 12900: "12.9k", 2_500_000: "2.5M"} {
		if got := fmtNum(in); got != want {
			t.Errorf("fmtNum(%v) = %q, want %q", in, got, want)
		}
	}
}

// TestChartGaps checks that a chart leaves gaps where samples are missing, summarizes
// only the samples it has, and labels them.
func TestChartGaps(t *testing.T) {
	points := []MetricPoint{{T: 0}, {T: 60}, {T: 120}, {T: 180}}
	values := []float64{10, 0, 30, 20}
	missing := []bool{false, true, false, false}
	st, ok := summarize(values, missing)
	if !ok || st.latest != 20 || st.peak != 30 || st.avg != 20 {
		t.Fatalf("summarize = %+v, %v", st, ok)
	}
	html := string(chart(chartSpec{Label: "Memory", Over: "the last hour", Full: true, Missing: missing}, points, values, fmtNum))
	for _, want := range []string{`data-ys="`, `,-,`, `No data`, `M0.00,`, `M66.67,`, `average 20, peak 30`} {
		if !strings.Contains(html, want) {
			t.Errorf("chart is missing %q:\n%s", want, html)
		}
	}
	if _, ok := summarize([]float64{0, 0}, []bool{true, true}); ok {
		t.Error("summarize of only gaps should report no data")
	}
}

// A smooth curve through a flat zero, a spike and back must not dip below zero (y=100)
// or rise above the spike (y=0): every control point stays within the data's range.
func TestMonotoneNeverOvershoots(t *testing.T) {
	path := monotone([][2]float64{{0, 100}, {25, 100}, {50, 0}, {75, 100}, {100, 100}})
	for _, f := range strings.FieldsFunc(path, func(r rune) bool { return r == ' ' || r == ',' || r == 'M' || r == 'C' }) {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			t.Fatalf("bad number %q in %s", f, path)
		}
		if v < 0 || v > 100 {
			t.Fatalf("control point %v outside 0..100 in %s", v, path)
		}
	}
	if got := fmtSmall(0.00563, 0.01, ""); got != "<0.01" {
		t.Errorf("fmtSmall = %q", got)
	}
	if got := fmtSmall(0.04, 0.1, "%.1f%%"); got != "<0.1%" {
		t.Errorf("fmtSmall CPU = %q", got)
	}
	if got := fmtSmall(2.25, 0.1, "%.1f%%"); got != "2.2%" && got != "2.3%" {
		t.Errorf("fmtSmall CPU = %q", got)
	}
}
