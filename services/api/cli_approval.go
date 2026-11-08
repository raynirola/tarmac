// Signing the CLI in from the browser: `tarmac login --browser` asks for a request
// (POST /v1/auth/cli), prints the dashboard's approval page and a short code, and polls.
// Someone signed in to the dashboard with a session (not a token) that proved both
// factors recently (needRecent; otherwise they confirm it's them first) types the code
// there, is shown where the request came from (its address, user agent and age) with a
// warning, and approves; the CLI's next poll gets an API token for them, once. The code
// is never filled in from a link, so nobody can send someone a link that approves their
// own request. The token lasts at most cliApprovalTokenDays and counts as a recent
// sign-in from when the approver last proved both factors. It's how accounts with only
// passkeys sign the CLI in, and an alternative for anyone.
//
// Requests are kept in the database (so any API process can answer, and a restart
// doesn't lose them) for cliApprovalLifetime, and are used once. Starting them is
// limited per client address (throttledRoutes), and each client and client network may
// have only a few open at once (cliApprovalsPerClient), so a few addresses can't crowd
// out everyone else; entering codes is limited per account (authLimits). The poll
// handle is a long random secret only the CLI has; the short code only matters
// together with a recently signed-in browser.

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Browser approval settings: how long a request lasts, how often the CLI may poll, how
// many requests one client may have open at once (its network networkClients times
// that), and the longest the token it gets lasts.
const (
	cliApprovalLifetime   = 10 * time.Minute
	cliPollInterval       = 3 * time.Second
	cliApprovalsPerClient = 5
	cliApprovalTokenDays  = 30
)

// cliCodeAlphabet is what approval codes are written in: consonants only, so a code
// never spells a word and no two letters look alike.
const cliCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

// Answers about approval requests, as people see them.
var (
	errApprovalGone  = &apiError{http.StatusNotFound, "that sign-in request expired or was used; run tarmac login --browser again"}
	errApprovalCode  = &apiError{http.StatusNotFound, "no sign-in request has that code; check it, or start again in your terminal"}
	errApprovalsFull = &apiError{http.StatusTooManyRequests, "too many sign-in requests from your network are open; finish or wait for those first"}
	errApproveInPage = &apiError{http.StatusForbidden, "approve CLI sign-ins in the dashboard, signed in there"}
)

// newCLICode is an approval code: eight consonants, written XXXX-XXXX.
func newCLICode() string {
	b := make([]byte, 8)
	rand.Read(b)
	for i := range b {
		b[i] = cliCodeAlphabet[int(b[i])%len(cliCodeAlphabet)]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// normalizeCLICode is a code as someone typed it: uppercased, without spaces or dashes,
// with the dash put back.
func normalizeCLICode(code string) string {
	c := strings.ToUpper(normalizeCode(code))
	if len(c) != 8 {
		return c
	}
	return c[:4] + "-" + c[4:]
}

// cliRequest is an open request as whoever approves it sees it: its code, and the
// address, user agent and time it was asked for from.
type cliRequest struct {
	Code      string
	IP        string
	UserAgent string
	CreatedAt time.Time
}

// age is how long ago r was asked for, at now, as people say it.
func (r cliRequest) age(now time.Time) string {
	d := now.Sub(r.CreatedAt).Round(time.Second)
	if d < time.Minute {
		return "just now"
	}
	return d.Round(time.Minute).String() + " ago"
}

// startCLIApproval opens a request asked for by the client at ip with user agent ua,
// returning the CLI's poll handle and the code to show. A client with
// cliApprovalsPerClient open, or a network with networkClients times that, is refused
// (errApprovalsFull); clients that can't be told apart share ten times as many.
func (s *server) startCLIApproval(ctx context.Context, ip, ua string) (handle, code string, err error) {
	handle, hash := newSecret("tmb_")
	limit := perClientCap(ip, cliApprovalsPerClient)
	for range 5 { // another open request may have drawn the same code
		code = newCLICode()
		tag, err := s.db.Exec(ctx, `INSERT INTO cli_approvals (handle_hash, code, client, network, ip, user_agent, expires_at)
			SELECT $1, $2, $3, $4, $5, $6, $7
			WHERE (SELECT count(*) FROM cli_approvals WHERE client = $3 AND expires_at > now()) < $8
			  AND (SELECT count(*) FROM cli_approvals WHERE network = $4 AND expires_at > now()) < $9`,
			hash, code, clientKey(ip), networkKey(ip), ip, truncate(ua, 200), time.Now().Add(cliApprovalLifetime), limit, networkClients*limit)
		if uniqueViolation(err, "cli_approvals_code_key") {
			s.db.Exec(ctx, `DELETE FROM cli_approvals WHERE code = $1 AND expires_at < now()`, code)
			continue
		}
		if err == nil && tag.RowsAffected() == 0 {
			err = errApprovalsFull
		}
		return handle, code, err
	}
	return "", "", errors.New("no free approval code after five tries")
}

// truncate is s cut to at most n bytes.
func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// openCLIRequest is the open, unapproved request with code, or errApprovalCode.
func (s *server) openCLIRequest(ctx context.Context, code string) (cliRequest, error) {
	var req cliRequest
	err := s.db.QueryRow(ctx, `SELECT code, ip, user_agent, created_at FROM cli_approvals
		WHERE code = $1 AND approved_by IS NULL AND expires_at > now()`, normalizeCLICode(code)).
		Scan(&req.Code, &req.IP, &req.UserAgent, &req.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return req, errApprovalCode
	}
	return req, err
}

// approveCLI approves the open, unapproved request with code for the account signed in
// with p, at its credentials epoch and with when it last proved both factors.
func (s *server) approveCLI(ctx context.Context, code string, p principal) error {
	tag, err := s.db.Exec(ctx, `UPDATE cli_approvals SET approved_by = $2, approved_epoch = $3, approved_verified_at = $4
		WHERE code = $1 AND approved_by IS NULL AND expires_at > now()`, normalizeCLICode(code), p.User.ID, p.User.Epoch, p.VerifiedAt)
	if err == nil && tag.RowsAffected() == 0 {
		return errApprovalCode
	}
	return err
}

// cliApproved is an approved request as its poll takes it: the account (at the epoch
// it approved at) and when it last proved both factors.
type cliApproved struct {
	User       User
	VerifiedAt time.Time
}

// pollCLIApproval answers the CLI polling with handle: the approval once (the request
// is gone after), or nil while it waits. Polling sooner than cliPollInterval after the
// last poll waits too; an unknown or expired handle is errApprovalGone.
func (s *server) pollCLIApproval(ctx context.Context, handle string) (got *cliApproved, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var approver *string
		var epoch *int64
		var verified *time.Time
		var early bool
		err := tx.QueryRow(ctx, `SELECT approved_by, approved_epoch, approved_verified_at, next_poll_at > now() FROM cli_approvals
			WHERE handle_hash = $1 AND expires_at > now() FOR UPDATE`, hashSecret(handle)).Scan(&approver, &epoch, &verified, &early)
		if errors.Is(err, pgx.ErrNoRows) {
			return errApprovalGone
		}
		if err != nil {
			return err
		}
		if approver == nil || early {
			_, err := tx.Exec(ctx, `UPDATE cli_approvals SET next_poll_at = $2 WHERE handle_hash = $1`, hashSecret(handle), time.Now().Add(cliPollInterval))
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM cli_approvals WHERE handle_hash = $1`, hashSecret(handle)); err != nil {
			return err
		}
		got = &cliApproved{VerifiedAt: *verified}
		if err := tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id = $1`, *approver).Scan(scanUser(&got.User)...); err != nil {
			return err
		}
		got.User.Epoch = *epoch // a token is only made if nothing signed the account out since
		return nil
	})
	return got, err
}

// cliApprovalAsk is what the token of a CLI sign-in approved in the browser is asked
// to be: a full token lasting cliApprovalTokenDays (or the default lifetime, if
// shorter), a recent sign-in from when the approver last proved both factors.
func cliApprovalAsk(verifiedAt time.Time) tokenAsk {
	def, _ := tokenLifetimes()
	return tokenAsk{Days: min(cliApprovalTokenDays, int(def.Hours()/24)), ProvedAt: verifiedAt}
}

// handleStartCLIApproval opens a browser approval request for the CLI.
func (s *server) handleStartCLIApproval(w http.ResponseWriter, r *http.Request) {
	handle, code, err := s.startCLIApproval(r.Context(), clientIP(r), r.UserAgent())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"handle": handle, "user_code": code,
		"verification_uri": s.dashboardURL + "/cli/approve", "expires_in": int(cliApprovalLifetime.Seconds()),
		"interval": int(cliPollInterval.Seconds())})
}

// cliPollRequest polls a browser approval request: its handle, and what to name the
// token it gets.
type cliPollRequest struct {
	Handle    string `json:"handle"`
	TokenName string `json:"token_name,omitempty"`
}

// handlePollCLIApproval takes a cliPollRequest: 202 while it waits, then the same
// response as a sign-in, with a token for the account that approved it
// (cliApprovalAsk).
func (s *server) handlePollCLIApproval(w http.ResponseWriter, r *http.Request) {
	var req cliPollRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	got, err := s.pollCLIApproval(r.Context(), req.Handle)
	if err != nil {
		writeErr(w, err)
		return
	}
	if got == nil {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	name := tokenName(req.TokenName)
	s.auditAs(r, got.User, "", "account.login", got.User.Email, http.StatusOK, map[string]any{"via": "browser approval", "token": name})
	s.respondWithToken(w, r, got.User, name, cliApprovalAsk(got.VerifiedAt), http.StatusOK)
}

// mayApproveCLI checks that request r may approve CLI sign-ins: it's signed in with a
// session, not a token (errApproveInPage), that proved both factors recently; if not
// recently, it sends the browser to confirm it's them, coming back here, and reports
// false. When it reports false, it has answered the request.
func (s *server) mayApproveCLI(w http.ResponseWriter, r *http.Request) bool {
	p, _ := principalFrom(r.Context())
	if p.Session == "" || p.TokenID != "" {
		pageErr(w, errApproveInPage)
		return false
	}
	return s.needRecentPageTo(w, r, "/cli/approve")
}

// pageCLIApproval shows the form for approving a CLI sign-in: the code is typed, never
// filled in from the link.
func (s *server) pageCLIApproval(w http.ResponseWriter, r *http.Request) {
	if !s.mayApproveCLI(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	render(w, cliApprovePage, map[string]any{"Title": "Sign in the CLI", "Email": p.User.Email})
}

// actionCLIApproval takes the form's code: first it shows the request it belongs to
// (where it came from, and when) with a warning, and only the second post, with
// approve=yes, approves it for the signed-in account. Codes entered are limited per
// account.
func (s *server) actionCLIApproval(w http.ResponseWriter, r *http.Request) {
	if !s.mayApproveCLI(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	code := r.FormValue("code")
	data := map[string]any{"Title": "Sign in the CLI", "Email": p.User.Email}
	err := s.authLimits.account(p.User.ID)
	var req cliRequest
	if err == nil {
		req, err = s.openCLIRequest(r.Context(), code)
	}
	if err == nil && r.FormValue("approve") == "yes" {
		err = s.approveCLI(r.Context(), code, p)
		if err == nil {
			auditNote(r.Context(), "account", p.User.Email)
			auditNote(r.Context(), "from", req.IP)
			render(w, cliApprovePage, map[string]any{"Title": "Sign in the CLI", "Approved": true})
			return
		}
	}
	if err != nil {
		w.WriteHeader(errStatus(err))
		data["Err"] = userMessage(err)
	} else {
		data["Request"] = map[string]any{"Code": req.Code, "IP": req.IP, "UserAgent": req.UserAgent, "Age": req.age(time.Now())}
	}
	render(w, cliApprovePage, data)
}

// cliApprovePage is the CLI approval page's template.
var cliApprovePage = page(dashboardFile("templates/cli_approve.html"))
