// The registry nodes fetch images through (TransferImage, runtime_transfer.go) keeps
// every image pushed to it until pruneRegistry deletes the ones no deployment needs any
// more, the same ones pruneImages removes from Docker, and has the registry free their
// layers. It goes through every workspace's repositories, so its requests carry tokens
// of the GC subject (list, read, delete; never push), each for what that one request
// needs (registry_scope.go).

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// registryMu keeps transfers and the registry's garbage collection apart: collection
// while a push is under way can delete layers the push just uploaded.
var registryMu sync.RWMutex

// registryClient talks to the registry's HTTP API.
var registryClient = &http.Client{}

// registryURL is the registry's HTTP API, as the platform reaches it (REGISTRY_URL).
func registryURL() string { return "http://" + env("REGISTRY_URL", "localhost:5050") }

// registryRequest is a request to path on the registry's API, with a token of the GC
// subject for access, what the request needs and nothing more
// (registry_scope.go). Only the API's own garbage collection makes them.
func registryRequest(ctx context.Context, method, path string, access registryAccess) (*http.Request, error) {
	token, err := issueRegistryToken(registryGC, access)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, registryURL()+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return req, nil
}

// registryTokenStatus is /healthz's check that the registry takes the platform's
// tokens: a token with no access, presented to its API's base, is "ok"; refused, the
// registry trusts another certificate (one made again here since it started, say).
func registryTokenStatus(ctx context.Context) string {
	token, err := issueRegistryToken(registryGC) // no access: enough for the API's base
	if err != nil {
		return "failing: " + err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, registryURL()+"/v2/", nil)
	if err != nil {
		return "failing: " + err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := registryClient.Do(req)
	if err != nil {
		return "unreachable: the registry didn't answer"
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return "ok"
	case http.StatusUnauthorized:
		return "failing: the registry refuses the platform's tokens; restart it (`just up`) if its certificate was made again"
	}
	return "failing: the registry answered " + resp.Status
}

// manifestTypes are the manifests a tag can point at; asking for all of them makes the
// registry answer with the digest it stored, which is the one to delete.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// registryGet GETs path from the registry's API, with a token for access, and decodes
// its JSON into v; a 404 (a repository with no tags left) leaves v as it is.
func registryGet(ctx context.Context, path string, access registryAccess, v any) error {
	req, err := registryRequest(ctx, http.MethodGet, path, access)
	if err != nil {
		return err
	}
	resp, err := registryClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil // a repository with no tags left
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// manifestDigest is the digest the registry stored for repo:tag, the one to delete.
func manifestDigest(ctx context.Context, repo, tag string) (string, error) {
	req, err := registryRequest(ctx, http.MethodHead, "/v2/"+repo+"/manifests/"+url.PathEscape(tag), repositoryAccess(repo, "pull"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", manifestTypes)
	resp, err := registryClient.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HEAD %s:%s: %s", repo, tag, resp.Status)
	}
	return resp.Header.Get("Docker-Content-Digest"), nil
}

// pruneRegistry deletes the registry's images no deployment needs, then has it free
// their layers. It reports how many images went and how many bytes that freed.
func (s *server) pruneRegistry(ctx context.Context) (int, int64, error) {
	kept, err := s.imagesToKeep(ctx)
	if err != nil {
		return 0, 0, err
	}
	repos, err := registryRepos(ctx)
	if err != nil {
		return 0, 0, err
	}
	drop, err := registryDrops(ctx, repos, kept)
	if err != nil {
		return 0, 0, err
	}
	deleted, err := deleteRegistryManifests(ctx, drop)
	if err != nil {
		return deleted, 0, err
	}
	if deleted == 0 {
		return 0, 0, nil
	}
	freed, err := collectRegistryGarbage(ctx)
	return deleted, freed, err
}

// registryTag is a tag in the registry and the manifest it points at.
type registryTag struct{ repo, tag, digest string }

// registryRepos names every repository in the registry, a page at a time.
func registryRepos(ctx context.Context) ([]string, error) {
	var repos []string
	for last := ""; ; { // a page at a time; the registry caps a page's size
		var page struct{ Repositories []string }
		if err := registryGet(ctx, "/v2/_catalog?n=100&last="+url.QueryEscape(last), catalogAccess, &page); err != nil {
			return nil, err
		}
		repos = append(repos, page.Repositories...)
		if len(page.Repositories) < 100 {
			return repos, nil
		}
		last = page.Repositories[len(page.Repositories)-1]
	}
}

// registryDrops are the tags of tarmac's repositories that kept (repo:tag → true) doesn't
// keep, less any whose image a kept tag also points at. A tag whose digest can't be had
// is skipped.
func registryDrops(ctx context.Context, repos []string, kept map[string]bool) ([]registryTag, error) {
	var drop []registryTag
	keepDigest := map[string]bool{} // a kept tag's image stays even if another tag of it goes
	for _, repo := range repos {
		if !strings.HasPrefix(repo, "tarmac/") {
			continue
		}
		var list struct{ Tags []string }
		if err := registryGet(ctx, "/v2/"+repo+"/tags/list", repositoryAccess(repo, "pull"), &list); err != nil {
			return nil, err
		}
		for _, tag := range list.Tags {
			digest, err := manifestDigest(ctx, repo, tag)
			if err != nil || digest == "" {
				continue
			}
			if kept[repo+":"+tag] {
				keepDigest[digest] = true
			} else {
				drop = append(drop, registryTag{repo, tag, digest})
			}
		}
	}
	return slices.DeleteFunc(drop, func(t registryTag) bool { return keepDigest[t.digest] }), nil
}

// deleteRegistryManifests deletes each tag's manifest, returning how many went (one
// already gone counts). It stops at the first failure; if the registry doesn't allow
// deleting at all, it returns 0 and says how to allow it.
func deleteRegistryManifests(ctx context.Context, drop []registryTag) (int, error) {
	deleted := 0
	for _, t := range drop {
		req, err := registryRequest(ctx, http.MethodDelete, "/v2/"+t.repo+"/manifests/"+t.digest, repositoryAccess(t.repo, "delete"))
		if err != nil {
			return deleted, err
		}
		resp, err := registryClient.Do(req)
		if err != nil {
			return deleted, err
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusAccepted, http.StatusNotFound: // deleted, or by an earlier tag of the same image
			deleted++
		case http.StatusMethodNotAllowed:
			return 0, fmt.Errorf("the registry doesn't allow deleting images: set REGISTRY_STORAGE_DELETE_ENABLED=true (compose.yaml)")
		default:
			return deleted, fmt.Errorf("deleting %s:%s: %s", t.repo, t.tag, resp.Status)
		}
	}
	return deleted, nil
}

// collectRegistryGarbage runs the registry's garbage collection, which deletes the
// layers no remaining image uses, while no transfer is pushing. It returns the bytes the
// registry's storage shrank by.
func collectRegistryGarbage(ctx context.Context) (int64, error) {
	here := withNode(ctx, fleet.node(localNode))
	list, err := runner.List(here, "com.docker.compose.service=registry", false)
	if err != nil {
		return 0, err
	}
	if len(list) == 0 {
		return 0, fmt.Errorf("no registry container (compose service registry) to collect garbage in")
	}
	name := list[0].Name
	size := func() int64 {
		out, err := runner.ExecOutput(here, name, []string{"du", "-sk", "/var/lib/registry"})
		if f := strings.Fields(out); err == nil && len(f) > 0 {
			kb, _ := strconv.ParseInt(f[0], 10, 64)
			return kb << 10
		}
		return 0
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	before := size()
	var out strings.Builder
	if err := runner.Exec(here, name, []string{"registry", "garbage-collect", "--delete-untagged", "/etc/distribution/config.yml"}, &out); err != nil {
		return 0, fmt.Errorf("registry garbage-collect: %w: %s", err, lastLine(out.String()))
	}
	return max(before-size(), 0), nil
}
