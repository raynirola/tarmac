// Passkeys (WebAuthn, through github.com/go-webauthn/webauthn). A passkey is made from
// the account page or while enrolling, and signs in from the sign-in page with no
// password: it's a discoverable credential with user verification required, so it's
// both factors at once. Each host the dashboard is served on is its own relying party
// (its host is the RP ID): DASHBOARD_URL's, and each of DASHBOARD_HOSTS over HTTPS. A
// ceremony's origin must be exactly the one the request came to, so a passkey made on
// one host only works there.
//
// A ceremony (making or using a passkey) is two requests: its options, then the
// browser's answer. Between them its state is kept in the database (so any API
// process can finish it, and a restart doesn't lose it), once, for ceremonyLifetime;
// each client may have maxCeremoniesPerClient in progress (ten times that for clients
// that can't be told apart). Each passkey's signature counter is kept; a counter that goes
// backwards means the passkey may have been copied, and its sign-in is refused.
// WEBAUTHN_RP_NAME is the name browsers show (default "tarmac").

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
)

// Passkey ceremony settings: how long one may take, and the most one client may have
// in progress at once.
const (
	ceremonyLifetime       = 5 * time.Minute
	maxCeremoniesPerClient = 20
)

// The ceremonies' purposes, which a ceremony is only finished for.
const (
	ceremonyRegister = "register"
	ceremonyLogin    = "login"
)

// Answers to passkey ceremonies that fail, as people see them.
var (
	errPasskeyFailed  = &apiError{http.StatusUnauthorized, "that passkey didn't work; try again, or use another way to sign in"}
	errPasskeyCloned  = &apiError{http.StatusUnauthorized, "that passkey may have been copied, so it can't sign in; use another way to sign in, then remove it"}
	errCeremonyGone   = &apiError{http.StatusBadRequest, "that took too long; try again"}
	errCeremoniesFull = &apiError{http.StatusTooManyRequests, "too many passkey attempts at once; try again in a few minutes"}
)

// webauthnRP is the relying party a request is for: its RP ID (the host it was sent
// to) and the exact origin its ceremonies must come from. ok is false where passkeys
// aren't offered: anywhere but DASHBOARD_URL itself (its scheme, host and port) and
// the DASHBOARD_HOSTS over HTTPS.
func webauthnRP(dashboardURL string, r *http.Request) (rpID, origin string, ok bool) {
	host := requestHost(r)
	scheme := "http"
	if secureRequest(r) {
		scheme = "https"
	}
	origin = scheme + "://" + strings.ToLower(r.Host)
	switch {
	case host != "" && host == urlHost(dashboardURL):
		return host, origin, origin == urlOrigin(dashboardURL)
	case dashboardHosts[host] && scheme == "https":
		return host, origin, true
	}
	return "", "", false
}

// urlOrigin is a URL's origin as browsers write it: scheme://host[:port], lowercased,
// without a default port.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "http" && p == "80") || (u.Scheme == "https" && p == "443") {
		host = strings.ToLower(u.Hostname())
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// newRelyingParty is the WebAuthn relying party rpID, accepting ceremonies from origin
// only, wanting discoverable credentials with user verification and no attestation.
func newRelyingParty(rpID, origin string) (*webauthn.WebAuthn, error) {
	return webauthn.New(&webauthn.Config{
		RPID:          rpID,
		RPDisplayName: env("WEBAUTHN_RP_NAME", "tarmac"),
		RPOrigins:     []string{origin},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
		AttestationPreference: protocol.PreferNoAttestation,
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyLifetime, TimeoutUVD: ceremonyLifetime},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyLifetime, TimeoutUVD: ceremonyLifetime},
		},
	})
}

// relyingParty is the relying party for request r (webauthnRP), made once per host.
func (s *server) relyingParty(r *http.Request) (*webauthn.WebAuthn, error) {
	rpID, origin, ok := webauthnRP(s.dashboardURL, r)
	if !ok {
		return nil, badRequestf("passkeys work at %s", s.dashboardURL)
	}
	if rp, ok := s.relyingParties.Load(rpID + " " + origin); ok {
		return rp.(*webauthn.WebAuthn), nil
	}
	rp, err := newRelyingParty(rpID, origin)
	if err != nil {
		return nil, err
	}
	s.relyingParties.Store(rpID+" "+origin, rp)
	return rp, nil
}

// passkeyUser is an account as WebAuthn sees it: its user handle is its ID, and its
// credentials are its passkeys for the relying party at hand.
type passkeyUser struct {
	user  User
	creds []webauthn.Credential
}

// WebAuthnID is the user handle: the account's ID.
func (u passkeyUser) WebAuthnID() []byte { return []byte(u.user.ID) }

// WebAuthnName is the account's email.
func (u passkeyUser) WebAuthnName() string { return u.user.Email }

// WebAuthnDisplayName is the account's name, or its email.
func (u passkeyUser) WebAuthnDisplayName() string {
	if u.user.Name != "" {
		return u.user.Name
	}
	return u.user.Email
}

// WebAuthnCredentials are the account's passkeys for the relying party.
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

// beginPasskeyRegistration starts making a passkey for u at rp: a discoverable one,
// with user verification, and not one of the passkeys u has there already.
func beginPasskeyRegistration(rp *webauthn.WebAuthn, u passkeyUser) (*protocol.CredentialCreation, *webauthn.SessionData, error) {
	return rp.BeginRegistration(u, webauthn.WithExclusions(webauthn.Credentials(u.creds).CredentialDescriptors()))
}

// finishPasskeyRegistration checks the browser's answer (body, as JSON) to a
// registration ceremony begun with data, and returns the new passkey.
func finishPasskeyRegistration(rp *webauthn.WebAuthn, u passkeyUser, data webauthn.SessionData, body []byte) (*webauthn.Credential, error) {
	parsed, err := protocol.ParseCredentialCreationResponseBytes(body)
	if err != nil {
		return nil, errPasskeyFailed
	}
	cred, err := rp.CreateCredential(u, data, parsed)
	if err != nil {
		return nil, errPasskeyFailed
	}
	return cred, nil
}

// beginPasskeyLogin starts a sign-in with any passkey for rp (a discoverable one),
// with user verification required.
func beginPasskeyLogin(rp *webauthn.WebAuthn) (*protocol.CredentialAssertion, *webauthn.SessionData, error) {
	return rp.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
}

// finishPasskeyLogin checks the browser's answer (body, as JSON) to a sign-in begun with
// data, finding the passkey's account with lookup, and returns the account and the
// passkey as it is now (its counter moved on). A passkey whose counter went backwards
// is refused with errPasskeyCloned, still returning both so the caller can record it.
func finishPasskeyLogin(rp *webauthn.WebAuthn, data webauthn.SessionData, body []byte, lookup func(rawID, userHandle []byte) (passkeyUser, error)) (passkeyUser, *webauthn.Credential, error) {
	parsed, err := protocol.ParseCredentialRequestResponseBytes(body)
	if err != nil {
		return passkeyUser{}, nil, errPasskeyFailed
	}
	var found passkeyUser
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		u, err := lookup(rawID, userHandle)
		found = u
		return u, err
	}
	_, cred, err := rp.ValidatePasskeyLogin(handler, data, parsed)
	if err != nil {
		return found, nil, errPasskeyFailed
	}
	if cred.Authenticator.CloneWarning {
		return found, cred, errPasskeyCloned
	}
	return found, cred, nil
}

// ceremony is a passkey ceremony between its two requests: what it's for, whose it is
// (a registration's account), the relying party it was begun for, its WebAuthn state
// and when it expires.
type ceremony struct {
	purpose string
	userID  string
	rpID    string
	data    webauthn.SessionData
	expires time.Time
}

// fits says whether c may finish as a ceremony for purpose, user userID ("" for a
// sign-in) and relying party rpID at now: it's for all three and hasn't expired.
func (c ceremony) fits(purpose, userID, rpID string, now time.Time) bool {
	return c.purpose == purpose && c.userID == userID && c.rpID == rpID && now.Before(c.expires)
}

// perClientCap is how many of something one client at ip may hold at once, given what
// one client that can be told apart may: ten times that for the shared address of
// clients that can't (sharedAddress).
func perClientCap(ip string, one int) int {
	if sharedAddress(ip) {
		return 10 * one
	}
	return one
}

// putCeremony stores c, begun by the client at ip, until it expires, and returns its ID
// (a secret only its browser gets; its hash is stored). It refuses with
// errCeremoniesFull when that client has its share in progress (perClientCap).
func (s *server) putCeremony(ctx context.Context, c ceremony, ip string) (string, error) {
	data, err := json.Marshal(c.data)
	if err != nil {
		return "", err
	}
	id, hash := newSecret("cer_")
	client := clientKey(ip)
	tag, err := s.db.Exec(ctx, `INSERT INTO passkey_ceremonies (id_hash, purpose, user_id, rp_id, data, client, expires_at)
		SELECT $1, $2, $3, $4, $5, $6, $7
		WHERE (SELECT count(*) FROM passkey_ceremonies WHERE client = $6 AND expires_at > now()) < $8`,
		hash, c.purpose, c.userID, c.rpID, data, client, time.Now().Add(ceremonyLifetime), perClientCap(ip, maxCeremoniesPerClient))
	if err == nil && tag.RowsAffected() == 0 {
		return "", errCeremoniesFull
	}
	return id, err
}

// takeCeremony returns the ceremony with this ID, once, if it fits purpose, user userID
// ("" for a sign-in) and relying party rpID; otherwise errCeremonyGone. It's gone after
// either way.
func (s *server) takeCeremony(ctx context.Context, id, purpose, userID, rpID string) (webauthn.SessionData, error) {
	var c ceremony
	var data []byte
	err := s.db.QueryRow(ctx, `DELETE FROM passkey_ceremonies WHERE id_hash = $1 RETURNING purpose, user_id, rp_id, data, expires_at`,
		hashSecret(id)).Scan(&c.purpose, &c.userID, &c.rpID, &data, &c.expires)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !c.fits(purpose, userID, rpID, time.Now()) {
		return webauthn.SessionData{}, errCeremonyGone
	}
	if err != nil {
		return webauthn.SessionData{}, err
	}
	err = json.Unmarshal(data, &c.data)
	return c.data, err
}

// passkeyColumns are the columns a webauthn.Credential is read from (scanPasskey).
const passkeyColumns = `credential_id, public_key, sign_count, transports, aaguid, backup_eligible, backup_state, attestation_type`

// scanPasskey reads passkeyColumns into a credential.
func scanPasskey(row pgx.CollectableRow) (webauthn.Credential, error) {
	var c webauthn.Credential
	var count int64
	var transports []string
	err := row.Scan(&c.ID, &c.PublicKey, &count, &transports, &c.Authenticator.AAGUID, &c.Flags.BackupEligible, &c.Flags.BackupState, &c.AttestationType)
	c.Authenticator.SignCount = uint32(count)
	c.Flags.UserPresent, c.Flags.UserVerified = true, true
	for _, t := range transports {
		c.Transport = append(c.Transport, protocol.AuthenticatorTransport(t))
	}
	return c, err
}

// passkeysFor is u's passkeys for relying party rpID, as WebAuthn needs them.
func (s *server) passkeysFor(ctx context.Context, u User, rpID string) (passkeyUser, error) {
	rows, err := s.db.Query(ctx, `SELECT `+passkeyColumns+` FROM passkeys WHERE user_id = $1 AND rp_id = $2`, u.ID, rpID)
	if err != nil {
		return passkeyUser{}, err
	}
	creds, err := pgx.CollectRows(rows, scanPasskey)
	return passkeyUser{user: u, creds: creds}, err
}

// savePasskey stores a new passkey for u at relying party rpID, named name, if a factor
// may be added to u now (mayAddFactor: enrolling is the pending sign-in enrolling the
// account's first factor, or nil from the account page), and emails the owner.
func (s *server) savePasskey(ctx context.Context, u User, rpID, name string, c *webauthn.Credential, enrolling *pendingSignIn) error {
	transports := make([]string, 0, len(c.Transport))
	for _, t := range c.Transport {
		transports = append(transports, string(t))
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := mayAddFactor(ctx, tx, u, enrolling); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO passkeys (id, user_id, name, rp_id, credential_id, public_key, sign_count, transports, aaguid,
			backup_eligible, backup_state, attestation_type) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			"pk_"+newID(), u.ID, factorName(name, "Passkey"), rpID, c.ID, c.PublicKey, int64(c.Authenticator.SignCount), transports,
			c.Authenticator.AAGUID, c.Flags.BackupEligible, c.Flags.BackupState, c.AttestationType)
		return err
	})
	if uniqueViolation(err, "passkeys_credential_id_key") {
		return conflictf("that passkey is already registered")
	}
	if err == nil {
		s.notifyAccount(u, addedNotice(enrolling))
	}
	return err
}

// passkeyLookup finds the account a passkey for relying party rpID belongs to, by its
// credential ID, checking the user handle the browser sent is that account's.
func (s *server) passkeyLookup(ctx context.Context, rpID string) func(rawID, userHandle []byte) (passkeyUser, error) {
	return func(rawID, userHandle []byte) (passkeyUser, error) {
		var u User
		err := s.db.QueryRow(ctx, `SELECT `+userColumnsU+` FROM passkeys p JOIN users u ON u.id = p.user_id
			WHERE p.credential_id = $1 AND p.rp_id = $2`, rawID, rpID).Scan(scanUser(&u)...)
		if err != nil {
			return passkeyUser{}, notFound(err)
		}
		if string(userHandle) != u.ID {
			return passkeyUser{}, errors.New("the user handle isn't the passkey's account")
		}
		return s.passkeysFor(ctx, u, rpID)
	}
}

// recordPasskeyUse saves a passkey's counter and backup state after a sign-in.
func (s *server) recordPasskeyUse(ctx context.Context, c *webauthn.Credential) error {
	_, err := s.db.Exec(ctx, `UPDATE passkeys SET sign_count = $2, backup_state = $3, last_used_at = now() WHERE credential_id = $1`,
		c.ID, int64(c.Authenticator.SignCount), c.Flags.BackupState)
	return err
}
