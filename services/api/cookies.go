// The dashboard's browser cookies. They're host-only (no Domain), so they go only to
// the host that set them. On a request that came over HTTPS (directly or through the
// edge router) they're Secure and named with a __Host- prefix (__Secure- below /), which
// browsers only accept over HTTPS: a cookie set over plain HTTP can't stand in for them.

package main

import "net/http"

// cookieName is the name a cookie with this base name and path has on r.
func cookieName(r *http.Request, name, path string) string {
	switch {
	case !secureRequest(r):
		return name
	case path == "/":
		return "__Host-" + name
	default:
		return "__Secure-" + name
	}
}

// setCookie sets c on w, named and marked Secure as r's scheme calls for.
func setCookie(w http.ResponseWriter, r *http.Request, c *http.Cookie) {
	c.Name = cookieName(r, c.Name, c.Path)
	c.Secure = secureRequest(r)
	http.SetCookie(w, c)
}

// clearCookie removes the cookie with this base name and path.
func clearCookie(w http.ResponseWriter, r *http.Request, name, path string) {
	setCookie(w, r, &http.Cookie{Name: name, Value: "", Path: path, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// requestCookie is the value of the cookie with this base name and path that r came
// with, under the name r's scheme calls for.
func requestCookie(r *http.Request, name, path string) (string, bool) {
	c, err := r.Cookie(cookieName(r, name, path))
	if err != nil {
		return "", false
	}
	return c.Value, true
}
