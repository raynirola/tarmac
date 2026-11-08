// Waiting, briefly, for what the seed started: engines until they're ready (then their
// read replicas and settings), and deploys a few builds at a time until each is live,
// failed or out of time. Nothing waits for ever, and a failure is reported without
// stopping the rest. The closing summary is here too.

package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// seedPoll is how often the seed checks on engines and deploys.
const seedPoll = 3 * time.Second

// waitEngines polls every queued engine until it's ready or failed, or the engine wait
// runs out, giving each its replicas and settings once it's ready.
func (sd *seeder) waitEngines() {
	if len(sd.engines) == 0 {
		return
	}
	fmt.Printf("\nWaiting up to %s for %d engines\n", sd.opts.EngineWait, len(sd.engines))
	deadline := time.Now().Add(sd.opts.EngineWait)
	pending := sd.engines
	for len(pending) > 0 {
		var still []engineJob
		for _, j := range pending {
			if !sd.checkEngine(j) {
				still = append(still, j)
			}
		}
		pending = still
		if len(pending) == 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(seedPoll)
	}
	for _, j := range pending {
		sd.failf("%s: %s (%s) isn't ready yet; it keeps provisioning, without its replicas or settings (run the seed again to add them)", j.envRef, j.plan.Name, j.plan.Engine)
	}
}

// checkEngine looks at one engine and reports whether it's settled: ready (and given
// its replicas and settings) or failed.
func (sd *seeder) checkEngine(j engineJob) bool {
	path := servicePath(j.project, j.env, j.plan.Name)
	var svc Service
	if err := j.c.call(http.MethodGet, path, nil, &svc); err != nil {
		sd.failf("%s: %s: %v", j.envRef, j.plan.Name, err)
		return true
	}
	switch svc.Status {
	case svcReady:
	case svcFailed:
		sd.failf("%s: %s (%s) failed: %s", j.envRef, j.plan.Name, j.plan.Engine, svc.Error)
		return true
	default:
		return false
	}
	if set, change := engineSettings(svc, j.plan); change {
		if err := j.c.call(http.MethodPatch, path, set, nil); err != nil {
			sd.failf("%s: %s replicas and settings: %v", j.envRef, j.plan.Name, err)
		} else {
			sd.logf("%s: %s is ready; %s", j.envRef, j.plan.Name, describeEngineSettings(set))
		}
		return true
	}
	sd.logf("%s: %s (%s) is ready", j.envRef, j.plan.Name, j.plan.Engine)
	return true
}

// describeEngineSettings says what an engine settings change does, for the log.
func describeEngineSettings(set serviceSettings) string {
	var parts []string
	if set.ReadReplicas != nil {
		parts = append(parts, fmt.Sprintf("adding %d read replica(s)", *set.ReadReplicas))
	}
	for k, v := range set.Settings {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ", ")
}

// runDeploys deploys the queued code services, at most opts.Builds at a time, each
// followed until it settles or opts.DeployWait passes.
func (sd *seeder) runDeploys() {
	if len(sd.deploys) == 0 {
		return
	}
	fmt.Printf("\nDeploying %d services, %d at a time (each followed for up to %s)\n", len(sd.deploys), sd.opts.Builds, sd.opts.DeployWait)
	jobs := make(chan deployJob)
	var wg sync.WaitGroup
	for range max(sd.opts.Builds, 1) {
		wg.Go(func() {
			for j := range jobs {
				sd.deploy(j)
			}
		})
	}
	for _, j := range sd.deploys {
		jobs <- j
	}
	close(jobs)
	wg.Wait()
}

// deploy deploys one code service from its example folder, unless deployDecision says
// not to, and follows the deployment.
func (sd *seeder) deploy(j deployJob) {
	path := servicePath(j.project, j.env, j.plan.Name)
	var svc Service
	if err := j.c.call(http.MethodGet, path, nil, &svc); err != nil {
		sd.failf("%s: %s: %v", j.envRef, j.plan.Name, err)
		return
	}
	ok, why := deployDecision(svc, sd.opts.Redeploy)
	if sd.opts.Redeploy && svc.Latest != nil && inProgress(svc.Latest.Status) {
		// Most likely the redeploy of the current image that setting its variables just
		// started: let it finish, then deploy the example as asked.
		if _, err := sd.settle(j, *svc.Latest); err != nil {
			return
		}
		ok = true
	}
	if !ok {
		if svc.Latest != nil && inProgress(svc.Latest.Status) {
			sd.follow(j, *svc.Latest)
			return
		}
		if svc.Latest != nil && svc.Latest.Status == statusAwaiting {
			// A deploy made in a protected environment: approve it, as its owner would.
			var d Deployment
			if err := j.c.call(http.MethodPost, "/v1/deployments/"+svc.Latest.ID+"/approve", nil, &d); err != nil {
				sd.failf("%s: approving %s's deploy %s: %v", j.envRef, j.plan.Name, svc.Latest.ID, err)
				return
			}
			sd.logf("%s: approved %s's deploy %s", j.envRef, j.plan.Name, d.ID)
			sd.follow(j, d)
			return
		}
		sd.logf("%s: %s is %s; not deploying it again", j.envRef, j.plan.Name, why)
		return
	}
	d, err := j.c.upload(sd.examples+"/"+j.plan.Example, j.project, j.env, j.plan.Name)
	if err != nil {
		sd.failf("%s: deploying %s: %v", j.envRef, j.plan.Name, err)
		return
	}
	sd.logf("%s: deploying %s from examples/%s (%s)", j.envRef, j.plan.Name, j.plan.Example, d.ID)
	sd.follow(j, d)
}

// settle polls a deployment until it settles or the deploy wait runs out, and returns
// it as it was last seen (an error, already recorded, if it couldn't be read).
func (sd *seeder) settle(j deployJob, d Deployment) (Deployment, error) {
	deadline := time.Now().Add(sd.opts.DeployWait)
	for inProgress(d.Status) && time.Now().Before(deadline) {
		time.Sleep(seedPoll)
		if err := j.c.call(http.MethodGet, "/v1/deployments/"+d.ID, nil, &d); err != nil {
			sd.failf("%s: %s: deployment %s: %v", j.envRef, j.plan.Name, d.ID, err)
			return d, err
		}
	}
	return d, nil
}

// follow polls a deployment until it settles or the deploy wait runs out, and reports
// how it ended.
func (sd *seeder) follow(j deployJob, d Deployment) {
	d, err := sd.settle(j, d)
	if err != nil {
		return
	}
	switch {
	case d.Status == statusLive && d.URL != "" && j.plan.Type == typeApp:
		sd.logf("%s: %s is live at %s", j.envRef, j.plan.Name, d.URL)
	case d.Status == statusLive || d.Status == statusSuperseded:
		sd.logf("%s: %s is deployed", j.envRef, j.plan.Name)
	case d.Status == statusAwaiting:
		sd.logf("%s: %s waits for approval (%s)", j.envRef, j.plan.Name, d.ID)
	case inProgress(d.Status):
		sd.failf("%s: %s is still %s after %s; it carries on (deployment %s)", j.envRef, j.plan.Name, d.Status, sd.opts.DeployWait, d.ID)
	default:
		sd.failf("%s: %s %s: %s (log: GET /v1/deployments/%s/logs)", j.envRef, j.plan.Name, d.Status, d.Error, d.ID)
	}
}

// printSummary lists every seeded project's environments and services, with their
// status and URLs.
func (sd *seeder) printSummary() {
	fmt.Println("\nSummary")
	for _, ref := range sd.shown {
		var p Project
		if err := ref.c.call(http.MethodGet, projectPath(ref.project), nil, &p); err != nil {
			fmt.Printf("%s/%s: %v\n", ref.workspace, ref.project, err)
			continue
		}
		fmt.Printf("%s / %s\n", ref.workspace, ref.project)
		for _, e := range p.Environments {
			fmt.Printf("  %s%s\n", e.Name, seedEnvNote(e))
			for _, svc := range e.Services {
				fmt.Printf("    %-16s %-9s %-14s %s\n", svc.Name, svc.Type, seedServiceState(svc), strings.Join(seedServiceURLs(svc), "  "))
			}
		}
	}
}

// seedEnvNote marks a default, protected or preview environment in the summary.
func seedEnvNote(e Environment) string {
	var notes []string
	if e.IsDefault {
		notes = append(notes, "default")
	}
	if e.Protected {
		notes = append(notes, "protected")
	}
	if e.ExpiresAt != nil {
		notes = append(notes, "preview until "+e.ExpiresAt.Format("Jan 2 15:04"))
	}
	if len(notes) == 0 {
		return ""
	}
	return " (" + strings.Join(notes, ", ") + ")"
}

// seedServiceState is a service's state for the summary: an engine's status, or a code
// service's live or latest deployment's.
func seedServiceState(svc Service) string {
	switch {
	case svc.engineBacked():
		return svc.Status
	case svc.Live != nil && svc.Sleeping:
		return "live, asleep"
	case svc.Live != nil:
		return "live"
	case svc.Latest != nil:
		return svc.Latest.Status
	}
	return svc.Status
}

// seedServiceURLs are where an app is served: its generated URL and custom domains.
func seedServiceURLs(svc Service) []string {
	var urls []string
	if svc.URL != "" {
		urls = append(urls, svc.URL)
	}
	for _, d := range svc.Domains {
		urls = append(urls, "http://"+d)
	}
	return urls
}
