// Tests for the network policy's reachability probe (egress_probe.go), without Docker.

package main

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestProbeFoundIn reads the node's addresses and gateways from a policy script's
// output, keeping only addresses.
func TestProbeFoundIn(t *testing.T) {
	f := probeFoundIn("locals: 192.168.5.15 2001:db8:5::15 bogus;rm\ngateways: 192.168.5.2 fe80::1\nin place: denied 9 destinations\n")
	if !slices.Equal(f.locals, []string{"192.168.5.15", "2001:db8:5::15"}) || !slices.Equal(f.gateways, []string{"192.168.5.2", "fe80::1"}) {
		t.Errorf("found %+v", f)
	}
	if f := probeFoundIn("ok"); len(f.locals)+len(f.gateways) != 0 {
		t.Errorf("found %+v in nothing", f)
	}
}

// TestProbeTargets samples what the policy denies: the node's addresses and the
// container's gateway on the listener's port and SSH's, the gateways (not link-local
// ones), the relays and metadata.
func TestProbeTargets(t *testing.T) {
	found := probeFound{locals: []string{"192.168.5.15", "2001:db8:5::15"}, gateways: []string{"192.168.5.2", "fe80::1", "2001:db8:5::1"}}
	got := probeTargets("192.168.64.2", found, []string{"192.168.64.1:18333", "", "not an address"}, 40000)
	for _, want := range []string{"192.168.5.15:40000", "192.168.5.15:22", "[2001:db8:5::15]:40000", "192.168.64.2:40000",
		probeGateway + ":40000", probeGateway + ":22", "192.168.5.2:5432", "192.168.5.2:22", "[2001:db8:5::1]:443",
		"192.168.64.1:18333", "169.254.169.254:80"} {
		if !slices.Contains(got, want) {
			t.Errorf("targets %v lack %s", got, want)
		}
	}
	for _, t2 := range got {
		if strings.Contains(t2, "fe80") || strings.Contains(t2, "not") {
			t.Errorf("target %s", t2)
		}
	}
	if probeAllowed() != "1.1.1.1:443" {
		t.Errorf("default allowed destination: %s", probeAllowed())
	}
	for in, want := range map[string]string{"off": "", "example.com:443": "", "[2606:4700::1111]:443": "[2606:4700::1111]:443"} {
		t.Setenv("TARMAC_NETWORK_PROBE_ALLOWED", in)
		if got := probeAllowed(); got != want {
			t.Errorf("TARMAC_NETWORK_PROBE_ALLOWED=%s: %q, want %q", in, got, want)
		}
	}
}

// TestProbeScript runs the probe container's script with a socat that connects only to
// what's listed, reporting what opened, the gateway's targets on the container's own
// gateway, and the allowed destination.
func TestProbeScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	fake := `ip() { echo "default via 172.31.0.1 dev eth0"; }
socat() { case "$3" in TCP:172.31.0.1:40000,*|TCP:1.1.1.1:443,*) return 0;; esac; return 1; }
`
	cmd := exec.Command(sh, "-c", fake+probeScript, "sh", "192.168.5.15:22", probeGateway+":40000", "169.254.169.254:80")
	cmd.Env = append(cmd.Environ(), "ALLOWED=1.1.1.1:443")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r := parseProbe(string(out))
	if !r.done || !r.allowed || !slices.Equal(r.reached, []string{"172.31.0.1:40000"}) {
		t.Errorf("result %+v from %q", r, out)
	}
	if r := parseProbe("reached 1.2.3.4:22\n"); r.done {
		t.Error("a probe cut short counted as done")
	}
	for name, script := range map[string]string{"probe": probeScript, "listen": probeListenScript} {
		if out, err := exec.Command(sh, "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s script isn't valid sh: %v: %s", name, err, out)
		}
	}
}

// fakeProbeDocker answers the probe's docker commands: probe containers on each
// network print what reach says they reached.
type fakeProbeDocker struct {
	calls [][]string
	reach map[string]string // network → probeScript output
}

func (f *fakeProbeDocker) run(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, args)
	if args[0] == "run" && slices.Contains(args, probeScript) {
		network := args[slices.Index(args, "--network")+1]
		if !slices.Contains(args, "--cap-drop") || slices.Contains(args, "--privileged") {
			return "", fmt.Errorf("a privileged probe")
		}
		return f.reach[network], nil
	}
	return "", nil
}

// ran says whether a command starting with prefix ran.
func (f *fakeProbeDocker) ran(prefix ...string) bool {
	return slices.ContainsFunc(f.calls, func(c []string) bool { return len(c) >= len(prefix) && slices.Equal(c[:len(prefix)], prefix) })
}

// TestProbeReachability fails a node where a container reached a denied destination
// from either network, or reached nothing at all while the node itself reaches the
// internet, and passes one where only the internet was reached (or the node has none);
// whatever it made goes.
func TestProbeReachability(t *testing.T) {
	saved, savedDocker := fleet, probeDocker
	defer func() { fleet, probeDocker = saved, savedDocker }()
	fleet = testFleet()
	n := fleet.nodes["node-1"]
	found := probeFound{locals: []string{"192.168.64.2"}, gateways: []string{"192.168.64.1"}}
	ok := "allowed 1.1.1.1:443\nprobed\n"
	for _, c := range []struct {
		name  string
		reach map[string]string
		want  string
	}{
		{"the policy holds", map[string]string{"bridge": ok, "*": ok}, ""},
		{"a denied destination from the new network", map[string]string{"bridge": ok, "*": "reached 192.168.64.1:22\n" + ok}, "a container reached 192.168.64.1:22 (from a new network)"},
		{"the node from the default bridge", map[string]string{"bridge": "reached 172.17.0.1:22\n" + ok, "*": ok}, "172.17.0.1:22 (from Docker's default bridge)"},
		{"nothing reached, though the node reaches the internet", map[string]string{"bridge": "probed\n", "*": "probed\n", "host": ok}, "couldn't reach 1.1.1.1:443 though the node can"},
		{"nothing reached, and the node has no internet", map[string]string{"bridge": "probed\n", "*": "probed\n", "host": "probed\n"}, ""},
		{"a probe cut short", map[string]string{"bridge": "", "*": ok}, "didn't finish"},
	} {
		f := &fakeProbeDocker{reach: map[string]string{}}
		probeDocker = func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "network" && args[1] == "create" {
				network := args[len(args)-1]
				f.reach[network] = c.reach["*"]
			}
			for k, v := range c.reach {
				if k != "*" {
					f.reach[k] = v
				}
			}
			return f.run(ctx, args...)
		}
		err := probeReachability(context.Background(), n, found)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if !f.ran("network", "create", "--label", probeLabel) || !f.ran("network", "rm") || !f.ran("rm", "-f") || !f.ran("network", "prune", "-f") {
			t.Errorf("%s: the probe's network and listener weren't made and removed: %v", c.name, f.calls)
		}
		listener := slices.IndexFunc(f.calls, func(c []string) bool { return slices.Contains(c, probeListenScript) })
		if listener < 0 || !slices.Contains(f.calls[listener], "host") {
			t.Errorf("%s: no listener on the node's own addresses", c.name)
		}
	}
}
