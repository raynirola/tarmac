// Tests of signing the CLI in from the browser against a real Postgres (see
// authz_db_test.go): a code approves once, from a recently signed-in session only, after
// showing where the request came from; the CLI's poll gets a capped token that counts
// as a recent sign-in, once; polls too close together wait; and each client may have
// only a few requests open.

package main

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestCLIApprovalStoreDB checks the requests' storage: codes, the approval, the poll
// and the per-client cap.
func TestCLIApprovalStoreDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	handle, code, err := s.startCLIApproval(ctx, "192.0.2.1", "tarmac-cli/1.0")
	if err != nil || !regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`).MatchString(code) {
		t.Fatalf("start: %q, %v", code, err)
	}
	if got, err := s.pollCLIApproval(ctx, handle); got != nil || err != nil {
		t.Errorf("before approval: %v, %v", got, err)
	}
	req, err := s.openCLIRequest(ctx, strings.ToLower(strings.ReplaceAll(code, "-", " ")))
	if err != nil || req.IP != "192.0.2.1" || req.UserAgent != "tarmac-cli/1.0" || req.age(time.Now()) != "just now" {
		t.Fatalf("the request as typed: %+v, %v", req, err)
	}
	if err := s.approveCLI(ctx, "WRNG-CODE", principal{User: ann}); err != errApprovalCode {
		t.Errorf("a wrong code: %v", err)
	}
	verified := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	if err := s.approveCLI(ctx, code, principal{User: ann, VerifiedAt: verified}); err != nil {
		t.Fatal(err)
	}
	if err := s.approveCLI(ctx, code, principal{User: ann}); err != errApprovalCode {
		t.Errorf("approved twice: %v", err)
	}
	if got, _ := s.pollCLIApproval(ctx, handle); got != nil {
		t.Error("a poll too soon after the last got the approval")
	}
	s.db.Exec(ctx, `UPDATE cli_approvals SET next_poll_at = now()`)
	got, err := s.pollCLIApproval(ctx, handle)
	if err != nil || got == nil || got.User.ID != ann.ID || got.User.Epoch != ann.Epoch || !got.VerifiedAt.Equal(verified) {
		t.Fatalf("after approval: %+v, %v", got, err)
	}
	if _, err := s.pollCLIApproval(ctx, handle); err != errApprovalGone {
		t.Errorf("polled again after the approval: %v", err)
	}

	for i := range cliApprovalsPerClient - 1 {
		if _, _, err := s.startCLIApproval(ctx, "192.0.2.9", ""); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	s.startCLIApproval(ctx, "192.0.2.9", "")
	if _, _, err := s.startCLIApproval(ctx, "192.0.2.9", ""); err != errApprovalsFull {
		t.Errorf("one more than a client's share: %v", err)
	}
	if _, _, err := s.startCLIApproval(ctx, "198.51.100.1", ""); err != nil {
		t.Errorf("another client is crowded out: %v", err)
	}
	s.db.Exec(ctx, `UPDATE cli_approvals SET expires_at = now() - interval '1 second'`)
	if _, err := s.openCLIRequest(ctx, code); err != errApprovalCode {
		t.Errorf("an expired request: %v", err)
	}
}

// TestCLIApprovalPagesDB checks the approval page: a session that didn't sign in
// recently confirms it's them first, the code is never filled in from the link, typing
// it shows the request before approving it, a token can't approve, and the CLI's token
// is capped and counts as a recent sign-in.
func TestCLIApprovalPagesDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	session, err := s.createSession(ctx, ann, "http://dash.test")
	if err != nil {
		t.Fatal(err)
	}
	c := newTwoFactorClient(t, s)
	c.cookies[sessionCookie] = session
	handle, code, _ := s.startCLIApproval(ctx, "192.0.2.1", "tarmac-cli/1.0")

	s.db.Exec(ctx, `UPDATE sessions SET verified_at = now() - interval '1 hour'`)
	if w := c.do("GET", "/cli/approve?code="+code, nil, ""); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/account/confirm?next=%2Fcli%2Fapprove") {
		t.Errorf("an old session: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("POST", "/cli/approve", map[string]string{"code": code, "approve": "yes"}, ""); w.Code != http.StatusSeeOther {
		t.Errorf("an old session approving: %d", w.Code)
	}
	s.db.Exec(ctx, `UPDATE sessions SET verified_at = now()`)
	if w := c.do("GET", "/cli/approve?code="+code, nil, ""); w.Code != http.StatusOK || strings.Contains(w.Body.String(), code) {
		t.Errorf("the page filled in the code from the link: %d", w.Code)
	}
	w := c.do("POST", "/cli/approve", map[string]string{"code": code}, "")
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, "192.0.2.1") || !strings.Contains(body, "tarmac-cli/1.0") ||
		!strings.Contains(body, "Only approve a code you started yourself") {
		t.Fatalf("the request before approving: %d\n%s", w.Code, body)
	}
	if got, _ := s.pollCLIApproval(ctx, handle); got != nil {
		t.Fatal("typing the code approved it")
	}
	_, token, _ := s.newTokenFor(ctx, principal{User: ann}, "t", tokenAsk{SignIn: true})
	if w := c.do("POST", "/cli/approve", map[string]string{"code": code, "approve": "yes"}, token); w.Code != http.StatusForbidden {
		t.Errorf("a token approving: %d", w.Code)
	}
	if w := c.do("POST", "/cli/approve", map[string]string{"code": code, "approve": "yes"}, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Approved") {
		t.Fatalf("approving: %d", w.Code)
	}
	s.db.Exec(ctx, `UPDATE cli_approvals SET next_poll_at = now()`)
	w = c.do("POST", "/v1/auth/cli/poll", map[string]string{"handle": handle}, "")
	got := c.json(w)
	if w.Code != http.StatusOK || got["token"] == nil || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the poll: %d %v (Cache-Control %q)", w.Code, got, w.Header().Get("Cache-Control"))
	}
	var days float64
	var recent bool
	s.db.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - created_at) / 86400, verified_at > now() - interval '1 minute'
		FROM api_tokens WHERE token_hash = $1`, hashSecret(got["token"].(string))).Scan(&days, &recent)
	if days > cliApprovalTokenDays+0.01 || !recent {
		t.Errorf("the CLI's token lasts %.1f days, recent sign-in %v", days, recent)
	}
}
