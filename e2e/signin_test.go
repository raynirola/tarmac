//go:build e2e

// Signing the suite in through the API, as the CLI does, when E2E_EMAIL and
// E2E_PASSWORD are set: the password, then a code from the account's authenticator app,
// generated here from E2E_TOTP_SECRET. An account with no second factor yet (one this
// signs up on a fresh dev platform, say) enrolls an authenticator app through the API,
// after proving its address with the code emailed to it, or with its confirmation link
// if it isn't confirmed yet, both read from Mailpit (mailpit_test.go); the run logs the
// app's key, to set as E2E_TOTP_SECRET for the next run.

package e2e

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// totpCode is an authenticator app's code (RFC 6238: HMAC-SHA-1, six digits, 30-second
// steps) for the base32 key at t.
func totpCode(key string, t time.Time) (string, error) {
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.ReplaceAll(key, " ", "")))
	if err != nil {
		return "", fmt.Errorf("E2E_TOTP_SECRET isn't a base32 key: %w", err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(t.Unix()/30))
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000), nil
}

// The suite's sign-in, made once per run: a code works once, so every test shares it.
var (
	signInOnce  sync.Once
	signedIn    string
	signInError error
)

// signInToken is the API token of the suite's own sign-in (signIn), made on first use.
func signInToken(t *testing.T) string {
	signInOnce.Do(func() { signedIn, signInError = signIn(t) })
	if signInError != nil {
		t.Fatalf("signing in as %s: %v", os.Getenv("E2E_EMAIL"), signInError)
	}
	return signedIn
}

// signInAnswer is what the sign-in endpoints answer, all in one: a challenge (with
// whether the account must enroll first, and how it proves its address), or a token.
type signInAnswer struct {
	Error              string `json:"error"`
	Challenge          string `json:"challenge"`
	EnrollmentRequired bool   `json:"enrollment_required"`
	EmailCodeSent      bool   `json:"email_code_sent"`
	EmailUnconfirmed   bool   `json:"email_unconfirmed"`
	Token              string `json:"token"`
}

// post sends body as JSON to the API's path, without a token, and decodes the answer
// into out, returning the HTTP status.
func post(path string, body, out any) (int, error) {
	b, _ := json.Marshal(body)
	resp, err := http.Post(apiURL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(raw))
	}
	return resp.StatusCode, nil
}

// signIn signs in as E2E_EMAIL with E2E_PASSWORD (signing up if there's no such
// account), finishing with a code from E2E_TOTP_SECRET, or enrolling an authenticator
// app if the account has no second factor yet. It returns the API token.
func signIn(t *testing.T) (string, error) {
	creds := map[string]string{"email": os.Getenv("E2E_EMAIL"), "password": os.Getenv("E2E_PASSWORD")}
	var a signInAnswer
	started := time.Now().Add(-5 * time.Second) // Mailpit's clock may differ a little
	status, err := post("/v1/auth/login", creds, &a)
	if status == http.StatusUnauthorized {
		status, err = post("/v1/auth/signup", creds, &a)
	}
	if err != nil {
		return "", err
	}
	if a.Challenge == "" {
		return "", fmt.Errorf("sign-in refused (%d): %s", status, a.Error)
	}
	if a.EnrollmentRequired {
		if err := proveAddress(a, creds["email"], started); err != nil {
			return "", err
		}
		return enroll(t, a.Challenge)
	}
	key := os.Getenv("E2E_TOTP_SECRET")
	if key == "" {
		return "", fmt.Errorf("the account has two-factor authentication: set E2E_TOTP_SECRET to its authenticator key")
	}
	return withCode(key, func(code string) (int, signInAnswer, error) {
		var done signInAnswer
		status, err := post("/v1/auth/login/second-factor", map[string]string{"challenge": a.Challenge, "code": code, "token_name": "e2e"}, &done)
		return status, done, err
	})
}

// proveAddress proves that the account signing in with a, which has no second factor
// yet, has its address, email: with the confirmation link sent to it since since, if
// it isn't confirmed yet, or with the code emailed for this sign-in.
func proveAddress(a signInAnswer, email string, since time.Time) error {
	var ok map[string]any
	if a.EmailUnconfirmed {
		link, err := fromMail(email, verifyLinkPattern, since)
		if err == nil {
			_, err = post("/v1/auth/verify", map[string]string{"token": link, "challenge": a.Challenge}, &ok)
		}
		return err
	}
	if !a.EmailCodeSent {
		since = time.Now().Add(-5 * time.Second)
		if _, err := post("/v1/auth/login/enroll/email/send", map[string]string{"challenge": a.Challenge}, &ok); err != nil {
			return err
		}
	}
	code, err := fromMail(email, emailCodePattern, since)
	if err == nil {
		_, err = post("/v1/auth/login/enroll/email", map[string]string{"challenge": a.Challenge, "code": code}, &ok)
	}
	return err
}

// enroll sets up an authenticator app for the account signing in with challenge,
// logging its key for the next run, and returns the sign-in's token.
func enroll(t *testing.T, challenge string) (string, error) {
	var setup struct{ Device, Secret string }
	if _, err := post("/v1/auth/login/enroll", map[string]string{"challenge": challenge, "name": "e2e"}, &setup); err != nil {
		return "", err
	}
	if setup.Secret == "" {
		return "", fmt.Errorf("no authenticator key came back")
	}
	t.Logf("enrolled an authenticator app for %s; for later runs set E2E_TOTP_SECRET=%s", os.Getenv("E2E_EMAIL"), setup.Secret)
	return withCode(setup.Secret, func(code string) (int, signInAnswer, error) {
		var done signInAnswer
		status, err := post("/v1/auth/login/enroll/confirm", map[string]string{"challenge": challenge, "device": setup.Device,
			"code": code, "token_name": "e2e"}, &done)
		return status, done, err
	})
}

// withCode finishes a sign-in with the current code for key, trying once more with the
// next step's code if this step's was refused (a run just before this one used it).
func withCode(key string, finish func(code string) (int, signInAnswer, error)) (string, error) {
	code, err := totpCode(key, time.Now())
	if err != nil {
		return "", err
	}
	status, done, err := finish(code)
	if status == http.StatusUnauthorized {
		time.Sleep(time.Duration(30-time.Now().Unix()%30+1) * time.Second)
		code, _ = totpCode(key, time.Now())
		status, done, err = finish(code)
	}
	if err != nil || done.Token == "" {
		return "", fmt.Errorf("finishing the sign-in (%d): %v %s", status, err, done.Error)
	}
	return done.Token, nil
}
