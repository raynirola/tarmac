// The sign-in page marks the way this browser last signed in ("Last used" on the
// password, passkey or GitHub button). It's a cookie the browser keeps across sign-outs,
// holding only the method's name: nothing about the account.

package main

import (
	"net/http"
	"time"
)

// lastSignInCookie names the cookie holding how this browser last signed in.
const lastSignInCookie = "tarmac_last_signin"

// The ways the sign-in page can mark as last used.
var signInMethods = map[string]bool{viaPassword: true, viaGitHub: true, viaPasskey: true}

// viaPasskey is a sign-in with a passkey, which is both factors at once.
const viaPasskey = "passkey"

// rememberSignIn notes on w that this browser just signed in by method, when it's one the
// sign-in page shows.
func rememberSignIn(w http.ResponseWriter, r *http.Request, method string) {
	if !signInMethods[method] {
		return
	}
	setCookie(w, r, &http.Cookie{Name: lastSignInCookie, Value: method, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: int((365 * 24 * time.Hour).Seconds())})
}

// lastSignIn is how the browser r came from last signed in, or "" if it hasn't (or the
// cookie holds anything else).
func lastSignIn(r *http.Request) string {
	if v, ok := requestCookie(r, lastSignInCookie); ok && signInMethods[v] {
		return v
	}
	return ""
}
