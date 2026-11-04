package main

// Database version upgrades. A minor one (18.5 to 18.6) pulls the newest image for the
// version and recreates the container on the same data: a few seconds' outage. A major
// one (Postgres 17 to 18) can't reuse the data directory: it copies everything into a new
// server of the new version, on a new volume, while the old one is read-only (reads keep
// working, writes fail), then swaps them. The old version's data stays, on its volume,
// until it's deleted, so a bad upgrade can be undone by hand.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"tarmac/api/engines"
)

// updateMinor pulls the newest image of a database's version and, if it's newer than what
// runs, restarts the database on it. It reports whether there was an update.
func (s *server) updateMinor(ctx context.Context, svc Service) (bool, error) {
	if !svc.engineBacked() || svc.Status != svcReady || svc.Container == "" {
		return false, conflictf("%s isn't a ready database", svc.Name)
	}
	e, _ := engines.Get(svc.Engine)
	base := e.Container(svc.Version, svc.Credentials).Image
	n := fleet.node(svc.NodeID)
	nctx := withNode(ctx, n)
	before, _ := dockerOutput(nctx, "image", "inspect", "-f", "{{.Id}}", base)
	if out, err := dockerOutput(nctx, "pull", "-q", base); err != nil {
		return false, fmt.Errorf("pulling %s: %w", base, err)
	} else {
		slog.Info("pulled", "image", base, "id", out)
	}
	after, _ := dockerOutput(nctx, "image", "inspect", "-f", "{{.Id}}", base)
	running, _ := dockerOutput(ctx, "inspect", "-f", "{{.Image}}", svc.Container)
	if svc.PITR {
		// It runs the archiver image built from the base here: rebuild it on the new base.
		if pit, ok := pointInTime(svc); ok {
			local := withNode(ctx, fleet.node(localNode))
			if n.remote() {
				before, _ = dockerOutput(local, "image", "inspect", "-f", "{{.Id}}", base)
				if _, err := dockerOutput(local, "pull", "-q", base); err != nil {
					return false, fmt.Errorf("pulling %s: %w", base, err)
				}
				after, _ = dockerOutput(local, "image", "inspect", "-f", "{{.Id}}", base)
			}
			if before == after {
				return false, nil
			}
			image, _ := pit.ArchiverImage(svc.Version)
			docker(local, io.Discard, "rmi", "-f", image)
			if n.remote() {
				docker(nctx, io.Discard, "rmi", "-f", image)
			}
		}
	} else if running == after {
		return false, nil
	}
	_, err := s.restartService(ctx, svc)
	return err == nil, err
}

// newerMajors are the versions a database can be upgraded to.
func newerMajors(svc Service) []string {
	e, ok := engines.Get(svc.Engine)
	if _, inPlace := e.(engines.InPlaceUpgrader); !ok || (svc.Engine != "postgres" && !inPlace) {
		return nil
	}
	cur, _ := strconv.ParseFloat(svc.Version, 64) // MySQL's are like 8.4
	var out []string
	for _, v := range e.Versions() {
		if n, _ := strconv.ParseFloat(v, 64); n > cur {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

func checkMajorUpgrade(svc Service, to string) error {
	if svc.Status != svcReady || svc.Container == "" {
		return conflictf("%s is %s; upgrade it once it's ready", svc.Name, svc.Status)
	}
	if !slices.Contains(newerMajors(svc), to) {
		e, _ := engines.Get(svc.Engine)
		return badRequestf("%s runs %s %s; newer versions: %s", svc.Name, e.Name(), svc.Version, cmpOr(strings.Join(newerMajors(svc), ", "), "none"))
	}
	if svc.PITR {
		return conflictf("turn off point-in-time restore first (its archive is for this version); turn it on again after")
	}
	if svc.Engine != "postgres" && svc.ReadReplicas > 0 {
		return conflictf("remove the read replicas first; add them again after")
	}
	return nil
}

// upgradeInPlace restarts a database on a newer version that reads its data as is.
func (s *server) upgradeInPlace(ctx context.Context, svc Service, to string) error {
	if _, err := s.db.Exec(ctx, `UPDATE services SET version = $2 WHERE id = $1`, svc.ID, to); err != nil {
		return err
	}
	svc.Version = to
	_, err := s.restartService(ctx, svc)
	return err
}

// upgradeMajor moves a Postgres database to a newer major version. It runs in the
// background: the service is "provisioning" meanwhile, and ready (or failed, with the old
// version running again) after.
func (s *server) upgradeMajor(ctx context.Context, svc Service, to string) error {
	e, _ := engines.Get(svc.Engine)
	from := svc.Version
	n := fleet.node(svc.NodeID)
	ctx = withNode(ctx, n)
	old, user := svc.Container, svc.Credentials["user"]
	volume := fmt.Sprintf("tarmac-%s-data-pg%s", svc.ID, to)
	if volume == engineVolume(svc) {
		volume += "-" + newID()[:4]
	}
	temp := engineContainer(svc) + "-upgrade"
	step := func(msg string) {
		s.setServiceState(ctx, svc.ID, svcProvisioning, "upgrading to PostgreSQL "+to+": "+msg)
	}
	undo := func(cause error) error { // the old version takes writes again
		docker(ctx, io.Discard, "rm", "-f", temp)
		docker(ctx, io.Discard, "volume", "rm", volume)
		psql(ctx, svc, old, "ALTER SYSTEM RESET default_transaction_read_only")
		psql(ctx, svc, old, "SELECT pg_reload_conf()")
		s.setServiceState(ctx, svc.ID, svcReady, "")
		return fmt.Errorf("upgrading to PostgreSQL %s: %w (still on %s)", to, cause, from)
	}

	step("pausing writes")
	for _, stmt := range []string{"ALTER SYSTEM SET default_transaction_read_only = on", "SELECT pg_reload_conf()",
		"SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()"} {
		if _, err := psql(ctx, svc, old, stmt); err != nil {
			return undo(err)
		}
	}

	step("starting the new version")
	spec := e.Container(to, svc.Credentials)
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return undo(err)
	}
	defer cleanup()
	if _, err := dockerOutput(ctx, "volume", "create", "--label", "tarmac.service="+svc.ID, volume); err != nil {
		return undo(err)
	}
	if _, err := dockerOutput(ctx, "run", "-d", "--name", temp, "--label", "tarmac.upgrade-of="+svc.ID, "--env-file", envFile,
		"-v", volume+":"+spec.DataDir, spec.Image); err != nil {
		return undo(err)
	}
	if err := waitFor(ctx, temp, e.ReadyCheck(svc.Credentials), engineReadyTimeout); err != nil {
		return undo(err)
	}

	step("copying the data")
	dump := dockerCmd(ctx, "exec", old, "pg_dumpall", "-U", user)
	load := dockerCmd(ctx, "exec", "-i", temp, "psql", "-U", user, "-d", "postgres", "-q")
	pipe, err := dump.StdoutPipe()
	if err != nil {
		return undo(err)
	}
	var dumpErr, loadOut bytes.Buffer
	dump.Stderr, load.Stdin, load.Stdout, load.Stderr = &dumpErr, pipe, &loadOut, &loadOut
	if err := dump.Start(); err != nil {
		return undo(err)
	}
	loadErr := load.Run()
	if err := dump.Wait(); err != nil {
		return undo(fmt.Errorf("pg_dumpall: %w: %s", err, strings.TrimSpace(dumpErr.String())))
	}
	if loadErr != nil {
		return undo(fmt.Errorf("loading: %w: %s", loadErr, lastLine(loadOut.String())))
	}
	// Every table made it, with every row (exact counts, so this reads them all once).
	count := `SELECT coalesce(string_agg(format('%s.%s=%s', schemaname, relname,
		(xpath('/row/c/text()', query_to_xml(format('SELECT count(*) AS c FROM %I.%I', schemaname, relname), false, true, '')))[1]::text), ',' ORDER BY schemaname, relname), '')
		FROM pg_stat_user_tables`
	want, err := psql(ctx, svc, old, count)
	if err != nil {
		return undo(err)
	}
	got, err := psql(ctx, svc, temp, count)
	if err != nil {
		return undo(err)
	}
	if got != want {
		return undo(errors.New("the copy doesn't match the original (tables or row counts differ)"))
	}

	step("switching over")
	docker(ctx, io.Discard, "rm", "-f", temp)
	if err := docker(ctx, io.Discard, "rm", "-f", old); err != nil {
		return undo(err)
	}
	for i := range runningReplicas(ctx, svc) { // they stream the old version: rebuilt below
		volume := replicaVolumeOf(ctx, replicaContainer(svc, i))
		docker(ctx, io.Discard, "rm", "-f", replicaContainer(svc, i))
		if volume != "" {
			docker(ctx, io.Discard, "volume", "rm", volume)
		}
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET version = $2, data_volume = $3, container = '' WHERE id = $1`, svc.ID, to, volume); err != nil {
		return err
	}
	if svc, err = s.serviceByID(ctx, svc.ID); err != nil {
		return err
	}
	if err := s.startEngine(ctx, svc); err != nil {
		s.setServiceState(ctx, svc.ID, svcFailed, fmt.Sprintf("upgraded to PostgreSQL %s but it didn't start: %v; the %s data is in volume tarmac-%s-data", to, err, from, svc.ID))
		return err
	}
	if svc, err = s.serviceByID(ctx, svc.ID); err != nil { // with its new container
		return err
	}
	if svc.ReadReplicas > 0 {
		step("rebuilding read replicas")
		if err := s.setReadReplicas(ctx, svc); err != nil {
			slog.Warn("rebuilding read replicas after an upgrade", "service", svc.Name, "err", err)
		}
	}
	slog.Info("upgraded", "service", svc.Name, "from", from, "to", to)
	return s.setServiceState(ctx, svc.ID, svcReady, "")
}

// oldDataVolumes are a database's volumes left by upgrades and failovers, on any node,
// that nothing uses: its previous data.
func oldDataVolumes(ctx context.Context, svc Service) []string {
	return slices.Collect(maps.Keys(oldVolumesByNode(ctx, svc)))
}

func oldVolumesByNode(ctx context.Context, svc Service) map[string]*node {
	keep := map[string]bool{engineVolume(svc): true} // replicas' volumes are in use: inUse
	old := map[string]*node{}
	for _, n := range fleet.all() {
		if !n.up.Load() {
			continue
		}
		nctx := withNode(ctx, n)
		if out, err := dockerOutput(nctx, "volume", "ls", "-q", "--filter", "label=tarmac.service="+svc.ID); err == nil {
			for _, v := range strings.Fields(out) {
				if !keep[v] && (strings.HasPrefix(v, "tarmac-"+svc.ID+"-data") || strings.HasPrefix(v, "tarmac-"+svc.ID+"-r")) && !inUse(nctx, v) {
					old[v] = n
				}
			}
		}
		// The original volume has no label: it's previous data once the data moved.
		if v := "tarmac-" + svc.ID + "-data"; !keep[v] && docker(nctx, io.Discard, "volume", "inspect", v) == nil && !inUse(nctx, v) {
			old[v] = n
		}
	}
	return old
}

func inUse(ctx context.Context, volume string) bool {
	out, _ := dockerOutput(ctx, "ps", "-aq", "--filter", "volume="+volume)
	return out != ""
}

// --- the API

// handleUpgrade takes {"to": "18"} for a major upgrade, or {} for the newest minor one.
func (s *server) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	var req struct{ To string }
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, err)
			return
		}
	}
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if req.To == "" || req.To == svc.Version {
		updated, err := s.updateMinor(ctx, svc)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"updated": updated})
		return
	}
	if err := checkMajorUpgrade(svc, req.To); err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "to", req.To)
	if svc.Engine != "postgres" {
		if err := s.upgradeInPlace(ctx, svc, req.To); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"upgrading_to": req.To})
		return
	}
	s.setServiceState(ctx, svc.ID, svcProvisioning, "upgrading to PostgreSQL "+req.To)
	go func() {
		if err := s.upgradeMajor(ctx, svc, req.To); err != nil {
			slog.Error("major upgrade", "service", svc.Name, "err", err)
			if cur, e := s.serviceByID(ctx, svc.ID); e == nil && cur.Status == svcReady {
				s.setServiceState(ctx, svc.ID, svcReady, err.Error()) // still on the old version, saying why
			}
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"upgrading_to": req.To})
}

// handleDeleteOldData deletes the volumes an upgrade or failover left behind.
func (s *server) handleDeleteOldData(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	for v, n := range oldVolumesByNode(r.Context(), svc) {
		if err := docker(withNode(r.Context(), n), io.Discard, "volume", "rm", v); err != nil {
			writeErr(w, fmt.Errorf("deleting %s: %w", v, err))
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- the dashboard

func (s *server) actionUpgrade(w http.ResponseWriter, r *http.Request) {
	to := r.FormValue("to")
	var res struct {
		Updated bool `json:"updated"`
	}
	err := s.viaAPI(r, s.handleUpgrade, map[string]string{"to": to}, &res)
	msg := "Already on the newest " + r.FormValue("version") + "."
	switch {
	case to != "":
		msg = "Upgrading to " + r.FormValue("engine") + " " + to + "; this page updates when it's done."
		if r.FormValue("engine") == "PostgreSQL" {
			msg = "Upgrading to PostgreSQL " + to + ". Writes pause while the data is copied; this page updates when it's done."
		}
	case res.Updated:
		msg = "Updated and restarted on the newest image."
	}
	done(w, r, pathURL(r)+"#config", err, msg)
}

func (s *server) actionDeleteOldData(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleDeleteOldData, nil, nil)
	done(w, r, pathURL(r)+"#config", err, "Deleted the old data.")
}
