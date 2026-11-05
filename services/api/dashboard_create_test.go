package main

import (
	"errors"
	"math"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"tarmac/api/engines"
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

func TestVolumeSizes(t *testing.T) {
	for in, want := range map[string]int64{"0B": 0, "29.83kB": 29830, "1.2GB": 1_200_000_000, "512MB": 512_000_000} {
		if got, ok := parseDockerSize(in); !ok || got != want {
			t.Errorf("parseDockerSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	if _, ok := parseDockerSize("N/A"); ok {
		t.Error("N/A should not parse")
	}
	v := Volume{SizeMB: 5000, UsedBytes: 4_600_000_000}
	if v.Size() != "5 GB" || v.UsedPct() != 92 {
		t.Errorf("Size %q, UsedPct %v", v.Size(), v.UsedPct())
	}
	if (Volume{SizeMB: 500, UsedBytes: -1}).UsedPct() != -1 || (Volume{SizeMB: 1500}).Size() != "1.5 GB" {
		t.Error("unmeasured or fractional sizes")
	}
	for in, want := range map[string]int{"": 0, "5": 5000, "0.5": 500} {
		if got, err := formSizeMB(in); err != nil || got != want {
			t.Errorf("formSizeMB(%q) = %d, %v", in, got, err)
		}
	}
	if defaultVolumeName("web", "/var/www/storage") != "web-var-www-storage" {
		t.Error(defaultVolumeName("web", "/var/www/storage"))
	}
}

func TestSplitDeployLog(t *testing.T) {
	log := "==> cloned repo\n==> building image\n#1 DONE\n==> deploying tarmac/x:1\n==> starting app web (replica 1 of 1) with 3 variables\n"
	build, deploy := splitDeployLog(log)
	if !strings.HasSuffix(build, "#1 DONE\n") || !strings.HasPrefix(deploy, "==> deploying ") {
		t.Fatalf("build %q, deploy %q", build, deploy)
	}
	// Logs from before the marker split at the first deploy-only step.
	build, deploy = splitDeployLog("==> building image\nok\n==> copied the image to node-2 in 3s\n==> starting worker w\n")
	if build != "==> building image\nok\n" || !strings.HasPrefix(deploy, "==> copied") {
		t.Fatalf("old log: build %q, deploy %q", build, deploy)
	}
	if build, deploy = splitDeployLog("==> building image\n#3 running\n"); deploy != "" || !buildStarted.MatchString(build) {
		t.Fatalf("still building: %q / %q", build, deploy)
	}
}

func TestMultilineEnv(t *testing.T) {
	key := "-----BEGIN KEY-----\nabc\n-----END KEY-----"
	path, cleanup, err := writeEnvFile(map[string]string{"A": "1", "PRIVATE_KEY": key})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "A=1\n" {
		t.Fatalf("env file = %q", b)
	}
	args, env := withMultilineEnv([]string{"run", "--env-file", path, "nginx"})
	if strings.Join(args, " ") != "run --env-file "+path+" -e PRIVATE_KEY nginx" || len(env) != 1 || env[0] != "PRIVATE_KEY="+key {
		t.Fatalf("args %q env %q", args, env)
	}
	cleanup()
	if args, env := withMultilineEnv([]string{"run", "--env-file", path, "nginx"}); len(args) != 4 || env != nil {
		t.Fatalf("after cleanup: %q %q", args, env)
	}
}

func TestTerminalText(t *testing.T) {
	if got := terminalText("a\r\nbuilding 10%\rbuilding 100%\r\nc"); got != "a\nbuilding 100%\nc" {
		t.Fatalf("terminalText = %q", got)
	}
}

func TestExecEnv(t *testing.T) {
	args, env := withExecEnv([]string{"exec", "-i", "c1", engines.ExecEnv("REDISCLI_AUTH", "pw"), "valkey-cli", "ping"})
	if strings.Join(args, " ") != "exec -e REDISCLI_AUTH -i c1 valkey-cli ping" || len(env) != 1 || env[0] != "REDISCLI_AUTH=pw" {
		t.Fatalf("args %q env %q", args, env)
	}
	if args, env := withExecEnv([]string{"logs", "c1"}); len(args) != 2 || env != nil {
		t.Fatalf("not exec: %q %q", args, env)
	}
	if got := strings.Join(engines.Redact([]string{engines.ExecEnv("MYSQL_PWD", "secret"), "mysqladmin"}), " "); strings.Contains(got, "secret") {
		t.Fatalf("Redact = %q", got)
	}
	// No engine command carries a password in plain sight any more.
	for _, typ := range []string{"redis", "valkey", "mysql", "mongodb"} {
		e, _ := engines.Get(typ)
		c := e.NewCredentials("db")
		c["password"], c["root_password"] = "pw-0123456789", "root-0123456789"
		cmds := [][]string{e.ReadyCheck(c), e.Container("1", c).Args}
		if b, ok := e.(engines.Backuper); ok {
			cmds = append(cmds, b.BackupCommand(c), b.RestoreCommand(c))
		}
		for _, cmd := range cmds {
			for _, a := range cmd {
				if _, _, isEnv := engines.SplitExecEnv(a); !isEnv && strings.Contains(a, "0123456789") {
					t.Errorf("%s: a password in %q", typ, engines.Redact(cmd))
				}
			}
		}
	}
}

func TestIsNodeConnError(t *testing.T) {
	for _, msg := range []string{
		"exit status 1: Cannot connect to the Docker daemon at unix:///x/var/nodes/node-3.sock. Is the docker daemon running?",
		`error during connect: Post "http://%2Fx%2Fnode-2.sock/v1.54/images/load": write unix ->/x/node-2.sock: write: broken pipe`,
		"dial unix /x/var/nodes/node-1.sock: connect: no such file or directory",
	} {
		if !isNodeConnError(msg) {
			t.Errorf("not seen as a link error: %s", msg)
		}
	}
	for _, msg := range []string{"Error response from daemon: No such container: x", "exit status 1: ERROR 1045 (28000): Access denied", "build failed: npm ERR!"} {
		if isNodeConnError(msg) {
			t.Errorf("wrongly seen as a link error: %s", msg)
		}
	}
}
