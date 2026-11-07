// Database version upgrades. A minor one (18.5 to 18.6) pulls the newest image for the
// version and recreates the container on the same data: a few seconds' outage. A major
// one (Postgres 17 to 18) can't reuse the data directory: it copies everything into a new
// server of the new version, on a new volume, while the old one is read-only (reads keep
// working, writes fail), then swaps them. The old version's data stays, on its volume,
// until it's deleted, so a bad upgrade can be undone by hand. Engines that read an older
// version's data as is (engines.InPlaceUpgrader) upgrade by a restart on the new image.

package main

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
	before := runner.ImageID(nctx, base)
	if err := runner.PullImage(nctx, base); err != nil {
		slog.Warn("pulling a database's newest image", "service", svc.Name, "image", base, "err", err)
		return false, errUpdateCheck(e, svc)
	}
	after := runner.ImageID(nctx, base)
	slog.Info("pulled", "image", base, "id", after)
	st, _ := runner.State(ctx, svc.Container)
	running := st.Image
	if svc.PITR {
		// It runs the archiver image built from the base here: rebuild it on the new base.
		if pit, ok := pointInTime(svc); ok {
			local := withNode(ctx, fleet.node(localNode))
			if n.remote() {
				before = runner.ImageID(local, base)
				if err := runner.PullImage(local, base); err != nil {
					slog.Warn("pulling a database's newest image", "service", svc.Name, "image", base, "err", err)
					return false, errUpdateCheck(e, svc)
				}
				after = runner.ImageID(local, base)
			}
			if before == after {
				return false, nil
			}
			image, _ := pit.ArchiverImage(svc.Version)
			runner.RemoveImage(local, image)
			if n.remote() {
				runner.RemoveImage(nctx, image)
			}
		}
	} else if running == after {
		return false, nil
	}
	err := s.reprovisionEngine(ctx, svc, opUpgrade, "to the newest "+svc.Version+" release")
	return err == nil, err
}

// errUpdateCheck is what users see when the newest release of a database's version
// couldn't be fetched; the cause is in the server log.
func errUpdateCheck(e engines.Engine, svc Service) error {
	return fmt.Errorf("couldn't get the newest %s %s; try again in a few minutes", e.Name(), svc.Version)
}

// copyUpgradeEngines are the engines whose major upgrades copy the data into a server of
// the new version (upgradeMajor) rather than restart on it in place.
var copyUpgradeEngines = map[string]bool{"postgres": true}

// upgradesByCopy reports whether svc's major upgrades copy its data (upgradeMajor).
func upgradesByCopy(svc Service) bool { return copyUpgradeEngines[svc.Engine] }

// newerMajors are the versions a database can be upgraded to.
func newerMajors(svc Service) []string {
	e, ok := engines.Get(svc.Engine)
	if _, inPlace := e.(engines.InPlaceUpgrader); !ok || (!upgradesByCopy(svc) && !inPlace) {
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

// checkMajorUpgrade refuses an upgrade of svc to version to that can't happen now: it
// isn't ready, to isn't a newer version, point-in-time restore is on, or (upgrading in
// place) it has read replicas.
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
	if !upgradesByCopy(svc) && svc.ReadReplicas > 0 {
		return conflictf("remove the read replicas first; add them again after")
	}
	return nil
}

// upgradeInPlace restarts a database on a newer version that reads its data as is.
func (s *server) upgradeInPlace(ctx context.Context, svc Service, to string) error {
	if _, err := s.db.Exec(ctx, `UPDATE services SET version = $2 WHERE id = $1`, svc.ID, to); err != nil {
		return err
	}
	from := svc.Version
	svc.Version = to
	return s.reprovisionEngine(ctx, svc, opUpgrade, "from "+from+" to "+to)
}

// pgUpgrade is one major upgrade of a Postgres database in progress (upgradeMajor).
type pgUpgrade struct {
	s        *server
	svc      Service
	e        engines.Engine
	from, to string
	old      string // the running container, of the old version
	user     string
	volume   string // the new version's data volume
	temp     string // the new version's server while the data is copied
}

// upgradeMajor moves a Postgres database to a newer major version. It runs in the
// background: the service is "provisioning" meanwhile, and ready (or failed, with the old
// version running again) after.
func (s *server) upgradeMajor(ctx context.Context, svc Service, to string) error {
	e, _ := engines.Get(svc.Engine)
	n := fleet.node(svc.NodeID)
	ctx = withNode(ctx, n)
	u := &pgUpgrade{s: s, svc: svc, e: e, from: svc.Version, to: to, old: svc.Container, user: svc.Credentials["user"],
		volume: fmt.Sprintf("tarmac-%s-data-pg%s", svc.ID, to), temp: engineContainer(svc) + "-upgrade"}
	if u.volume == engineVolume(svc) {
		u.volume += "-" + newID()[:4]
	}

	u.step(ctx, "pausing writes")
	if err := u.pauseWrites(ctx); err != nil {
		return u.undo(ctx, err)
	}
	u.step(ctx, "starting the new version")
	cleanup, err := u.startNewVersion(ctx)
	defer cleanup()
	if err != nil {
		return u.undo(ctx, err)
	}
	u.step(ctx, "copying the data")
	if err := u.copyData(ctx); err != nil {
		return u.undo(ctx, err)
	}
	u.step(ctx, "switching over")
	return u.switchOver(ctx)
}

// step shows what the upgrade is doing on the service, which stays provisioning.
func (u *pgUpgrade) step(ctx context.Context, msg string) {
	opStep(ctx, "%s", msg)
	u.s.setServiceState(ctx, u.svc.ID, svcProvisioning, "upgrading to PostgreSQL "+u.to+": "+msg)
}

// undo abandons the upgrade before the switch-over: the new version's server and data
// go, and the old version takes writes again. It returns cause, explained.
func (u *pgUpgrade) undo(ctx context.Context, cause error) error {
	runner.Remove(ctx, u.temp)
	runner.RemoveVolumes(ctx, u.volume)
	psql(ctx, u.svc, u.old, "ALTER SYSTEM RESET default_transaction_read_only")
	psql(ctx, u.svc, u.old, "SELECT pg_reload_conf()")
	u.s.setServiceState(ctx, u.svc.ID, svcReady, "")
	return fmt.Errorf("upgrading to PostgreSQL %s: %s (still on %s)", u.to, publicError(cause), u.from)
}

// pauseWrites makes the old version read-only and ends its client connections, so
// nothing is written after the copy starts.
func (u *pgUpgrade) pauseWrites(ctx context.Context) error {
	for _, stmt := range []string{"ALTER SYSTEM SET default_transaction_read_only = on", "SELECT pg_reload_conf()",
		"SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()"} {
		if _, err := psql(ctx, u.svc, u.old, stmt); err != nil {
			return err
		}
	}
	return nil
}

// startNewVersion runs a server of the new version on a new volume, alone on a network
// of its own (upgradeNetwork), and waits until it's ready. The caller calls cleanup
// (never nil) once it's done with the server, whether this failed or not.
func (u *pgUpgrade) startNewVersion(ctx context.Context) (cleanup func(), err error) {
	spec := u.e.Container(u.to, u.svc.Credentials)
	envFile, removeEnv, err := writeEnvFile(spec.Env)
	if err != nil {
		return func() {}, err
	}
	network := upgradeNetwork(u.svc.ID)
	cleanup = func() {
		removeEnv()
		runner.Remove(ctx, u.temp) // already gone after a switch-over or an undo
		if err := runner.RemoveNetwork(ctx, network); err != nil {
			slog.Warn("removing an upgrade's network", "network", network, "err", err)
		}
	}
	if err := runner.CreateVolume(ctx, u.volume, "tarmac.service="+u.svc.ID); err != nil {
		return cleanup, err
	}
	if err := ensureNetworkOn(ctx, network, upgradeNetworkCreate(u.svc.ID)); err != nil {
		return cleanup, err
	}
	if err := runner.Start(ctx, InstanceSpec{Name: u.temp, Image: spec.Image, EnvFile: envFile, NoRestart: true, Network: network,
		Labels: []string{"tarmac.upgrade-of=" + u.svc.ID}, Mounts: []Mount{{Volume: u.volume, Path: spec.DataDir}}}, io.Discard); err != nil {
		return cleanup, err
	}
	return cleanup, waitFor(ctx, u.temp, u.e.ReadyCheck(u.svc.Credentials), engineReadyTimeout)
}

// upgradeNetwork is the network a major upgrade's temporary server runs on alone: not
// Docker's default bridge, which builders and other platform containers share, while
// it holds a full copy of the data. The copy goes through exec, so it needs no peers.
func upgradeNetwork(svcID string) string { return "tarmac-upgrade-" + svcID }

// upgradeNetworkCreate is an upgrade network's create request: an internal bridge (no
// route out), whose label keeps environment network clean-ups off it.
func upgradeNetworkCreate(svcID string) map[string]any {
	return map[string]any{"Driver": "bridge", "Internal": true,
		"Labels": map[string]string{"tarmac.network": "upgrade", "tarmac.upgrade-of": svcID}}
}

// pgUpgradeCount lists every user table with its exact row count, to compare the copy
// with the original (it reads every table once).
const pgUpgradeCount = `SELECT coalesce(string_agg(format('%s.%s=%s', schemaname, relname,
		(xpath('/row/c/text()', query_to_xml(format('SELECT count(*) AS c FROM %I.%I', schemaname, relname), false, true, '')))[1]::text), ',' ORDER BY schemaname, relname), '')
		FROM pg_stat_user_tables`

// copyData pipes pg_dumpall of the old version into the new one, then checks that every
// table made it, with every row.
func (u *pgUpgrade) copyData(ctx context.Context) error {
	dump := runner.ExecCommand(ctx, u.old, []string{"pg_dumpall", "-U", u.user}, ExecOpts{})
	load := runner.ExecCommand(ctx, u.temp, []string{"psql", "-U", u.user, "-d", "postgres", "-q"}, ExecOpts{Stdin: true})
	pipe, err := dump.StdoutPipe()
	if err != nil {
		return err
	}
	var dumpErr, loadOut bytes.Buffer
	dump.Stderr, load.Stdin, load.Stdout, load.Stderr = &dumpErr, pipe, &loadOut, &loadOut
	if err := dump.Start(); err != nil {
		return err
	}
	loadErr := load.Run()
	if err := dump.Wait(); err != nil {
		return fmt.Errorf("pg_dumpall: %w: %s", err, strings.TrimSpace(dumpErr.String()))
	}
	if loadErr != nil {
		return fmt.Errorf("loading: %w: %s", loadErr, lastLine(loadOut.String()))
	}
	want, err := psql(ctx, u.svc, u.old, pgUpgradeCount)
	if err != nil {
		return err
	}
	got, err := psql(ctx, u.svc, u.temp, pgUpgradeCount)
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("the copy doesn't match the original (tables or row counts differ)")
	}
	return nil
}

// switchOver replaces the old version with the new: the database starts on the new
// volume, its read replicas (which streamed the old version) are rebuilt, and it's
// marked ready. Past removing the old container there's no undo: a failure to start
// marks it failed, saying where the old data is.
func (u *pgUpgrade) switchOver(ctx context.Context) error {
	s, svc := u.s, u.svc
	runner.Remove(ctx, u.temp)
	if err := runner.Remove(ctx, u.old); err != nil {
		return u.undo(ctx, err)
	}
	for i := range runningReplicas(ctx, svc) { // they stream the old version: rebuilt below
		removeReplica(ctx, svc, i)
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET version = $2, data_volume = $3, container = '' WHERE id = $1`, svc.ID, u.to, u.volume); err != nil {
		return err
	}
	var err error
	if svc, err = s.serviceByID(ctx, svc.ID); err != nil {
		return err
	}
	if err := s.startEngine(ctx, svc); err != nil {
		s.setServiceState(ctx, svc.ID, svcFailed, fmt.Sprintf("upgraded to PostgreSQL %s but it didn't start: %s; the PostgreSQL %s data is still kept", u.to, publicError(err), u.from))
		return err
	}
	if svc, err = s.serviceByID(ctx, svc.ID); err != nil { // with its new container
		return err
	}
	if svc.ReadReplicas > 0 {
		u.step(ctx, "rebuilding read replicas")
		if err := s.setReadReplicas(ctx, svc); err != nil {
			slog.Warn("rebuilding read replicas after an upgrade", "service", svc.Name, "err", err)
		}
	}
	slog.Info("upgraded", "service", svc.Name, "from", u.from, "to", u.to)
	return s.setServiceState(ctx, svc.ID, svcReady, "")
}

// oldDataVolumes are a database's volumes left by upgrades and failovers, on any node,
// that nothing uses: its previous data.
func oldDataVolumes(ctx context.Context, svc Service) []string {
	return slices.Collect(maps.Keys(oldVolumesByNode(ctx, svc)))
}

// oldVolumesByNode is oldDataVolumes, with the node each is on.
func oldVolumesByNode(ctx context.Context, svc Service) map[string]*node {
	keep := map[string]bool{engineVolume(svc): true} // replicas' volumes are in use: inUse
	old := map[string]*node{}
	for _, n := range fleet.all() {
		if !n.up.Load() {
			continue
		}
		nctx := withNode(ctx, n)
		if vols, err := runner.ListVolumes(nctx, "tarmac.service="+svc.ID); err == nil {
			for _, v := range vols {
				if !keep[v] && (strings.HasPrefix(v, "tarmac-"+svc.ID+"-data") || strings.HasPrefix(v, "tarmac-"+svc.ID+"-r")) && !inUse(nctx, v) {
					old[v] = n
				}
			}
		}
		// The original volume has no label: it's previous data once the data moved.
		if v := "tarmac-" + svc.ID + "-data"; !keep[v] && runner.VolumeExists(nctx, v) && !inUse(nctx, v) {
			old[v] = n
		}
	}
	return old
}

// inUse reports whether any container uses volume.
func inUse(ctx context.Context, volume string) bool {
	using, _ := runner.UsingVolume(ctx, volume)
	return len(using) > 0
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
	if !upgradesByCopy(svc) {
		if err := s.upgradeInPlace(ctx, svc, req.To); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"upgrading_to": req.To})
		return
	}
	s.setServiceState(ctx, svc.ID, svcProvisioning, "upgrading to PostgreSQL "+req.To)
	go func() {
		ctx, done := s.beginOp(ctx, svc.ID, opUpgrade, "from "+svc.Version+" to "+req.To)
		err := s.upgradeMajor(ctx, svc, req.To)
		if err != nil {
			slog.Error("major upgrade", "service", svc.Name, "err", err)
			err = errors.New(publicError(err)) // one reference for the log, the record and the service
		}
		done(err)
		if err != nil {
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
	if err == nil {
		err = refuseIfProtected(svc.env, "delete old data in it")
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	for v, n := range oldVolumesByNode(r.Context(), svc) {
		if err := runner.RemoveVolumes(withNode(r.Context(), n), v); err != nil {
			slog.Warn("deleting old data", "service", svc.Name, "volume", v, "node", n.ID, "err", err)
			writeErr(w, &apiError{http.StatusServiceUnavailable, "couldn't delete the old data; try again in a few minutes"})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- the dashboard

// actionUpgrade is the dashboard's upgrade button: to the form's version, or to the
// newest image of the current one.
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
		msg = "Updated and restarted on the newest release."
	}
	done(w, r, pathURL(r)+"#config", err, msg)
}

// actionDeleteOldData is the dashboard's button for deleting old data volumes.
func (s *server) actionDeleteOldData(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleDeleteOldData, nil, nil)
	done(w, r, pathURL(r)+"#config", err, "Deleted the old data.")
}
