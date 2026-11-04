package main

// Point-in-time restore. With it on, a database (Postgres, through engines.PointInTime)
// ships its write-ahead log to object storage continuously (at most a minute behind),
// takes a base backup daily, and keeps a week of them. A restore makes a new database
// recovered to any moment in that window; the original keeps running untouched, and its
// services can be linked to the restored one once it looks right.
//
// The archive lives in the workspace's own bucket under the service's ID, reached with
// credentials that can't reach any other bucket (storage_accounts.go), and encrypted by
// the archiver (libsodium) with a key derived from the workspace's data key. Database
// containers reach object storage through the host gateway (PITR_S3_ENDPOINT).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/hkdf"

	"tarmac/api/engines"
)

const (
	pitrKeep        = 8 // daily base backups kept: a week of restorable history
	pitrBackupEvery = 24 * time.Hour
	recoveryTimeout = 30 * time.Minute
	gatewayHost     = "host.docker.internal:host-gateway"
)

// recovery is how a database being restored starts the first time.
type recovery struct {
	from   map[string]string // the source's archive environment
	backup string
	target time.Time
}

var (
	imageBuilds sync.Mutex // one archiver image build at a time
	pitrLocks   sync.Map   // service ID → *sync.Mutex: one base backup at a time
)

func pointInTime(svc Service) (engines.PointInTime, bool) {
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return nil, false
	}
	pit, ok := e.(engines.PointInTime)
	return pit, ok
}

// archiveEnv is the archiver's environment for svc's archive.
func (s *server) archiveEnv(ctx context.Context, svc Service) (map[string]string, error) {
	dek, err := s.keys.dek(ctx, svc.env.project.WorkspaceID)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, dek, nil, []byte("tarmac pitr archive "+svc.ID)), key); err != nil {
		return nil, err
	}
	bucket, creds, err := s.workspaceStorage(ctx, svc.env.project.WorkspaceID)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"WALG_S3_PREFIX": "s3://" + bucket + "/pitr/" + svc.ID,
		"AWS_ENDPOINT":   storageEndpointFor(svc.env), "AWS_S3_FORCE_PATH_STYLE": "true",
		"AWS_REGION": "us-east-1", "AWS_ACCESS_KEY_ID": creds.AccessKey, "AWS_SECRET_ACCESS_KEY": creds.SecretKey,
		"WALG_LIBSODIUM_KEY": hex.EncodeToString(key), "WALG_LIBSODIUM_KEY_TRANSFORM": "hex",
	}, nil
}

// ensureArchiverImage builds the engine's image with the archiver, once.
func ensureArchiverImage(ctx context.Context, pit engines.PointInTime, version string) (string, error) {
	image, dockerfile := pit.ArchiverImage(version)
	imageBuilds.Lock()
	defer imageBuilds.Unlock()
	if docker(ctx, io.Discard, "image", "inspect", image) == nil {
		return image, nil
	}
	slog.Info("building the point-in-time archiver image", "image", image)
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", "build", "-t", image, "-")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(dockerfile), &out, &out
	if err := cmd.Run(); err != nil {
		tail := out.String()
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		return "", fmt.Errorf("building %s: %w: %s", image, err, tail)
	}
	return image, nil
}

// archiveSpec changes a database's container to archive continuously, and to recover
// on its first start if it's being restored.
func (s *server) archiveSpec(ctx context.Context, svc Service, spec *engines.Container) (*recovery, error) {
	pit, ok := pointInTime(svc)
	if !ok || !svc.PITR {
		return nil, nil
	}
	archive, err := s.archiveEnv(ctx, svc)
	if err != nil {
		return nil, err
	}
	if spec.Image, err = ensureArchiverImage(ctx, pit, svc.Version); err != nil {
		return nil, err
	}
	pit.Archive(spec, svc.Credentials, archive)
	if svc.env.Cluster == localNode {
		spec.ExtraHosts = append(spec.ExtraHosts, gatewayHost)
	}
	if v, ok := s.recoveries.Load(svc.ID); ok {
		r := v.(recovery)
		pit.Recover(spec, r.from, r.backup, r.target)
		return &r, nil
	}
	return nil, nil
}

// finishRecovery waits for a restored database to replay up to its target and promote.
func (s *server) finishRecovery(ctx context.Context, svc Service, container string) error {
	pit, _ := pointInTime(svc)
	if err := waitFor(ctx, container, pit.Recovered(svc.Credentials), recoveryTimeout); err != nil {
		return fmt.Errorf("recovering: %w", err)
	}
	if err := runInContainer(ctx, container, pit.FinishRecovery(svc.Credentials)); err != nil {
		return err
	}
	s.recoveries.Delete(svc.ID)
	_, err := s.db.Exec(ctx, `UPDATE services SET restoring = false WHERE id = $1`, svc.ID)
	return err
}

// withArchiver runs an archiver command in a throwaway container, for archives whose
// database may not be running.
func (s *server) withArchiver(ctx context.Context, svc Service, archive map[string]string, cmd []string) ([]byte, error) {
	pit, _ := pointInTime(svc)
	image, err := ensureArchiverImage(ctx, pit, svc.Version)
	if err != nil {
		return nil, err
	}
	envFile, cleanup, err := writeEnvFile(archive)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	// On a node of the database's cluster, which can reach its archive.
	n := fleet.node(localNode)
	if svc.env.Cluster != localNode {
		nodes, err := fleet.placeOn(svc.env.Cluster, 1)
		if err != nil {
			return nil, err
		}
		n = nodes[0]
		if err := ensureImage(ctx, n, image, io.Discard); err != nil {
			return nil, err
		}
	}
	var stdout, stderr bytes.Buffer
	c := dockerCmd(withNode(ctx, n), append([]string{"run", "--rm", "--add-host", gatewayHost, "--env-file", envFile,
		"--label", "tarmac.archiver=" + svc.ID, image}, cmd...)...)
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", strings.Join(cmd, " "), err, lastLine(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

type BaseBackup struct {
	Name     string    `json:"name"`
	Finished time.Time `json:"finished"`
}

func (s *server) baseBackups(ctx context.Context, svc Service, archive map[string]string) ([]BaseBackup, error) {
	pit, _ := pointInTime(svc)
	out, err := s.withArchiver(ctx, svc, archive, pit.ListBackups())
	if err != nil {
		if strings.Contains(err.Error(), "No backups found") {
			return nil, nil
		}
		return nil, err
	}
	var raw []struct {
		Name     string    `json:"backup_name"`
		Finished time.Time `json:"finish_time"`
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("reading the base backup list: %w", err)
	}
	backups := make([]BaseBackup, len(raw))
	for i, b := range raw {
		backups[i] = BaseBackup{b.Name, b.Finished.UTC()}
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].Finished.Before(backups[j].Finished) })
	return backups, nil
}

// takeBaseBackup backs a database up and drops base backups beyond the retention.
func (s *server) takeBaseBackup(ctx context.Context, svc Service) error {
	mu, _ := pitrLocks.LoadOrStore(svc.ID, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	pit, _ := pointInTime(svc)
	var out bytes.Buffer
	if err := docker(ctx, &out, append([]string{"exec", "-u", "postgres", svc.Container}, pit.BaseBackup()...)...); err != nil {
		return fmt.Errorf("base backup: %w: %s", err, lastLine(out.String()))
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET pitr_base_backup_at = now() WHERE id = $1`, svc.ID); err != nil {
		return err
	}
	if err := docker(ctx, &out, append([]string{"exec", "-u", "postgres", svc.Container}, pit.Retain(pitrKeep)...)...); err != nil {
		slog.Warn("pruning old base backups", "service", svc.Name, "err", err)
	}
	return nil
}

// runPITRBackups takes each archiving database's daily base backup.
func (s *server) runPITRBackups() {
	for range time.Tick(10 * time.Minute) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		rows, err := s.db.Query(ctx, `SELECT id FROM services WHERE pitr AND status = 'ready' AND container <> ''
			AND (pitr_base_backup_at IS NULL OR pitr_base_backup_at < now() - $1::interval)`, pitrBackupEvery.String())
		var ids []string
		if err == nil {
			var id string
			for rows.Next() {
				rows.Scan(&id)
				ids = append(ids, id)
			}
			rows.Close()
		}
		for _, id := range ids {
			svc, err := s.serviceByID(ctx, id)
			if err == nil {
				err = s.takeBaseBackup(ctx, svc)
			}
			if err != nil {
				slog.Warn("daily base backup", "service", id, "err", err)
			}
		}
		cancel()
	}
}

// --- turning it on and off

// setPITR turns continuous archiving on or off. The database restarts on the same data
// (a few seconds' outage); turning it on also takes the first base backup, and turning
// it off deletes the archive.
func (s *server) setPITR(ctx context.Context, svc Service, on bool) error {
	if _, ok := pointInTime(svc); !ok {
		return badRequestf("%s databases don't support point-in-time restore yet", svc.Engine)
	}
	if svc.Status != svcReady {
		return conflictf("%s is %s", svc.Name, svc.Status)
	}
	if svc.PITR == on {
		return nil
	}
	if !on {
		if err := need(ctx, roleAdmin); err != nil { // it deletes the archive
			return err
		}
		if err := refuseIfProtected(svc.env, "turn off point-in-time restore"); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET pitr = $2, pitr_since = CASE WHEN $2 THEN now() END,
		pitr_base_backup_at = NULL, status = $3 WHERE id = $1`, svc.ID, on, svcProvisioning); err != nil {
		return err
	}
	go func() {
		ctx := context.Background()
		err := s.restartEngine(ctx, svc.ID)
		if err != nil && on {
			// Couldn't archive (no network to build the image, say): put it back as it was.
			slog.Error("turning on point-in-time restore; turning it back off", "service", svc.Name, "err", err)
			s.db.Exec(ctx, `UPDATE services SET pitr = false, pitr_since = NULL WHERE id = $1`, svc.ID)
			if rerr := s.restartEngine(ctx, svc.ID); rerr == nil {
				s.setServiceState(ctx, svc.ID, svcReady, "point-in-time restore couldn't be turned on: "+err.Error())
			}
			return
		}
		if err != nil {
			return
		}
		fresh, err := s.serviceByID(ctx, svc.ID)
		if err != nil {
			return
		}
		if on {
			if err := s.takeBaseBackup(ctx, fresh); err != nil {
				slog.Warn("first base backup", "service", svc.Name, "err", err)
			}
		} else if err := s.deleteArchive(ctx, fresh); err != nil {
			slog.Warn("deleting the archive", "service", svc.Name, "err", err)
		}
	}()
	return nil
}

// restartEngine recreates a database's container on its data, with its current settings.
func (s *server) restartEngine(ctx context.Context, id string) error {
	svc, err := s.serviceByID(ctx, id)
	if err != nil {
		return err
	}
	docker(ctx, io.Discard, "rm", "-f", engineContainer(svc))
	if err := s.startEngine(ctx, svc); err != nil {
		s.setServiceState(ctx, id, svcFailed, err.Error())
		return err
	}
	return s.setServiceState(ctx, id, svcReady, "")
}

// deleteArchive removes a database's whole archive.
func (s *server) deleteArchive(ctx context.Context, svc Service) error {
	pit, ok := pointInTime(svc)
	if !ok {
		return nil
	}
	archive, err := s.archiveEnv(ctx, svc)
	if err != nil {
		return err
	}
	_, err = s.withArchiver(ctx, svc, archive, pit.DeleteArchive())
	return err
}

// --- the restorable window

type PITRStatus struct {
	Enabled      bool         `json:"enabled"`
	Since        *time.Time   `json:"since,omitempty"`
	Earliest     *time.Time   `json:"earliest,omitempty"` // the first moment that can be restored
	Latest       *time.Time   `json:"latest,omitempty"`   // the last log shipped
	Archived     int          `json:"archived"`
	Failed       int          `json:"failed"`
	BaseBackups  []BaseBackup `json:"base_backups,omitempty"`
	LastBaseAt   *time.Time   `json:"last_base_backup_at,omitempty"`
	Provisioning bool         `json:"provisioning,omitempty"`
}

func (s *server) pitrStatus(ctx context.Context, svc Service) (PITRStatus, error) {
	st := PITRStatus{Enabled: svc.PITR, Since: svc.PITRSince, LastBaseAt: svc.PITRBaseBackupAt, Provisioning: svc.Status == svcProvisioning}
	pit, ok := pointInTime(svc)
	if !ok || !svc.PITR {
		return st, nil
	}
	archive, err := s.archiveEnv(ctx, svc)
	if err != nil {
		return st, err
	}
	if st.BaseBackups, err = s.baseBackups(ctx, svc, archive); err != nil {
		return st, err
	}
	if len(st.BaseBackups) > 0 {
		st.Earliest = &st.BaseBackups[0].Finished
	}
	if svc.Status == svcReady && svc.Container != "" {
		out, err := dockerOutput(ctx, append([]string{"exec", svc.Container}, pit.ArchiverStatus(svc.Credentials)...)...)
		if err == nil {
			var last string
			fmt.Sscanf(strings.ReplaceAll(out, "|", " "), "%d %d %s", &st.Archived, &st.Failed, &last)
			if t, err := time.Parse(time.RFC3339Nano, last); err == nil {
				st.Latest = &t
			}
		}
	}
	return st, nil
}

// --- restoring

// restorePITR makes a new database in env, called name, holding src's data as it was
// at target. It returns once the new database is provisioning; recovery runs after.
func (s *server) restorePITR(ctx context.Context, src Service, target time.Time, env Environment, name string) (Service, error) {
	pit, ok := pointInTime(src)
	switch {
	case !ok:
		return Service{}, badRequestf("%s databases don't support point-in-time restore yet", src.Engine)
	case !src.PITR:
		return Service{}, conflictf("point-in-time restore isn't on for %s; turn it on with tarmac db pitr %s on", src.Name, src.Name)
	case target.After(time.Now()):
		return Service{}, badRequestf("%s is in the future", target.UTC().Format(time.RFC3339))
	}
	if name == "" {
		name = src.Name + "-" + target.UTC().Format("0102-1504")
	}
	if err := checkName("service", name); err != nil {
		return Service{}, err
	}
	archive, err := s.archiveEnv(ctx, src)
	if err != nil {
		return Service{}, err
	}
	// Ship the log written so far, so recent moments are restorable.
	if src.Status == svcReady && src.Container != "" {
		switched := time.Now().UTC()
		if err := runInContainer(ctx, src.Container, [][]string{pit.SwitchLog(src.Credentials)}); err == nil {
			for range 30 {
				if st, err := s.pitrStatus(ctx, src); err == nil && st.Latest != nil && !st.Latest.Before(switched) {
					break
				}
				time.Sleep(time.Second)
			}
		}
	}
	backups, err := s.baseBackups(ctx, src, archive)
	if err != nil {
		return Service{}, err
	}
	var base *BaseBackup
	for i := range backups {
		if !backups[i].Finished.After(target) {
			base = &backups[i]
		}
	}
	if base == nil {
		if len(backups) == 0 {
			return Service{}, conflictf("%s has no base backup yet; the first is taken when point-in-time restore is turned on", src.Name)
		}
		return Service{}, badRequestf("the earliest moment %s can be restored to is %s", src.Name, backups[0].Finished.Format(time.RFC3339))
	}
	svc, err := s.createService(ctx, env, Service{Name: name, Type: src.Type, Engine: src.Engine, Version: src.Version,
		Status: svcProvisioning, Credentials: src.Credentials}) // the restored data has the source's users and passwords
	if errors.Is(err, errExists) {
		return svc, conflictf("%s/%s already has a service named %s; pass another name", env.project.Name, env.Name, name)
	}
	if err != nil {
		return svc, err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET pitr = true, pitr_since = now(), restoring = true WHERE id = $1`, svc.ID); err != nil {
		return svc, err
	}
	s.recoveries.Store(svc.ID, recovery{from: archive, backup: base.Name, target: target})
	go func() {
		s.provisionEngine(svc.ID)
		if fresh, err := s.serviceByID(context.Background(), svc.ID); err == nil && fresh.Status == svcReady {
			if err := s.takeBaseBackup(context.Background(), fresh); err != nil {
				slog.Warn("first base backup of a restored database", "service", fresh.Name, "err", err)
			}
		}
	}()
	return s.serviceByID(ctx, svc.ID)
}

// parseRestoreTime takes RFC 3339 ("2026-11-04T08:39:09Z") or "2026-11-04 08:39[:09]"
// (UTC unless the time has an offset).
func parseRestoreTime(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, badRequestf(`give the time as "2026-11-04 08:39:09" (UTC) or RFC 3339`)
}

// --- handlers

func (s *server) handlePITR(w http.ResponseWriter, r *http.Request) {
	svc, err := s.pathService(r)
	var st PITRStatus
	if err == nil {
		st, err = s.pitrStatus(r.Context(), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleSetPITR takes {"enabled": true|false}.
func (s *server) handleSetPITR(w http.ResponseWriter, r *http.Request) {
	var req struct{ Enabled bool }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil {
		err = s.setPITR(context.WithoutCancel(r.Context()), svc, req.Enabled)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "enabled", req.Enabled)
	w.WriteHeader(http.StatusAccepted)
}

// handleRestorePITR takes {"time", "environment"?, "name"?} and returns the new database.
func (s *server) handleRestorePITR(w http.ResponseWriter, r *http.Request) {
	var req struct{ Time, Environment, Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	target, err := parseRestoreTime(req.Time)
	var src Service
	if err == nil {
		src, err = s.pathService(r)
	}
	env := src.env
	if err == nil && req.Environment != "" && req.Environment != src.env.Name {
		if env, err = s.getEnvironment(r.Context(), src.env.project, req.Environment); errors.Is(err, errNotFound) {
			err = notFoundf("%s has no environment named %s", src.env.project.Name, req.Environment)
		}
	}
	var svc Service
	if err == nil {
		svc, err = s.restorePITR(context.WithoutCancel(r.Context()), src, target, env, req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "to", target.Format(time.RFC3339))
	auditNote(r.Context(), "into", env.Name+"/"+svc.Name)
	svc, _ = s.describe(r.Context(), svc, false)
	writeJSON(w, http.StatusAccepted, svc)
}

// storageEndpointFor is how a cluster's containers reach object storage: the host
// gateway here, or the tunnel's relay for a remote cluster.
func storageEndpointFor(e Environment) string {
	if c := fleet.clusters[e.Cluster]; c != nil && c.overlay() && c.S3Endpoint != "" {
		return c.S3Endpoint
	}
	return env("PITR_S3_ENDPOINT", "http://host.docker.internal:8333")
}
