// tarmac db backups: backing up now, listing and restoring backups, scheduled
// backups, and point-in-time restore. The tarmac db verb table is in db.go.

package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// backup is one backup of a database, as the API reports it.
type backup struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Trigger   string `json:"trigger"`
	SizeBytes int64  `json:"size_bytes"`
	Error     string `json:"error"`
	StartedAt string `json:"started_at"`
}

// dbBackup backs a database up now and waits for the backup to finish.
func dbBackup(a dbArgs) error {
	pos := a.pos
	if len(pos) != 1 {
		return errors.New("usage: tarmac db backup <name>")
	}
	var b backup
	if err := sendJSON(http.MethodPost, a.db(pos[0]).servicePath()+"/backups", nil, &b); err != nil {
		return err
	}
	fmt.Printf("Backing up %s (%s)", pos[0], b.ID)
	for b.Status == "running" {
		time.Sleep(time.Second)
		fmt.Print(".")
		if err := getJSON("/v1/backups/"+b.ID, &b); err != nil {
			return err
		}
	}
	fmt.Println()
	if b.Status != "completed" {
		return fmt.Errorf("backup failed: %s", b.Error)
	}
	fmt.Printf("✓ %s: %d bytes. Restore with: tarmac db restore %s\n", b.ID, b.SizeBytes, b.ID)
	return nil
}

// dbBackups lists a database's backups.
func dbBackups(a dbArgs) error {
	pos := a.pos
	if len(pos) != 1 {
		return errors.New("usage: tarmac db backups <name>")
	}
	var bs []backup
	if err := getJSON(a.db(pos[0]).servicePath()+"/backups", &bs); err != nil {
		return err
	}
	if len(bs) == 0 {
		fmt.Printf("%s has no backups. Make one: tarmac db backup %s\n", pos[0], pos[0])
		return nil
	}
	tw := table()
	fmt.Fprintln(tw, "BACKUP\tSTATUS\tTRIGGER\tSIZE\tSTARTED\tERROR")
	for _, b := range bs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", b.ID, b.Status, b.Trigger, b.SizeBytes, ago(b.StartedAt), b.Error)
	}
	return tw.Flush()
}

// dbRestore restores a backup over a database's data, after confirmation, or
// with --to-time makes a new database from a point in time.
func dbRestore(a dbArgs) error {
	t, pos := a.t, a.pos
	if a.toTime != "" {
		if len(pos) != 1 {
			return errors.New(`usage: tarmac db restore <database> --to-time "2026-11-04 08:39:09" [--into new-name] [--to-env env]`)
		}
		return restorePointInTime(a.db(pos[0]), a.toTime, a.into, a.toEnv)
	}
	if len(pos) != 1 {
		return errors.New("usage: tarmac db restore <backup> [-e env --into database] [--yes], or tarmac db restore <database> --to-time <time>")
	}
	req := map[string]string{"service": a.into}
	where := "the database it came from"
	if a.into != "" {
		req["environment"] = t.Environment
		where = t.Environment + "/" + a.into
	}
	if err := confirm("This replaces all data in "+where+" with backup "+pos[0]+".", pos[0], a.yes); err != nil {
		return err
	}
	var res struct{ Restored, Into string }
	if err := sendJSON(http.MethodPost, "/v1/backups/"+url.PathEscape(pos[0])+"/restore", req, &res); err != nil {
		return err
	}
	fmt.Printf("✓ Restored %s into %s\n", res.Restored, res.Into)
	return nil
}

// dbBackupSchedule sets (or with "" clears) a database's backup schedule and,
// with --keep, how many scheduled backups it keeps.
func dbBackupSchedule(a dbArgs) error {
	pos := a.pos
	if len(pos) != 2 {
		return errors.New(`usage: tarmac db backup-schedule <name> "<cron, UTC>" [--keep 7]   ("" turns it off)`)
	}
	set := map[string]any{"backup_schedule": pos[1]}
	if a.keep > 0 {
		set["backup_retention"] = a.keep
	}
	var svc service
	if err := sendJSON(http.MethodPatch, a.db(pos[0]).servicePath(), set, &svc); err != nil {
		return err
	}
	if svc.BackupSchedule == "" {
		fmt.Printf("Scheduled backups of %s are off.\n", pos[0])
	} else {
		fmt.Printf("%s is backed up on %q (UTC), keeping the newest %d.\n", pos[0], svc.BackupSchedule, svc.BackupRetention)
	}
	return nil
}

// dbPITR turns point-in-time restore on or off (off after confirmation, as it
// deletes the archive), or shows its state.
func dbPITR(a dbArgs) error {
	pos := a.pos
	if len(pos) == 2 && (pos[1] == "on" || pos[1] == "off") {
		if pos[1] == "off" {
			if err := confirm("This turns off point-in-time restore for "+pos[0]+" and deletes its archive.", pos[0], a.yes); err != nil {
				return err
			}
		}
		if err := sendJSON(http.MethodPut, a.db(pos[0]).servicePath()+"/pitr", map[string]bool{"enabled": pos[1] == "on"}, nil); err != nil {
			return err
		}
		if pos[1] == "on" {
			fmt.Printf("Turning on point-in-time restore for %s: it restarts (a few seconds) to archive its log continuously,\nthen takes its first base backup. Check with: tarmac db pitr %s\n", pos[0], pos[0])
		} else {
			fmt.Printf("Point-in-time restore is off for %s, and its archive is being deleted.\n", pos[0])
		}
		return nil
	}
	if len(pos) != 1 {
		return errors.New("usage: tarmac db pitr <name> [on | off]")
	}
	return pitrStatus(a.db(pos[0]))
}

// pitrState is a database's point-in-time restore archive, as the API reports it.
type pitrState struct {
	Enabled, Provisioning bool
	Since, Earliest       *time.Time
	Latest                *time.Time
	LastBaseAt            *time.Time `json:"last_base_backup_at"`
	Archived, Failed      int
	BaseBackups           []struct {
		Name     string
		Finished time.Time
	} `json:"base_backups"`
}

// pitrStatus prints whether t can be restored to a point in time, and from when.
func pitrStatus(t target) error {
	var st pitrState
	if err := getJSON(t.servicePath()+"/pitr", &st); err != nil {
		return err
	}
	if !st.Enabled {
		fmt.Printf("Point-in-time restore is off for %s. Turn it on: tarmac db pitr %s on\n", t.Service, t.Service)
		return nil
	}
	tw := table()
	fmt.Fprintf(tw, "Point-in-time restore:\ton since %s\n", local(st.Since))
	switch {
	case st.Earliest == nil && st.Provisioning:
		fmt.Fprintf(tw, "Restorable:\tnot yet: restarting to archive, then the first base backup\n")
	case st.Earliest == nil:
		fmt.Fprintf(tw, "Restorable:\tnot yet: waiting for the first base backup\n")
	default:
		fmt.Fprintf(tw, "Restorable:\tany moment from %s to now\n", local(st.Earliest))
	}
	fmt.Fprintf(tw, "Log archived:\t%d segments, last %s\n", st.Archived, local(st.Latest))
	if st.Failed > 0 {
		fmt.Fprintf(tw, "Archive failures:\t%d (check the database's logs)\n", st.Failed)
	}
	fmt.Fprintf(tw, "Base backups:\t%d (daily; a week is kept)\n", len(st.BaseBackups))
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\nRestore into a new database: tarmac db restore %s --to-time \"%s\"\n", t.Service, time.Now().UTC().Add(-10*time.Minute).Format("2006-01-02 15:04:05"))
	return nil
}

// local formats t in the local time zone, or "-" for nil.
func local(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("Jan 02 15:04:05 MST")
}

// restorePointInTime makes a new database from t as it was at when, and waits for it.
func restorePointInTime(t target, when, name, toEnv string) error {
	var svc service
	if err := sendJSON(http.MethodPost, t.servicePath()+"/pitr/restore", map[string]string{"time": when, "name": name, "environment": toEnv}, &svc); err != nil {
		return err
	}
	env := t.Environment
	if toEnv != "" {
		env = toEnv
	}
	fmt.Printf("Restoring %s as it was at %s into a new database, %s/%s.\nFetching a base backup and replaying the log", t.Service, when, env, svc.Name)
	dst := target{t.Project, env, svc.Name}
	if status, errMsg, err := waitService(dst); err == nil {
		if status == "failed" {
			fmt.Println()
			return fmt.Errorf("restoring failed: %s", errMsg)
		}
		fmt.Printf("\n✓ %s is ready, with %s's data as of %s. %s keeps running unchanged.\n", svc.Name, t.Service, when, t.Service)
		fmt.Printf("  Point a service at it: tarmac db unlink %s --from <service> && tarmac db link %s --to <service>\n", t.Service, svc.Name)
		return nil
	}
	for { // the stream isn't available: poll
		time.Sleep(2 * time.Second)
		if err := getJSON(dst.servicePath(), &svc); err != nil {
			return err
		}
		switch svc.Status {
		case "ready":
			fmt.Printf("\n✓ %s is ready, with %s's data as of %s. %s keeps running unchanged.\n", svc.Name, t.Service, when, t.Service)
			fmt.Printf("  Point a service at it: tarmac db unlink %s --from <service> && tarmac db link %s --to <service>\n", t.Service, svc.Name)
			return nil
		case "failed":
			fmt.Println()
			return fmt.Errorf("restoring failed: %s", svc.Error)
		}
		fmt.Print(".")
	}
}
