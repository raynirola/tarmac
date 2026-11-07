// Tests for what removing a preview's copied secrets takes out of its deployments'
// configs, and for which deployments skip approval (github_preview_secrets.go).

package main

import (
	"maps"
	"slices"
	"testing"
)

func TestSecretScrub(t *testing.T) {
	scrub := newSecretScrub(map[string]string{"STRIPE_KEY": "stripe-value-abc123"},
		map[string]string{"DB_PASSWORD": "hunter2-but-longer", "STRIPE_KEY": "stripe-value-abc123"},
		[]string{"stripe-value-abc123", "hunter2-but-longer", "short", ""})
	if !slices.Equal(scrub.Keys, []string{"DB_PASSWORD", "STRIPE_KEY"}) {
		t.Fatalf("keys %v", scrub.Keys)
	}
	cfg := DeployConfig{Variables: map[string]string{
		"STRIPE_KEY":   "changed in the preview",                     // by name
		"DB_PASSWORD":  "hunter2-but-longer",                         // by name
		"DATABASE_URL": "postgres://app:hunter2-but-longer@db:5432/", // holds a removed value (a reference)
		"COPY":         "short",                                      // is a removed value
		"GREETING":     "a short hello",                              // holds a value too short to look for
		"EMPTY":        "",
		"PORT":         "8080",
	}, StartCommand: "./serve"}
	if !scrub.apply(&cfg) {
		t.Fatal("apply reported no change")
	}
	if got := slices.Sorted(maps.Keys(cfg.Variables)); !slices.Equal(got, []string{"EMPTY", "GREETING", "PORT"}) {
		t.Fatalf("left %v", got)
	}
	if cfg.StartCommand != "./serve" {
		t.Fatalf("start command %q", cfg.StartCommand)
	}
	if scrub.apply(&cfg) {
		t.Fatal("a second apply changed something")
	}
	if (secretScrub{}).apply(&DeployConfig{}) {
		t.Fatal("an empty config changed")
	}
}

func TestSkipsApproval(t *testing.T) {
	for trigger, want := range map[string]bool{
		triggerMaintenance: true, triggerSecretCleanup: true,
		"config": false, "redeploy": false, "rollback": false, "upload": false, "github": false, triggerImage: false,
	} {
		if got := skipsApproval(trigger); got != want {
			t.Errorf("skipsApproval(%q) = %v; want %v", trigger, got, want)
		}
	}
}
