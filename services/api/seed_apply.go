// Applying the seed's plan (seed_plan.go) over the running API, as the demo accounts:
// workspaces and members, projects and environments, variables, engines and code
// services. Whatever exists already (looked up by name) is kept; a step that fails is
// reported and the rest carries on. Waiting for engines and deploys is in
// seed_wait.go.

package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// seeder applies the plan: a client per account (by key), where the example folders
// are, and what it found to wait for, deploy and protect along the way.
type seeder struct {
	clients  map[string]seedClient
	emails   map[string]string // account key → email
	examples string
	opts     seedOptions

	mu       sync.Mutex
	problems []string
	engines  []engineJob
	deploys  []deployJob
	protect  []envRef
	shown    []projectRef // what the summary lists
}

// seedOptions are the seed's limits: builds at a time, and how long to wait for each
// deploy and for the engines.
type seedOptions struct {
	Builds     int
	DeployWait time.Duration
	EngineWait time.Duration
	Redeploy   bool // deploy live services again (their examples changed)
}

// envRef is an environment, with the client that reaches its workspace.
type envRef struct {
	c            seedClient
	workspace    string // its name, for messages
	project, env string
}

// String is the environment as people write it: Workspace/project/env.
func (e envRef) String() string { return e.workspace + "/" + e.project + "/" + e.env }

// projectRef is a project the summary lists, with the client that reaches it.
type projectRef struct {
	c                  seedClient
	workspace, project string
}

// engineJob is an engine to wait for, then give its replicas and settings.
type engineJob struct {
	envRef
	plan enginePlan
}

// deployJob is a code service to deploy from an example folder.
type deployJob struct {
	envRef
	plan servicePlan
}

// logf prints a line of progress.
func (sd *seeder) logf(format string, args ...any) { fmt.Printf("  "+format+"\n", args...) }

// failf prints and records a step that failed; the seed carries on.
func (sd *seeder) failf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintln(os.Stderr, "  ! "+msg)
	sd.mu.Lock()
	sd.problems = append(sd.problems, msg)
	sd.mu.Unlock()
}

// applyWorkspace makes a workspace with its members, channel and projects.
func (sd *seeder) applyWorkspace(wp workspacePlan) {
	fmt.Printf("%s (owner %s)\n", wp.Name, sd.emails[wp.Owner])
	slug, err := sd.ensureWorkspace(sd.clients[wp.Owner], wp.Name)
	if err != nil {
		sd.failf("%s: workspace: %v", wp.Name, err)
		return
	}
	c := sd.clients[wp.Owner].as(slug)
	sd.ensureMembers(c, wp)
	if wp.Channel != nil {
		sd.ensureChannel(c, wp.Name, *wp.Channel)
	}
	for _, pp := range wp.Projects {
		sd.applyProject(c, wp.Name, pp)
	}
}

// ensureWorkspace finds the owner's workspace named name, or makes it, and returns its
// slug.
func (sd *seeder) ensureWorkspace(owner seedClient, name string) (string, error) {
	var mine []Workspace
	if err := owner.call(http.MethodGet, "/v1/workspaces", nil, &mine); err != nil {
		return "", err
	}
	if w, ok := findWorkspace(mine, name); ok {
		return w.Slug, nil
	}
	var w Workspace
	if err := owner.call(http.MethodPost, "/v1/workspaces", map[string]string{"name": name}, &w); err != nil {
		return "", err
	}
	sd.logf("created workspace %s (%s)", name, w.Slug)
	return w.Slug, nil
}

// ensureMembers makes each planned member one at their role: invited by the owner and
// accepting as themselves, or with their role changed.
func (sd *seeder) ensureMembers(c seedClient, wp workspacePlan) {
	var list struct{ Members []Member }
	if err := c.call(http.MethodGet, "/v1/workspace/members", nil, &list); err != nil {
		sd.failf("%s: members: %v", wp.Name, err)
		return
	}
	for _, m := range wp.Members {
		email := sd.emails[m.Account]
		var err error
		switch memberChange(list.Members, email, m.Role) {
		case memberInvite:
			err = sd.inviteMember(c, sd.clients[m.Account], email, m.Role)
		case memberRole:
			err = c.call(http.MethodPatch, "/v1/workspace/members/"+url.PathEscape(email), map[string]string{"role": m.Role}, nil)
		default:
			continue
		}
		if err != nil {
			sd.failf("%s: member %s as %s: %v", wp.Name, email, m.Role, err)
			continue
		}
		sd.logf("%s is a %s", email, m.Role)
	}
}

// inviteMember invites email at role and accepts the invitation as them.
func (sd *seeder) inviteMember(c, invitee seedClient, email, role string) error {
	var inv Invitation
	if err := c.call(http.MethodPost, "/v1/workspace/invitations", map[string]string{"email": email, "role": role}, &inv); err != nil {
		return err
	}
	return invitee.as("").call(http.MethodPost, "/v1/invitations/accept", map[string]string{"token": inv.Token}, nil)
}

// ensureChannel adds the notification channel unless one has its name.
func (sd *seeder) ensureChannel(c seedClient, workspace string, ch channelRequest) {
	var list struct{ Channels []Channel }
	if err := c.call(http.MethodGet, "/v1/workspace/notifications", nil, &list); err != nil {
		sd.failf("%s: notification channels: %v", workspace, err)
		return
	}
	if slices.ContainsFunc(list.Channels, func(x Channel) bool { return x.Name == ch.Name }) {
		return
	}
	if err := c.call(http.MethodPost, "/v1/workspace/notifications", ch, nil); err != nil {
		sd.failf("%s: notification channel %s: %v", workspace, ch.Name, err)
		return
	}
	sd.logf("added notification channel %s (%s)", ch.Name, strings.Join(ch.Events, ", "))
}

// applyProject makes a project, its shared variables and its environments.
func (sd *seeder) applyProject(c seedClient, workspace string, pp projectPlan) {
	p, err := sd.ensureProject(c, pp)
	if err != nil {
		sd.failf("%s/%s: project: %v", workspace, pp.Name, err)
		return
	}
	sd.mu.Lock()
	sd.shown = append(sd.shown, projectRef{c: c, workspace: workspace, project: pp.Name})
	sd.mu.Unlock()
	sd.ensureVariables(c, workspace+"/"+pp.Name, projectPath(pp.Name)+"/variables", "project", pp.Shared, nil)
	sd.ensureVariables(c, workspace+"/"+pp.Name, projectPath(pp.Name)+"/variables", "project", pp.Secrets, slices.Collect(maps.Keys(pp.Secrets)))
	for _, ep := range pp.Envs {
		ref := envRef{c: c, workspace: workspace, project: pp.Name, env: ep.Name}
		e, err := sd.ensureEnv(ref, p, ep)
		if err != nil {
			sd.failf("%s: environment: %v", ref, err)
			continue
		}
		sd.applyEnv(ref, e, ep)
	}
}

// ensureProject finds the project or makes it, with its first environment, and returns
// it with its environments and their services.
func (sd *seeder) ensureProject(c seedClient, pp projectPlan) (Project, error) {
	var p Project
	err := c.call(http.MethodGet, projectPath(pp.Name), nil, &p)
	if !hasStatus(err, http.StatusNotFound) {
		return p, err
	}
	if err := c.call(http.MethodPost, "/v1/projects", map[string]string{"name": pp.Name, "environment": pp.Envs[0].Name}, nil); err != nil {
		return p, err
	}
	sd.logf("created project %s", pp.Name)
	return p, c.call(http.MethodGet, projectPath(pp.Name), nil, &p)
}

// ensureEnv finds the environment in p or makes it: on cluster local when the caller is
// an operator (others can't choose, and get the default cluster), with a lifetime for a
// preview.
func (sd *seeder) ensureEnv(ref envRef, p Project, ep envPlan) (Environment, error) {
	if e, ok := findEnv(p, ep.Name); ok {
		return e, nil
	}
	req := createEnvRequest{Name: ep.Name, TTL: ep.TTL}
	if sd.operatorClient(ref.c) {
		req.Cluster = localNode
	}
	var e Environment
	if err := ref.c.call(http.MethodPost, projectPath(ref.project)+"/environments", req, &e); err != nil {
		return e, err
	}
	sd.logf("created environment %s/%s", ref.project, ep.Name)
	return e, nil
}

// operatorClient reports whether c acts as a platform operator.
func (sd *seeder) operatorClient(c seedClient) bool {
	for _, a := range seedAccounts {
		if a.Operator && sd.clients[a.Key].token == c.token {
			return true
		}
	}
	return false
}

// applyEnv makes an environment's engines, sets its variables, makes its code services,
// and queues them for waiting and deploying, and the environment for protecting.
func (sd *seeder) applyEnv(ref envRef, e Environment, ep envPlan) {
	if e.Protected {
		// A protected environment holds deploys for approval and refuses deletions: lift
		// it for this run, and protectEnvs puts it back once the deploys are done.
		if err := ref.c.call(http.MethodPatch, envPath(ref.project, ref.env), updateEnvRequest{Protected: ptr(false)}, nil); err != nil {
			sd.failf("%s: lifting its protection for this run: %v", ref, err)
			return
		}
		e.Protected = false
		sd.logf("%s: protection lifted for this run", ref)
	}
	sd.removeUnplanned(ref, e, ep)
	for _, en := range ep.Engines {
		if sd.ensureEngine(ref, e, en) {
			sd.mu.Lock()
			sd.engines = append(sd.engines, engineJob{envRef: ref, plan: en})
			sd.mu.Unlock()
		}
	}
	// After the engines, which the variables may reference.
	sd.ensureVariables(ref.c, ref.String(), envPath(ref.project, ref.env)+"/variables", "environment", ep.Vars, nil)
	for _, sp := range ep.Services {
		if sd.ensureCodeService(ref, e, sp) {
			sd.mu.Lock()
			sd.deploys = append(sd.deploys, deployJob{envRef: ref, plan: sp})
			sd.mu.Unlock()
		}
	}
	if ep.Protect && !e.Protected {
		sd.mu.Lock()
		sd.protect = append(sd.protect, ref)
		sd.mu.Unlock()
	}
}

// removeUnplanned deletes the apps, workers and jobs in e that the plan no longer has
// (renamed or dropped examples). Engines are kept: they hold data.
func (sd *seeder) removeUnplanned(ref envRef, e Environment, ep envPlan) {
	for _, svc := range unplannedServices(e, ep) {
		if err := ref.c.call(http.MethodDelete, servicePath(ref.project, ref.env, svc), nil, nil); err != nil {
			sd.failf("%s: removing %s, which the plan no longer has: %v", ref, svc, err)
			continue
		}
		sd.logf("%s: removed %s, which the plan no longer has", ref, svc)
	}
}

// ensureVariables sets the variables of want that aren't set yet at path (a scope's
// variables, whose own are those from source), keeping secret those named in secret.
func (sd *seeder) ensureVariables(c seedClient, where, path, source string, want map[string]string, secret []string) {
	if len(want) == 0 {
		return
	}
	var have []EnvVar
	if err := c.call(http.MethodGet, path, nil, &have); err != nil {
		sd.failf("%s: variables: %v", where, err)
		return
	}
	set := variablesToSet(want, have, source)
	if len(set) == 0 {
		return
	}
	req := variablesRequest{Set: set}
	for _, k := range secret {
		if _, ok := set[k]; ok {
			req.Secret = append(req.Secret, k)
		}
	}
	if err := c.call(http.MethodPatch, path, req, nil); err != nil {
		sd.failf("%s: variables %s: %v", where, strings.Join(slices.Sorted(maps.Keys(set)), ", "), err)
		return
	}
	sd.logf("%s: set %s variables %s", where, source, strings.Join(slices.Sorted(maps.Keys(set)), ", "))
}

// ensureEngine makes an engine unless it exists, at the dev preset's size; one that
// failed is restarted, which provisions it again. It reports whether to wait for it:
// not when it couldn't be made or restarted.
func (sd *seeder) ensureEngine(ref envRef, e Environment, en enginePlan) bool {
	if svc, ok := findService(e, en.Name); ok {
		if svc.Status != svcFailed {
			return true
		}
		if err := ref.c.call(http.MethodPost, servicePath(ref.project, ref.env, en.Name)+"/restart", nil, nil); err != nil {
			sd.failf("%s: %s (%s) failed earlier (%s), and restarting it failed: %v", ref, en.Name, en.Engine, svc.Error, err)
			return false
		}
		sd.logf("%s: %s (%s) failed earlier; restarting it", ref, en.Name, en.Engine)
		return true
	}
	preset := enginePresetDev()
	req := map[string]any{"name": en.Name, "engine": en.Engine, "cpu_limit": preset.CPU,
		"memory_limit_mb": preset.MemoryMB, "backup_retention": preset.Backups}
	if err := ref.c.call(http.MethodPost, envPath(ref.project, ref.env)+"/services", req, nil); err != nil {
		sd.failf("%s: %s (%s): %v", ref, en.Name, en.Engine, err)
		return false
	}
	sd.logf("%s: provisioning %s (%s, %s)", ref, en.Name, en.Engine, sizeText(preset.CPU, preset.MemoryMB))
	return true
}

// ensureCodeService makes an app, worker or job unless it exists, and gives it the
// seed's size, sleep, volume, domain, alert and variables. It reports whether to queue
// it for deploying.
func (sd *seeder) ensureCodeService(ref envRef, e Environment, sp servicePlan) bool {
	path := servicePath(ref.project, ref.env, sp.Name)
	svc, ok := findService(e, sp.Name)
	if !ok {
		req := createServiceRequest{Name: sp.Name, Type: sp.Type, StartCommand: sp.Start, Schedule: sp.Schedule}
		if err := ref.c.call(http.MethodPost, envPath(ref.project, ref.env)+"/services", req, &svc); err != nil {
			sd.failf("%s: %s: %v", ref, sp.Name, err)
			return false
		}
		sd.logf("%s: created %s %s (from examples/%s)", ref, sp.Type, sp.Name, sp.Example)
	}
	if set, change := codeSettings(svc, sp); change {
		if err := ref.c.call(http.MethodPatch, path, set, nil); err != nil {
			sd.failf("%s: %s settings: %v", ref, sp.Name, err)
		}
	}
	if sp.Volume != "" && !hasVolume(svc, sp.Volume) {
		sd.step(ref, sp.Name, "volume "+sp.Volume, ref.c.call(http.MethodPost, path+"/volumes",
			map[string]any{"path": sp.Volume, "size_mb": seedVolumeMB}, nil))
	}
	if sp.Domain != "" && !hasDomain(svc, sp.Domain) {
		sd.step(ref, sp.Name, "domain "+sp.Domain, ref.c.call(http.MethodPost, path+"/domains", map[string]string{"hostname": sp.Domain}, nil))
	}
	if sp.Alert != nil {
		sd.ensureAlert(ref, sp)
	}
	sd.ensureVariables(ref.c, ref.String()+"/"+sp.Name, path+"/variables", "service", sp.Vars, nil)
	return true
}

// ensureAlert adds the service's alert unless it has one on that metric.
func (sd *seeder) ensureAlert(ref envRef, sp servicePlan) {
	path := servicePath(ref.project, ref.env, sp.Name) + "/alerts"
	var rules []AlertRule
	if err := ref.c.call(http.MethodGet, path, nil, &rules); err != nil {
		sd.failf("%s: %s alerts: %v", ref, sp.Name, err)
		return
	}
	if !hasAlert(rules, sp.Alert.Metric) {
		sd.step(ref, sp.Name, fmt.Sprintf("alert %s > %g", sp.Alert.Metric, sp.Alert.Threshold), ref.c.call(http.MethodPost, path, sp.Alert, nil))
	}
}

// step logs a step on a service that worked, or records one that failed.
func (sd *seeder) step(ref envRef, service, what string, err error) {
	if err != nil {
		sd.failf("%s: %s %s: %v", ref, service, what, err)
		return
	}
	sd.logf("%s: %s: added %s", ref, service, what)
}

// protectEnvs protects the environments the plan protects, once their deploys are done.
func (sd *seeder) protectEnvs() {
	for _, ref := range sd.protect {
		if err := ref.c.call(http.MethodPatch, envPath(ref.project, ref.env), updateEnvRequest{Protected: ptr(true)}, nil); err != nil {
			sd.failf("%s: protecting: %v", ref, err)
			continue
		}
		sd.logf("%s is protected: deploys there wait for approval", ref)
	}
}
