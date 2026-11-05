package main

import (
	"errors"
	"math"
	"strings"
	"net/http/httptest"
	"testing"
)

func TestDoneKeepsQuery(t *testing.T) {
	w := httptest.NewRecorder()
	done(w, httptest.NewRequest("POST", "/p/shop/production/services", nil), "/p/shop/production/services/new?kind=postgres", errors.New("name taken"), "")
	if got, want := w.Header().Get("Location"), "/p/shop/production/services/new?kind=postgres&error=name+taken"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestEngineTileNames(t *testing.T) {
	for _, c := range []struct{ name, category, short, blurb string }{
		{"S3-compatible object storage (SeaweedFS)", "storage", "SeaweedFS", "S3-compatible buckets"},
		{"Valkey (Redis-compatible)", "cache", "Valkey", "Redis-compatible"},
		{"PostgreSQL", "database", "PostgreSQL", "SQL database"},
	} {
		e := engineChoice{Name: c.name, Category: c.category}
		if e.Short() != c.short || e.Blurb() != c.blurb {
			t.Errorf("%q: got %q / %q, want %q / %q", c.name, e.Short(), e.Blurb(), c.short, c.blurb)
		}
	}
}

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
