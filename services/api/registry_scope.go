// Who may touch which of the registry's repositories (registry_token.go issues the
// tokens). Images the platform builds for a service are named per workspace,
// tarmac/<workspace>/<service>:<deployment> (imageName), so a token for one workspace's
// subject names repositories under tarmac/<workspace>/ only. Every token names exact
// repositories (the registry matches them exactly), and each transfer gets one for the
// one repository it moves: push and pull here, pull only on the node.
//
// Subjects:
//   - workspace:<id>: pull and push on tarmac/<id>/<service>.
//   - tarmac-platform: pull and push on the platform's own shared images, the engines'
//     archiver images (engines.SharedRepositories), which hold no workspace's code.
//   - tarmac-gc: listing the catalog, and reading and deleting manifests under
//     tarmac/, for the API's own garbage collection (registry_gc.go), which goes
//     through every repository. Only the API mints it, in-process, one request's
//     access at a time; it can't push.

package main

import (
	"fmt"
	"slices"
	"strings"

	"tarmac/api/engines"
)

// The registry's subjects (see above).
const (
	registryGC       = "tarmac-gc"
	registryPlatform = "tarmac-platform"
	workspacePrefix  = "workspace:"
)

// platformImagePrefix starts every repository the platform builds or pushes.
const platformImagePrefix = "tarmac/"

// workspaceSubject is the registry subject of workspace ws.
func workspaceSubject(ws string) string { return workspacePrefix + ws }

// imageName is the image a deployment of svc builds: in its workspace's namespace.
func imageName(svc Service, deployment string) string {
	return serviceRepository(svc) + ":" + deployment
}

// serviceRepository is the repository svc's builds go in, under its workspace's.
func serviceRepository(svc Service) string {
	return platformImagePrefix + svc.env.project.WorkspaceID + "/" + svc.ID
}

// serviceOwnsImage reports whether image is one the platform built for svc.
func serviceOwnsImage(svc Service, image string) bool {
	return svc.env.project.WorkspaceID != "" && strings.HasPrefix(image, serviceRepository(svc)+":")
}

// imageRepository is an image reference's repository: without its digest or tag.
func imageRepository(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

// imageSubject is the subject whose tokens move one of the platform's images: its
// workspace's for a service's build, the platform's for a shared image. Anything else
// isn't the platform's to move.
func imageSubject(image string) (string, error) {
	repo := imageRepository(image)
	if ws, ok := repositoryWorkspace(repo); ok {
		return workspaceSubject(ws), nil
	}
	if platformSharedRepository(repo) {
		return registryPlatform, nil
	}
	return "", fmt.Errorf("%s isn't one of the platform's images", image)
}

// repositoryWorkspace is the workspace whose namespace repo is in,
// tarmac/<workspace>/<service>, if it's in one.
func repositoryWorkspace(repo string) (string, bool) {
	rest, ok := strings.CutPrefix(repo, platformImagePrefix)
	if !ok {
		return "", false
	}
	ws, svc, ok := strings.Cut(rest, "/")
	if !ok || !validWorkspaceID(ws) || !validRepoComponent(svc) {
		return "", false
	}
	return ws, true
}

// sharedRepositories are the platform's shared images' repositories: the engines'
// archiver images, outside every workspace's namespace.
var sharedRepositories = engines.SharedRepositories()

// platformSharedRepository reports whether repo is one of the platform's shared images
// (sharedRepositories). Nothing else outside a workspace's namespace is.
func platformSharedRepository(repo string) bool { return slices.Contains(sharedRepositories, repo) }

// validWorkspaceID reports whether s has a workspace ID's form (ws_ and lowercase
// letters, digits or underscores), which is also a valid repository component.
func validWorkspaceID(s string) bool {
	rest, ok := strings.CutPrefix(s, "ws_")
	return ok && rest != "" && validRepoComponent(s) && strings.Trim(rest, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// validRepoComponent reports whether s is one non-empty repository path component:
// lowercase letters, digits and the separators . _ -, without a slash.
func validRepoComponent(s string) bool {
	return s != "" && !strings.Contains(s, "/") && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789._-") == ""
}

// registryAllows reports whether subject may have action on the resource a names.
func registryAllows(subject string, a registryAccess, action string) bool {
	if a.Type == catalogAccess.Type && a.Name == catalogAccess.Name {
		return subject == registryGC && action == "*"
	}
	if a.Type != "repository" {
		return false
	}
	switch {
	case subject == registryGC:
		return strings.HasPrefix(a.Name, platformImagePrefix) && (action == "pull" || action == "delete")
	case action != "pull" && action != "push":
		return false
	case subject == registryPlatform:
		return platformSharedRepository(a.Name)
	default:
		ws, ok := strings.CutPrefix(subject, workspacePrefix)
		got, in := repositoryWorkspace(a.Name)
		return ok && in && got == ws
	}
}

// registryGrant is the part of want that subject may have: each resource with only
// the actions allowed on it, and resources with none left out (a token server grants
// what it may of what's asked).
func registryGrant(subject string, want []registryAccess) []registryAccess {
	var out []registryAccess
	for _, a := range want {
		var actions []string
		for _, act := range a.Actions {
			if registryAllows(subject, a, act) && !slices.Contains(actions, act) {
				actions = append(actions, act)
			}
		}
		if len(actions) > 0 {
			out = append(out, registryAccess{Type: a.Type, Name: a.Name, Actions: actions})
		}
	}
	return out
}

// registryAllowsAll checks subject may have all of want: the platform asks only for
// what it needs, so anything refused is a mistake, not something to drop quietly.
func registryAllowsAll(subject string, want []registryAccess) error {
	for _, a := range want {
		for _, act := range a.Actions {
			if !registryAllows(subject, a, act) {
				return fmt.Errorf("registry: %s may not %s %s:%s", subject, act, a.Type, a.Name)
			}
		}
	}
	return nil
}
