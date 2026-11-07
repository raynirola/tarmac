// Tests that suspended workspaces' containers are stopped on every node reachable, that
// containers started after a workspace was stopped are found, and, from the source,
// that background work and GitHub events check suspension and repository use where
// they must (suspend.go, github_preview.go, github_webhook.go, deploy_pipeline.go).

package main

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNodesRuntime is a runtime whose every node runs one container of service svc-1,
// and that records which nodes were asked to stop or remove it.
type fakeNodesRuntime struct {
	Runtime
	mu      sync.Mutex
	stopped []string // node IDs
	removed []string
	failOn  string // a node whose listing fails
}

func (f *fakeNodesRuntime) List(ctx context.Context, label string, _ bool) ([]InstanceInfo, error) {
	n := nodeFrom(ctx)
	if n.ID == f.failOn {
		return nil, errors.New("listing failed")
	}
	return []InstanceInfo{{Name: "svc-1-" + n.ID, Labels: map[string]string{"tarmac.service": "svc-1"}}}, nil
}

func (f *fakeNodesRuntime) Stop(ctx context.Context, _ time.Duration, names ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, nodeFrom(ctx).ID)
	return nil
}

func (f *fakeNodesRuntime) Remove(ctx context.Context, names ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, nodeFrom(ctx).ID)
	return nil
}

// withFakeNodes runs test with the local node and node-2 up, node-1 (between them)
// down, and the fake runtime.
func withFakeNodes(t *testing.T, f *fakeNodesRuntime) {
	savedFleet, savedRunner := fleet, runner
	t.Cleanup(func() { fleet, runner = savedFleet, savedRunner })
	fleet, runner = testFleet(), f
	fleet.nodes[localNode].up.Store(true)
	fleet.nodes["node-2"].up.Store(true)
}

// TestStopServiceContainersEveryNode checks that a node that's down doesn't keep the
// nodes after it from being stopped, and is still reported.
func TestStopServiceContainersEveryNode(t *testing.T) {
	f := &fakeNodesRuntime{}
	withFakeNodes(t, f)
	err := stopServiceContainers(context.Background(), "svc-1")
	if err == nil || !strings.Contains(err.Error(), "node-1") {
		t.Errorf("err = %v, want node-1 reported", err)
	}
	if !slices.Equal(f.stopped, []string{localNode, "node-2"}) {
		t.Errorf("stopped on %v", f.stopped)
	}

	f = &fakeNodesRuntime{failOn: localNode}
	withFakeNodes(t, f)
	fleet.nodes["node-1"].up.Store(true)
	err = stopServiceContainers(context.Background(), "svc-1")
	if err == nil || !strings.Contains(err.Error(), localNode) {
		t.Errorf("err = %v, want the failed node reported", err)
	}
	if !slices.Equal(f.stopped, []string{"node-1", "node-2"}) {
		t.Errorf("stopped on %v after a failed listing", f.stopped)
	}
}

// TestRemoveServiceContainersEveryNode checks the same of removing a preview service's
// containers.
func TestRemoveServiceContainersEveryNode(t *testing.T) {
	f := &fakeNodesRuntime{}
	withFakeNodes(t, f)
	if err := removeServiceContainers(context.Background(), "svc-1"); err == nil {
		t.Error("a node down wasn't reported")
	}
	if !slices.Equal(f.removed, []string{localNode, "node-2"}) {
		t.Errorf("removed on %v", f.removed)
	}
}

// TestStrayServices checks which running containers belong to suspended workspaces.
func TestStrayServices(t *testing.T) {
	running := []InstanceInfo{
		{Name: "a", Labels: map[string]string{"tarmac.service": "svc-b"}},
		{Name: "b", Labels: map[string]string{"tarmac.service": "svc-a"}},
		{Name: "c", Labels: map[string]string{"tarmac.service": "svc-b"}},
		{Name: "d", Labels: map[string]string{"tarmac.service": "svc-active"}},
		{Name: "e", Labels: map[string]string{}},
	}
	got := strayServices(running, map[string]string{"svc-a": "ws-1", "svc-b": "ws-2", "svc-idle": "ws-1"})
	if !slices.Equal(got, []string{"svc-a", "svc-b"}) {
		t.Errorf("strays %v", got)
	}
	if got := strayServices(running, nil); len(got) != 0 {
		t.Errorf("strays with nothing suspended: %v", got)
	}
}

// TestSuspensionErrors checks the errors suspension work answers with.
func TestSuspensionErrors(t *testing.T) {
	for _, err := range []error{errSuspended, errSuspensionBusy} {
		if err.(*apiError).status != 409 || strings.Contains(err.Error(), "tarmac") {
			t.Errorf("%v", err)
		}
	}
}

// TestResetResult checks what a password reset answers.
func TestResetResult(t *testing.T) {
	b, _ := json.Marshal(resetResult{Recovered: true})
	if string(b) != `{"recovered":true}` {
		t.Errorf("%s", b)
	}
	if _, ok := apiDocs["POST /v1/auth/password/reset"]; !ok {
		t.Error("the reset isn't documented")
	}
}

// packageFuncs parses the package's non-test sources: each function's declaration by
// name, and its source text.
func packageFuncs(t *testing.T) (map[string]*ast.FuncDecl, map[string]string) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	decls, texts := map[string]*ast.FuncDecl{}, map[string]string{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				decls[fn.Name.Name] = fn
				texts[fn.Name.Name] = string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
			}
		}
	}
	return decls, texts
}

// callsIn is the names of the functions and methods fn calls, in source order.
func callsIn(fn *ast.FuncDecl) []string {
	var calls []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			switch f := c.Fun.(type) {
			case *ast.SelectorExpr:
				calls = append(calls, f.Sel.Name)
			case *ast.Ident:
				calls = append(calls, f.Name)
			}
		}
		return true
	})
	return calls
}

// TestBackgroundWorkSkipsSuspended checks that every background job that lists services
// leaves out suspended workspaces' (activeServiceSQL).
func TestBackgroundWorkSkipsSuspended(t *testing.T) {
	_, texts := packageFuncs(t)
	for _, name := range []string{
		"scheduledJobIDs",     // scheduler
		"startDueBackups",     // backups
		"runPITRBackups",      // point-in-time recovery
		"runAutoscaler",       // autoscaler
		"runSleeper",          // sleeper
		"runFailover",         // failover
		"checkPendingDomains", // domains
		"liveRoutes",          // routes
		"linkedServices",      // GitHub pushes and previews
		"previewBaseServices", // closed pull requests
	} {
		text, ok := texts[name]
		if !ok {
			t.Errorf("%s is gone", name)
			continue
		}
		if !strings.Contains(text, "activeServiceSQL") {
			t.Errorf("%s doesn't leave out suspended workspaces", name)
		}
	}
	if !strings.Contains(texts["dropPreviewSecrets"], "suspended_at IS NULL") {
		t.Error("dropPreviewSecrets checks previews in suspended workspaces, whose clean-up can't run")
	}
}

// TestChecksComeFirst checks that GitHub events check the repository may be used
// before anything is made for it or written to it, and that a deployment checks its
// workspace and source when it runs, not only when it was started.
func TestChecksComeFirst(t *testing.T) {
	decls, texts := packageFuncs(t)
	for fn, writes := range map[string][]string{
		"onPullRequest": {"prComment", "deployPreview", "previewFor", "updatePRComment"},
		"onPush":        {"deployCommit", "awaitCI"},
		"closePreviews": {"prComment", "updatePRComment"},
	} {
		calls := callsIn(decls[fn])
		check := slices.Index(calls, "eventRepoUsable")
		if check < 0 {
			t.Errorf("%s doesn't check the repository", fn)
			continue
		}
		for i, c := range calls {
			if slices.Contains(writes, c) && i < check {
				t.Errorf("%s calls %s before checking the repository", fn, c)
			}
		}
	}
	if calls := callsIn(decls["onPullRequest"]); slices.Index(calls, "closePreviews") > slices.Index(calls, "linkedServices") {
		t.Error("closed pull requests depend on the installation's workspace now")
	}
	calls := callsIn(decls["mayRun"])
	if !slices.Contains(calls, "refuseSuspended") || !slices.Contains(calls, "checkGitSource") {
		t.Errorf("mayRun calls %v", calls)
	}
	if !slices.Contains(callsIn(decls["runDeployment"]), "mayRun") {
		t.Error("a held or resumed deployment isn't checked when it runs")
	}
	if !strings.Contains(texts["checkGitSource"], "workspace_id = $2") {
		t.Error("checkGitSource doesn't check the installation's workspace")
	}
}

// TestPreviewsRechecked checks that protecting an environment, and the migration for
// previews checked before shared secrets were, have previews checked again.
func TestPreviewsRechecked(t *testing.T) {
	if !strings.Contains(recheckPreviewsSQL, "secrets_checked = false") || !strings.Contains(recheckPreviewsSQL, "base_env_id = $1") {
		t.Errorf("recheckPreviewsSQL = %s", recheckPreviewsSQL)
	}
	_, texts := packageFuncs(t)
	if !strings.Contains(texts["previewsOfProtected"], "recheckPreviewsSQL") || !strings.Contains(texts["previewsOfProtected"], "dropPreviewSecrets") {
		t.Error("previewsOfProtected doesn't check its previews again")
	}
	sql, err := migrationFiles.ReadFile("migrations/038_recheck_protected_previews.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sql), "SET secrets_checked = false") || !strings.Contains(string(sql), "b.protected") {
		t.Errorf("038: %s", sql)
	}
	calls := callsIn(packageDecl(t, "restoreWorkspace"))
	if d, s := slices.Index(calls, "dropPreviewSecrets"), slices.Index(calls, "startWorkspaceAgain"); d < 0 || d > s {
		t.Error("restoring a workspace starts its previews before their secrets go")
	}
}

// packageDecl is the package's function called name.
func packageDecl(t *testing.T, name string) *ast.FuncDecl {
	decls, _ := packageFuncs(t)
	if decls[name] == nil {
		t.Fatalf("%s is gone", name)
	}
	return decls[name]
}
