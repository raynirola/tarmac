// Tests of the local database clients tarmac db connect runs.

package main

import (
	"strings"
	"testing"
)

// TestDatabaseClientKeepsPasswordsOffArgv checks that no client gets the password on
// its command line, where this machine's process list shows it, and that each gets it
// another way: its environment or its private file.
func TestDatabaseClientKeepsPasswordsOffArgv(t *testing.T) {
	const pass = "s3cr#t\"pw"
	escaped := "s3cr%23t%22pw"
	for engine, raw := range map[string]string{
		"postgres": "postgres://app:" + escaped + "@127.0.0.1:5433/app?sslmode=disable",
		"mysql":    "mysql://app:" + escaped + "@127.0.0.1:3307/app",
		"mongodb":  "mongodb://app:" + escaped + "@127.0.0.1:27018/app?authSource=admin",
		"valkey":   "redis://default:" + escaped + "@127.0.0.1:6380",
		"redis":    "redis://default:" + escaped + "@127.0.0.1:6381/2",
	} {
		c, ok := databaseClient(engine, raw)
		if !ok {
			t.Fatalf("%s: no client", engine)
		}
		for _, a := range c.argv {
			if strings.Contains(a, "s3cr") {
				t.Errorf("%s: the password is in argv %q", engine, c.argv)
			}
		}
		elsewhere := c.file + strings.Join(c.env, "\n")
		if !strings.Contains(elsewhere, "s3cr") {
			t.Errorf("%s: the client doesn't get the password at all", engine)
		}
		if c.file != "" && !strings.Contains(strings.Join(c.argv, " "), fileArg) {
			t.Errorf("%s: the private file isn't passed to the client", engine)
		}
	}
	if c, _ := databaseClient("mysql", "mysql://app:"+escaped+"@127.0.0.1:3307/app"); !strings.Contains(c.file, `password="s3cr#t\"pw"`) {
		t.Errorf("mysql option file %q: the password should be quoted, # and all", c.file)
	}
	if c, _ := databaseClient("postgres", "postgres://app:"+escaped+"@127.0.0.1:5433/app"); c.env[0] != "PGPASSWORD="+pass {
		t.Errorf("psql env %q", c.env)
	}
	if _, ok := databaseClient("rabbitmq", "amqp://app:x@127.0.0.1:5673"); ok {
		t.Error("an engine without a client gets none")
	}
}
