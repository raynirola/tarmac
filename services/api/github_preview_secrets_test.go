// Tests for what removing a preview's copied secrets takes out of its deployments'
// configs, and for which deployments skip approval (github_preview_secrets.go).

package main

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"
)

// TestSecretScrub checks what a scrub removes: copied secrets by name, and variables
// holding a removed value long enough to look for, whether copied or shared.
func TestSecretScrub(t *testing.T) {
	scrub := newSecretScrub(map[string]string{"STRIPE_KEY": "stripe-value-abc123", "FLAG": "true"},
		map[string]string{"DB_PASSWORD": "hunter2-but-longer", "STRIPE_KEY": "stripe-value-abc123"},
		[]string{"shared-secret-value", "short", ""})
	if !slices.Equal(scrub.Keys, []string{"DB_PASSWORD", "FLAG", "STRIPE_KEY"}) {
		t.Fatalf("keys %v", scrub.Keys)
	}
	if !slices.Equal(scrub.Values, []string{"hunter2-but-longer", "shared-secret-value", "stripe-value-abc123"}) {
		t.Fatalf("values %v", scrub.Values)
	}
	cfg := DeployConfig{Variables: map[string]string{
		"STRIPE_KEY":   "changed in the preview",                     // by name
		"DB_PASSWORD":  "hunter2-but-longer",                         // by name
		"FLAG":         "true",                                       // by name
		"DATABASE_URL": "postgres://app:hunter2-but-longer@db:5432/", // holds a removed value (a reference)
		"API_TOKEN":    "shared-secret-value",                        // a shared secret's value
		"COPY":         "short",                                      // a value too short to look for
		"DEBUG":        "true",                                       // the same, though a copied secret had it
		"GREETING":     "a short hello",                              // holds a value too short to look for
		"EMPTY":        "",
		"PORT":         "8080",
	}, StartCommand: "./serve"}
	if !scrub.apply(&cfg) {
		t.Fatal("apply reported no change")
	}
	if got := slices.Sorted(maps.Keys(cfg.Variables)); !slices.Equal(got, []string{"COPY", "DEBUG", "EMPTY", "GREETING", "PORT"}) {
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
	if (secretScrub{Values: []string{"1"}}).apply(&DeployConfig{Variables: map[string]string{"WORKERS": "1"}}) {
		t.Fatal("a short value in a scrub (from an older plan) removed an unrelated variable")
	}
}

// TestSecretScrubAcrossServices checks that a preview service loses a variable holding
// another service's copied secret, through a reference (${{api.STRIPE_KEY}}), though
// not that service's variables by name.
func TestSecretScrubAcrossServices(t *testing.T) {
	env := map[string]string{"SENTRY_DSN": "https://sentry.example/123"}
	api := map[string]string{"STRIPE_KEY": "sk-live-abcdef123456"}
	web := map[string]string{}
	values := previewSecretValues(env, []map[string]string{api, web}, []string{"shared-secret-value"})
	scrub := newSecretScrub(env, web, values)
	if slices.Contains(scrub.Keys, "STRIPE_KEY") {
		t.Errorf("web loses api's variable names: %v", scrub.Keys)
	}
	cfg := DeployConfig{Variables: map[string]string{
		"PAYMENTS_KEY": "sk-live-abcdef123456",       // ${{api.STRIPE_KEY}}
		"STRIPE_KEY":   "web's own, not a copy",      // web's own variable of that name
		"TOKEN":        "Bearer shared-secret-value", // a shared secret's value
		"PORT":         "8080",
	}}
	scrub.apply(&cfg)
	if got := slices.Sorted(maps.Keys(cfg.Variables)); !slices.Equal(got, []string{"PORT", "STRIPE_KEY"}) {
		t.Errorf("left %v", got)
	}
}

// TestLockServices checks that lockServices holds every lock until released, and gives
// back the ones it took when it can't take them all.
func TestLockServices(t *testing.T) {
	s := &server{}
	unlock, err := s.lockServices(context.Background(), []string{"svc_a", "svc_b"})
	if err != nil {
		t.Fatal(err)
	}
	busy := func(id string) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		u, err := s.lockService(ctx, id)
		if err == nil {
			u()
		}
		return err != nil
	}
	if !busy("svc_a") || !busy("svc_b") {
		t.Fatal("a lock wasn't held")
	}
	unlock()
	if busy("svc_a") || busy("svc_b") {
		t.Fatal("a lock wasn't released")
	}

	held, _ := s.lockService(context.Background(), "svc_b")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.lockServices(ctx, []string{"svc_a", "svc_b"}); err == nil {
		t.Fatal("took a lock someone else holds")
	}
	if busy("svc_a") {
		t.Fatal("a failed lockServices kept a lock")
	}
	held()
}

// TestNotSecret checks what previews of protected environments get of the shared variables.
func TestNotSecret(t *testing.T) {
	got := notSecret(map[string]string{"API_KEY": "s3cret", "REGION": "eu"}, map[string]bool{"API_KEY": true})
	if len(got) != 1 || got["REGION"] != "eu" {
		t.Fatalf("got %v", got)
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
