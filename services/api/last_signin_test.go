package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestLastSignIn checks only the sign-in page's methods are remembered and read back.
func TestLastSignIn(t *testing.T) {
	for _, m := range []string{viaPassword, viaPasskey, viaGitHub, "recovery", "<script>"} {
		w := httptest.NewRecorder()
		rememberSignIn(w, httptest.NewRequest("POST", "/login", nil), m)
		r := httptest.NewRequest("GET", "/login", nil)
		for _, c := range w.Result().Cookies() {
			r.AddCookie(c)
		}
		want := m
		if !signInMethods[m] {
			want = ""
		}
		if got := lastSignIn(r); got != want {
			t.Errorf("%s: read back %q, want %q", m, got, want)
		}
	}
	r := httptest.NewRequest("GET", "/login", nil)
	r.AddCookie(&http.Cookie{Name: lastSignInCookie, Value: "anything"})
	if got := lastSignIn(r); got != "" {
		t.Errorf("an unknown value read back as %q", got)
	}
}

// TestLastUsedPill checks the sign-in page marks the last used method's button, and only it.
func TestLastUsedPill(t *testing.T) {
	button := regexp.MustCompile(`(?s)<button[^>]*>([^<]*)<span class="last-used">Last used</span></button>`)
	for method, label := range map[string]string{viaPassword: "Sign in", viaPasskey: "Sign in with a passkey", viaGitHub: "Sign in with GitHub"} {
		w := httptest.NewRecorder()
		render(w, loginPage, map[string]any{"Title": "Sign in", "Next": "/", "Passkeys": true, "GitHub": true, "LastUsed": method})
		body := w.Body.String()
		if n := strings.Count(body, `class="last-used"`); n != 1 {
			t.Errorf("%s: %d pills", method, n)
		}
		if m := button.FindStringSubmatch(body); m == nil || strings.TrimSpace(m[1]) != label {
			t.Errorf("%s: pill on %v, want %q", method, m, label)
		}
	}
	w := httptest.NewRecorder()
	render(w, loginPage, map[string]any{"Title": "Sign in", "Next": "/", "Passkeys": true, "GitHub": true})
	if strings.Contains(w.Body.String(), `class="last-used"`) {
		t.Error("a browser that never signed in got a pill")
	}
}
