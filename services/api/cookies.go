// The dashboard's browser cookies. They're host-only (no Domain) with Path=/, so they go
// only to the host that set them. On a request that came over HTTPS (directly or through
// the edge router) they're Secure and named with a __Host- prefix, which browsers only
// accept over HTTPS, host-only and for /: neither a cookie set over plain HTTP nor one a
// sibling subdomain sets for the parent domain can stand in for them. Apps are kept off
// the dashboard's registrable domain altogether (checkCookieIsolation).

package main

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// cookieName is the name a cookie with this base name has on r.
func cookieName(r *http.Request, name string) string {
	if secureRequest(r) {
		return "__Host-" + name
	}
	return name
}

// setCookie sets c on w for the whole host, named and marked Secure as r's scheme calls
// for.
func setCookie(w http.ResponseWriter, r *http.Request, c *http.Cookie) {
	c.Name = cookieName(r, c.Name)
	c.Path = "/"
	c.Secure = secureRequest(r)
	http.SetCookie(w, c)
}

// clearCookie removes the cookie with this base name.
func clearCookie(w http.ResponseWriter, r *http.Request, name string) {
	setCookie(w, r, &http.Cookie{Name: name, Value: "", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// requestCookie is the value of the cookie with this base name that r came with, under
// the name r's scheme calls for.
func requestCookie(r *http.Request, name string) (string, bool) {
	c, err := r.Cookie(cookieName(r, name))
	if err != nil {
		return "", false
	}
	return c.Value, true
}

// checkCookieIsolation refuses an APPS_DOMAIN whose apps would share a registrable
// domain (a public suffix plus one label) with one of the dashboard's hosts: an app
// there could set a cookie for that whole domain, which the dashboard would be sent.
// Names under a public suffix (localhost, for one) are each a site of their own.
func checkCookieIsolation(appsDomain string, dashboardHosts []string) error {
	apps := registrableDomain(strings.ToLower(strings.TrimSuffix(appsDomain, ".")))
	if apps == "" {
		return nil
	}
	for _, h := range dashboardHosts {
		if registrableDomain(h) == apps {
			return fmt.Errorf("apps under %s and the dashboard at %s share the domain %s, so apps could set cookies the dashboard gets; serve apps under a domain of their own",
				appsDomain, h, apps)
		}
	}
	return nil
}

// registrableDomain is host's public suffix plus one label, or "" for an IP address or
// a public suffix itself.
func registrableDomain(host string) string {
	if net.ParseIP(host) != nil {
		return ""
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return d
}

// dashboardHostList is every host the dashboard is served at: DASHBOARD_URL's and
// DASHBOARD_HOSTS.
func dashboardHostList() []string {
	hosts := []string{dashboardHost}
	for h := range dashboardHosts {
		hosts = append(hosts, h)
	}
	return hosts
}
