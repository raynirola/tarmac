// Bonjour names for the local network. When the dashboard's LAN hosts (DASHBOARD_HOSTS,
// e.g. tarmac.local) or the apps domain (APPS_DOMAIN, e.g. tarmac.local, so apps are at
// <label>.tarmac.local) are .local names, the edge announces every one it serves through
// the machine's own Bonjour service (macOS dns-sd), pointing at this machine's address on
// the network: phones and other computers there can then open them. mDNS has no
// wildcards, so each app's name is announced as its route appears, and withdrawn when it
// goes; everything is announced again when the machine's address changes.

package main

import (
	"context"
	"log/slog"
	"net"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// announceEvery is how often the announced names are brought up to date.
const announceEvery = 5 * time.Second

// announcer keeps one Bonjour announcement per .local name the edge serves.
type announcer struct {
	names    func() []string                                // the names to announce now
	address  func() string                                  // this machine's address on the network, "" if none
	announce func(host, ip string) (stop func(), err error) // starts announcing host at ip
	mu       sync.Mutex
	ip       string
	running  map[string]func()
}

// newAnnouncer announces the .local names among the dashboard's hosts and the apps' routes
// through dns-sd, or returns nil when there are none to announce or no dns-sd here.
func newAnnouncer(t *routeTable, dashHosts map[string]bool) *announcer {
	if !anyLocal(t.suffix, dashHosts) {
		return nil
	}
	if _, err := exec.LookPath("dns-sd"); err != nil {
		slog.Warn("not announcing .local names: dns-sd isn't here (macOS only)")
		return nil
	}
	return &announcer{names: func() []string { return localNames(t, dashHosts) }, address: networkAddress,
		announce: dnsSD, running: map[string]func(){}}
}

// anyLocal reports whether the apps domain (suffix, "." + APPS_DOMAIN) or a dashboard host
// is a .local name.
func anyLocal(suffix string, dashHosts map[string]bool) bool {
	if strings.HasSuffix(suffix, ".local") {
		return true
	}
	for h := range dashHosts {
		if strings.HasSuffix(h, ".local") {
			return true
		}
	}
	return false
}

// localNames is every .local name the edge serves: the dashboard's hosts, each route's
// generated name (its label under the apps domain) and custom domains, sorted.
func localNames(t *routeTable, dashHosts map[string]bool) []string {
	set := map[string]bool{}
	for h := range dashHosts {
		set[h] = true
	}
	t.mu.RLock()
	for key := range t.routes {
		if !strings.Contains(key, ".") {
			key += t.suffix // a generated domain's label
		}
		set[key] = true
	}
	t.mu.RUnlock()
	var out []string
	for h := range set {
		if strings.HasSuffix(h, ".local") {
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out
}

// run keeps the announcements up to date until ctx ends, then withdraws them all.
func (a *announcer) run(ctx context.Context) {
	tick := time.NewTicker(announceEvery)
	defer tick.Stop()
	for {
		a.sync()
		select {
		case <-ctx.Done():
			a.stopAll()
			return
		case <-tick.C:
		}
	}
}

// sync announces the names not announced yet and withdraws those no longer served; when
// the machine's address changed, it announces them all again at the new one.
func (a *announcer) sync() {
	a.mu.Lock()
	defer a.mu.Unlock()
	ip := a.address()
	if ip != a.ip {
		a.stopAllLocked()
		if ip == "" {
			slog.Warn("not on a network: .local names aren't announced until it is")
		} else {
			slog.Info("announcing .local names", "address", ip)
		}
		a.ip = ip
	}
	if ip == "" {
		return
	}
	want := a.names()
	for host, stop := range a.running {
		if !slices.Contains(want, host) {
			stop()
			delete(a.running, host)
		}
	}
	for _, host := range want {
		if _, ok := a.running[host]; ok {
			continue
		}
		stop, err := a.announce(host, ip)
		if err != nil {
			slog.Warn("announcing a .local name", "host", host, "err", err)
			continue
		}
		a.running[host] = stop
	}
}

// stopAll withdraws every announcement.
func (a *announcer) stopAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopAllLocked()
}

// stopAllLocked is stopAll with a.mu held.
func (a *announcer) stopAllLocked() {
	for host, stop := range a.running {
		stop()
		delete(a.running, host)
	}
}

// dnsSD announces host at ip through the Bonjour service, as an HTTPS service of that
// name, until stop is called.
func dnsSD(host, ip string) (func(), error) {
	cmd := exec.Command("dns-sd", "-P", host, "_https._tcp", "local", "443", host, ip, "path=/")
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() { cmd.Process.Kill(); cmd.Wait() }, nil
}

// networkAddress is this machine's IPv4 address on its default route, or "" when it isn't
// on a network. Nothing is sent: a UDP "connection" only picks the source address.
func networkAddress() string {
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer c.Close()
	ip := c.LocalAddr().(*net.UDPAddr).IP
	if ip.IsLoopback() {
		return ""
	}
	return ip.String()
}
