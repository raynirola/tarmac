// How the dashboard writes values for people: sizes, durations, counts, times and
// variables. Most are template functions (dashboard_render.go); charts and their
// number formats are in dashboard_charts.go.

package main

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// sleepText writes a sleep delay in seconds as people say it: 5 minutes, 1 hour.
func sleepText(sec int) string {
	switch d := time.Duration(sec) * time.Second; {
	case d%time.Hour == 0:
		if d == time.Hour {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return fmt.Sprintf("%d seconds", sec)
}

// varSource names where a variable comes from, for its chip: shared, the environment's
// name, a linked service's name, or tarmac for platform variables.
func varSource(source, env string) string {
	switch {
	case source == "project":
		return "shared"
	case source == "environment":
		return env
	case source == "platform":
		return "tarmac"
	case strings.HasPrefix(source, "link:"):
		return strings.TrimPrefix(source, "link:")
	}
	return source
}

// decimalBytes writes sizes in powers of 1000, like volume limits and Docker: 52.4 MB.
func decimalBytes(n int64) string {
	switch {
	case n >= 1e12:
		return fmt.Sprintf("%.2f TB", float64(n)/1e12)
	case n >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.0f kB", float64(n)/1e3)
	}
	return fmt.Sprintf("%d B", n)
}

// humanBytes writes sizes in powers of 1024, with one decimal: 1.5 GB, 512.0 KB.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// num writes an optional measurement with one decimal, or "-" when there is none.
func num(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *v)
}

// maskPassword replaces every occurrence of password in s with dots; s is unchanged
// when password is empty.
func maskPassword(s, password string) string {
	if password == "" {
		return s
	}
	return strings.ReplaceAll(s, password, "••••••")
}

// sortedKeys returns m's keys in order.
func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// ago writes how long ago t was: just now, 5m ago, 3h ago, or its date after a day.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("Jan 2")
	}
}

// duration writes how long something took, or "running" and how long so far when end
// is nil.
func duration(start time.Time, end *time.Time) string {
	if end == nil {
		return "running " + time.Since(start).Round(time.Second).String()
	}
	return end.Sub(start).Round(100 * time.Millisecond).String()
}

// compact writes 1234 as 1.2k and 1234567 as 1.2M.
func compact(n int) string {
	switch {
	case n >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e3), ".0") + "k"
	}
	return strconv.Itoa(n)
}

// percent writes part as a share of whole with up to one decimal: 2.5%, 0% when whole
// is zero.
func percent(part, whole int) string {
	if whole == 0 {
		return "0%"
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(part)*100/float64(whole)), ".0") + "%"
}

// kv is a variable as the dashboard shows it; Value is empty for viewers.
type kv struct {
	Key, Value string
	Secret     bool // hidden from everyone once set
	Shown      bool // Value is filled in: not secret, and the viewer may read values
}

// visibleVars lists vars in key order, with their values only when show is set (the
// viewer is a developer or above) and they aren't secret.
func visibleVars(vars map[string]string, secret map[string]bool, show bool) []kv {
	var out []kv
	for _, k := range sortedKeys(vars) {
		row := kv{Key: k, Secret: secret[k]}
		if show && !row.Secret {
			row.Value, row.Shown = vars[k], true
		}
		out = append(out, row)
	}
	return out
}

// canReadValues reports whether the request's user may read variable values: developers
// and above, as the API allows.
func canReadValues(r *http.Request) bool { return need(r.Context(), roleDeveloper) == nil }

// groups4 is s in groups of four characters with spaces between, for reading a key out
// (a TOTP secret) and typing it in.
func groups4(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}
