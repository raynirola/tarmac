// Describing services for the API: the fields of Service that aren't stored but
// derived, such as its live deployment, where it runs, its links and its URL.

package main

import (
	"context"
	"errors"
	"time"

	"tarmac/api/engines"
)

// describe fills in a service's derived fields. single adds details only shown on its own page.
func (s *server) describe(ctx context.Context, svc Service, single bool) (Service, error) {
	svc.Project, svc.Environment, svc.PrivateHost = svc.env.project.Name, svc.env.Name, svc.Name
	if svc.engineBacked() {
		return s.describeEngine(ctx, svc, single)
	}

	svc.Status = svcNotDeployed
	deps, err := s.listDeployments(ctx, svc.ID, 1)
	if err != nil {
		return svc, err
	}
	if len(deps) > 0 {
		svc.Latest, svc.Status = &deps[0], deps[0].Status
	}
	if svc, err = s.describeLive(ctx, svc); err != nil {
		return svc, err
	}
	if svc.Domain != "" {
		svc.URL = s.appURL(svc.Domain)
	}
	if svc.Type == typeCron && svc.Live != nil {
		svc.NextRun = nextRun(svc.Schedule, time.Now().UTC())
	}
	svc.Runtime = s.serviceRuntime(ctx, svc)
	if svc.Volumes, err = s.listVolumes(ctx, svc.ID); err != nil {
		return svc, err
	}
	if svc.Domains, err = s.customDomains(ctx, svc.ID); err != nil {
		return svc, err
	}
	if svc.Pending, err = s.pendingDomains(ctx, svc.ID); err != nil {
		return svc, err
	}
	svc.Repo, err = s.repoLink(ctx, svc.ID)
	return s.hidePlacement(ctx, svc), err
}

// hidePlacement drops which machines a service runs on unless the caller operates the
// platform: users see their services, not the servers under them.
func (s *server) hidePlacement(ctx context.Context, svc Service) Service {
	if len(svc.RunsOn) > 0 && s.needOperator(ctx) != nil {
		svc.RunsOn = nil
	}
	return svc
}

// describeEngine fills in an engine-backed service's derived fields: its node, the
// services that use it, its settings and, when single and the caller is a developer,
// a connection URL from this machine.
func (s *server) describeEngine(ctx context.Context, svc Service, single bool) (Service, error) {
	if svc.Container != "" {
		svc.RunsOn = []string{fleet.node(svc.NodeID).ID}
	}
	users, err := s.usersOf(ctx, svc)
	if err != nil {
		return svc, err
	}
	for _, u := range users {
		svc.UsedBy = append(svc.UsedBy, u.Name)
	}
	if e, ok := engines.Get(svc.Engine); ok {
		if single && svc.HostPort > 0 && !fleet.node(svc.NodeID).remote() && need(ctx, roleDeveloper) == nil {
			svc.ConnURL = e.URL(svc.Credentials, localPublishIP, svc.HostPort)
		}
		if conf, ok := e.(engines.Configurable); ok {
			svc.Settings, svc.SettingDefs = engines.Effective(e, svc.SettingOverrides), conf.Settings()
		}
	}
	return s.hidePlacement(ctx, svc), nil
}

// describeLive fills in an app, worker or job's live deployment and the nodes its
// replicas run on. Having no live deployment isn't an error.
func (s *server) describeLive(ctx context.Context, svc Service) (Service, error) {
	switch live, err := s.liveDeployment(ctx, svc.ID); {
	case err == nil:
		svc.Live = &live
		seen := map[string]bool{}
		for _, in := range live.Instances {
			if n := fleet.node(in.Node).ID; !seen[n] {
				seen[n] = true
				svc.RunsOn = append(svc.RunsOn, n)
			}
		}
	case !errors.Is(err, errNotFound):
		return svc, err
	}
	return svc, nil
}

// describeAll lists an environment's services, each described as in a list.
func (s *server) describeAll(ctx context.Context, env Environment) ([]Service, error) {
	svcs, err := s.listServices(ctx, env)
	if err != nil {
		return nil, err
	}
	for i := range svcs {
		if svcs[i], err = s.describe(ctx, svcs[i], false); err != nil {
			return nil, err
		}
	}
	return svcs, nil
}
