package main

import (
	"slices"
	"testing"
)

// TestLocalNames checks the announced names: the dashboard's .local hosts, each route's
// generated name under a .local apps domain and its .local custom domains, nothing else.
func TestLocalNames(t *testing.T) {
	rt := &routeTable{routes: map[string]*liveRoute{"web-shop": {}, "api-shop": {}, "shop.tarmac.local": {}, "shop.example.com": {}}, suffix: ".tarmac.local"}
	got := localNames(rt, map[string]bool{"tarmac.local": true, "tarmac.localhost": true})
	want := []string{"api-shop.tarmac.local", "shop.tarmac.local", "tarmac.local", "web-shop.tarmac.local"}
	if !slices.Equal(got, want) {
		t.Errorf("names %v, want %v", got, want)
	}
	if anyLocal(".localhost", map[string]bool{"tarmac.localhost": true}) {
		t.Error("nothing .local, yet something to announce")
	}
}

// TestAnnouncerSync checks names are announced once, withdrawn when no longer served,
// and all announced again when the machine's address changes.
func TestAnnouncerSync(t *testing.T) {
	names, ip := []string{"a.tarmac.local", "tarmac.local"}, "192.168.1.5"
	live := map[string]string{} // host → ip it's announced at
	starts := 0
	a := &announcer{names: func() []string { return names }, address: func() string { return ip }, running: map[string]func(){},
		announce: func(host, at string) (func(), error) {
			starts++
			live[host] = at
			return func() { delete(live, host) }, nil
		}}
	a.sync()
	a.sync()
	if starts != 2 || len(live) != 2 {
		t.Fatalf("after two syncs: %d starts, live %v; want each name announced once", starts, live)
	}
	names = []string{"tarmac.local", "b.tarmac.local"}
	a.sync()
	if _, ok := live["a.tarmac.local"]; ok || live["b.tarmac.local"] != ip {
		t.Errorf("after a route change: live %v", live)
	}
	ip = "192.168.1.9"
	a.sync()
	for h, at := range live {
		if at != ip {
			t.Errorf("%s still announced at %s after the address changed", h, at)
		}
	}
	ip = ""
	a.sync()
	if len(live) != 0 {
		t.Errorf("off the network, still announcing %v", live)
	}
}
