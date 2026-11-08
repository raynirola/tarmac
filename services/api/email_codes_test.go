// Tests, without a database, of the rules that protect enrolling and changing second
// factors: emailed codes, the account's lockout after wrong codes, the share of
// confirmation emails each account keeps, the notices' fixed texts, the CLI approval's
// codes, page and token, the passkey-only answer, and responses kept out of caches.

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestEmailCodes checks an emailed code's form, that it's matched as typed, how many
// wrong tries it takes, and when a sign-in may enroll.
func TestEmailCodes(t *testing.T) {
	code := newEmailCode()
	if !regexp.MustCompile(`^\d{4} \d{4}$`).MatchString(code) {
		t.Fatalf("code %q", code)
	}
	hash := emailCodeHash(code)
	if emailCodeHash(strings.ReplaceAll(code, " ", "-")) != hash || emailCodeHash(" "+strings.ReplaceAll(code, " ", "")+" ") != hash {
		t.Error("a code typed with dashes or without spaces doesn't match")
	}
	if match, _ := emailCodeOutcome(hash, code, 0); !match {
		t.Error("the right code")
	}
	for failures, usedUp := range map[int]bool{0: false, emailCodeTries - 2: false, emailCodeTries - 1: true} {
		if match, got := emailCodeOutcome(hash, "0000 0000x", failures); match || got != usedUp {
			t.Errorf("a wrong code after %d: used up %v, want %v", failures, got, usedUp)
		}
	}
	if !mayEmailCode(emailCodesPerHour-1, emailCodesPerDay-1) || mayEmailCode(emailCodesPerHour, 0) || mayEmailCode(0, emailCodesPerDay) {
		t.Error("codes per mailbox an hour and a day")
	}
	confirmed := User{EmailVerified: true}
	for _, c := range []struct {
		p    pendingSignIn
		want error
	}{
		{pendingSignIn{User: confirmed, EmailProved: true}, nil},
		{pendingSignIn{User: confirmed}, errProveEmailFirst},
		{pendingSignIn{User: User{}}, errConfirmEmailFirst},
	} {
		if got := mayProveEmail(c.p); got != c.want {
			t.Errorf("%+v: %v, want %v", c.p, got, c.want)
		}
	}
	if emailCodeLifetime > pendingLifetime || errStatus(errBadEmailCode) != http.StatusUnauthorized {
		t.Error("a code outlives its sign-in, or a wrong one isn't a 401 that clients ask again after")
	}
}

// TestSecondFactorLockout checks how long codes are refused after wrong ones in a row.
func TestSecondFactorLockout(t *testing.T) {
	for failures, want := range map[int]time.Duration{0: 0, freeFailures - 1: 0, freeFailures: time.Minute, 2*freeFailures - 1: time.Minute,
		2 * freeFailures: 2 * time.Minute, 3 * freeFailures: 4 * time.Minute, 100: time.Hour, 1 << 20: time.Hour} {
		if got := secondFactorLockout(failures); got != want {
			t.Errorf("after %d: %v, want %v", failures, got, want)
		}
	}
	err := errLockedOut(90 * time.Second)
	if errStatus(err) != http.StatusTooManyRequests || !strings.Contains(userMessage(err), "2 minute") {
		t.Errorf("locked out: %d %q", errStatus(err), userMessage(err))
	}
}

// TestVerifyCountsAllow checks that each account keeps a share of confirmation emails
// of its own, and that the mailbox's oldest unconfirmed account may use it even once
// the mailbox's share is gone.
func TestVerifyCountsAllow(t *testing.T) {
	full := verifiesPerHour
	for _, c := range []struct {
		name string
		c    verifyCounts
		want bool
	}{
		{"nothing sent", verifyCounts{}, true},
		{"a sign-up, the mailbox's share used", verifyCounts{MailboxHour: full, MailboxDay: full}, false},
		{"an account, the mailbox's share used", verifyCounts{MailboxHour: full, MailboxDay: full, OwnHour: 1, OwnDay: 1}, false},
		{"the oldest account, the mailbox's share used", verifyCounts{MailboxHour: full, MailboxDay: full, Oldest: true}, true},
		{"the oldest account, its own share used", verifyCounts{OwnHour: full, OwnDay: full, Oldest: true}, false},
		{"the oldest account, today's share used", verifyCounts{OwnDay: verifiesPerDay, Oldest: true}, false},
	} {
		if got := c.c.allow(); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// TestNoticeEmails checks every security notice has a fixed subject and body, that the
// operator's reset points to the sign-in page, and that nothing goes to an unconfirmed
// address.
func TestNoticeEmails(t *testing.T) {
	for n := noticeFactorAdded; n <= noticeFirstFactorAdded; n++ {
		subject, body := noticeEmail(n, "https://dash.example/login")
		if subject == "" || body == "" || strings.Contains(body, "%") || len(strings.Split(body, "\n")) > 12 {
			t.Errorf("notice %d: %q\n%s", n, subject, body)
		}
	}
	if _, body := noticeEmail(noticeOperatorReset, "https://dash.example/login"); !strings.Contains(body, "https://dash.example/login") {
		t.Error("the reset notice doesn't say where to sign in")
	}
	if _, body := emailCodeEmail("1234 5678"); !strings.Contains(body, "1234 5678") || !strings.Contains(body, "10 minutes") {
		t.Errorf("the code email:\n%s", body)
	}
	var sent []string
	s := &server{mail: mailer{addr: "off", outbox: func(to, _, _ string) { sent = append(sent, to) }}, notices: newNoticeLimits()}
	s.notifyAccount(User{ID: "usr_1", Email: "ann@example.com"}, noticeFactorAdded)
	if len(sent) != 0 {
		t.Error("a notice went to an unconfirmed address")
	}
	for range 3*noticesPerHour + 2 {
		s.notifyAccount(User{ID: "usr_1", Email: "ann@example.com", EmailVerified: true}, noticeFactorAdded)
	}
	if len(sent) != 3*noticesPerHour {
		t.Errorf("%d notices sent at once, want the burst of %d", len(sent), 3*noticesPerHour)
	}
}

// TestCLIApprovalTokens checks the approval codes, and the token a CLI sign-in approved
// in the browser gets: capped, and a recent sign-in from the approver's.
func TestCLIApprovalTokens(t *testing.T) {
	code := newCLICode()
	if !regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`).MatchString(code) ||
		normalizeCLICode(strings.ToLower(strings.ReplaceAll(code, "-", " "))) != code {
		t.Errorf("code %q", code)
	}
	now := time.Now()
	if got := (cliRequest{CreatedAt: now.Add(-3 * time.Minute)}).age(now); got != "3m0s ago" {
		t.Errorf("age %q", got)
	}
	proved := now.Add(-2 * time.Minute)
	ask := cliApprovalAsk(proved)
	def, most := tokenLifetimes()
	g, err := grantToken(principal{User: User{ID: "usr_1"}}, ask, now, def, most)
	if err != nil || g.VerifiedAt == nil || !g.VerifiedAt.Equal(proved) || g.Expires.After(now.Add(cliApprovalTokenDays*24*time.Hour)) {
		t.Errorf("the approved token: %+v, %v", g, err)
	}
	if needRecent(principal{VerifiedAt: *g.VerifiedAt}, now) != nil {
		t.Error("the approved token isn't a recent sign-in")
	}
	if g, _ := grantToken(principal{TokenID: "tok_1", Scope: scopeFull, Expires: now.Add(time.Hour)}, ask, now, def, most); g.VerifiedAt != nil {
		t.Error("a token's token counts as a sign-in")
	}
}

// TestCLIApprovalPage checks that the approval page never fills in the code from its
// link, refuses tokens, and sends a session that didn't sign in recently to confirm it.
func TestCLIApprovalPage(t *testing.T) {
	s := &server{}
	get := func(p principal) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/cli/approve?code=BCDF-GHJK", nil)
		w := httptest.NewRecorder()
		s.pageCLIApproval(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
		return w
	}
	u := User{Email: "ann@example.com"}
	if w := get(principal{User: u, Session: "s", VerifiedAt: time.Now()}); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "BCDF-GHJK") {
		t.Errorf("the page: %d, filled in: %v", w.Code, strings.Contains(w.Body.String(), "BCDF-GHJK"))
	}
	if w := get(principal{User: u, TokenID: "tok_1", VerifiedAt: time.Now()}); w.Code != http.StatusForbidden {
		t.Errorf("a token: %d", w.Code)
	}
	if w := get(principal{User: u, Session: "s"}); w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "/account/confirm") {
		t.Errorf("an old session: %d to %q", w.Code, w.Header().Get("Location"))
	}
}

// TestAnswerableHere checks that a pending API sign-in with only passkeys is pointed to
// the browser when given an authenticator code, and still takes a recovery code.
func TestAnswerableHere(t *testing.T) {
	s := &server{dashboardURL: "https://dash.example"}
	passkeys := factors{Passkeys: []passkeyInfo{{}}, RecoveryLeft: 3}
	if err := s.answerableHere(passkeys, "123456"); err == nil || !strings.Contains(userMessage(err), "tarmac login --browser") ||
		!strings.Contains(userMessage(err), "https://dash.example") {
		t.Errorf("an authenticator code for passkeys only: %v", err)
	}
	if err := s.answerableHere(passkeys, "aaaa-bbbb-cccc-dddd"); err != nil {
		t.Errorf("a recovery code: %v", err)
	}
	if err := s.answerableHere(factors{}, "123456"); err != errEnrollFirst {
		t.Errorf("no factor: %v", err)
	}
	if err := s.answerableHere(factors{TOTP: []totpDevice{{}}}, "123456"); err != nil {
		t.Errorf("an authenticator code: %v", err)
	}
}

// TestNoStore checks that routed responses aren't cached unless the handler says how.
func TestNoStore(t *testing.T) {
	w := httptest.NewRecorder()
	noStore(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })(w, httptest.NewRequest("GET", "/", nil))
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", w.Header().Get("Cache-Control"))
	}
	w = httptest.NewRecorder()
	noStore(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Cache-Control", "max-age=600") })(w, httptest.NewRequest("GET", "/", nil))
	if w.Header().Get("Cache-Control") != "max-age=600" {
		t.Errorf("a handler's own: %q", w.Header().Get("Cache-Control"))
	}
}
