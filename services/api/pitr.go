// Point-in-time restore. With it on, a database (Postgres, through engines.PointInTime)
// ships its write-ahead log to object storage continuously (at most a minute behind),
// takes a base backup daily, and keeps a week of them. A restore makes a new database
// recovered to any moment in that window; the original keeps running untouched, and its
// services can be linked to the restored one once it looks right.
//
// The archive lives in the workspace's own bucket under the service's ID, reached with
// an account that reaches nothing else (pitr_storage.go), and encrypted by
// the archiver (libsodium) with a key derived from the workspace's data key. Database
// containers reach object storage through their node's storage relay
// (storage_relay.go), the only way to it that the node's network policy leaves open.
//
// This file sets up archiving: the archive's environment, the archiver image, and
// running archiver commands. Base backups are in pitr_backups.go, turning it on and off
// in pitr_toggle.go, the restorable window in pitr_status.go, restoring in
// pitr_restore.go.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/hkdf"

	"tarmac/api/engines"
)

// Point-in-time restore's retention and timing.
const (
	pitrKeep        = 8 // daily base backups kept: a week of restorable history
	pitrBackupEvery = 24 * time.Hour
	recoveryTimeout = 30 * time.Minute
)

// Locks for work that mustn't overlap.
var (
	imageBuilds sync.Mutex // one archiver image build at a time
	pitrLocks   sync.Map   // service ID → *sync.Mutex: one base backup at a time
)

// pointInTime is svc's engine as an engines.PointInTime, if it supports point-in-time
// restore.
func pointInTime(svc Service) (engines.PointInTime, bool) {
	e, ok := engines.Get(svc.Engine)
	if !ok {
		return nil, false
	}
	pit, ok := e.(engines.PointInTime)
	return pit, ok
}

// archiveEnv is the archiver's environment for svc's archive, with svc's own account
// (pitr_storage.go).
func (s *server) archiveEnv(ctx context.Context, svc Service) (map[string]string, error) {
	return s.archiveEnvAs(ctx, svc, svc.ID, roleArchive)
}

// sourceArchiveEnv is the environment that reads src's archive for a restore into the
// database restored, with restored's read-only account on it.
func (s *server) sourceArchiveEnv(ctx context.Context, src Service, restored string) (map[string]string, error) {
	return s.archiveEnvAs(ctx, src, restored, roleRestore)
}

// archiveEnvAs is the archiver's environment for svc's archive, reached with
// account's account in role.
func (s *server) archiveEnvAs(ctx context.Context, svc Service, account, role string) (map[string]string, error) {
	ws := svc.env.project.WorkspaceID
	dek, err := s.keys.dek(ctx, ws)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, dek, nil, []byte("tarmac pitr archive "+svc.ID)), key); err != nil {
		return nil, err
	}
	bucket, err := s.workspaceBucket(ctx, ws)
	if err != nil {
		return nil, err
	}
	creds, err := s.archiveAccount(ctx, ws, bucket, account, role, svc.ID)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"WALG_S3_PREFIX": "s3://" + bucket + "/pitr/" + svc.ID,
		"AWS_ENDPOINT":   storageEndpoint, "AWS_S3_FORCE_PATH_STYLE": "true",
		"AWS_REGION": "us-east-1", "AWS_ACCESS_KEY_ID": creds.AccessKey, "AWS_SECRET_ACCESS_KEY": creds.SecretKey,
		"WALG_LIBSODIUM_KEY": hex.EncodeToString(key), "WALG_LIBSODIUM_KEY_TRANSFORM": "hex",
	}, nil
}

// ensureArchiverImage builds the engine's image with the archiver, once.
func ensureArchiverImage(ctx context.Context, pit engines.PointInTime, version string) (string, error) {
	image, dockerfile := pit.ArchiverImage(version)
	imageBuilds.Lock()
	defer imageBuilds.Unlock()
	if runner.HasImage(ctx, image) {
		return image, nil
	}
	slog.Info("building the point-in-time archiver image", "image", image)
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", "build", "-t", image, "-")
	cmd.Env = toolEnv("") // not the API's own (toolenv.go)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(dockerfile), &out, &out
	if err := cmd.Run(); err != nil {
		tail := out.String()
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		slog.Error("building the point-in-time archiver image", "image", image, "err", err, "output", tail)
		return "", fmt.Errorf("couldn't set up point-in-time restore; try again in a few minutes")
	}
	return image, nil
}

// archiveSpec changes a database's container to archive continuously, and to recover
// on its first start if it's being restored. It returns the archive's settings, which
// setUpStartedEngine hands to the started container (never in its environment), and
// the recovery, if any; both nil without point-in-time restore.
func (s *server) archiveSpec(ctx context.Context, svc Service, spec *engines.Container) (map[string]string, *recovery, error) {
	pit, ok := pointInTime(svc)
	if !ok || !svc.PITR {
		return nil, nil, nil
	}
	archive, err := s.archiveEnv(ctx, svc)
	if err != nil {
		return nil, nil, err
	}
	if spec.Image, err = ensureArchiverImage(ctx, pit, svc.Version); err != nil {
		return nil, nil, err
	}
	pit.Archive(spec, svc.Credentials) // it's given storage access where it's placed (runEngineContainer)
	if v, ok := s.recoveries.Load(svc.ID); ok {
		r := v.(recovery)
		pit.Recover(spec, r.backup, r.target)
		return archive, &r, nil
	}
	return archive, nil, nil
}

// giveArchiveSettings hands a just-started archiving container its archive's settings
// and, while it recovers, the source archive's (engines.PointInTime.ArchiveSettings),
// retrying while the container comes up.
func giveArchiveSettings(ctx context.Context, l engineLaunch, container string) error {
	pit, ok := l.e.(engines.PointInTime)
	if !ok || l.archive == nil {
		return nil
	}
	var from map[string]string
	if l.recovering != nil {
		from = l.recovering.from
	}
	if err := waitEngineReady(ctx, container, pit.ArchiveSettings(l.archive, from)); err != nil {
		return infra(fmt.Errorf("point-in-time archiving: %w", err))
	}
	return nil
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
	// On the storage network only: object storage is all it reaches.
	hosts, err := ensureStorageAccess(ctx, n)
	if err != nil {
		slog.Error("point-in-time archiver: reaching object storage", "service", svc.ID, "node", n.ID, "err", err)
		return nil, fmt.Errorf("%s's point-in-time restore history isn't available right now; try again in a few minutes", svc.Name)
	}
	var stdout, stderr bytes.Buffer
	c := runner.RunCommand(withNode(ctx, n), InstanceSpec{Name: "tarmac-" + svc.ID + "-archive-" + newID(), Image: image, Command: cmd,
		EnvFile: envFile, Network: storageNetwork, Labels: []string{"tarmac.archiver=" + svc.ID}, ExtraHosts: []string{hosts}})
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		detail := lastLine(stderr.String())
		if strings.Contains(detail, "No backups found") {
			return nil, errNoBaseBackups
		}
		slog.Error("point-in-time archiver command", "service", svc.ID, "cmd", strings.Join(cmd, " "), "err", err, "stderr", detail)
		return nil, fmt.Errorf("%s's point-in-time restore history isn't available right now; try again in a few minutes", svc.Name)
	}
	return stdout.Bytes(), nil
}

// errNoBaseBackups is an archive that has no base backups yet.
var errNoBaseBackups = errors.New("no base backups yet")

// lastLine is the last line of s, trimmed: usually where a command says what went wrong.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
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
	if _, err = s.withArchiver(ctx, svc, archive, pit.DeleteArchive()); err != nil {
		return err
	}
	return s.removeArchiveAccount(ctx, svc.ID, roleArchive)
}
