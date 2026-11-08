// Tests of the seed's pure parts: what the plan covers, the decisions that keep a second
// run from duplicating anything, the credentials files and the upload archive. None
// needs the database, Docker or a running API.

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"tarmac/api/engines"
)

// planEnvs calls f with every environment of the plan, with its workspace and project.
func planEnvs(plan []workspacePlan, f func(w workspacePlan, p projectPlan, e envPlan)) {
	for _, w := range plan {
		for _, p := range w.Projects {
			for _, e := range p.Envs {
				f(w, p, e)
			}
		}
	}
}

func TestSeedPlanCoversEveryEngine(t *testing.T) {
	used := map[string]bool{}
	planEnvs(seedPlan("x"), func(_ workspacePlan, _ projectPlan, e envPlan) {
		for _, en := range e.Engines {
			if _, ok := engines.Get(en.Engine); !ok {
				t.Errorf("%s: unknown engine %q", en.Name, en.Engine)
			}
			used[en.Engine] = true
		}
	})
	for _, typ := range engines.Types() {
		if !used[typ] {
			t.Errorf("no %s in the plan", typ)
		}
	}
}

func TestSeedPlanDeploysEveryExample(t *testing.T) {
	dirs, err := os.ReadDir("../../examples")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, d := range dirs {
		if d.IsDir() {
			want[d.Name()] = true
		}
	}
	used := map[string]bool{}
	planEnvs(seedPlan("x"), func(_ workspacePlan, _ projectPlan, e envPlan) {
		for _, s := range e.Services {
			if !want[s.Example] {
				t.Errorf("%s: no examples/%s", s.Name, s.Example)
			}
			used[s.Example] = true
		}
	})
	for name := range want {
		if !used[name] {
			t.Errorf("examples/%s isn't deployed by the seed", name)
		}
	}
}

func TestSeedPlanFeatures(t *testing.T) {
	var workers, crons, volumes, domains, alerts, replicas, pooling, protected, previews, secrets, staging int
	plan := seedPlan("x")
	for _, w := range plan {
		for _, p := range w.Projects {
			secrets += len(p.Secrets)
		}
	}
	planEnvs(plan, func(_ workspacePlan, _ projectPlan, e envPlan) {
		if e.Protect {
			protected++
		}
		if e.TTL != "" {
			previews++
		}
		if e.Name == "staging" {
			staging++
		}
		for _, en := range e.Engines {
			if en.ReadReplicas > 0 {
				replicas++
			}
			if en.Settings["pooling"] == "on" {
				pooling++
			}
		}
		for _, s := range e.Services {
			switch s.Type {
			case typeWorker:
				workers++
			case typeCron:
				crons++
				if s.Schedule == "" {
					t.Errorf("%s: a scheduled job without a schedule", s.Name)
				}
			}
			if s.Volume != "" {
				volumes++
			}
			if s.Domain != "" {
				domains++
				if _, err := (domainPolicy{appsDomain: "tarmac.local", reserved: []string{"tarmac.local"}}).check(s.Domain); err != nil {
					t.Errorf("%s: domain %s: %v", s.Name, s.Domain, err)
				}
			}
			if s.Alert != nil {
				alerts++
			}
		}
	})
	for what, n := range map[string]int{"worker": workers, "scheduled job": crons, "volume": volumes, "domain": domains, "alert": alerts,
		"read replica": replicas, "pooling": pooling, "protected environment": protected, "preview": previews, "secret": secrets, "staging": staging} {
		if n == 0 {
			t.Errorf("the plan has no %s", what)
		}
	}
}

func TestSeedPlanNames(t *testing.T) {
	planEnvs(seedPlan("x"), func(w workspacePlan, p projectPlan, e envPlan) {
		names := map[string]bool{}
		check := func(kind, name string) {
			if err := checkName(kind, name); err != nil {
				t.Errorf("%s/%s/%s: %v", w.Name, p.Name, e.Name, err)
			}
			if names[name] {
				t.Errorf("%s/%s/%s: two services named %s", w.Name, p.Name, e.Name, name)
			}
			names[name] = true
		}
		for kind, name := range map[string]string{"project": p.Name, "environment": e.Name} {
			if err := checkName(kind, name); err != nil {
				t.Error(err)
			}
		}
		for _, en := range e.Engines {
			check("service", en.Name)
		}
		for _, s := range e.Services {
			check("service", s.Name)
		}
	})
}

// seedRef is a ${{service.KEY}} reference.
var seedRef = regexp.MustCompile(`\$\{\{([a-z0-9-]+)\.([A-Z_]+)\}\}`)

func TestSeedPlanReferencesResolve(t *testing.T) {
	planEnvs(seedPlan("x"), func(w workspacePlan, p projectPlan, e envPlan) {
		offers := map[string]map[string]string{}
		for _, en := range e.Engines {
			eng, _ := engines.Get(en.Engine)
			c := eng.NewCredentials("app")
			offers[en.Name] = eng.AppEnv(c, en.Name, 1)
		}
		for _, sp := range e.Services { // what platformEnv sets: TARMAC_PUBLIC_URL for apps, which have a domain
			svc := Service{Name: sp.Name, Type: sp.Type, env: Environment{Name: e.Name, project: Project{Name: p.Name}}}
			if sp.Type == typeApp {
				svc.Domain = sp.Name + "-demo"
			}
			offers[sp.Name] = (&server{}).platformEnv(svc)
		}
		vars := []map[string]string{e.Vars}
		for _, s := range e.Services {
			vars = append(vars, s.Vars)
		}
		for _, vs := range vars {
			for k, v := range vs {
				for _, m := range seedRef.FindAllStringSubmatch(v, -1) {
					if _, ok := offers[m[1]][m[2]]; !ok {
						t.Errorf("%s/%s/%s: %s=%s: %s offers no %s", w.Name, p.Name, e.Name, k, v, m[1], m[2])
					}
				}
			}
		}
	})
}

func TestSeedPlanRoles(t *testing.T) {
	keys := map[string]bool{}
	for _, a := range seedAccounts {
		keys[a.Key] = true
	}
	roles := map[string]map[string]string{}
	for _, w := range seedPlan("x") {
		roles[w.Name] = map[string]string{w.Owner: "owner"}
		for _, m := range w.Members {
			if !keys[m.Account] {
				t.Errorf("%s: unknown account %s", w.Name, m.Account)
			}
			if _, ok := roleNames[m.Role]; !ok {
				t.Errorf("%s: unknown role %s", w.Name, m.Role)
			}
			roles[w.Name][m.Account] = m.Role
		}
	}
	want := map[string]map[string]string{
		"Acme":    {"uxtest": "owner", "alice": "developer"},
		"Globex":  {"alice": "owner", "uxtest": "admin"},
		"Initech": {"bob": "owner", "uxtest": "viewer", "alice": "developer"},
	}
	for ws, w := range want {
		if !maps.Equal(roles[ws], w) {
			t.Errorf("%s: roles %v, want %v", ws, roles[ws], w)
		}
	}
}

func TestFindWorkspaceOnlyOwned(t *testing.T) {
	ws := []Workspace{{Name: "Acme", Slug: "acme-x", Role: "viewer"}, {Name: "Acme", Slug: "acme", Role: "owner"}}
	if w, ok := findWorkspace(ws, "Acme"); !ok || w.Slug != "acme" {
		t.Errorf("found %+v %v, want the owned acme", w, ok)
	}
	if _, ok := findWorkspace(ws[:1], "Acme"); ok {
		t.Error("found a workspace the caller doesn't own")
	}
}

func TestMemberChange(t *testing.T) {
	members := []Member{{Email: "a@x", Role: "owner"}, {Email: "b@x", Role: "viewer"}}
	for _, c := range []struct{ email, role, want string }{
		{"b@x", "viewer", ""},
		{"b@x", "developer", memberRole},
		{"c@x", "admin", memberInvite},
	} {
		if got := memberChange(members, c.email, c.role); got != c.want {
			t.Errorf("memberChange(%s, %s) = %q, want %q", c.email, c.role, got, c.want)
		}
	}
}

func TestVariablesToSet(t *testing.T) {
	have := []EnvVar{
		{Key: "SAME", Value: "1", Source: "service"},
		{Key: "CHANGED", Value: "old", Source: "service"},
		{Key: "REF", Value: "postgres://...", Raw: "${{db.DATABASE_URL}}", Source: "service"},
		{Key: "SECRET", Source: "project", Secret: true},
		{Key: "ELSEWHERE", Value: "1", Source: "environment"},
	}
	want := map[string]string{"SAME": "1", "CHANGED": "new", "REF": "${{db.DATABASE_URL}}", "ELSEWHERE": "1", "NEW": "x"}
	got := variablesToSet(want, have, "service")
	if w := map[string]string{"CHANGED": "new", "ELSEWHERE": "1", "NEW": "x"}; !maps.Equal(got, w) {
		t.Errorf("variablesToSet = %v, want %v", got, w)
	}
	if got := variablesToSet(map[string]string{"SECRET": "s"}, have, "project"); len(got) != 0 {
		t.Errorf("an existing secret is set again: %v", got)
	}
}

func TestCodeSettings(t *testing.T) {
	app := servicePlan{Type: typeApp, Sleep: true}
	set, ok := codeSettings(Service{}, app)
	if !ok || *set.CPULimit != seedAppCPU || *set.MemoryLimitMB != seedAppMemoryMB || *set.SleepAfter != seedSleepAfter {
		t.Errorf("a new app gets %+v %v", set, ok)
	}
	if _, ok := codeSettings(Service{CPULimit: seedAppCPU, MemoryLimitMB: seedAppMemoryMB, SleepAfter: seedSleepAfter}, app); ok {
		t.Error("an app that has its settings is changed again")
	}
	set, ok = codeSettings(Service{CPULimit: seedAppCPU, MemoryLimitMB: seedAppMemoryMB}, servicePlan{Type: typeWorker, Sleep: true})
	if ok || set.SleepAfter != nil {
		t.Errorf("a worker is put to sleep: %+v", set)
	}
}

func TestEngineSettings(t *testing.T) {
	p := enginePlan{ReadReplicas: 1, Settings: map[string]string{"pooling": "on"}}
	set, ok := engineSettings(Service{Settings: map[string]string{"pooling": "off"}}, p)
	if !ok || *set.ReadReplicas != 1 || set.Settings["pooling"] != "on" {
		t.Errorf("engineSettings = %+v %v", set, ok)
	}
	if _, ok := engineSettings(Service{ReadReplicas: 1, Settings: map[string]string{"pooling": "on"}}, p); ok {
		t.Error("an engine that has its settings is changed again")
	}
	if _, ok := engineSettings(Service{}, enginePlan{}); ok {
		t.Error("an engine with nothing planned is changed")
	}
}

func TestDeployDecision(t *testing.T) {
	live := &Deployment{Status: statusLive}
	for _, c := range []struct {
		svc      Service
		redeploy bool
		want     bool
	}{
		{Service{}, false, true},
		{Service{Live: live}, false, false},
		{Service{Live: live}, true, true},
		{Service{Live: live, Latest: &Deployment{Status: statusBuilding}}, true, false},
		{Service{Latest: &Deployment{Status: statusAwaiting}}, true, false},
		{Service{Latest: &Deployment{Status: statusFailed}}, false, true},
		{Service{Latest: &Deployment{Status: statusCancelled}}, false, true},
	} {
		if got, why := deployDecision(c.svc, c.redeploy); got != c.want {
			t.Errorf("deployDecision(live %v, latest %v, redeploy %v) = %v (%s), want %v", c.svc.Live, c.svc.Latest, c.redeploy, got, why, c.want)
		}
	}
}

// TestUnplannedServices checks that apps the plan dropped are listed for removal, and
// engines never are.
func TestUnplannedServices(t *testing.T) {
	e := Environment{Services: []Service{{Name: "web"}, {Name: "old-app"}, {Name: "db", Engine: "postgres"}}}
	got := unplannedServices(e, envPlan{Services: []servicePlan{{Name: "web"}}})
	if len(got) != 1 || got[0] != "old-app" {
		t.Errorf("unplannedServices = %v, want [old-app]", got)
	}
}

func TestHasDomainVolumeAlert(t *testing.T) {
	svc := Service{Domains: []string{"a.localhost"}, Pending: []CustomDomain{{Hostname: "b.example.com"}}, Volumes: []Volume{{Path: "/data"}}}
	if !hasDomain(svc, "a.localhost") || !hasDomain(svc, "b.example.com") || hasDomain(svc, "c.localhost") {
		t.Error("hasDomain is wrong")
	}
	if !hasVolume(svc, "/data") || hasVolume(svc, "/other") {
		t.Error("hasVolume is wrong")
	}
	if !hasAlert([]AlertRule{{Metric: "cpu"}}, "cpu") || hasAlert(nil, "cpu") {
		t.Error("hasAlert is wrong")
	}
}

func TestSeedCredsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	accounts := []seededAccount{
		{seedAccount: seedAccounts[0], seedCreds: seedCreds{Password: "pw1", TOTPSecret: "AAAA", RecoveryCodes: []string{"aaaa-bbbb", "cccc-dddd"}}},
		{seedAccount: seedAccounts[1], seedCreds: seedCreds{Password: "pw2", TOTPSecret: "BBBB", RecoveryCodes: []string{"eeee-ffff"}}},
	}
	path, err := writeSeedCreds(dir, accounts, "http://tarmac.localhost:8080")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, filepath.Join(dir, uxTestFile)} {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, mode %v; want 0600", f, err, info.Mode().Perm())
		}
	}
	got, err := loadSeedCreds(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		g := got[a.Key]
		if g.Password != a.Password || g.TOTPSecret != a.TOTPSecret || !slices.Equal(g.RecoveryCodes, a.RecoveryCodes) {
			t.Errorf("%s: read back %+v, want %+v", a.Key, g, a.seedCreds)
		}
	}
}

func TestLoadSeedCredsPrefersUXTestFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, seedAccountsFile), []byte("UXTEST_PASSWORD=old\nALICE_PASSWORD=a\n"), 0o600)
	os.WriteFile(filepath.Join(dir, uxTestFile), []byte("email=uxtest@tarmac.test\npassword=kept\ntotp_secret=ABCD\nrecovery_codes=\"x y\"\n"), 0o600)
	got, err := loadSeedCreds(dir)
	if err != nil {
		t.Fatal(err)
	}
	if u := got["uxtest"]; u.Password != "kept" || u.TOTPSecret != "ABCD" || !slices.Equal(u.RecoveryCodes, []string{"x", "y"}) {
		t.Errorf("uxtest = %+v, want the UX test file's", u)
	}
	if got["alice"].Password != "a" || got["bob"].Password != "" {
		t.Errorf("alice %+v, bob %+v", got["alice"], got["bob"])
	}
}

func TestLoadSeedCredsWithoutFiles(t *testing.T) {
	got, err := loadSeedCreds(t.TempDir())
	if err != nil || got["uxtest"].Password != "" {
		t.Errorf("loadSeedCreds = %+v, %v", got, err)
	}
}

func TestNewSeedPassword(t *testing.T) {
	a, b := newSeedPassword(), newSeedPassword()
	if len(a) != 20 || a == b {
		t.Errorf("passwords %q and %q", a, b)
	}
	if _, err := checkCredentials("someone@tarmac.test", a); err != nil {
		t.Errorf("a seed password is refused: %v", err)
	}
}

func TestSeedTarGz(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o644)
	os.WriteFile(filepath.Join(dir, "src", "a.txt"), []byte("a"), 0o644)
	os.MkdirAll(filepath.Join(dir, "node_modules", "x"), 0o755)
	os.WriteFile(filepath.Join(dir, "node_modules", "x", "index.js"), []byte("x"), 0o644)
	files, err := seedSourceFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := seedTarGz(&buf, dir, files); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	slices.Sort(names)
	if want := []string{"main.go", "src/a.txt"}; !slices.Equal(names, want) {
		t.Errorf("archive has %v, want %v", names, want)
	}
}

func TestSeedAPIURL(t *testing.T) {
	t.Setenv("TARMAC_API_URL", "http://localhost:8080/")
	if got := seedAPIURL(); got != "http://localhost:8080" {
		t.Errorf("seedAPIURL = %q", got)
	}
	t.Setenv("TARMAC_API_URL", "")
	t.Setenv("DASHBOARD_URL", "")
	if got := seedAPIURL(); !strings.HasPrefix(got, "http://tarmac.localhost") {
		t.Errorf("seedAPIURL = %q, want the default dashboard", got)
	}
}
