// Rotating a database's password: setting the new one on the server (live, for engines
// that can; by a restart for those that read it only when they start), saving it, then
// updating everything that uses it: read replicas and the services that use it. How each engine
// takes a new password is a passwordChanger.

package main

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"tarmac/api/engines"
)

// passwordChanger is how one engine takes a new password.
type passwordChanger interface {
	// setPassword gives the running database password, or, for an engine that isn't
	// live, checks that a restart can. It fails before anything is saved: the database
	// isn't ready, isn't of this kind, or refused the change.
	setPassword(ctx context.Context, svc Service, password string) error
	// live reports whether setPassword changed the password on the running server, so
	// connections opened with the old one keep working until they close. If not, the
	// database restarts to read the new one (a few seconds).
	live() bool
}

// passwordChangers are the engines whose servers change their password live, by type.
// Any other service is taken for a Redis or Valkey server (keyValuePassword).
var passwordChangers = map[string]passwordChanger{
	"postgres": postgresPassword{},
	"mysql":    mysqlPassword{},
	"mongodb":  mongoPassword{},
}

// passwordChangerFor is how svc's engine takes a new password.
func passwordChangerFor(svc Service) passwordChanger {
	if c, ok := passwordChangers[svc.Engine]; ok {
		return c
	}
	return keyValuePassword{}
}

// postgresPassword changes the app user's password with ALTER USER.
type postgresPassword struct{}

// setPassword runs ALTER USER in the running database.
func (postgresPassword) setPassword(ctx context.Context, svc Service, password string) error {
	if err := needPostgres(svc); err != nil {
		return err
	}
	_, err := psql(ctx, svc, svc.Container, fmt.Sprintf(`ALTER USER "%s" PASSWORD '%s'`, svc.Credentials["user"], password))
	return err
}

// live is true: Postgres changes it live.
func (postgresPassword) live() bool { return true }

// mysqlPassword changes the app user's password with ALTER USER, as root.
type mysqlPassword struct{}

// setPassword runs ALTER USER in the running database (mysqlSetPassword).
func (mysqlPassword) setPassword(ctx context.Context, svc Service, password string) error {
	if err := needRunningEngine(svc); err != nil {
		return err
	}
	return mysqlSetPassword(ctx, svc, password)
}

// live is true: MySQL changes it live.
func (mysqlPassword) live() bool { return true }

// mongoPassword changes the root user's password with mongosh.
type mongoPassword struct{}

// setPassword runs engines.MongoSetPassword in the running database.
func (mongoPassword) setPassword(ctx context.Context, svc Service, password string) error {
	if err := needRunningEngine(svc); err != nil {
		return err
	}
	if _, err := runner.ExecOutput(ctx, svc.Container, engines.MongoSetPassword(svc.Credentials, password)); err != nil {
		return fmt.Errorf("changing MongoDB's password: %w", err) // mongosh exits non-zero if it's refused
	}
	return nil
}

// live is true: MongoDB changes it live.
func (mongoPassword) live() bool { return true }

// keyValuePassword is Redis's or Valkey's: the password is in the server's arguments, so
// it takes a restart.
type keyValuePassword struct{}

// setPassword checks svc is a running Redis or Valkey server; the restart sets it.
func (keyValuePassword) setPassword(_ context.Context, svc Service, _ string) error {
	_, err := keyValueCLI(svc)
	return err
}

// live is false: the server reads its password when it starts.
func (keyValuePassword) live() bool { return false }

// rotatePassword gives a database a new password, then everything that uses it: read
// replicas (their streaming connection) and the services that use it (redeployed with the new
// variables). Postgres, MySQL and MongoDB change it live, so connections opened with the
// old one keep working until they close; Redis and Valkey, whose password is in the
// server's arguments, restart with the new one (a few seconds).
func (s *server) rotatePassword(ctx context.Context, svc Service) error {
	password := engines.Password() // hex: safe inside SQL and conninfo quotes
	changer := passwordChangerFor(svc)
	if err := changer.setPassword(ctx, svc, password); err != nil {
		return err
	}
	creds, err := s.saveRotatedPassword(ctx, svc, password)
	if err != nil {
		return err
	}
	svc.Credentials = creds
	if !changer.live() { // the rest read it when they start
		if err := s.reprovisionEngine(ctx, svc, opRestart, "new password"); err != nil {
			return err
		}
	}
	if err := setReplicaPasswords(ctx, svc, password); err != nil {
		return err
	}
	return s.releaseUsersOfEngine(ctx, svc, "the password of "+svc.Name+" changed")
}

// saveRotatedPassword stores svc's credentials with password in place of the old one,
// sealed, and returns them.
func (s *server) saveRotatedPassword(ctx context.Context, svc Service, password string) (engines.Credentials, error) {
	creds := engines.Credentials{}
	for k, v := range svc.Credentials {
		creds[k] = v
	}
	creds["password"] = password
	sealed, err := s.keys.sealJSON(ctx, svc.env.project.WorkspaceID, kindCredentials, creds)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(ctx, `UPDATE services SET credentials = $2 WHERE id = $1`, svc.ID, sealed); err != nil {
		return nil, err
	}
	return creds, nil
}

// conninfoPassword finds the password in a libpq connection string.
var conninfoPassword = regexp.MustCompile(`password=('[^']*'|\S+)`)

// setReplicaPasswords gives svc's running read replicas the new password for their
// streaming connection to the primary, and reloads their configuration.
func setReplicaPasswords(ctx context.Context, svc Service, password string) error {
	for i := range runningReplicas(ctx, svc) {
		replica := replicaContainer(svc, i)
		info, err := psql(ctx, svc, replica, "SHOW primary_conninfo")
		if err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
		info = conninfoPassword.ReplaceAllString(info, "password="+password)
		if _, err := psql(ctx, svc, replica, "ALTER SYSTEM SET primary_conninfo = '"+strings.ReplaceAll(info, "'", "''")+"'"); err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
		if _, err := psql(ctx, svc, replica, "SELECT pg_reload_conf()"); err != nil {
			return fmt.Errorf("replica %d: %w", i+1, err)
		}
	}
	return nil
}

// handleRotatePassword rotates the database's password (admins only), then returns 204.
func (s *server) handleRotatePassword(w http.ResponseWriter, r *http.Request) {
	if err := need(r.Context(), roleAdmin); err != nil {
		writeErr(w, err)
		return
	}
	svc, err := s.pathService(r)
	if err == nil {
		err = s.rotatePassword(context.WithoutCancel(r.Context()), svc)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// actionRotatePassword is the dashboard's new-password button, through the API.
func (s *server) actionRotatePassword(w http.ResponseWriter, r *http.Request) {
	err := s.viaAPI(r, s.handleRotatePassword, nil, nil)
	done(w, r, pathURL(r)+"#config", err, "New password set. Linked services are redeploying with it.")
}
