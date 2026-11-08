// Build caching. Docker's BuildKit already reuses unchanged layers between builds, so a
// rebuild after a code change only redoes the steps after it. What the platform adds:
//
//   - Isolation: Railpack's cache directories (npm, pip, composer, .next/cache, apt...)
//     are BuildKit cache mounts named in the build plan, and those names are global to
//     the builder, so every app would share one npm cache, and a build could plant files
//     another's build then uses. Each environment builds in its own builder
//     (builders.go), so its caches, including mounts a user's own Dockerfile declares,
//     are its own: a PR preview or a development environment can't poison what a
//     production build reads. The plan's cache names are also prefixed with the
//     environment's ID.
//   - Limits: build cache older than a week is dropped, and its total is capped at
//     BUILD_CACHE_MAX (default 10GB). Old deployments' images are deleted, keeping what's
//     live or in flight and each service's latest few, for rollbacks.
//   - Visibility: the deploy log says how many build steps came from the cache.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// keepImages is how many of each service's latest images are kept for rollbacks,
// besides what's live or in flight.
const keepImages = 5

// scopeCaches renames a Railpack plan's caches to scope-name, and the steps' references.
func scopeCaches(planPath, scope string) error {
	rename := func(name string) string { return scope + "-" + name }
	return editPlan(planPath, func(plan map[string]any) {
		if caches, ok := plan["caches"].(map[string]any); ok {
			scoped := make(map[string]any, len(caches))
			for name, c := range caches {
				scoped[rename(name)] = c
			}
			plan["caches"] = scoped
		}
		steps, _ := plan["steps"].([]any)
		for _, st := range steps {
			step, _ := st.(map[string]any)
			names, _ := step["caches"].([]any)
			for i, n := range names {
				if name, ok := n.(string); ok {
					names[i] = rename(name)
				}
			}
		}
	})
}

// editPlan reads the Railpack plan at planPath, changes it with edit, and writes it back.
func editPlan(planPath string, edit func(plan map[string]any)) error {
	b, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	var plan map[string]any
	if err := json.Unmarshal(b, &plan); err != nil {
		return err
	}
	edit(plan)
	out, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	return os.WriteFile(planPath, out, 0o644)
}

// cacheCounter watches BuildKit's plain progress: each vertex ("#12 npm install") ends
// CACHED or DONE. BuildKit's own bookkeeping (loading the definition, resolving images,
// exporting) isn't counted as a build step.
type cacheCounter struct {
	mu     sync.Mutex
	names  map[string]string // vertex → its first line
	result map[string]bool   // vertex → cached
	order  []string
	buf    []byte
	line   *regexp.Regexp
}

// internalStep matches the names of BuildKit's and Railpack's bookkeeping steps, which
// cacheCounter doesn't count as build steps.
var internalStep = regexp.MustCompile(`^\[internal\]|^\[auth\]|^resolve |^load |^docker-image://|^exporting|^naming to|^writing image|^unpacking|^transferring|^local://|^importing cache|^\[railpack\] (merge|secrets)|^copy /mise|^create mise config|^mkdir /etc/mise`)

// newCacheCounter returns an empty cacheCounter.
func newCacheCounter() *cacheCounter {
	return &cacheCounter{names: map[string]string{}, result: map[string]bool{}, line: regexp.MustCompile(`^#(\d+) (.*)$`)}
}

// Write reads BuildKit progress lines from p; partial lines wait for the next write.
// It never fails.
func (c *cacheCounter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p...)
	for {
		i := strings.IndexByte(string(c.buf), '\n')
		if i < 0 {
			break
		}
		m := c.line.FindStringSubmatch(string(c.buf[:i]))
		c.buf = c.buf[i+1:]
		if m == nil {
			continue
		}
		id, rest := m[1], m[2]
		if _, seen := c.names[id]; !seen {
			c.names[id] = rest
			c.order = append(c.order, id)
		}
		switch {
		case rest == "CACHED":
			c.result[id] = true
		case strings.HasPrefix(rest, "DONE "):
			if _, ok := c.result[id]; !ok {
				c.result[id] = false
			}
		}
	}
	return len(p), nil
}

// summary counts the finished build steps, and how many of them came from the cache.
func (c *cacheCounter) summary() (cached, total int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range c.order {
		hit, finished := c.result[id]
		if !finished || internalStep.MatchString(c.names[id]) {
			continue
		}
		total++
		if hit {
			cached++
		}
	}
	return cached, total
}

// --- cleanup

// runBuildCleanup prunes old images and build cache every hour.
func (s *server) runBuildCleanup() {
	limit := env("BUILD_CACHE_MAX", "10gb")
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		if n, err := s.pruneImages(ctx); err != nil {
			slog.Warn("pruning images", "err", err)
		} else if n > 0 {
			slog.Info("pruned old deployment images", "count", n)
		}
		if err := docker(ctx, io.Discard, "builder", "prune", "-f", "--filter", "until=168h"); err != nil {
			slog.Warn("pruning old build cache", "err", err)
		}
		if err := docker(ctx, io.Discard, "builder", "prune", "-f", "--max-used-space", limit); err != nil {
			slog.Warn("capping build cache", "limit", limit, "err", err)
		}
		docker(ctx, io.Discard, "image", "prune", "-f") // dangling layers left by retagging
		if n, freed, err := s.pruneRegistry(ctx); err != nil {
			slog.Warn("pruning the registry", "err", err)
		} else if n > 0 {
			slog.Info("pruned old images from the registry", "count", n, "freed", humanBytes(freed))
		}
		pruneBuilders(ctx)
		cancel()
		time.Sleep(time.Hour)
	}
}

// pruneImages deletes deployment images nothing needs: a service's images except the
// live one, any in flight or waiting for approval, and its latest few; and every image
// of a service that no longer exists.
func (s *server) pruneImages(ctx context.Context) (int, error) {
	total := 0
	var errs []error
	onEachNode(ctx, func(ctx context.Context) { // images copied to nodes pile up there too
		n, err := s.pruneImagesOn(ctx)
		total += n
		errs = append(errs, err)
	})
	return total, errors.Join(errs...)
}

// pruneImagesOn deletes the images on ctx's node that imagesToKeep doesn't keep, and
// marks their deployments' images pruned: services' builds, tarmac/<workspace>/<service>
// (registry_scope.go). Images still in use are skipped.
func (s *server) pruneImagesOn(ctx context.Context) (int, error) {
	out, err := dockerOutput(ctx, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=tarmac/*/svc_*")
	if err != nil || out == "" {
		return 0, err
	}
	kept, err := s.imagesToKeep(ctx)
	if err != nil {
		return 0, err
	}
	pruned := 0
	for _, img := range strings.Fields(out) {
		if kept[img] {
			continue
		}
		if err := docker(ctx, io.Discard, "rmi", img); err != nil {
			continue // still used by a container (e.g. a job run), or already gone
		}
		pruned++
		s.db.Exec(ctx, `UPDATE deployments SET image_pruned_at = now() WHERE image = $1 AND image_pruned_at IS NULL`, img)
	}
	return pruned, nil
}

// imagesToKeep are the deployment images still needed: each service's live one, any in
// flight or waiting for approval, and its latest few (rollbacks). Redeploys reuse an
// image, so distinct images are ranked by when each was last deployed.
func (s *server) imagesToKeep(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT image FROM (
			SELECT image, row_number() OVER (PARTITION BY service_id ORDER BY last_used DESC) AS n FROM (
				SELECT service_id, image, max(created_at) AS last_used FROM deployments
				WHERE image <> '' AND image_pruned_at IS NULL GROUP BY service_id, image) used) ranked
		WHERE n <= $1
		UNION SELECT image FROM deployments WHERE image <> '' AND status IN ('live', 'queued', 'building', 'deploying', 'awaiting_approval')`, keepImages)
	if err != nil {
		return nil, err
	}
	keep, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, img := range keep {
		kept[img] = true
	}
	return kept, nil
}

// cacheLine reports a build's cache use for the deploy log.
func cacheLine(c *cacheCounter) string {
	cached, total := c.summary()
	if total == 0 {
		return ""
	}
	return fmt.Sprintf("build cache: %d of %d steps reused", cached, total)
}
