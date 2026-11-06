// Tests for pacing volume measurements (volumes_usage.go).

package main

import (
	"testing"
	"time"
)

// TestVolumeReadingDue paces measurements by their cost, and every pass near a limit.
func TestVolumeReadingDue(t *testing.T) {
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	const limit = 100 << 20
	for _, c := range []struct {
		name string
		r    volumeReading
		want bool
	}{
		{"cheap, measured last pass", volumeReading{bytes: 1 << 20, at: ago(2 * time.Minute), took: 20 * time.Millisecond}, true},
		{"cheap, measured just now", volumeReading{bytes: 1 << 20, at: ago(30 * time.Second), took: 20 * time.Millisecond}, false},
		{"costly (6s): every 5 minutes", volumeReading{bytes: 1 << 20, at: ago(4 * time.Minute), took: 6 * time.Second}, false},
		{"costly (6s), 5 minutes on", volumeReading{bytes: 1 << 20, at: ago(5 * time.Minute), took: 6 * time.Second}, true},
		{"very costly: at most 15 minutes apart", volumeReading{bytes: 1 << 20, at: ago(15 * time.Minute), took: time.Minute}, true},
		{"near its limit: every pass", volumeReading{bytes: 80 << 20, at: ago(10 * time.Second), took: time.Minute}, true},
	} {
		if got := c.r.due(limit); got != c.want {
			t.Errorf("%s: due = %v, want %v", c.name, got, c.want)
		}
	}
	// No limit (a database's data volume): paced by cost alone.
	if (volumeReading{bytes: 1 << 40, at: ago(time.Minute), took: time.Second}).due(0) {
		t.Error("an unlimited volume measured a minute ago shouldn't be due")
	}
}
