// Tests for webhook deliveries (github_webhook.go): their signatures, and the commit
// messages that ask not to deploy.

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os/exec"
	"strings"
	"testing"
)

// TestValidSignature checks deliveries signed with the webhook secret are accepted,
// against openssl's digest as well as Go's, and others refused.
func TestValidSignature(t *testing.T) {
	body := []byte(`{"zen":"Keep it logically awesome."}`)
	want := "sha256=" + strings.TrimSpace(opensslHMAC(t, "secret", body))
	if !validSignature("secret", body, want) {
		t.Fatalf("rejected openssl's signature %s", want)
	}
	if validSignature("secret", body, "") || validSignature("other", body, signFor("secret", body)) {
		t.Fatal("accepted a missing or wrongly keyed signature")
	}
	if !validSignature("secret", body, signFor("secret", body)) {
		t.Fatal("rejected a good signature")
	}
}

// signFor is the X-Hub-Signature-256 header GitHub sends for body.
func signFor(secret string, body []byte) string { return "sha256=" + hmacHex(secret, body) }

// opensslHMAC computes the digest with openssl, independently of Go.
func opensslHMAC(t *testing.T, secret string, body []byte) string {
	cmd := exec.Command("openssl", "dgst", "-sha256", "-hmac", secret, "-r")
	cmd.Stdin = bytes.NewReader(body)
	out, err := cmd.Output()
	if err != nil {
		t.Skip("openssl not available")
	}
	return strings.Fields(string(out))[0]
}

// hmacHex is body's HMAC-SHA256 under secret, in hex.
func hmacHex(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// TestSkipDeploy checks which commit messages skip deploying.
func TestSkipDeploy(t *testing.T) {
	for msg, want := range map[string]bool{"Fix typo [skip deploy]": true, "docs [CI SKIP]": true, "[no deploy] wip": true,
		"Deploy the new skip button": false, "Fix [skip] parsing": false} {
		if got := skipDeploy(msg); got != want {
			t.Errorf("skipDeploy(%q) = %v, want %v", msg, got, want)
		}
	}
}
