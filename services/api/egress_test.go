// Tests for the nodes' network policy (egress.go) and the storage relay that's its one
// opening (storage_relay.go).

package main

import (
	"fmt"
	"maps"
	"net"
	"os"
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
	t.Setenv("TARMAC_EGRESS_DENY", "10.9.0.0/16, not-an-address, 1.2.3.4;reboot, 2001:DB8:64::/48, fd12:3456::1, ::1, ::, ::ffff:10.1.2.3")
	f := testFleet()
	remote := f.egressPolicyFor(f.nodes["node-1"])
	for _, want := range []string{"169.254.0.0/16", "192.168.64.1", "192.168.64.2", "192.168.64.3", "10.9.0.0/16",
		"fe80::/10", "fd00:ec2::254", "2001:db8:64::/48", "fd12:3456::1", "10.1.2.3"} {
		if !slices.Contains(remote.Deny, want) {
			t.Errorf("deny list %v lacks %s", remote.Deny, want)
		}
	}
	for _, bad := range []string{"not-an-address", "1.2.3.4;reboot", "127.0.0.1", "", "::1", "::", "2001:DB8:64::/48"} {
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
		"-A TARMAC-FORWARD-CTR -m conntrack --ctdir REPLY -m connmark --mark " + policyConnMark + " -j RETURN",
		"-A TARMAC-INPUT-CTR -m conntrack --ctdir REPLY -m connmark --mark " + policyConnMark + " -j RETURN",
		"-A TARMAC-MARK-EXT -p tcp --syn -j CONNMARK --set-xmark " + policyConnMark,
		"-A TARMAC-MARK-NAT -p udp -m conntrack --ctstate DNAT -j CONNMARK --set-xmark " + policyConnMark,
		`iptables -w -t mangle -C POSTROUTING -j TARMAC-MARK-NAT 2>/dev/null || iptables -w -t mangle -I POSTROUTING 1 -j TARMAC-MARK-NAT`,
		// IPv6: the same chains, jumps and anti-spoofing with ip6tables, neighbor
		// discovery to the node, and the rules kept where they're in effect.
		`deny6=""`,
		"ip6tables-restore -w --noflush",
		`ip6tables -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || ip6tables -w -t raw -I PREROUTING 1 -j TARMAC-SPOOF`,
		`ip6tables -w -C DOCKER-USER -j TARMAC-FORWARD 2>/dev/null || ip6tables -w -I DOCKER-USER 1 -j TARMAC-FORWARD`,
		`ip6tables -w -t mangle -C POSTROUTING -j TARMAC-MARK-NAT 2>/dev/null || ip6tables -w -t mangle -I POSTROUTING 1 -j TARMAC-MARK-NAT`,
		"-A TARMAC-INPUT-CTR -p ipv6-icmp -m icmp6 --icmpv6-type 135 -j RETURN",
		"-A TARMAC-INPUT-CTR -d fe80::/10 -j REJECT",
		"-A TARMAC-FORWARD-CTR -p ipv6-icmp -m conntrack --ctstate RELATED -j RETURN",
		`for d in $deny6 $nets6 $gws6; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`,
		`for d in $dns6; do echo "-A TARMAC-FORWARD-CTR -d $d -p udp --dport 53 -j RETURN"`,
		"> " + policyRules6,
		`conntrack -D -f ipv6 -s "$1" --mask-src "$2" -d "$3" --mask-dst "$4" -q "$l"`,
		// No ip6tables on a node with IPv6: the IPv4 policy, and a failure saying so.
		`|| { echo "applied for IPv4, but ` + policyNo6 + `: $no6" >&2; exit 6; }`,
		`no6="$t isn't installed"; have6=0;`,
		"-A TARMAC-SPOOF -i br-+ -m rpfilter --invert -j DROP", // no forged sources
		"-A TARMAC-SPOOF -i docker0 -m rpfilter --invert -j DROP",
		`iptables -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || iptables -w -t raw -I PREROUTING 1 -j TARMAC-SPOOF`,
		`iptables -w -t mangle -C PREROUTING -j TARMAC-MARK 2>/dev/null || iptables -w -t mangle -I PREROUTING 1 -j TARMAC-MARK`,
		`iptables -w -t mangle -C OUTPUT -j TARMAC-MARK 2>/dev/null || iptables -w -t mangle -I OUTPUT 1 -j TARMAC-MARK`,
		"-A TARMAC-FORWARD-CTR -o br-+ -j RETURN",
		"-A TARMAC-FORWARD -i docker0 -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD -i br-+ -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD -i docker_gwbridge -j TARMAC-FORWARD-CTR",
		"-A TARMAC-FORWARD-CTR -i br-tm-builds -p tcp -m conntrack --ctstate DNAT --ctorigdstport 5051 -j RETURN",
		"-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT",
		`for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`,
		"-A TARMAC-INPUT-CTR -i br-tm-storage -p tcp --dport 18333 -j RETURN",
		"-A TARMAC-INPUT-CTR -i br-tm-builds -p tcp --dport 5051 -j RETURN",
		// The marking chains are made and jumped to before the rules are restored.
		"for c in TARMAC-MARK TARMAC-MARK-EXT TARMAC-MARK-NAT; do iptables -w -t mangle -N $c 2>/dev/null || true; done",
		// Docker's own unit, whatever it's called, requires the boot-time unit.
		`sed "s/docker\.service/$dunit/g" > ` + policyUnitFile + ".new",
		"systemctl reenable --quiet " + policyUnit + ".service",
		"echo 'rc_need=\"${rc_need:-} " + policyUnit + "\"' >> /etc/conf.d/docker",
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
		// Only connections through NAT (replies to one of the node's own addresses).
		`conntrack -D -s "$1" --mask-src "$2" -d "$3" --mask-dst "$4" -q "$l"`,
		"> " + policySum + ".new",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if !strings.Contains(egressPolicy{Deny: []string{"1.2.3.4", "fe80::/10", metadataIPv6}}.script(), `deny="1.2.3.4"`+"\n"+`deny6="fe80::/10 fd00:ec2::254"`) {
		t.Error("the deny list isn't split by family")
	}
	// The IPv6 policy is put in place only where the node has IPv6 and ip6tables.
	if i := strings.Index(s, `if [ "$have6" = 1 ]; then`); i < 0 || i > strings.Index(s, "ip6tables-restore -w --noflush") {
		t.Error("ip6tables-restore runs on a node without IPv6 or ip6tables")
	}
	if strings.Contains(s, "-D FORWARD") || strings.Contains(s, "conntrack -U") {
		t.Error("the script still carries an earlier version's clean-up")
	}
	// Nothing lets an established connection a container started through unchecked,
	// nor a reply on a connection whatever began it.
	if strings.Contains(s, "ESTABLISHED") {
		t.Error("the script lets established connections through before checking them")
	}
	if strings.Contains(s, "--ctdir REPLY -j RETURN") {
		t.Error("the script lets replies through on any connection")
	}
	// The digest is saved last, once the policy is saved with its boot-time unit, and
	// it's what the check is given.
	if strings.Index(s, policySum) < strings.Index(s, "rc-update add") {
		t.Error("the digest is saved before the boot-time unit is in place")
	}
	if !strings.Contains(s, p.digest()) || !strings.Contains(p.verifyScript(), `= "`+p.digest()+`" ]`) {
		t.Error("the check isn't given the digest the script saves")
	}
	if other := (egressPolicy{Deny: []string{"169.254.0.0/16"}}); other.digest() == p.digest() {
		t.Error("two policies have the same digest")
	}
	// Traffic to other containers is left to Docker after published ports are refused,
	// and before the deny list is, but not traffic out through the host's own bridges.
	denyAll := `for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d`
	if i := strings.Index(s, "-o br-+ -j RETURN"); i < strings.Index(s, "--ctstate DNAT -j REJECT") || i > strings.Index(s, denyAll) ||
		i < strings.Index(s, `-o $u -d $d -j REJECT`) {
		t.Error("traffic between containers is let through in the wrong place")
	}
	// The marking chains are jumped to before the rules are restored.
	if strings.Index(s, "-I PREROUTING 1 -j TARMAC-MARK") > strings.Index(s, "iptables-restore -w --noflush") {
		t.Error("connections can begin unmarked while the rules are restored")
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
		for name, script := range map[string]string{"apply": s, "verify": p.verifyScript(), "boot": policyBootScript, "openrc": policyOpenRC} {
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
	icmpType            int      // an ICMPv6 packet's type
	dir                 string   // conntrack direction: ORIGINAL or REPLY
	states              []string // conntrack states: NEW, ESTABLISHED, DNAT...
	syn                 bool     // a TCP SYN
	spoofed             bool     // its source isn't routed back through the interface it came in on
	marked              bool     // its connection has policyConnMark
}

// marked says whether TARMAC-MARK marks a connection whose first packet is began
// (in is "" for one the node itself began, in OUTPUT).
//
// Its NAT is known only once nat has seen it: TARMAC-MARK (PREROUTING or OUTPUT) sees
// it NEW, TARMAC-MARK-NAT (POSTROUTING) NEW and, if began's states have it, DNAT.
func marked(t *testing.T, rules []string, began packet) bool {
	t.Helper()
	nat := slices.Contains(began.states, "DNAT")
	began.states = []string{"NEW"}
	if verdict(t, rules, "TARMAC-SPOOF", &began) == "DROP" { // raw, before conntrack: no entry at all
		return false
	}
	verdict(t, rules, "TARMAC-MARK", &began)
	if nat {
		began.states = append(began.states, "DNAT")
	}
	verdict(t, rules, "TARMAC-MARK-NAT", &began)
	return began.marked
}

// policyRulesFor runs p's rules commands in sh, with the node's networks, gateways and
// resolvers as given, on a node whose uplink is a bridge of its own (br-lan), and
// returns the rules they print.
func policyRulesFor(t *testing.T, p egressPolicy, nets, gws, dns string) []string {
	t.Helper()
	return familyRulesFor(t, p, ipv4, nets, gws, dns)
}

// familyRulesFor is policyRulesFor for family f, whose deny list is p's entries of
// that family.
func familyRulesFor(t *testing.T, p egressPolicy, f family, nets, gws, dns string) []string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	deny4, deny6 := splitFamilies(p.Deny)
	deny := deny4
	if f.v6 {
		deny = deny6
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s=%q; %s=%q; %s=%q; %s=%q; uplinks=br-lan\n", f.deny[1:], strings.Join(deny, " "), f.nets[1:], nets, f.gws[1:], gws, f.dns[1:], dns)
	p.rules(func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }, f)
	out, err := exec.Command(sh, "-c", b.String()).CombinedOutput()
	if err != nil {
		t.Fatalf("rules: %v: %s", err, out)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// verdict walks chain for pkt as iptables would, for the matches the policy uses:
// "REJECT", or "" if it falls through (Docker's own rules then decide). CONNMARK marks
// pkt's connection.
func verdict(t *testing.T, rules []string, chain string, pkt *packet) string {
	t.Helper()
	for _, r := range rules {
		f := strings.Fields(r)
		if len(f) < 2 || f[0] != "-A" || f[1] != chain {
			continue
		}
		target, match := "", true
		for i := 2; i < len(f); i++ {
			neg := f[i] == "!"
			if neg {
				i++
			}
			k, v := f[i], ""
			if k != "--syn" && k != "--invert" && i+1 < len(f) { // flags without a value
				i++
				v = f[i]
			}
			var m bool
			switch k {
			case "-m", "--set-xmark":
				continue
			case "-j":
				target = v
				continue
			case "-i":
				m = ifaceMatch(v, pkt.in)
			case "-o":
				m = ifaceMatch(v, pkt.out)
			case "-d":
				m = cidrContains(v, pkt.dst)
			case "-p":
				m = v == pkt.proto
			case "--syn":
				m = pkt.proto == "tcp" && pkt.syn
			case "--invert": // -m rpfilter --invert: the reverse-path check fails
				m = pkt.spoofed
			case "--dport", "--ctorigdstport":
				m = v == strconv.Itoa(pkt.dport)
			case "--icmpv6-type":
				m = pkt.proto == "ipv6-icmp" && v == strconv.Itoa(pkt.icmpType)
			case "--ctdir":
				m = v == pkt.dir
			case "--mark":
				m = v == policyConnMark && pkt.marked
			case "--ctstate":
				for _, s := range strings.Split(v, ",") {
					m = m || slices.Contains(pkt.states, s)
				}
			default:
				t.Fatalf("rule %q: unknown match %s", r, k)
			}
			match = match && m != neg
		}
		if !match {
			continue
		}
		switch target {
		case "RETURN":
			return ""
		case "REJECT", "DROP":
			return target
		case "CONNMARK":
			pkt.marked = true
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
	if !strings.Contains(cidr, "/") && strings.Contains(cidr, ":") {
		cidr += "/128"
	} else if !strings.Contains(cidr, "/") {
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
	// How a connection began, if not by a container on the packet's interface: the node
	// itself (in OUTPUT) or the outside, with a handshake or picked up mid-stream.
	node, nodePicked := &packet{proto: "tcp", syn: true}, &packet{proto: "tcp"}
	outside, outsidePicked := &packet{in: "eth0", proto: "tcp", syn: true}, &packet{in: "eth0", proto: "tcp"}
	for _, c := range []struct {
		name, chain string
		pkt         packet
		want        string
		began       *packet
	}{
		// Replies on connections the node's side picked up mid-stream, once their entry
		// went (the container's own in-window RST, say): the container turned a
		// connection it opened before the rules into one the node seems to have begun.
		{"a reply on a connection to the node's sshd, picked up", "TARMAC-INPUT", packet{in: "br-a1", dst: "192.168.5.15", proto: "tcp", dport: 51000, dir: "REPLY", states: est}, "REJECT", nodePicked},
		{"a reply on one to the bridge's gateway, picked up", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 51000, dir: "REPLY", states: est}, "REJECT", nodePicked},
		{"a reply on one to the relay host, picked up", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "tcp", dport: 15050, dir: "REPLY", states: est}, "REJECT", outsidePicked},
		// A sibling container forges the first packet "from" the node's address on the
		// shared bridge, to plant a marked entry the victim's replies would ride.
		{"a reply on a connection forged from another host's address", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "udp", dport: 51000, dir: "REPLY", states: est}, "REJECT", &packet{in: "br-a1", proto: "udp", spoofed: true}},
		{"a reply on a connection forged from the node's address", "TARMAC-INPUT", packet{in: "br-a1", dst: "192.168.5.15", proto: "tcp", dport: 51000, dir: "REPLY", states: est}, "REJECT", &packet{in: "br-a1", proto: "tcp", spoofed: true}},
		// UDP: replies pass only on exchanges with a published port (conntrack's DNAT),
		// whoever began them; on nothing else the node or the outside begins.
		{"a reply to the node's own UDP datagram", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "udp", dport: 41000, dir: "REPLY", states: est}, "REJECT", &packet{proto: "udp"}},
		{"a reply to the node's UDP to its own published port", "TARMAC-INPUT", packet{in: "br-a1", dst: "192.168.5.15", proto: "udp", dport: 41000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", &packet{proto: "udp", states: []string{"DNAT"}}},
		{"a published UDP port's reply to the edge through the host gateway", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.5.2", proto: "udp", dport: 41000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", &packet{in: "eth0", proto: "udp", states: []string{"DNAT"}}},
		{"a reply to UDP from the host gateway, not to a published port", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.5.2", proto: "udp", dport: 41000, dir: "REPLY", states: est}, "REJECT", &packet{in: "eth0", proto: "udp"}},
		{"a reply to UDP from the node's network on the uplink bridge", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-lan", dst: "192.168.5.20", proto: "udp", dport: 41000, dir: "REPLY", states: est}, "REJECT", &packet{in: "br-lan", proto: "udp"}},
		{"a published UDP port's reply on the uplink bridge", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-lan", dst: "192.168.5.20", proto: "udp", dport: 41000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", &packet{in: "br-lan", proto: "udp", states: []string{"DNAT"}}},
		{"a reply to the node's ping", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "icmp", dir: "REPLY", states: est}, "", &packet{proto: "icmp"}},
		{"a reply on another protocol the node began", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "sctp", dport: 41000, dir: "REPLY", states: est}, "REJECT", &packet{proto: "sctp"}},
		// A container's own DNS: its queries are checked, the answers come from outside.
		{"a resolver's answer to a container", "TARMAC-FORWARD", packet{in: "eth0", out: "br-a1", dst: "172.18.0.5", proto: "udp", dport: 41000, dir: "REPLY", states: est}, "", nil},
		{"a container's UDP to the relay host", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "udp", dport: 53000, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"a mirror's reply to a builder", "TARMAC-FORWARD", packet{in: "br-m1", out: "br-tm-builds", dst: "172.29.0.2", proto: "tcp", dport: 41000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", &packet{in: "br-tm-builds", proto: "tcp", syn: true}},
		{"a container's own connection to the node, picked up", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 22, dir: "ORIGINAL", states: est}, "REJECT", &packet{in: "br-a1", proto: "tcp"}},
		{"an established connection to the relay host", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "tcp", dport: 15050, dir: "ORIGINAL", states: est}, "REJECT", nil},
		{"a new one to metadata", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "169.254.169.254", proto: "tcp", dport: 80, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"the host gateway", "TARMAC-FORWARD", packet{in: "docker0", out: "eth0", dst: "192.168.5.2", proto: "tcp", dport: 5432, dir: "ORIGINAL", states: est}, "REJECT", nil},
		{"another tenant's published port", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-b2", dst: "172.19.0.4", proto: "tcp", dport: 3000, dir: "ORIGINAL", states: []string{"ESTABLISHED", "DNAT"}}, "REJECT", nil},
		{"a reply to the edge through the SSH host", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.64.1", proto: "tcp", dport: 40000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", outside},
		{"DNS on the node's network", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "192.168.5.3", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, "", nil},
		{"the internet", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "1.1.1.1", proto: "tcp", dport: 443, dir: "ORIGINAL", states: est}, "", nil},
		{"inside a network overlapping a deny entry", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-a1", dst: "172.18.0.5", proto: "tcp", dport: 5432, dir: "ORIGINAL", states: est}, "", nil},
		{"a builder to the mirror", "TARMAC-FORWARD", packet{in: "br-tm-builds", out: "br-m1", dst: "172.20.0.9", proto: "tcp", dport: 5051, dir: "ORIGINAL", states: []string{"NEW", "DNAT"}}, "", nil},
		{"not from a container", "TARMAC-FORWARD", packet{in: "eth0", out: "br-a1", dst: "192.168.64.1", proto: "tcp", dport: 80, dir: "ORIGINAL", states: nw}, "", nil},
		{"an established connection to the node's API", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 8080, dir: "ORIGINAL", states: est}, "REJECT", nil},
		{"a reply to the node's health check", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 51000, dir: "REPLY", states: est}, "", node},
		{"the storage relay from the storage network", "TARMAC-INPUT", packet{in: storageBridge, dst: "172.30.0.1", proto: "tcp", dport: storageRelayPort, dir: "ORIGINAL", states: nw}, "", nil},
		{"the storage relay from elsewhere", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: storageRelayPort, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"the node's DNS", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, "", nil},
		// Only the builders' network reaches the mirrors.
		{"another container to the mirror", "TARMAC-FORWARD", packet{in: "docker0", out: "br-m1", dst: "172.20.0.9", proto: "tcp", dport: 5051, dir: "ORIGINAL", states: []string{"NEW", "DNAT"}}, "REJECT", nil},
		{"another container to the mirror on the node", "TARMAC-INPUT", packet{in: "br-a1", dst: "172.18.0.1", proto: "tcp", dport: 5051, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"a builder to the mirror on the node", "TARMAC-INPUT", packet{in: "br-tm-builds", dst: "172.29.0.1", proto: "tcp", dport: 5051, dir: "ORIGINAL", states: nw}, "", nil},
		// The node's own bridge to its network (br-lan) isn't a container network: what
		// containers send out through it is checked, the host's own traffic isn't.
		{"a container to the relay host beyond the uplink bridge", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-lan", dst: "192.168.64.1", proto: "tcp", dport: 15050, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"a container to the node's network beyond the uplink bridge", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-lan", dst: "192.168.5.20", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"a container to the internet through the uplink bridge", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-lan", dst: "1.1.1.1", proto: "tcp", dport: 443, dir: "ORIGINAL", states: nw}, "", nil},
		{"SSH to the node from its network on the uplink bridge", "TARMAC-INPUT", packet{in: "br-lan", dst: "192.168.5.15", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "", nil},
		{"the network's traffic routed through the node", "TARMAC-FORWARD", packet{in: "br-lan", out: "eth1", dst: "10.0.0.5", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "", nil},
	} {
		began := packet{in: c.pkt.in, proto: c.pkt.proto, syn: true}
		if c.began != nil {
			began = *c.began
		}
		c.pkt.marked = marked(t, rules, began)
		if got := verdict(t, rules, c.chain, &c.pkt); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// A container's packet forging one of the node's addresses is dropped outright.
	forged := packet{in: "br-a1", proto: "udp", spoofed: true, states: nw}
	if got := verdict(t, rules, "TARMAC-SPOOF", &forged); got != "DROP" || forged.marked {
		t.Errorf("a forged packet: %q (marked %v), want it dropped unmarked", got, forged.marked)
	}
	// The uplink bridge isn't reverse-path checked as a container network would be.
	lan := packet{in: "br-lan", proto: "udp", spoofed: true, states: nw}
	if got := verdict(t, rules, "TARMAC-SPOOF", &lan); got != "" {
		t.Errorf("a packet on the uplink bridge: %q, want it left alone", got)
	}
	// Only a connection's first packet marks it.
	late := packet{proto: "tcp", syn: true, states: est}
	if verdict(t, rules, "TARMAC-MARK", &late); late.marked {
		t.Error("an established connection was marked")
	}
	lateUDP := packet{proto: "udp", states: []string{"ESTABLISHED", "DNAT"}}
	if verdict(t, rules, "TARMAC-MARK-NAT", &lateUDP); lateUDP.marked {
		t.Error("an established UDP exchange was marked")
	}
}

// TestEgressRules6 walks IPv6 packets through the IPv6 rules: the node's own addresses,
// networks (a ULA one too) and gateways, link-local addresses beyond neighbor discovery,
// metadata and the deny list are refused; DNS, the internet, replies to connections made
// to containers and traffic inside their own networks pass.
func TestEgressRules6(t *testing.T) {
	p := egressPolicy{Deny: []string{"169.254.0.0/16", "2001:db8:64::1", "fe80::/10", metadataIPv6}, MirrorPorts: []int{5051}, StoragePort: storageRelayPort}
	rules := familyRulesFor(t, p, ipv6, "2001:db8:5::/64 fd12:3456:789a::/64", "2001:db8:5::1", "2001:db8:5::53")
	if slices.ContainsFunc(rules, func(r string) bool { return strings.Contains(r, "169.254.") || strings.Contains(r, "-p icmp ") }) {
		t.Errorf("IPv4 in the IPv6 rules: %v", rules)
	}
	est, nw := []string{"ESTABLISHED"}, []string{"NEW"}
	icmp := func(dst string, typ int) packet {
		return packet{in: "br-a1", dst: dst, proto: "ipv6-icmp", icmpType: typ, dir: "ORIGINAL", states: []string{"INVALID"}}
	}
	for _, c := range []struct {
		name, chain string
		pkt         packet
		want        string
		began       *packet
	}{
		{"the node's global address", "TARMAC-INPUT", packet{in: "br-a1", dst: "2001:db8:5::15", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"the node's link-local address", "TARMAC-INPUT", packet{in: "br-a1", dst: "fe80::1", proto: "tcp", dport: 8080, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"DNS to the node's link-local address", "TARMAC-INPUT", packet{in: "br-a1", dst: "fe80::1", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"DNS to the node", "TARMAC-INPUT", packet{in: "br-a1", dst: "fd00:1::1", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, "", nil},
		{"a neighbor solicitation to the node", "TARMAC-INPUT", icmp("ff02::1:ff00:1", 135), "", nil},
		{"a neighbor advertisement to the node", "TARMAC-INPUT", icmp("fe80::1", 136), "", nil},
		{"a router solicitation", "TARMAC-INPUT", icmp("ff02::2", 133), "", nil},
		{"a router advertisement from a container", "TARMAC-INPUT", icmp("ff02::1", 134), "REJECT", nil},
		{"a ping to the node's link-local address", "TARMAC-INPUT", icmp("fe80::1", 128), "REJECT", nil},
		{"an ICMPv6 error about a connection", "TARMAC-INPUT", packet{in: "br-a1", dst: "fd00:1::1", proto: "ipv6-icmp", icmpType: 1, dir: "ORIGINAL", states: []string{"RELATED"}}, "", nil},
		{"cloud metadata", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: metadataIPv6, proto: "tcp", dport: 80, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"another host on the node's network", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2001:db8:5::20", proto: "tcp", dport: 22, dir: "ORIGINAL", states: est}, "REJECT", nil},
		{"the node's ULA network", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth1", dst: "fd12:3456:789a::9", proto: "tcp", dport: 5432, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"the node's gateway", "TARMAC-FORWARD", packet{in: "docker0", out: "eth0", dst: "2001:db8:5::1", proto: "tcp", dport: 80, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"a deny list entry", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2001:db8:64::1", proto: "tcp", dport: 15050, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"a link-local address beyond the node", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "fe80::2", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"another tenant's published port", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-b2", dst: "fd00:2::4", proto: "tcp", dport: 3000, dir: "ORIGINAL", states: []string{"NEW", "DNAT"}}, "REJECT", nil},
		{"the internet", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2606:4700:4700::1111", proto: "tcp", dport: 443, dir: "ORIGINAL", states: nw}, "", nil},
		{"DNS on the node's network", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2001:db8:5::53", proto: "udp", dport: 53, dir: "ORIGINAL", states: nw}, "", nil},
		{"inside a container network", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-a1", dst: "fd00:1::5", proto: "tcp", dport: 5432, dir: "ORIGINAL", states: est}, "", nil},
		{"a builder to the mirror", "TARMAC-FORWARD", packet{in: "br-tm-builds", out: "br-m1", dst: "fd00:9::9", proto: "tcp", dport: 5051, dir: "ORIGINAL", states: []string{"NEW", "DNAT"}}, "", nil},
		{"a reply to the edge through the gateway", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2001:db8:5::1", proto: "tcp", dport: 40000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", &packet{in: "eth0", proto: "tcp", syn: true}},
		{"a reply on a connection to the gateway, picked up", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2001:db8:5::1", proto: "tcp", dport: 40000, dir: "REPLY", states: est}, "REJECT", &packet{in: "eth0", proto: "tcp"}},
		{"a reply to the node's UDP datagram", "TARMAC-INPUT", packet{in: "br-a1", dst: "fd00:1::1", proto: "udp", dport: 41000, dir: "REPLY", states: est}, "REJECT", &packet{proto: "udp"}},
		{"a published UDP port's reply", "TARMAC-FORWARD", packet{in: "br-a1", out: "eth0", dst: "2001:db8:5::1", proto: "udp", dport: 41000, dir: "REPLY", states: []string{"ESTABLISHED", "DNAT"}}, "", &packet{in: "eth0", proto: "udp", states: []string{"DNAT"}}},
		{"a reply forged from the node's address", "TARMAC-INPUT", packet{in: "br-a1", dst: "2001:db8:5::15", proto: "tcp", dport: 51000, dir: "REPLY", states: est}, "REJECT", &packet{in: "br-a1", proto: "tcp", spoofed: true}},
		{"the storage relay from elsewhere", "TARMAC-INPUT", packet{in: "br-a1", dst: "fd00:1::1", proto: "tcp", dport: storageRelayPort, dir: "ORIGINAL", states: nw}, "REJECT", nil},
		{"SSH to the node on the uplink bridge", "TARMAC-INPUT", packet{in: "br-lan", dst: "2001:db8:5::15", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "", nil},
		{"out the uplink bridge to the node's network", "TARMAC-FORWARD", packet{in: "br-a1", out: "br-lan", dst: "2001:db8:5::20", proto: "tcp", dport: 22, dir: "ORIGINAL", states: nw}, "REJECT", nil},
	} {
		began := packet{in: c.pkt.in, proto: c.pkt.proto, syn: true}
		if c.began != nil {
			began = *c.began
		}
		c.pkt.marked = marked(t, rules, began)
		if got := verdict(t, rules, c.chain, &c.pkt); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	forged := packet{in: "docker0", proto: "udp", spoofed: true, states: nw}
	if got := verdict(t, rules, "TARMAC-SPOOF", &forged); got != "DROP" {
		t.Errorf("a forged IPv6 packet: %q, want it dropped", got)
	}
}

// TestDiscover6 finds the node's IPv6 networks (a ULA one, and one it only has an
// address in), gateways, addresses and resolvers, as the script's awk does, leaving out
// Docker's networks, link-local ones and routes through a gateway.
func TestDiscover6(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	fake := `ip() {
  case "$*" in
  "-6 route show") printf '%s\n' "2001:db8:5::/64 dev eth0 proto ra metric 100 expires 86000sec pref medium" \
    "fd12:3456:789a::/64 dev eth1 proto kernel metric 256 pref medium" "fe80::/64 dev eth0 proto kernel metric 256" \
    "fd00:1::/64 dev br-0123456789ab proto kernel metric 256" "2001:db8:99::/48 via 2001:db8:5::1 dev eth0 metric 1024" \
    "unreachable fd00::/8 dev lo metric 1024" "default via fe80::1 dev eth0 proto ra metric 100";;
  "-6 route show default") echo "default via fe80::1 dev eth0 proto ra metric 100";;
  "-6 -o addr show scope global") printf '%s\n' "2: eth0    inet6 2001:db8:5::15/64 scope global dynamic" \
    "3: eth1    inet6 fd12:3456:789a::2/64 scope global" "4: wg0    inet6 2001:db8:77::3/128 scope global" \
    "5: br-0123456789ab    inet6 fd00:1::1/64 scope global";;
  *) ;;
  esac
}
`
	out, err := exec.Command(sh, "-c", fake+policyDiscover+`echo "nets6=$(echo $nets6)"; echo "ctrnets6=$(echo $ctrnets6)"; echo "gws6=$gws6"; echo "locals6=$(echo $locals6)"`).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, want := range []string{
		"nets6=2001:db8:5::/64 2001:db8:5::15/64 2001:db8:77::3/128 fd12:3456:789a::/64 fd12:3456:789a::2/64",
		"ctrnets6=fd00:1::/64", "gws6=fe80::1", "locals6=2001:db8:5::15 fd12:3456:789a::2 2001:db8:77::3",
	} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("found %q, want %q", out, want)
		}
	}
}

// TestDockerIfaces tells Docker's interfaces from the host's own, as the script's awk
// does: an uplink bridge named br-* is the host's.
func TestDockerIfaces(t *testing.T) {
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("no awk")
	}
	in := "docker0\ndocker_gwbridge\nbr-0123456789ab\nbr-tm-storage\nbr-tm-builds\nbr-lan\nbr-ex\nbr-0123456789abc\neth0\nveth12ab\n"
	cmd := exec.Command(awk, fmt.Sprintf(`$1~/%s/`, dockerIfaceRE))
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "docker0 docker_gwbridge br-0123456789ab br-tm-storage br-tm-builds"
	if got := strings.Join(strings.Fields(string(out)), " "); got != want {
		t.Errorf("Docker's interfaces: %q, want %q", got, want)
	}
}

// TestCgroupUnit finds the systemd unit dockerd runs in, from its cgroup file (v2 or
// v1), and nothing for a process outside one.
func TestCgroupUnit(t *testing.T) {
	sed, err := exec.LookPath("sed")
	if err != nil {
		t.Skip("no sed")
	}
	for in, want := range map[string]string{
		"0::/system.slice/snap.docker.dockerd.service\n":                                      "snap.docker.dockerd.service",
		"12:pids:/system.slice/docker.service\n1:name=systemd:/system.slice/docker.service\n": "docker.service",
		"0::/user.slice/user-1000.slice/session-2.scope\n":                                    "",
		"0::/system.slice/x\\x2ddocker.service\n":                                             "",
	} {
		cmd := exec.Command(sed, "-n", cgroupUnitSed)
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if got := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]); err != nil || got != want {
			t.Errorf("%q: %q (%v), want %q", in, got, err, want)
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

// TestPolicyCIDR6 turns IPv6 addresses and CIDRs into conntrack's address and mask.
func TestPolicyCIDR6(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for in, want := range map[string]string{"fe80::/10": "fe80:: ffc0:0:0:0:0:0:0:0", "fd00:ec2::254": "fd00:ec2::254 ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"2001:db8::/36": "2001:db8:: ffff:ffff:f000:0:0:0:0:0"} {
		out, err := exec.Command(sh, "-c", policyCIDR6+`; cidr6 "$1"`, "sh", in).CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("cidr6 %s = %q (%v), want %q", in, got, err, want)
		}
	}
}

// TestVerifyDigests runs the check's digest step on a node whose policy is saved, in
// effect but not saved, and out of date.
func TestVerifyDigests(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	p := egressPolicy{Deny: []string{"169.254.0.0/16"}}
	v := p.verifyScript()
	step := v[strings.Index(v, "if ! [ "):strings.Index(v, "iptables -w -C INPUT")]
	dir := t.TempDir()
	step = strings.NewReplacer(policySum, dir+"/sum", policyApplied, dir+"/applied").Replace(step)
	for _, c := range []struct{ sum, applied, want string }{
		{p.digest(), p.digest(), ""},
		{"old", p.digest(), ", " + policyUnsaved},
		{"", p.digest(), ", " + policyUnsaved},
		{"old", "old", ", the current policy"},
		{"", "", ", the current policy"},
		// Saved, but something else is in effect: not ok.
		{p.digest(), "old", ", the current policy"},
		{p.digest(), "", ", the current policy"},
	} {
		os.Remove(dir + "/sum")
		os.Remove(dir + "/applied")
		if c.sum != "" {
			os.WriteFile(dir+"/sum", []byte(c.sum+"\n"), 0o644)
		}
		if c.applied != "" {
			os.WriteFile(dir+"/applied", []byte(c.applied+"\n"), 0o644)
		}
		out, err := exec.Command(sh, "-c", `missing=""`+"\n"+step+`printf %s "$missing"`).CombinedOutput()
		if err != nil || string(out) != c.want {
			t.Errorf("sum %q, applied %q: %q (%v), want %q", c.sum, c.applied, out, err, c.want)
		}
	}
	// The script notes the policy as applied before saving it, and saved last.
	s := p.script()
	if a, k, d := strings.Index(s, "> "+policyApplied), strings.Index(s, "exit 4"), strings.Index(s, "> "+policySum); a < 0 || a > k || d < k {
		t.Error("the applied digest isn't written before the policy is saved, or the saved one after")
	}
}

// TestVerifyScript checks what the check looks for: the policy wanted now, every jump
// and rule, and a boot-time unit (missing on a node with neither systemd nor OpenRC).
func TestVerifyScript(t *testing.T) {
	p := egressPolicy{Deny: []string{"169.254.0.0/16"}}
	v := p.verifyScript()
	for _, want := range []string{"-C INPUT -j TARMAC-INPUT", "-C DOCKER-USER -j TARMAC-FORWARD", "-C FORWARD -j DOCKER-USER",
		"-t mangle -C PREROUTING -j TARMAC-MARK", "-t mangle -C OUTPUT -j TARMAC-MARK", "iptables -w -t mangle -S",
		"iptables -w -t mangle -C POSTROUTING -j TARMAC-MARK-NAT",
		// IPv6 where the node has it, and its absence where there's no ip6tables.
		`ip6tables -w -C INPUT -j TARMAC-INPUT 2>/dev/null || missing="$missing, the IPv6 INPUT jump"`,
		`ip6tables -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || missing="$missing, the IPv6 anti-spoofing jump"`,
		"grep -c '^-A TARMAC-' " + policyRules6, `missing="$missing, ` + policyNo6Item + ` ($no6)"`,
		policyTargets,
		"grep -c '^-A TARMAC-' " + policyRules, "is-enabled --quiet " + policyUnit, "exit 5",
		`[ "$(cat ` + policySum + ` 2>/dev/null)" = "` + p.digest() + `" ]`,
		"else\n  missing=\"$missing, a boot-time unit",
		// Docker, whatever its unit's name, needs the boot-time unit; OpenRC starts it at boot.
		`systemctl show -p Requires --value "$dunit" 2>/dev/null | grep -qw ` + policyUnit + ".service",
		"rc-update show boot 2>/dev/null | grep -qw " + policyUnit,
		"grep -qs '^rc_need=.*" + policyUnit + "' /etc/conf.d/docker"} {
		if !strings.Contains(v, want) {
			t.Errorf("verify script lacks %q", want)
		}
	}
	if strings.Contains(v, "@DIGEST@") {
		t.Error("the verify script wasn't given the policy's digest")
	}
	if !strings.Contains(policyBootScript, "iptables-restore -w --noflush < "+policyRules) || !strings.Contains(policyBootScript, policyJumps) {
		t.Error("the boot script doesn't restore the saved rules and their jumps")
	}
	if !strings.Contains(policyBootScript, "ip6tables-restore -w --noflush < "+policyRules6) || !strings.Contains(policyBootScript, policyJumps6) {
		t.Error("the boot script doesn't restore the saved IPv6 rules and their jumps")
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
	storage := map[string]string{storageCheck: "no point-in-time archive account is made: the store doesn't keep accounts to their prefix: x"}
	if policyChecksFor(storage, false); storage[storageCheck] != "not ok" {
		t.Errorf("the store check's reasons shown to anyone: %v", storage)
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
	p.record("n", true, errTest("iptables-restore isn't installed"))
	if got := p.status("n"); got != "not in place: iptables-restore isn't installed" {
		t.Errorf("after a failure: %q", got)
	}
	// A check that passes (the earlier rules still there) doesn't clear a failed apply.
	p.record("n", false, nil)
	if got := p.status("n"); got != "not in place: iptables-restore isn't installed" {
		t.Errorf("a check after a failed apply: %q", got)
	}
	p.record("n", true, nil)
	if got := p.status("n"); got != "ok" {
		t.Errorf("after it's applied: %q", got)
	}
	p.record("n", false, errTest("missing: the INPUT jump"))
	if got := p.status("n"); got != "not in place: missing: the INPUT jump" {
		t.Errorf("after a check failed: %q", got)
	}
	p.record("n", false, nil)
	if got := p.status("n"); got != "ok" {
		t.Errorf("after a check passed: %q", got)
	}
	// Applied in place but not for good (no boot-time unit): a check still can't clear it.
	p.record("n", true, errTest("applied, but neither systemd nor OpenRC is here to restore it after a reboot"))
	p.record("n", false, nil)
	if got := p.status("n"); !strings.HasPrefix(got, "not in place: applied, but") {
		t.Errorf("a check after an apply that couldn't install a boot-time unit: %q", got)
	}
	// The rules are there, but a container reached what they deny.
	p.record("n", true, nil)
	p.recordProbe("n", errTest("a container reached 192.168.5.2:22"))
	if got := p.status("n"); got != "in place, but it doesn't hold: a container reached 192.168.5.2:22" {
		t.Errorf("after a failed probe: %q", got)
	}
	p.recordProbe("n", nil)
	if got := p.status("n"); got != "ok" {
		t.Errorf("after a passing probe: %q", got)
	}
	t.Setenv("TARMAC_NETWORK_PROBE", "off")
	if got := p.status("n"); !strings.HasPrefix(got, "ok, but unprobed") {
		t.Errorf("probe turned off: %q", got)
	}
	t.Setenv("TARMAC_NETWORK_PROBE", "")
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
	ref := "127.0.0.1:5050/tarmac/ws_1/svc_a:dep_b"
	digests := `["127.0.0.1:5050/tarmac/ws_1/svc_other@sha256:aaa","127.0.0.1:5050/tarmac/ws_1/svc_a@sha256:bbb"]`
	if got := pushedDigest(digests, ref); got != "127.0.0.1:5050/tarmac/ws_1/svc_a@sha256:bbb" {
		t.Errorf("pushedDigest = %q", got)
	}
	if got := pushedDigest(`[]`, ref); got != "" {
		t.Errorf("no digests gave %q", got)
	}
	if got := pushedDigest(`not json`, ref); got != "" {
		t.Errorf("bad output gave %q", got)
	}
}

// TestOnlyNotKept leaves a node whose policy can't be kept across a reboot to the next
// apply, unless the check finds rules or jumps missing too, or the policy changed.
func TestOnlyNotKept(t *testing.T) {
	p := &networkPolicies{state: map[string]policyState{}, kicks: make(chan string, 1)}
	unkept := errTest("exit status 5: missing: " + policyUnsaved + ", a boot-time unit (neither systemd nor OpenRC is here)")
	if p.onlyNotKept("n", unkept) {
		t.Error("skipped re-applying before any apply failed")
	}
	p.record("n", true, errTest(policyNotKept+" neither systemd nor OpenRC is here to restore it after a reboot"))
	if !p.onlyNotKept("n", unkept) {
		t.Error("re-applies every minute on a node with no boot-time unit")
	}
	if !p.onlyNotKept("n", errTest("missing: "+policyUnsaved+", Docker's systemd unit")) {
		t.Error("re-applies every minute on a node whose Docker unit isn't found")
	}
	if p.onlyNotKept("n", errTest("missing: "+policyUnsaved+", the INPUT jump, a boot-time unit (neither systemd nor OpenRC is here)")) {
		t.Error("a missing jump wasn't re-applied")
	}
	if p.onlyNotKept("n", errTest("missing: the current policy, a boot-time unit (neither systemd nor OpenRC is here)")) {
		t.Error("a changed policy waits for the next apply on a node that can't keep it")
	}
	p.record("n", true, errTest("iptables-restore isn't installed"))
	if p.onlyNotKept("n", unkept) {
		t.Error("skipped re-applying after another failure")
	}
	// No ip6tables: re-applying can't put IPv6 filtering in place either.
	no6 := errTest("missing: " + policyNo6Item + " (ip6tables isn't installed)")
	p.record("n", true, errTest("applied for IPv4, but "+policyNo6+": ip6tables isn't installed"))
	if !p.onlyNotKept("n", no6) {
		t.Error("re-applies every minute on a node without ip6tables")
	}
	if p.onlyNotKept("n", unkept) {
		t.Error("a missing boot-time unit is left alone after an apply that only lacked ip6tables")
	}
	p.record("n", true, errTest(policyNotKept+" neither systemd nor OpenRC is here to restore it after a reboot; and "+policyNo6+": ip6tables isn't installed"))
	if !p.onlyNotKept("n", errTest(unkept.Error()+", "+string(no6)[len("missing: "):])) {
		t.Error("re-applies every minute on a node with neither a boot-time unit nor ip6tables")
	}
}

// TestStoragePendingStatus shows archiving databases left off a node's storage network
// in its policy status.
func TestStoragePendingStatus(t *testing.T) {
	p := &networkPolicies{state: map[string]policyState{}, kicks: make(chan string, 1)}
	p.record("pending-node", true, nil)
	storagePending.Store("pending-node", 2)
	defer storagePending.Delete("pending-node")
	if got := p.status("pending-node"); !strings.HasPrefix(got, "in place, but 2 archiving") {
		t.Errorf("status = %q", got)
	}
	storagePending.Store("pending-node", 0)
	if got := p.status("pending-node"); got != "ok" {
		t.Errorf("status once moved = %q", got)
	}
}

// TestRegistryRelaySpec names the relay's target and image, so either changing
// replaces it.
func TestRegistryRelaySpec(t *testing.T) {
	pinned := "alpine/socat:1.8.0.1@sha256:" + strings.Repeat("ab", 32)
	a, b := registryRelaySpec("127.0.0.1:15051", registryRelayImage), registryRelaySpec("127.0.0.1:15051", pinned)
	if a == b || !strings.Contains(b, pinned) || !strings.HasPrefix(a, "127.0.0.1:15051 ") {
		t.Errorf("specs %q, %q", a, b)
	}
}
