package engines

import (
	"strings"
	"testing"
	"time"
)

func TestRecoverUsesTheRestoresOwnAccount(t *testing.T) {
	spec := &Container{Env: map[string]string{"AWS_ACCESS_KEY_ID": "OWN", "AWS_SECRET_ACCESS_KEY": "own-secret"}}
	from := map[string]string{"WALG_S3_PREFIX": "s3://b/pitr/src", "WALG_LIBSODIUM_KEY": "k",
		"AWS_ACCESS_KEY_ID": "RESTORE", "AWS_SECRET_ACCESS_KEY": "restore-secret"}
	postgres{}.Recover(spec, from, "base_1", time.Unix(0, 0))
	if spec.Env["TARMAC_FROM_ACCESS_KEY"] != "RESTORE" || spec.Env["TARMAC_FROM_SECRET_KEY"] != "restore-secret" {
		t.Errorf("the source archive's account isn't passed: %v", spec.Env)
	}
	if spec.Env["AWS_ACCESS_KEY_ID"] != "OWN" {
		t.Errorf("the database's own account was replaced: %v", spec.Env)
	}
}

func TestRecoverScriptKeepsKeysOutOfTheDataDirectory(t *testing.T) {
	// The restore_command is written through a quoted heredoc, so the variables stay
	// unexpanded in postgresql.auto.conf and are read from the environment when it runs.
	conf, _, ok := strings.Cut(postgresRecoverScript[strings.Index(postgresRecoverScript, "<<'CONF'"):], "\nCONF\n")
	if !ok {
		t.Fatal("no quoted heredoc for the recovery settings")
	}
	for _, v := range []string{`"$TARMAC_FROM_KEY"`, `"$TARMAC_FROM_ACCESS_KEY"`, `"$TARMAC_FROM_SECRET_KEY"`} {
		if !strings.Contains(conf, v) {
			t.Errorf("restore_command doesn't read %s from the environment:\n%s", v, conf)
		}
	}
	if !strings.Contains(postgresRecoverScript, `AWS_ACCESS_KEY_ID="$TARMAC_FROM_ACCESS_KEY"`) {
		t.Error("the base backup isn't fetched with the restore's account")
	}
}
