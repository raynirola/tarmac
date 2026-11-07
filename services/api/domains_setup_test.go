// Tests of the start-up clean-up of squatted custom domains, and of how a verification
// that lost a race is reported.

package main

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestSquatted checks which custom domains are removed: another app's generated
// hostname, or a name under one in another workspace; not the app's own generated
// name, names under its own workspace's apps, or unrelated names.
func TestSquatted(t *testing.T) {
	generated := []domainClaim{
		{"web-shop.localhost", "svc_victim", "ws_b"},
		{"api.localhost", "svc_own", "ws_a"},
	}
	custom := []domainClaim{
		{"web-shop.localhost", "svc_evil", "ws_a"},      // another app's generated domain
		{"x.web-shop.localhost", "svc_evil", "ws_a"},    // under another workspace's
		{"api.localhost", "svc_own", "ws_a"},            // its own generated domain
		{"v1.api.localhost", "svc_other", "ws_a"},       // under its own workspace's app
		{"shop.localhost", "svc_evil", "ws_a"},          // nobody's generated domain
		{"www.example.com", "svc_evil", "ws_a"},         // a real domain
		{"web-shop.localhost.example", "svc_x", "ws_a"}, // only looks alike
		{"web-shop.localhost", "svc_other2", "ws_b"},    // same workspace, another app: still taken
	}
	var got []string
	for _, c := range squatted(custom, generated) {
		got = append(got, c.host+" "+c.serviceID)
	}
	want := []string{"web-shop.localhost svc_evil", "x.web-shop.localhost svc_evil", "web-shop.localhost svc_other2"}
	if !slices.Equal(got, want) {
		t.Errorf("squatted = %v, want %v", got, want)
	}
}

// TestClaimGone checks how markVerified reports a claim that wasn't marked: a conflict
// if it's gone (another app verified the name) or was added again, still pending,
// nothing if it's verified.
func TestClaimGone(t *testing.T) {
	err := claimGone(pgx.ErrNoRows, false, "www.example.com")
	var ae *apiError
	if !errors.As(err, &ae) || ae.status != http.StatusConflict {
		t.Errorf("a dropped claim: %v, want a conflict", err)
	}
	if err := claimGone(nil, true, "www.example.com"); err != nil {
		t.Errorf("verified already: %v, want nil", err)
	}
	if err := claimGone(nil, false, "www.example.com"); !errors.As(err, &ae) || ae.status != http.StatusConflict {
		t.Errorf("a claim added again, still pending: %v, want a conflict", err)
	}
	boom := errors.New("connection reset")
	if err := claimGone(boom, false, "www.example.com"); !errors.Is(err, boom) {
		t.Errorf("a database error: %v, want it passed on", err)
	}
}
