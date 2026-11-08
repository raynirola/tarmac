// Tests of passkeys.go: whole WebAuthn ceremonies against a software authenticator
// (registering, signing in, and what's refused: another origin or host, no user
// verification, a counter going backwards, a user handle that isn't the passkey's
// account), which hosts are relying parties, and the ceremony store.

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// The authenticator data flags a software authenticator sets.
const (
	flagUP = 0x01 // user present
	flagUV = 0x04 // user verified
	flagAT = 0x40 // attested credential data included
)

// softKey is a software passkey: a P-256 key for one relying party and account.
type softKey struct {
	id         []byte
	key        *ecdsa.PrivateKey
	rpID       string
	userHandle []byte
	counter    uint32
}

// newSoftKey makes a passkey for rpID and the account with this user handle.
func newSoftKey(t *testing.T, rpID string, userHandle []byte) *softKey {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	rand.Read(id)
	return &softKey{id: id, key: key, rpID: rpID, userHandle: userHandle}
}

// b64 is base64url without padding, as WebAuthn's JSON writes binary.
func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// authData is authenticator data for k's relying party with flags, k's counter and
// attested (credential data, or none).
func (k *softKey) authData(flags byte, attested []byte) []byte {
	h := sha256.Sum256([]byte(k.rpID))
	out := append(h[:], flags)
	out = binary.BigEndian.AppendUint32(out, k.counter)
	return append(out, attested...)
}

// coseKey is k's public key as a COSE EC2 key (ES256).
func (k *softKey) coseKey(t *testing.T) []byte {
	pub, err := k.key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	raw := pub.Bytes() // 0x04 || X || Y
	enc, _ := cbor.CTAP2EncOptions().EncMode()
	b, err := enc.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: raw[1:33], -3: raw[33:]})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// clientData is the client data JSON a browser at origin makes for a ceremony of typ.
func clientData(typ, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return b
}

// register answers a registration ceremony's challenge from origin, with flags (which
// get AT added), as the browser's JSON.
func (k *softKey) register(t *testing.T, challenge, origin string, flags byte) []byte {
	attested := make([]byte, 16) // a zero AAGUID
	attested = binary.BigEndian.AppendUint16(attested, uint16(len(k.id)))
	attested = append(append(attested, k.id...), k.coseKey(t)...)
	enc, _ := cbor.CTAP2EncOptions().EncMode()
	obj, err := enc.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": k.authData(flags|flagAT, attested)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"id": b64(k.id), "rawId": b64(k.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64(clientData("webauthn.create", challenge, origin)), "attestationObject": b64(obj),
			"transports": []string{"internal"}}})
	return b
}

// assert answers a sign-in ceremony's challenge from origin, with flags and k's next
// counter, as the browser's JSON.
func (k *softKey) assert(t *testing.T, challenge, origin string, flags byte) []byte {
	k.counter++
	data := k.authData(flags, nil)
	cd := clientData("webauthn.get", challenge, origin)
	sum := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, data...), sum[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, k.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"id": b64(k.id), "rawId": b64(k.id), "type": "public-key", "clientExtensionResults": map[string]any{},
		"response": map[string]any{"clientDataJSON": b64(cd), "authenticatorData": b64(data), "signature": b64(sig), "userHandle": b64(k.userHandle)}})
	return b
}

// testRP is the relying party for the dashboard at http://tarmac.localhost:8080.
func testRP(t *testing.T) *webauthn.WebAuthn {
	rp, err := newRelyingParty("tarmac.localhost", "http://tarmac.localhost:8080")
	if err != nil {
		t.Fatal(err)
	}
	return rp
}

// registerSoftKey runs a registration ceremony for u with k from origin and flags.
func registerSoftKey(t *testing.T, rp *webauthn.WebAuthn, u passkeyUser, k *softKey, origin string, flags byte) (*webauthn.Credential, error) {
	creation, data, err := beginPasskeyRegistration(rp, u)
	if err != nil {
		t.Fatal(err)
	}
	return finishPasskeyRegistration(rp, u, *data, k.register(t, creation.Response.Challenge.String(), origin, flags))
}

// TestPasskeyRegistration checks making a passkey: it's asked for as a discoverable
// credential with user verification, and only an answer from the dashboard's exact
// origin, for its host, with the user verified, makes one.
func TestPasskeyRegistration(t *testing.T) {
	rp := testRP(t)
	u := passkeyUser{user: User{ID: "usr_1", Email: "ann@example.com"}}
	creation, _, err := beginPasskeyRegistration(rp, u)
	if err != nil {
		t.Fatal(err)
	}
	sel := creation.Response.AuthenticatorSelection
	if sel.ResidentKey != protocol.ResidentKeyRequirementRequired || sel.UserVerification != protocol.VerificationRequired {
		t.Errorf("asks for %+v; want a discoverable credential with user verification", sel)
	}
	if creation.Response.RelyingParty.ID != "tarmac.localhost" || string(mustUserID(t, creation)) != "usr_1" {
		t.Errorf("relying party %q, user %v", creation.Response.RelyingParty.ID, creation.Response.User.ID)
	}

	k := newSoftKey(t, "tarmac.localhost", []byte("usr_1"))
	cred, err := registerSoftKey(t, rp, u, k, "http://tarmac.localhost:8080", flagUP|flagUV)
	if err != nil {
		t.Fatalf("registering: %v", err)
	}
	if string(cred.ID) != string(k.id) || len(cred.PublicKey) == 0 || cred.Transport[0] != "internal" {
		t.Errorf("credential %+v", cred)
	}

	for name, c := range map[string]struct {
		key    *softKey
		origin string
		flags  byte
	}{
		"another origin":         {k, "http://evil.localhost:8080", flagUP | flagUV},
		"another port":           {k, "http://tarmac.localhost:9090", flagUP | flagUV},
		"another relying party":  {newSoftKey(t, "evil.localhost", []byte("usr_1")), "http://tarmac.localhost:8080", flagUP | flagUV},
		"no user verification":   {k, "http://tarmac.localhost:8080", flagUP},
		"no user presence or UV": {k, "http://tarmac.localhost:8080", 0},
	} {
		if _, err := registerSoftKey(t, rp, u, c.key, c.origin, c.flags); err != errPasskeyFailed {
			t.Errorf("%s: %v, want errPasskeyFailed", name, err)
		}
	}
}

// mustUserID is the user handle a registration ceremony asks for.
func mustUserID(t *testing.T, c *protocol.CredentialCreation) []byte {
	id, ok := c.Response.User.ID.(protocol.URLEncodedBase64)
	if !ok {
		t.Fatalf("user ID is %T", c.Response.User.ID)
	}
	return id
}

// TestPasskeyLogin checks signing in with a passkey: a discoverable ceremony with user
// verification required that finds the account by the passkey; the counter moves on,
// and one going backwards (a copied passkey), another origin, no user verification, or
// a user handle that isn't the account's is refused.
func TestPasskeyLogin(t *testing.T) {
	rp := testRP(t)
	ann := User{ID: "usr_1", Email: "ann@example.com"}
	k := newSoftKey(t, "tarmac.localhost", []byte(ann.ID))
	cred, err := registerSoftKey(t, rp, passkeyUser{user: ann}, k, "http://tarmac.localhost:8080", flagUP|flagUV)
	if err != nil {
		t.Fatal(err)
	}
	stored := *cred
	lookup := func(rawID, handle []byte) (passkeyUser, error) {
		if string(rawID) != string(stored.ID) || string(handle) != ann.ID {
			return passkeyUser{}, errors.New("not the passkey's account")
		}
		return passkeyUser{user: ann, creds: []webauthn.Credential{stored}}, nil
	}
	login := func(k *softKey, origin string, flags byte) (passkeyUser, *webauthn.Credential, error) {
		assertion, data, err := beginPasskeyLogin(rp)
		if err != nil {
			t.Fatal(err)
		}
		if assertion.Response.UserVerification != protocol.VerificationRequired || len(assertion.Response.AllowedCredentials) != 0 {
			t.Errorf("sign-in options %+v; want any passkey, with user verification", assertion.Response)
		}
		return finishPasskeyLogin(rp, *data, k.assert(t, assertion.Response.Challenge.String(), origin, flags), lookup)
	}

	pu, got, err := login(k, "http://tarmac.localhost:8080", flagUP|flagUV)
	if err != nil || pu.user.ID != ann.ID || got.Authenticator.SignCount != 1 {
		t.Fatalf("signing in: %+v, %+v, %v", pu.user, got, err)
	}
	stored = *got

	if _, _, err := login(k, "http://evil.localhost:8080", flagUP|flagUV); err != errPasskeyFailed {
		t.Errorf("another origin: %v", err)
	}
	if _, _, err := login(k, "http://tarmac.localhost:8080", flagUP); err != errPasskeyFailed {
		t.Errorf("no user verification: %v", err)
	}
	impostor := *k
	impostor.userHandle = []byte("usr_2")
	if _, _, err := login(&impostor, "http://tarmac.localhost:8080", flagUP|flagUV); err != errPasskeyFailed {
		t.Errorf("another account's user handle: %v", err)
	}

	stored.Authenticator.SignCount = 50 // the original has been used far more than this copy
	pu, got, err = login(k, "http://tarmac.localhost:8080", flagUP|flagUV)
	if err != errPasskeyCloned || pu.user.ID != ann.ID || got == nil {
		t.Errorf("a counter going backwards: %v (user %q)", err, pu.user.ID)
	}
}

// TestWebAuthnRP checks which hosts are relying parties, and the origin each takes:
// DASHBOARD_URL's exactly, and DASHBOARD_HOSTS over HTTPS only.
func TestWebAuthnRP(t *testing.T) {
	prev := dashboardHosts
	dashboardHosts = map[string]bool{"tarmac.local": true}
	t.Cleanup(func() { dashboardHosts = prev })
	const dash = "http://tarmac.localhost:8080"
	for _, c := range []struct {
		url, rpID, origin string
		tls, ok           bool
	}{
		{"http://tarmac.localhost:8080/login", "tarmac.localhost", "http://tarmac.localhost:8080", false, true},
		{"http://TARMAC.localhost:8080/login", "tarmac.localhost", "http://tarmac.localhost:8080", false, true},
		{"http://tarmac.localhost:9999/login", "", "", false, false},
		{"https://tarmac.localhost:8080/login", "", "", true, false},
		{"https://tarmac.local/login", "tarmac.local", "https://tarmac.local", true, true},
		{"http://tarmac.local/login", "", "", false, false},
		{"http://localhost:8080/login", "", "", false, false},
		{"https://evil.example/login", "", "", true, false},
	} {
		r := httptest.NewRequest("GET", c.url, nil)
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		rpID, origin, ok := webauthnRP(dash, r)
		if ok != c.ok || ok && (rpID != c.rpID || origin != c.origin) {
			t.Errorf("%s: %q %q %v; want %q %q %v", c.url, rpID, origin, ok, c.rpID, c.origin, c.ok)
		}
	}
	if urlOrigin("https://Tarmac.Example:443/x") != "https://tarmac.example" || urlOrigin("http://h:8080") != "http://h:8080" {
		t.Error("urlOrigin")
	}
}

// TestCeremonyStore checks that a ceremony is finished once, only for its purpose,
// account and relying party, and not after it expires; and that it caps how many are
// in progress.
func TestCeremonyStore(t *testing.T) {
	var cs ceremonyStore
	now := time.Now()
	data := webauthn.SessionData{Challenge: "c"}
	id, err := cs.put(ceremony{purpose: ceremonyRegister, userID: "usr_1", rpID: "h", data: data}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.take(id, ceremonyLogin, "usr_1", "h", now); err != errCeremonyGone {
		t.Errorf("another purpose: %v", err)
	}
	id, _ = cs.put(ceremony{purpose: ceremonyRegister, userID: "usr_1", rpID: "h", data: data}, now)
	for name, c := range map[string][3]string{"another account": {ceremonyRegister, "usr_2", "h"}, "another host": {ceremonyRegister, "usr_1", "x"}} {
		if _, err := cs.take(id, c[0], c[1], c[2], now); err != errCeremonyGone {
			t.Errorf("%s: %v", name, err)
		}
		id, _ = cs.put(ceremony{purpose: ceremonyRegister, userID: "usr_1", rpID: "h", data: data}, now)
	}
	if got, err := cs.take(id, ceremonyRegister, "usr_1", "h", now); err != nil || got.Challenge != "c" {
		t.Errorf("take: %v, %v", got, err)
	}
	if _, err := cs.take(id, ceremonyRegister, "usr_1", "h", now); err != errCeremonyGone {
		t.Errorf("taken twice: %v", err)
	}
	id, _ = cs.put(ceremony{purpose: ceremonyLogin, rpID: "h", data: data}, now)
	if _, err := cs.take(id, ceremonyLogin, "", "h", now.Add(ceremonyLifetime+time.Second)); err != errCeremonyGone {
		t.Errorf("expired: %v", err)
	}
	for range maxCeremonies {
		cs.put(ceremony{purpose: ceremonyLogin}, now)
	}
	if _, err := cs.put(ceremony{purpose: ceremonyLogin}, now); err != errCeremoniesFull {
		t.Errorf("over the cap: %v", err)
	}
	if _, err := cs.put(ceremony{purpose: ceremonyLogin}, now.Add(ceremonyLifetime+time.Second)); err != nil {
		t.Errorf("expired ones should make room: %v", err)
	}
}
