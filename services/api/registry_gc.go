package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// The registry nodes fetch images through (TransferImage) keeps every image pushed to
// it until pruneRegistry deletes the ones no deployment needs any more, the same ones
// pruneImages removes from Docker, and has the registry free their layers.

// registryMu keeps transfers and the registry's garbage collection apart: collection
// while a push is under way can delete layers the push just uploaded.
var registryMu sync.RWMutex

var registryClient = &http.Client{}

func registryURL() string { return "http://" + env("REGISTRY_URL", "localhost:5050") }

// manifestTypes are the manifests a tag can point at; asking for all of them makes the
// registry answer with the digest it stored, which is the one to delete.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

func registryGet(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, registryURL()+path, nil)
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

func manifestDigest(ctx context.Context, repo, tag string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, registryURL()+"/v2/"+repo+"/manifests/"+url.PathEscape(tag), nil)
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
	var repos []string
	for last := ""; ; { // a page at a time; the registry caps a page's size
		var page struct{ Repositories []string }
		if err := registryGet(ctx, "/v2/_catalog?n=100&last="+url.QueryEscape(last), &page); err != nil {
			return 0, 0, err
		}
		repos = append(repos, page.Repositories...)
		if len(page.Repositories) < 100 {
			break
		}
		last = page.Repositories[len(page.Repositories)-1]
	}
	type tagged struct{ repo, tag, digest string }
	var drop []tagged
	keepDigest := map[string]bool{} // a kept tag's image stays even if another tag of it goes
	for _, repo := range repos {
		if !strings.HasPrefix(repo, "tarmac/") {
			continue
		}
		var list struct{ Tags []string }
		if err := registryGet(ctx, "/v2/"+repo+"/tags/list", &list); err != nil {
			return 0, 0, err
		}
		for _, tag := range list.Tags {
			digest, err := manifestDigest(ctx, repo, tag)
			if err != nil || digest == "" {
				continue
			}
			if kept[repo+":"+tag] {
				keepDigest[digest] = true
			} else {
				drop = append(drop, tagged{repo, tag, digest})
			}
		}
	}
	deleted := 0
	for _, t := range drop {
		if keepDigest[t.digest] {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, registryURL()+"/v2/"+t.repo+"/manifests/"+t.digest, nil)
		if err != nil {
			return deleted, 0, err
		}
		resp, err := registryClient.Do(req)
		if err != nil {
			return deleted, 0, err
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusAccepted, http.StatusNotFound: // deleted, or by an earlier tag of the same image
			deleted++
		case http.StatusMethodNotAllowed:
			return 0, 0, fmt.Errorf("the registry doesn't allow deleting images: set REGISTRY_STORAGE_DELETE_ENABLED=true (compose.yaml)")
		default:
			return deleted, 0, fmt.Errorf("deleting %s:%s: %s", t.repo, t.tag, resp.Status)
		}
	}
	if deleted == 0 {
		return 0, 0, nil
	}
	freed, err := collectRegistryGarbage(ctx)
	return deleted, freed, err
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
