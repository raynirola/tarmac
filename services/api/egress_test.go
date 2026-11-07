// Tests for the nodes' network policy (egress.go) and the storage relay that's its one
// opening (storage_relay.go).

package main

import (
	"fmt"
	"maps"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testFleet is a fleet like deploy/nodes.example.json's: the local node and a remote
// cluster behind the tunnel's relays.
func testFleet() *nodeFleet {
	f := &nodeFleet{nodes: map[string]*node{localNode: {ID: localNode, Cluster: localNode}},
		clusters: map[string]*cluster{localNode: {ID: localNode}, "mini": {ID: "mini", S3Endpoint: "http://192.168.64.1:18333"}}}
	f.cfg.Relay.Listen, f.cfg.Relay.Registry, f.cfg.Socks = "192.168.64.1:18333", "192.168.64.1:15050", "127.0.0.1:1081"
	for id, addr := range map[string]string{"node-1": "192.168.64.2", "node-2": "192.168.64.3"} {
		f.nodes[id] = &node{ID: id, Cluster: "mini", Address: addr}
	}
	return f
}

// TestEgressPolicyDenies keeps containers from metadata, every node and the relays,
// and lets builders reach the mirrors only on the local node.
func TestEgressPolicyDenies(t *testing.T) {
	t.Setenv("TARMAC_EGRESS_DENY", "10.9.0.0/16, not-an-address, 1.2.3.4;reboot")
	f := testFleet()
	remote := f.egressPolicyFor(f.nodes["node-1"])
	for _, want := range []string{"169.254.0.0/16", "192.168.64.1", "192.168.64.2", "192.168.64.3", "10.9.0.0/16"} {
		if !slices.Contains(remote.Deny, want) {
			t.Errorf("deny list %v lacks %s", remote.Deny, want)
		}
	}
	for _, bad := range []string{"not-an-address", "1.2.3.4;reboot", "127.0.0.1", ""} {
		if slices.Contains(remote.Deny, bad) {
			t.Errorf("deny list %v has %q", remote.Deny, bad)
		}
	}
	if len(remote.MirrorPorts) != 0 {
		t.Errorf("a remote node opened the mirrors' ports: %v", remote.MirrorPorts)
	}
	if local := f.egressPolicyFor(f.nodes[localNode]); !slices.Equal(local.MirrorPorts, []int{5051, 5052}) {
		t.Errorf("local mirror ports = %v, want 5051 and 5052", local.MirrorPorts)
	}
	if remote.StoragePort != storageRelayPort {
		t.Errorf("storage port = %d, want %d", remote.StoragePort, storageRelayPort)
	}
}

// TestEgressScript checks the rules the script installs: replies pass, container traffic
// is checked, published ports and the node itself are refused, and the openings are
// only the ones meant.
func TestEgressScript(t *testing.T) {
	p := egressPolicy{Deny: []string{"169.254.0.0/16", "192.168.64.1"}, MirrorPorts: []int{5051}, StoragePort: storageRelayPort}
	s := p.script()
	for _, want := range []string{
		`deny="169.254.0.0/16 192.168.64.1"`,
		"-A TARMAC-FORWARD-CTR -m conntrack --ctdir REPLY -j RETURN",
		"-A TARMAC-INPUT-CTR -m conntrack --ctdir REPLY -j RETURN",
		"-A TARMAC-FORWARD-CTR -o br-+ -j RETURN",
		"-A TARMAC-FORWARD -i docker0 -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD -i br-+ -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD -i docker_gwbridge -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD-CTR -i docker0 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 5051 -j RETURN",
		"-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT",
		`for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`,
		"-A TARMAC-INPUT-CTR -i br-tm-storage -p tcp --dport 18333 -j RETURN",
		"-A TARMAC-INPUT-CTR -i docker0 -p tcp --dport 5051 -j RETURN",
		"-A TARMAC-INPUT-CTR -j REJECT",
		"iptables-restore -w --noflush",
		`iptables -w -C INPUT -j TARMAC-INPUT 2>/dev/null || iptables -w -I INPUT 1 -j TARMAC-INPUT`,
		`iptables -w -C DOCKER-USER -j TARMAC-FORWARD 2>/dev/null || iptables -w -I DOCKER-USER 1 -j TARMAC-FORWARD`,
		// Saved, with a boot-time unit Docker needs, and stale connections dropped.
		"> " + policyRules,
		policyUnitFile,
		"RequiredBy=docker.service",
		"Before=network-pre.target docker.service containerd.service",
		"systemctl enable --quiet " + policyUnit + ".service",
		"rc-update add " + policyUnit + " boot",
		`conntrack -D -s "$1" --mask-src "$2" -d "$3" --mask-dst "$4"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	// Nothing lets an established connection a container started through unchecked.
	if strings.Contains(s, "ESTABLISHED") {
		t.Error("the script lets established connections through before checking them")
	}
	// Traffic to other containers is left to Docker after published ports are refused,
	// and before the deny list is.
	if i := strings.Index(s, "-o br-+ -j RETURN"); i < strings.Index(s, "--ctstate DNAT -j REJECT") || i > strings.Index(s, "for d in $deny") {
		t.Error("traffic between containers is let through in the wrong place")
	}
	// The mirrors' exception comes before published ports are refused, and DNS before
	// the node's own networks are.
	if strings.Index(s, "--ctorigdstport 5051") > strings.Index(s, "--ctstate DNAT -j REJECT") {
		t.Error("the mirrors' exception comes after published ports are refused")
	}
	if strings.Index(s, "--dport 53 -j RETURN") > strings.Index(s, "for d in $deny") {
		t.Error("DNS is allowed after the node's networks are refused")
	}
	if strings.Contains(egressPolicy{}.script(), "--dport 5051") {
		t.Error("a policy without mirrors opened their port")
	}
	if sh, err := exec.LookPath("sh"); err == nil {
		for name, script := range map[string]string{"apply": s, "verify": verifyScript, "boot": policyBootScript, "openrc": policyOpenRC} {
			if out, err := exec.Command(sh, "-n", "-c", script).CombinedOutput(); err != nil {
				t.Errorf("%s script isn't valid sh: %v: %s", name, err, out)
			}
		}
	}
}

// packet is a packet as the policy's rules see it.
type packet struct {
	in, out, dst, proto string
	dport               int
	dir                 string   // conntrack direction: ORIGINAL or REPLY
	states              []string // conntrack states: NEW, ESTABLISHED, DNAT...
}

// policyRulesFor runs p's rules commands in sh, with the node's networks, gateways and
// resolvers as given, and returns the rules they print.
func policyRulesFor(t *testing.T, p egressPolicy, nets, gws, dns string) []string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "deny=%q; nets=%q; gws=%q; dns=%q\n", strings.Join(p.Deny, " "), nets, gws, dns)
	p.rules(func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) })
	out, err := exec.Command(sh, "-c", b.String()).CombinedOutput()
	if err != nil {
		t.Fatalf("rules: %v: %s", err, out)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// verdict walks chain for pkt as iptables would, for the matches the policy uses:
// "REJECT", or "" if it falls through (Docker's own rules then decide).
func verdict(t *testing.T, rules []string, chain string, pkt packet) string {
	t.Helper()
	for _, r := range rules {
		f := strings.Fields(r)
		if len(f) < 2 || f[0] != "-A" || f[1] != chain {
			continue
		}
		target, match := "", true
		for i := 2; i+1 < len(f); i += 2 {
			k, v := f[i], f[i+1]
			switch k {
			case "-m":
			case "-j":
				target = v
			case "-i":
				match = match && ifaceMatch(v, pkt.in)
			case "-o":
				match = match && ifaceMatch(v, pkt.out)
			case "-d":
				match = match && cidrContains(v, pkt.dst)
			case "-p":
				match = match && v == pkt.proto
			case "--dport", "--ctorigdstport":
				match = match && v == strconv.Itoa(pkt.dport)
			case "--ctdir":
				match = match && v == pkt.dir
			case "--ctstate":
				any := false
				for _, s := range strings.Split(v, ",") {
					any = any || slices.Contains(pkt.states, s)
				}
				match = match && any
			default:
				t.Fatalf("rule %q: unknown match %s", r, k)
			}
		}
		if !match {
			continue
		}
		switch target {
		case "RETURN":
			return ""
		case "REJECT":
			return "REJECT"
		default:
			if v := verdict(t, rules, target, pkt); v != "" {
				return v
			}
		}
	}
	return ""
}

// ifaceMatch matches an interface against iptables' name, where a trailing + is a prefix.
func ifaceMatch(pattern, iface string) bool {
	if p, ok := strings.CutSuffix(pattern, "+"); ok {
		return strings.HasPrefix(iface, p)
	}
	return pattern == iface
}

// cidrContains says addr is in cidr (or is that address).
func cidrContains(cidr, addr string) bool {
	if !strings.Contains(cidr, "/") {
		cidr += "/32"
	}
	_, n, err := net.ParseCIDR(cidr)
	return err == nil && n.Contains(net.ParseIP(addr))
}

// TestEgressRules walks packets through the rules: what containers start to denied
// places is refused even once established, while replies to connections made to them,
// DNS, the internet and traffic inside their own networks pass.
func TestEgressRules(t *testing.T) {
	p := egressPolicy{Deny: []string{"169.254.0.0/16", "172.18.0.0/16", "192.168.64.1"}, MirrorPorts: []int{5051}, StoragePort: storageRelayPort}
	rules := policyRulesFor(t, p, "192.168.5.0/24", "192.168.5.2", "192.168.5.3")
	est, nw := []string{"ESTABLISHED"}, []string{"NEW"}
	for _, c := range []struct {
		name, chain string
		pkt         packet
		want        string
	}{
		{"an established connection to the relay host", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "tcp", dport: 15050, dir: "ORIGINAL", states: est}, "REJECT"},
		{"a new one to metadata", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "169.254.169.254", proto: "tcp", dport: 80, dir: "ORIGINAL", states: nw}, "REJECT"},
		{"the host gateway", "TARMAC-FORWARD", packet{in: "docker0", out: "eth0", dst: "192.168.5.2", proto: "tcp", dport: 5432, dir: "ORIGINAL", states: est}, "REJECT"},
		{"another tenant's published port", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-b2", dst: "172.19.0.4", proto: "tcp", dport: 3000, dir: "ORIGINAL", states: []string{"ESTABLISHED", "DNAT"}}, "REJECT"},
		{"a reply to the edge through the SSH host", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "tcp", dport: 40000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, ""},
		{"DNS on the node's network", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.5.3", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, ""},
		{"the internet", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "1.1.1.1", proto: "tcp", dport: 443, dir: "ORIGINAL", states: est}, ""},
		{"inside a network overlapping a deny entry", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-a1", dst: "172.18.0.5", proto: "tcp", dport: 5432, dir: "ORIGINAL", states: est}, ""},
		{"a builder to the mirror", "TARMAC-FORWARD", packet{in: "docker0", out: "docker0", dst: "172.17.0.9", proto: "tcp", dport: 5051, dir: "ORIGINAL", states: []string{"NEW", "DNAT"}}, ""},
		{"not from a container", "TARMAC-FORWARD", packet{in: "eth0", out: "br-a1", dst: "192.168.64.1", proto: "tcp", dport: 80, dir: "ORIGINAL", states: nw}, ""},
		{"an established connection to the node's API", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 8080, dir: "ORIGINAL", states: est}, "REJECT"},
		{"a reply to the node's health check", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 51000, dir: "REPLY", states: est}, ""},
		{"the storage relay from the storage network", "TARMAC-INPUT", packet{in: storageBridge, dst: "172.30.0.1", proto: "tcp", dport: storageRelayPort, dir: "ORIGINAL", states: nw}, ""},
		{"the storage relay from elsewhere", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: storageRelayPort, dir: "ORIGINAL", states: nw}, "REJECT"},
		{"the node's DNS", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, ""},
	} {
		if got := verdict(t, rules, c.chain, c.pkt); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestPolicyCIDR turns addresses and CIDRs into conntrack's address and mask.
func TestPolicyCIDR(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for in, want := range map[string]string{"10.9.0.0/16": "10.9.0.0 255.255.0.0", "1.2.3.4": "1.2.3.4 255.255.255.255",
		"192.168.64.0/20": "192.168.64.0 255.255.240.0", "0.0.0.0/0": "0.0.0.0 0.0.0.0"} {
		out, err := exec.Command(sh, "-c", policyCIDR+`; cidr "$1"`, "sh", in).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("cidr %s = %q (%v), want %q", in, got, err, want)
		}
	}
}

// TestVerifyScript checks what the check looks for.
func TestVerifyScript(t *testing.T) {
	for _, want := range []string{"-C INPUT -j TARMAC-INPUT", "-C DOCKER-USER -j TARMAC-FORWARD", "-C FORWARD -j DOCKER-USER",
		"grep -c '^-A TARMAC-' " + policyRules, "is-enabled --quiet " + policyUnit, "exit 5"} {
		if !strings.Contains(verifyScript, want) {
			t.Errorf("verify script lacks %q", want)
		}
	}
	if !strings.Contains(policyBootScript, "iptables-restore -w --noflush < "+policyRules) || !strings.Contains(policyBootScript, policyJumps) {
		t.Error("the boot script doesn't restore the saved rules and their jumps")
	}
}

// TestHelperImage uses TARMAC_HELPER_IMAGE only when it's pinned by digest.
func TestHelperImage(t *testing.T) {
	pinned := "alpine/socat:1.8.0.1@sha256:" + strings.Repeat("ab", 32)
	for in, want := range map[string]string{"": registryRelayImage, "alpine/socat:latest": registryRelayImage,
		pinned: pinned, "alpine/socat@sha256:short": registryRelayImage, pinned + " ; rm -rf /": registryRelayImage} {
		t.Setenv("TARMAC_HELPER_IMAGE", in)
		if got := helperImage(); got != want {
			t.Errorf("TARMAC_HELPER_IMAGE=%q: %q, want %q", in, got, want)
		}
	}
}

// TestPolicyChecksFor shows each node's policy to operators only.
func TestPolicyChecksFor(t *testing.T) {
	checks := func() map[string]string {
		return map[string]string{"postgres": "ok", "network policy local": "ok", "network policy node-1": "not in place: missing: the INPUT jump"}
	}
	op := checks()
	policyChecksFor(op, true)
	if len(op) != 3 {
		t.Errorf("operator checks = %v", op)
	}
	anon := checks()
	policyChecksFor(anon, false)
	if want := map[string]string{"postgres": "ok", "network policy": "not ok"}; !maps.Equal(anon, want) {
		t.Errorf("anonymous checks = %v, want %v", anon, want)
	}
	ok := map[string]string{"network policy local": "ok"}
	if policyChecksFor(ok, false); ok["network policy"] != "ok" || len(ok) != 1 {
		t.Errorf("all ok = %v", ok)
	}
}

// TestNodeLocks gives each node its own lock.
func TestNodeLocks(t *testing.T) {
	var l nodeLocks
	a := l.of("a")
	a.Lock()
	defer a.Unlock()
	if !l.of("b").TryLock() {
		t.Error("node b waited on node a")
	}
	if l.of("a").TryLock() {
		t.Error("node a's lock was taken twice")
	}
}

// TestPolicyStatus reports a node's policy to operators.
func TestPolicyStatus(t *testing.T) {
	p := &networkPolicies{state: map[string]policyState{}, kicks: make(chan string, 1)}
	if got := p.status("n"); got != "not in place yet" {
		t.Errorf("before any attempt: %q", got)
	}
	p.record("n", errTest("iptables-restore isn't installed"))
	if got := p.status("n"); got != "not in place: iptables-restore isn't installed" {
		t.Errorf("after a failure: %q", got)
	}
	p.record("n", nil)
	if got := p.status("n"); got != "ok" {
		t.Errorf("after it's applied: %q", got)
	}
	p.state["n"] = policyState{At: time.Now().Add(-networkPolicyStale - time.Minute)}
	if got := p.status("n"); !strings.HasPrefix(got, "not checked for") {
		t.Errorf("not seen in place for a while: %q", got)
	}
	t.Setenv("TARMAC_NETWORK_POLICY", "off")
	if got := p.status("n"); !strings.HasPrefix(got, "off") {
		t.Errorf("turned off: %q", got)
	}
	p.kick("a")
	p.kick("b") // full: dropped, not blocking
	if id := <-p.kicks; id != "a" {
		t.Errorf("kicked %q, want a", id)
	}
}

// errTest is an error with a fixed message.
type errTest string

// Error is the message.
func (e errTest) Error() string { return string(e) }

// TestStorageUpstream is where each node's relay forwards: a remote cluster's endpoint,
// else the local store.
func TestStorageUpstream(t *testing.T) {
	saved := fleet
	defer func() { fleet = saved }()
	fleet = testFleet()
	if got := storageUpstream(fleet.nodes["node-1"]); got != "192.168.64.1:18333" {
		t.Errorf("remote upstream = %q", got)
	}
	if got := storageUpstream(fleet.nodes[localNode]); got != "127.0.0.1:8333" {
		t.Errorf("local upstream = %q", got)
	}
	for in, want := range map[string]string{"http://s3.internal": "s3.internal:80", "https://s3.internal": "s3.internal:443", "nope": ""} {
		if got := endpointHostPort(in); got != want {
			t.Errorf("endpointHostPort(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestGatewayOf finds the storage network's gateway, from its subnet if it isn't listed.
func TestGatewayOf(t *testing.T) {
	if gw, err := gatewayOf([]ipamConfig{{Subnet: "172.20.0.0/16", Gateway: "172.20.0.1"}}); err != nil || gw != "172.20.0.1" {
		t.Errorf("listed gateway: %q, %v", gw, err)
	}
	if gw, err := gatewayOf([]ipamConfig{{Subnet: "fd00::/64"}, {Subnet: "172.21.0.0/16"}}); err != nil || gw != "172.21.0.1" {
		t.Errorf("from the subnet: %q, %v", gw, err)
	}
	if _, err := gatewayOf(nil); err == nil {
		t.Error("no configs gave a gateway")
	}
}

// TestStorageAccessSpec puts an archiving database on the storage network too, naming
// the relay, without touching its own network or the caller's hosts.
func TestStorageAccessSpec(t *testing.T) {
	hosts := []string{"db.internal:10.0.0.9"}
	spec := InstanceSpec{Name: "db", Image: "postgres", Network: "tarmac-env", Aliases: []string{"db"}, ExtraHosts: hosts}
	withStorageAccess(&spec, "tarmac-storage:172.20.0.1")
	if len(hosts) != 1 {
		t.Error("withStorageAccess changed the caller's hosts")
	}
	c, err := spec.create()
	if err != nil {
		t.Fatal(err)
	}
	if c.HostConfig.NetworkMode != "tarmac-env" {
		t.Errorf("network mode = %q", c.HostConfig.NetworkMode)
	}
	eps := c.NetworkingConfig.EndpointsConfig
	if len(eps) != 2 || !slices.Equal(eps["tarmac-env"].Aliases, []string{"db"}) || len(eps[storageNetwork].Aliases) != 0 {
		t.Errorf("endpoints = %+v", eps)
	}
	if !slices.Contains(c.HostConfig.ExtraHosts, "tarmac-storage:172.20.0.1") || c.Labels["tarmac.storage"] != "1" {
		t.Errorf("hosts %v, labels %v", c.HostConfig.ExtraHosts, c.Labels)
	}
	args := strings.Join(spec.args(), " ")
	if !strings.Contains(args, "--network tarmac-env") || !strings.Contains(args, "--network "+storageNetwork) {
		t.Errorf("docker run args: %s", args)
	}
	if storageEndpoint != "http://tarmac-storage:18333" {
		t.Errorf("storage endpoint = %s", storageEndpoint)
	}
}

// TestPushedDigest pins a transfer to the digest the push stored.
func TestPushedDigest(t *testing.T) {
	ref := "127.0.0.1:5050/tarmac/svc_a:dep_b"
	digests := `["127.0.0.1:5050/tarmac/svc_other@sha256:aaa","127.0.0.1:5050/tarmac/svc_a@sha256:bbb"]`
	if got := pushedDigest(digests, ref); got != "127.0.0.1:5050/tarmac/svc_a@sha256:bbb" {
		t.Errorf("pushedDigest = %q", got)
	}
	if got := pushedDigest(`[]`, ref); got != "" {
		t.Errorf("no digests gave %q", got)
	}
	if got := pushedDigest(`not json`, ref); got != "" {
		t.Errorf("bad output gave %q", got)
	}
}
