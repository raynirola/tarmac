package main

import (
	"path"
	"slices"
	"strings"
	"testing"
)

// allows reports whether rules grant action on bucket/key, matching rules with a
// trailing * by prefix as the store does.
func allows(rules []string, action, bucket, key string) bool {
	target := action + ":" + bucket + "/" + key
	for _, r := range rules {
		if p, ok := strings.CutSuffix(r, "*"); ok && strings.HasPrefix(target, p) || r == target {
			return true
		}
	}
	return false
}

func TestArchiveRulesReachOnlyTheirArchive(t *testing.T) {
	rules, err := archiveRules("tarmac-ws-ab12", "0a1b2c3d4e", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"Read", "List", "Write", "Tagging"} {
		if !allows(rules, a, "tarmac-ws-ab12", "pitr/0a1b2c3d4e/wal_005/000000010000000000000001.br") {
			t.Errorf("%s on its own archive refused: %v", a, rules)
		}
	}
	for _, key := range []string{"pitr/0a1b2c3d4eff/basebackups_005/x", "pitr/9999999999/wal_005/x", "pitr/", "other"} {
		if allows(rules, "Write", "tarmac-ws-ab12", key) || allows(rules, "Read", "tarmac-ws-ab12", key) {
			t.Errorf("reaches %s: %v", key, rules)
		}
	}
	if allows(rules, "Read", "tarmac-ws-cd34", "pitr/0a1b2c3d4e/x") {
		t.Errorf("reaches another bucket: %v", rules)
	}
	if slices.ContainsFunc(rules, func(r string) bool { return !strings.Contains(r, ":") || path.Base(r) != "*" }) {
		t.Errorf("a rule isn't limited to the archive: %v", rules)
	}
}

func TestArchiveRulesReadOnly(t *testing.T) {
	rules, err := archiveRules("tarmac-ws-ab12", "0a1b2c3d4e", false)
	if err != nil {
		t.Fatal(err)
	}
	if !allows(rules, "Read", "tarmac-ws-ab12", "pitr/0a1b2c3d4e/x") || !allows(rules, "List", "tarmac-ws-ab12", "pitr/0a1b2c3d4e/") {
		t.Errorf("can't read: %v", rules)
	}
	if allows(rules, "Write", "tarmac-ws-ab12", "pitr/0a1b2c3d4e/x") || allows(rules, "Tagging", "tarmac-ws-ab12", "pitr/0a1b2c3d4e/x") {
		t.Errorf("can change the source archive: %v", rules)
	}
}

func TestArchiveRulesRefuseOddNames(t *testing.T) {
	for _, c := range [][2]string{{"tarmac-ws-ab12", "a b"}, {"tarmac-ws-ab12", "../x"}, {"b,Admin", "0a1b"}, {"", "0a1b"}, {"tarmac-ws-ab12", ""}, {"Bucket", "0a1b"}} {
		if _, err := archiveRules(c[0], c[1], true); err == nil {
			t.Errorf("archiveRules(%q, %q) accepted", c[0], c[1])
		}
	}
}

func TestArchiveUsersDiffer(t *testing.T) {
	if archiveUser("0a1b2c3d4e", roleArchive) == archiveUser("0a1b2c3d4e", roleRestore) {
		t.Error("a database's archive and restore accounts share a user")
	}
	if archiveSecretKind("0a1b2c3d4e", roleArchive) == archiveSecretKind("0a1b2c3d4e", roleRestore) ||
		archiveSecretKind("0a1b2c3d4e", roleArchive) == archiveSecretKind("ffffffffff", roleArchive) {
		t.Error("archive secrets aren't bound to their database and role")
	}
	if strings.HasPrefix(archiveUser("0a1b2c3d4e", roleArchive), "tarmac-ws-") {
		t.Error("an archive user can collide with a workspace's shared account")
	}
}

func TestUpgradeNetworkIsInternal(t *testing.T) {
	c := upgradeNetworkCreate("0a1b2c3d4e")
	if c["Internal"] != true {
		t.Errorf("upgrade network has a route out: %v", c)
	}
	if l, _ := c["Labels"].(map[string]string); l["tarmac.network"] == "environment" || l["tarmac.network"] == "" {
		t.Errorf("upgrade network labels: %v", c["Labels"])
	}
	if upgradeNetwork("0a1b2c3d4e") == upgradeNetwork("ffffffffff") || upgradeNetwork("x") == "bridge" {
		t.Error("upgrade networks aren't per database")
	}
}
