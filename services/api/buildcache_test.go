// Tests for build caching (buildcache.go): scoping Railpack's caches and counting cache
// hits. TestParseSince is here too, though parseSince is in logs.go.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestScopeCaches checks a plan's caches and the steps' references to them are renamed,
// and the rest of the plan kept.
func TestScopeCaches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	os.WriteFile(path, []byte(`{"caches":{"npm-install":{"directory":"/root/.npm","type":"shared"},"apt":{"directory":"/var/cache/apt","type":"locked"}},
		"steps":[{"name":"install","caches":["npm-install"]},{"name":"packages","caches":["apt"]},{"name":"build"}],"deploy":{}}`), 0o644)
	if err := scopeCaches(path, "prj_abc"); err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Caches map[string]struct{ Directory string }
		Steps  []struct {
			Name   string
			Caches []string
		}
		Deploy map[string]any
	}
	b, _ := os.ReadFile(path)
	json.Unmarshal(b, &plan)
	if plan.Caches["prj_abc-npm-install"].Directory != "/root/.npm" || len(plan.Caches) != 2 {
		t.Errorf("caches not renamed: %v", plan.Caches)
	}
	if plan.Steps[0].Caches[0] != "prj_abc-npm-install" || plan.Steps[1].Caches[0] != "prj_abc-apt" || plan.Steps[2].Caches != nil {
		t.Errorf("step references not renamed: %+v", plan.Steps)
	}
	if plan.Deploy == nil {
		t.Error("other plan fields lost")
	}
}

// TestCacheCounter checks build steps are counted across arbitrary chunks of output,
// leaving out BuildKit's bookkeeping.
func TestCacheCounter(t *testing.T) {
	c := newCacheCounter()
	// BuildKit plain progress, written in arbitrary chunks.
	for _, chunk := range []string{
		"#1 [internal] load build definition from plan.json\n#1 DONE 0.0s\n#2 resolve image config for docker-image://ghcr.io/x\n#2 DONE 0.6s\n",
		"#12 npm install\n#12 CACHED\n#13 npm run bu", "ild\n#13 0.3 > build\n#13 DONE 2.1s\n#22 install apt packages: libatomic1\n#22 CACHED\n",
		"#5 [install 1/2] RUN npm ci\n#5 CACHED\n#30 exporting to image\n#30 DONE 0.4s\n",
	} {
		c.Write([]byte(chunk))
	}
	if cached, total := c.summary(); cached != 3 || total != 4 {
		t.Errorf("got %d of %d cached, want 3 of 4", cached, total)
	}
}

// TestParseSince checks the lookback durations parseSince accepts, capped at a week, and
// the ones it refuses.
func TestParseSince(t *testing.T) {
	for in, want := range map[string]time.Duration{"30m": 30 * time.Minute, "6h": 6 * time.Hour, "2d": 48 * time.Hour, "30d": 7 * 24 * time.Hour} {
		if got, err := parseSince(in); err != nil || got != want {
			t.Errorf("parseSince(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "-1h", "0d", "soon"} {
		if _, err := parseSince(bad); err == nil {
			t.Errorf("parseSince(%q) accepted", bad)
		}
	}
}
