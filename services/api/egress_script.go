// The shell scripts behind each node's network policy (egress.go): the one that puts
// it in place and saves it with a boot-time unit, and the one that checks it's still
// there. Both run as root in the node's own namespaces, through a short-lived
// privileged helper container.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// The files and boot-time unit that put the policy back after a reboot, before Docker
// restarts the node's containers.
const (
	policyDir      = "/etc/tarmac"
	policyRules    = policyDir + "/network-policy.rules"
	policyRules6   = policyDir + "/network-policy6.rules"
	policySum      = policyDir + "/network-policy.sum"
	policyApplied  = policyDir + "/network-policy.applied"
	policyBoot     = policyDir + "/network-policy.sh"
	policyUnit     = "tarmac-network-policy"
	policyUnitFile = "/etc/systemd/system/" + policyUnit + ".service"
	policyInitFile = "/etc/init.d/" + policyUnit
)

// script is the shell script that puts the policy in place on a node, for IPv4 and
// IPv6 alike. It finds the node's own networks, gateways and resolvers, makes sure the
// marking and anti-spoofing chains are jumped to, then replaces the TARMAC-* chains in
// one iptables-restore (raw and mangle before filter, so no connection begins unmarked
// between the two) and makes sure the filter chains are jumped to; then the same with
// ip6tables. If they changed, it drops the tracked connections containers had open,
// through NAT, to what's now denied. With the policy in effect, it notes its digest as
// applied (policyApplied). Then it saves the rules, with a boot-time unit that restores
// them before Docker starts, and last of all the digest again (policySum). The check
// compares both with the one it's given, so it tells a policy that changed from one in
// effect that can't be kept across a reboot.
//
// A node whose kernel has IPv6 but that has no ip6tables gets the IPv4 policy, and the
// script then fails with status 6 (saying policyNo6), so the node's status isn't ok: its
// containers' IPv6 traffic isn't checked. A kernel without IPv6 needs no IPv6 policy.
func (p egressPolicy) script() string {
	return p.body() + kernelLimits(nodePidMax()) + saveDigest(policyApplied, p.digest()) + policyPersist() + saveDigest(policySum, p.digest()) +
		`[ -z "$no6" ] || { echo "applied for IPv4, but ` + policyNo6 + `: $no6" >&2; exit 6; }` + "\n" +
		policyTargets + `echo "in place: denied $(echo $deny $nets $gws $deny6 $nets6 $gws6 | wc -w) destinations"` + "\n"
}

// policyNo6 is what the script says when the node has IPv6 but no ip6tables to filter
// it with; the check finds "IPv6 filtering" missing then.
const policyNo6 = "IPv6 isn't filtered"

// saveDigest is the commands that write digest to path whole.
func saveDigest(path, digest string) string {
	return "mkdir -p " + policyDir + " && printf '%s\\n' " + digest + " > " + path + ".new && mv -f " + path + ".new " + path + "\n"
}

// kernelLimits is the part of the policy's script that raises the node's
// kernel.pid_max and kernel.threads-max to at least n (nodePidMax), and saves what's
// in effect for boot, so the tenant containers' PIDs limits can't add up to every PID
// on the node. It never fails the script: a kernel that refuses says so on stderr.
// n <= 0 leaves them be.
func kernelLimits(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(`(
for k in pid_max threads-max; do
  cur=$(cat /proc/sys/kernel/$k 2>/dev/null || echo 0)
  if [ "$cur" -lt %[1]d ] 2>/dev/null; then
    echo %[1]d > /proc/sys/kernel/$k 2>/dev/null || echo "couldn't raise kernel.$k to %[1]d" >&2
  fi
done
if [ -d /etc/sysctl.d ]; then
  printf 'kernel.pid_max = %%s\nkernel.threads-max = %%s\n' "$(cat /proc/sys/kernel/pid_max)" "$(cat /proc/sys/kernel/threads-max)" > /etc/sysctl.d/90-tarmac.conf
fi
) || true
`, n)
}

// digest identifies the policy the platform wants on a node: a hash of everything
// that puts it in place (the node's own networks are found there, as it's applied)
// and keeps it there.
func (p egressPolicy) digest() string {
	sum := sha256.Sum256([]byte(p.body() + policyPersist()))
	return hex.EncodeToString(sum[:])
}

// family is one IP version's part of the policy: its tools, its ICMP, and the script's
// variables for it.
type family struct {
	v6                   bool
	ipt                  string // iptables or ip6tables
	icmp                 string // its ICMP's protocol name
	rules                string // the variable holding its rules
	deny, nets, gws, dns string // what's denied, and the resolvers containers may reach
}

// The two families.
var (
	ipv4 = family{ipt: "iptables", icmp: "icmp", rules: "$rules", deny: "$deny", nets: "$nets", gws: "$gws", dns: "$dns"}
	ipv6 = family{v6: true, ipt: "ip6tables", icmp: "ipv6-icmp", rules: "$rules6", deny: "$deny6", nets: "$nets6", gws: "$gws6", dns: "$dns6"}
)

// denied is what the family's rules refuse beyond the node itself: the deny list, the
// node's own networks and its gateways.
func (f family) denied() string { return f.deny + " " + f.nets + " " + f.gws }

// splitFamilies splits a deny list into its IPv4 and IPv6 entries.
func splitFamilies(entries []string) (v4, v6 []string) {
	for _, e := range entries {
		if strings.Contains(e, ":") {
			v6 = append(v6, e)
		} else {
			v4 = append(v4, e)
		}
	}
	return v4, v6
}

// body is the script up to the policy being in effect, before it's saved.
func (p egressPolicy) body() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("set -eu")
	w("PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	w(`for t in iptables iptables-restore ip awk; do command -v "$t" >/dev/null || { echo "$t isn't installed" >&2; exit 3; }; done`)
	b.WriteString(policyFind6)
	b.WriteString(policyDiscover)
	deny4, deny6 := splitFamilies(p.Deny)
	w("deny=%q", strings.Join(deny4, " "))
	w("deny6=%q", strings.Join(deny6, " "))
	for _, f := range []family{ipv4, ipv6} {
		w("%s=$(", f.rules[1:])
		p.rules(w, f)
		w(")")
	}
	for _, f := range []family{ipv4, ipv6} {
		if f.v6 {
			w(`if [ "$have6" = 1 ]; then`)
		}
		b.WriteString(markChains(f))
		w(`printf '%%s\n' "%s" | %s-restore -w --noflush 2>/dev/null || printf '%%s\n' "%s" | %s-restore --noflush`, f.rules, f.ipt, f.rules, f.ipt)
		b.WriteString(f.jumps())
		if f.v6 {
			w("fi")
		}
	}
	w(`changed=1; if [ -f %s ] && [ "$(cat %s)" = "$rules" ]; then changed=0; fi`, policyRules, policyRules)
	w(`if [ "$have6" = 1 ] && ! { [ -f %s ] && [ "$(cat %s)" = "$rules6" ]; }; then changed=1; fi`, policyRules6, policyRules6)
	b.WriteString(policyFlush)
	return b.String()
}

// policyFind6 sets $have6 to 1 if the node's IPv6 is to be filtered: its kernel has
// IPv6 and ip6tables is installed. If it has IPv6 but no ip6tables, $no6 says which
// tool is missing.
const policyFind6 = `have6=0; no6=""
if [ -e /proc/net/if_inet6 ]; then
  have6=1
  for t in ip6tables ip6tables-restore; do command -v "$t" >/dev/null || { no6="$t isn't installed"; have6=0; }; done
fi
`

// policyDiscover finds, for both families, the networks the host itself is on (not
// containers'), its containers' networks, its gateways, its own addresses and its
// resolvers. The host's own bridges named br-* (an uplink such as br-lan) aren't
// Docker's: the policy treats them as the host's interfaces, not containers'. An IPv6
// network the host is on is one it has a global address in or an on-link route to, a
// ULA one included; link-local addresses are denied whole (fe80::/10 is in the deny
// list), apart from what neighbor discovery needs (rules).
var policyDiscover = strings.ReplaceAll(`uplinks=$(ip -o link show | awk -F': ' '{n=$2; sub(/@.*/, "", n); if(n~/^br-/ && n!~/@RE@/) print n}')
nets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d!="" && d!="lo" && d!~/@RE@/ && d!~/^(veth|vx-)/) print $1}')
ctrnets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d~/@RE@/) print $1}')
gws=$(ip -4 route show default | awk '{for(i=1;i<NF;i++) if($i=="via") print $(i+1)}')
locals=$(ip -4 -o addr show | awk '$2!="lo" && $2!~/@RE@/ && $2!~/^(veth|vx-)/ {split($4,a,"/"); print a[1]}')
dns=$(cat /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | awk '$1=="nameserver" && $2~/^[0-9.]+$/ && $2!~/^127\./ {print $2}' | sort -u)
nets6=$( { ip -6 route show 2>/dev/null | awk '$1~/:/ && $1!~/^(fe80|ff)/ {v=0; d=""; for(i=2;i<NF;i++){if($i=="via") v=1; if($i=="dev") d=$(i+1)}; if(!v && d!="" && d!="lo" && d!~/@RE@/ && d!~/^(veth|vx-)/) print $1}'; ip -6 -o addr show scope global 2>/dev/null | awk '$2!="lo" && $2!~/@RE@/ && $2!~/^(veth|vx-)/ {print $4}'; } | sort -u)
ctrnets6=$(ip -6 route show 2>/dev/null | awk '$1~/:/ && $1!~/^(fe80|ff)/ {d=""; for(i=2;i<NF;i++) if($i=="dev") d=$(i+1); if(d~/@RE@/) print $1}')
gws6=$(ip -6 route show default 2>/dev/null | awk '{for(i=1;i<NF;i++) if($i=="via") print $(i+1)}')
locals6=$(ip -6 -o addr show scope global 2>/dev/null | awk '$2!="lo" && $2!~/@RE@/ && $2!~/^(veth|vx-)/ {split($4,a,"/"); print a[1]}')
dns6=$(cat /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | awk '$1=="nameserver" && $2~/:/ && $2!~/%/ && $2!="::1" {print $2}' | sort -u)
`, "@RE@", dockerIfaceRE)

// policyTargets prints, for the reachability probe (egress_probe.go), the node's own
// addresses and its gateways.
const policyTargets = `echo "locals:" $locals $locals6
echo "gateways:" $gws $gws6
`

// rules writes the commands that print family f's chains, for iptables-restore (or
// ip6tables-restore). Container traffic (from the bridges) is checked in the -CTR
// chains, where every packet in a connection's original direction is: what a container
// itself started, even a connection it opened before the rules were there. Packets in
// the reply direction pass only on connections the TARMAC-MARK chains marked as they
// began: those a container began (whose other direction these chains check), and those
// the node or the outside began with a handshake (the node's own connections, the edge
// reaching a published port). One that conntrack picked up mid-stream from the node's
// side (its next packet after the entry went) isn't marked, so a container can't turn
// a connection it opened itself into a reply that passes.
//
// UDP has no handshake, so a UDP exchange the node or the outside starts with a
// container is marked only when it's to a port the node publishes: conntrack's DNAT,
// known once the nat table has seen its first packet (TARMAC-MARK-NAT, in mangle's
// POSTROUTING). Nothing else the node starts with a container over UDP gets replies
// through. The platform publishes no UDP port today, and a container's own DNS
// queries, to the node's resolvers or to the node itself, are exchanges it began. ICMP
// echo the node or the outside sends is marked too; other protocols aren't.
//
// The host's own br-* bridges ($uplinks) are left out of every container rule: the
// traffic on them is the host's, and what containers send out through them is checked
// against the deny list like through any other interface.
//
// IPv6 has the same chains, with ICMPv6, and lets neighbor discovery reach the node
// (neighborDiscovery), which containers need on their bridge; anything else to one of
// the node's link-local addresses is refused.
func (p egressPolicy) rules(w func(string, ...any), f family) {
	// A container only sends from an address of the network it's on. One that sends
	// from any other (the node's, a gateway's, metadata's, another host's) is forging it,
	// to plant a "reply" for a sibling container's connection: the reverse-path check
	// drops it in raw's PREROUTING, before conntrack sees it, bridged between containers
	// or not. (Local addresses fail the check too. IPv6's lets duplicate address
	// detection's unspecified source through, and checks a link-local one against the
	// interface it came in on.) rpfilter only works in PREROUTING, so it has a chain of
	// its own, not TARMAC-MARK, which OUTPUT also jumps to.
	w("echo '*raw'")
	w("echo ':TARMAC-SPOOF - [0:0]'")
	w(`for u in $uplinks; do echo "-A TARMAC-SPOOF -i $u -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-SPOOF -i %s -m rpfilter --invert -j DROP'", i)
	}
	w("echo COMMIT")
	w("echo '*mangle'")
	for _, c := range []string{"TARMAC-MARK", "TARMAC-MARK-EXT", "TARMAC-MARK-NAT"} {
		w("echo ':%s - [0:0]'", c)
	}
	w("echo '-A TARMAC-MARK -m conntrack ! --ctstate NEW -j RETURN'")
	w(`for u in $uplinks; do echo "-A TARMAC-MARK -i $u -j TARMAC-MARK-EXT"; echo "-A TARMAC-MARK -i $u -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-MARK -i %s -j CONNMARK --set-xmark %s'", i, policyConnMark)
	}
	w("echo '-A TARMAC-MARK -j TARMAC-MARK-EXT'")
	// Begun by the node or the outside: a TCP handshake, or a ping.
	w("echo '-A TARMAC-MARK-EXT -p tcp --syn -j CONNMARK --set-xmark %s'", policyConnMark)
	w("echo '-A TARMAC-MARK-EXT -p %s -j CONNMARK --set-xmark %s'", f.icmp, policyConnMark)
	// UDP to a published port, once it's known to be one.
	w("echo '-A TARMAC-MARK-NAT -m conntrack ! --ctstate NEW -j RETURN'")
	w("echo '-A TARMAC-MARK-NAT -p udp -m conntrack --ctstate DNAT -j CONNMARK --set-xmark %s'", policyConnMark)
	w("echo COMMIT")
	w("echo '*filter'")
	for _, c := range []string{"TARMAC-FORWARD", "TARMAC-FORWARD-CTR", "TARMAC-INPUT", "TARMAC-INPUT-CTR"} {
		w("echo ':%s - [0:0]'", c)
	}
	// Forwarded: through the node, to anywhere else.
	w(`for u in $uplinks; do echo "-A TARMAC-FORWARD -i $u -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-FORWARD -i %s -j TARMAC-FORWARD-CTR'", i)
	}
	w("echo '-A TARMAC-FORWARD-CTR -m conntrack --ctdir REPLY -m connmark --mark %s -j RETURN'", policyConnMark)
	w("echo '-A TARMAC-FORWARD-CTR -p %s -m conntrack --ctstate RELATED -j RETURN'", f.icmp)
	w(`for d in %s; do echo "-A TARMAC-FORWARD-CTR -d $d -p udp --dport 53 -j RETURN"; echo "-A TARMAC-FORWARD-CTR -d $d -p tcp --dport 53 -j RETURN"; done`, f.dns)
	for _, port := range p.MirrorPorts {
		w("echo '-A TARMAC-FORWARD-CTR -i %s -p tcp -m conntrack --ctstate DNAT --ctorigdstport %d -j RETURN'", builderBridge, port)
	}
	// A port published on any of the node's addresses, reached from a container.
	w("echo '-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT'")
	// Out through one of the host's own bridges: the deny list applies.
	w(`for u in $uplinks; do for d in %s; do echo "-A TARMAC-FORWARD-CTR -o $u -d $d -j REJECT"; done; done`, f.denied())
	// To other containers: Docker's own rules decide, whatever the deny list says, so an
	// entry overlapping Docker's address pools can't cut traffic inside a network.
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-FORWARD-CTR -o %s -j RETURN'", i)
	}
	w(`for d in %s; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`, f.denied())
	// To the node itself: DNS, the storage relay (from the storage network) and the
	// mirrors (from the builders' network) only; over IPv6, neighbor discovery too.
	w(`for u in $uplinks; do echo "-A TARMAC-INPUT -i $u -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-INPUT -i %s -j TARMAC-INPUT-CTR'", i)
	}
	w("echo '-A TARMAC-INPUT-CTR -m conntrack --ctdir REPLY -m connmark --mark %s -j RETURN'", policyConnMark)
	w("echo '-A TARMAC-INPUT-CTR -p %s -m conntrack --ctstate RELATED -j RETURN'", f.icmp)
	if f.v6 {
		for _, t := range neighborDiscovery {
			w("echo '-A TARMAC-INPUT-CTR -p ipv6-icmp -m icmp6 --icmpv6-type %d -j RETURN'", t)
		}
		w("echo '-A TARMAC-INPUT-CTR -d fe80::/10 -j REJECT'")
	}
	w("echo '-A TARMAC-INPUT-CTR -p udp --dport 53 -j RETURN'")
	w("echo '-A TARMAC-INPUT-CTR -p tcp --dport 53 -j RETURN'")
	if p.StoragePort > 0 {
		w("echo '-A TARMAC-INPUT-CTR -i %s -p tcp --dport %d -j RETURN'", storageBridge, p.StoragePort)
	}
	for _, port := range p.MirrorPorts {
		w("echo '-A TARMAC-INPUT-CTR -i %s -p tcp --dport %d -j RETURN'", builderBridge, port)
	}
	w("echo '-A TARMAC-INPUT-CTR -j REJECT'")
	w("echo COMMIT")
}

// neighborDiscovery are the ICMPv6 types a container sends the node to find its
// gateway and its neighbors on the bridge: router solicitation, neighbor solicitation
// and neighbor advertisement.
var neighborDiscovery = []int{133, 135, 136}

// policyConnMark is the conntrack mark, one bit and its mask, on connections whose
// replies containers may send (TARMAC-MARK, in rules).
const policyConnMark = "0x400000/0x400000"

// dockerIfaceRE matches, as an awk regular expression, the host interfaces of Docker's
// networks: docker0, docker_gwbridge, user-defined bridges (br- and the first 12 hex
// digits of the network's ID) and the platform's fixed-name bridges (br-tm-...). Any
// other br-* interface is the host's own. (Spelled out: not every awk has {12}.)
var dockerIfaceRE = "^(docker0|docker_gwbridge|br-" + strings.Repeat("[0-9a-f]", 12) + "|br-tm-.+)$"

// markChains makes sure the marking and anti-spoofing chains exist and are jumped to
// before family f's rules are restored: connections that begin while they are, are
// marked as they should be.
func markChains(f family) string {
	return strings.ReplaceAll(`for c in TARMAC-MARK TARMAC-MARK-EXT TARMAC-MARK-NAT; do @IPT@ -w -t mangle -N $c 2>/dev/null || true; done
@IPT@ -w -t raw -N TARMAC-SPOOF 2>/dev/null || true
`, "@IPT@", f.ipt) + f.markJumps()
}

// markJumps makes sure mangle's PREROUTING and OUTPUT (where connections begin) jump to
// TARMAC-MARK, its POSTROUTING (where a connection's NAT is known) to TARMAC-MARK-NAT,
// and raw's PREROUTING to TARMAC-SPOOF.
func (f family) markJumps() string {
	return strings.ReplaceAll(`@IPT@ -w -t mangle -C PREROUTING -j TARMAC-MARK 2>/dev/null || @IPT@ -w -t mangle -I PREROUTING 1 -j TARMAC-MARK
@IPT@ -w -t mangle -C OUTPUT -j TARMAC-MARK 2>/dev/null || @IPT@ -w -t mangle -I OUTPUT 1 -j TARMAC-MARK
@IPT@ -w -t mangle -C POSTROUTING -j TARMAC-MARK-NAT 2>/dev/null || @IPT@ -w -t mangle -I POSTROUTING 1 -j TARMAC-MARK-NAT
@IPT@ -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || @IPT@ -w -t raw -I PREROUTING 1 -j TARMAC-SPOOF
`, "@IPT@", f.ipt)
}

// jumps makes sure INPUT, DOCKER-USER and the marking chains' hooks (markJumps) jump to
// family f's chains. Docker keeps a DOCKER-USER chain that's already there, and jumps
// to it from FORWARD before its own rules accept container traffic, so at boot, before
// Docker starts, the chain is made here (and for IPv6 where Docker leaves ip6tables
// alone).
func (f family) jumps() string {
	return strings.ReplaceAll(`@IPT@ -w -n -L DOCKER-USER >/dev/null 2>&1 || @IPT@ -w -N DOCKER-USER
@IPT@ -w -C DOCKER-USER -j TARMAC-FORWARD 2>/dev/null || @IPT@ -w -I DOCKER-USER 1 -j TARMAC-FORWARD
@IPT@ -w -C FORWARD -j DOCKER-USER 2>/dev/null || @IPT@ -w -I FORWARD 1 -j DOCKER-USER
@IPT@ -w -C INPUT -j TARMAC-INPUT 2>/dev/null || @IPT@ -w -I INPUT 1 -j TARMAC-INPUT
`, "@IPT@", f.ipt) + f.markJumps()
}

// policyJumps and policyJumps6 are each family's jumps.
var (
	policyJumps  = ipv4.jumps()
	policyJumps6 = ipv6.jumps()
)

// policyPersist saves the rules just applied and installs the boot-time unit that
// restores them: a systemd unit Docker's own unit requires (so the node's containers
// never come back without the policy), or an OpenRC service in the boot runlevel that
// Docker's service needs. The rules are written only when they changed ($changed). A
// node with neither, or whose Docker doesn't run from a unit or service it can find,
// can't keep the policy across a reboot: the script says so (starting "applied, but",
// policyNotKept, and adding policyNo6 if IPv6 isn't filtered either) and fails with
// status 4, so the node's status shows it. The IPv6 rules are kept only where they're
// in effect.
func policyPersist() string {
	return `mkdir -p ` + policyDir + `
if [ "$changed" = 1 ]; then printf '%s\n' "$rules" > ` + policyRules + `.new && mv -f ` + policyRules + `.new ` + policyRules + `; fi
if [ "$have6" != 1 ]; then rm -f ` + policyRules6 + `
elif [ "$changed" = 1 ]; then printf '%s\n' "$rules6" > ` + policyRules6 + `.new && mv -f ` + policyRules6 + `.new ` + policyRules6 + `; fi
no6note=""; [ -z "$no6" ] || no6note="; and ` + policyNo6 + `: $no6"
cat > ` + policyBoot + `.new <<'TARMAC_EOF'
` + policyBootScript + `TARMAC_EOF
chmod 0755 ` + policyBoot + `.new && mv -f ` + policyBoot + `.new ` + policyBoot + `
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null; then
` + policyDockerUnit + `
  [ -n "$dunit" ] || { echo "` + policyNotKept + ` Docker's systemd unit isn't found, so it can't be restored before Docker starts after a reboot$no6note" >&2; exit 4; }
  sed "s/docker\.service/$dunit/g" > ` + policyUnitFile + `.new <<'TARMAC_EOF'
` + policySystemdUnit + `TARMAC_EOF
  if [ "$(cat ` + policyUnitFile + `.new)" != "$(cat ` + policyUnitFile + ` 2>/dev/null)" ]; then
    mv -f ` + policyUnitFile + `.new ` + policyUnitFile + `
    systemctl daemon-reload
    systemctl reenable --quiet ` + policyUnit + `.service
  else
    rm -f ` + policyUnitFile + `.new
  fi
  systemctl is-enabled --quiet ` + policyUnit + `.service 2>/dev/null || systemctl enable --quiet ` + policyUnit + `.service
elif command -v rc-update >/dev/null; then
  [ -f /etc/init.d/docker ] || { echo "` + policyNotKept + ` Docker's OpenRC service isn't found, so it can't be restored before Docker starts after a reboot$no6note" >&2; exit 4; }
  cat > ` + policyInitFile + ` <<'TARMAC_EOF'
` + policyOpenRC + `TARMAC_EOF
  chmod 0755 ` + policyInitFile + `
  rc-update show boot 2>/dev/null | grep -qw ` + policyUnit + ` || rc-update add ` + policyUnit + ` boot >/dev/null
  grep -qs '^rc_need=.*` + policyUnit + `' /etc/conf.d/docker || echo 'rc_need="${rc_need:-} ` + policyUnit + `"' >> /etc/conf.d/docker
else
  echo "` + policyNotKept + ` neither systemd nor OpenRC is here to restore it after a reboot$no6note" >&2
  exit 4
fi
`
}

// policyUnsaved is what the check finds missing when the policy wanted now is in
// effect (policyApplied) but isn't saved to be restored at boot (policySum).
const policyUnsaved = "the current policy's boot-time copy"

// policyNotKept starts what the script says when the policy is in place but can't be
// kept across a reboot (status 4).
const policyNotKept = "applied, but"

// policyDockerUnit sets $dunit to the systemd unit that runs Docker: docker.service,
// or else the one dockerd's process runs in (snap.docker.dockerd.service, say); empty
// if there's none.
const policyDockerUnit = `  dunit=docker.service
  if [ "$(systemctl show -p LoadState --value docker.service 2>/dev/null)" != loaded ]; then
    dunit=""
    for p in /proc/[0-9]*; do
      [ "$(cat "$p/comm" 2>/dev/null)" = dockerd ] || continue
      dunit=$(sed -n '` + cgroupUnitSed + `' "$p/cgroup" 2>/dev/null | head -n 1)
      break
    done
  fi`

// cgroupUnitSed is the sed command that prints the systemd unit (a .service whose name
// needs no escaping) a /proc/<pid>/cgroup file places the process in.
const cgroupUnitSed = `s|^[0-9]*:[^:]*:.*/\([A-Za-z0-9@._-]*\.service\)$|\1|p`

// policyFlush, when the rules changed and conntrack is installed, drops the tracked
// connections from containers' networks to what's denied that go through NAT (their
// replies come back to one of the node's own addresses), so nothing a container had
// open carries on through it. The rules refuse those connections' packets anyway.
// Connections to the node itself aren't NATed and are left: dropping one would only let
// the node's next packet on it start a new entry, picked up mid-stream.
const policyFlush = `if [ "$changed" = 1 ] && command -v conntrack >/dev/null; then
` + policyCIDR + `
` + policyCIDR6 + `
  for s in $ctrnets; do
    for d in $deny $nets $gws; do
      for l in $locals; do
        set -- $(cidr "$s") $(cidr "$d")
        conntrack -D -s "$1" --mask-src "$2" -d "$3" --mask-dst "$4" -q "$l" >/dev/null 2>&1 || true
      done
    done
  done
  if [ "$have6" = 1 ]; then
    for s in $ctrnets6; do
      for d in $deny6 $nets6 $gws6; do
        for l in $locals6; do
          set -- $(cidr6 "$s") $(cidr6 "$d")
          conntrack -D -f ipv6 -s "$1" --mask-src "$2" -d "$3" --mask-dst "$4" -q "$l" >/dev/null 2>&1 || true
        done
      done
    done
  fi
fi
`

// policyCIDR is a shell function that prints an IPv4 address or CIDR as conntrack
// takes it: the address and its dotted mask.
const policyCIDR = `cidr() { echo "$1" | awk -F/ '{p=($2==""?32:$2); m=""; for(i=0;i<4;i++){b=(p>=8?8:(p>0?p:0)); p-=b; m=m (i?".":"") (256-2^(8-b))} print $1, m}'; }`

// policyCIDR6 is policyCIDR for IPv6: the address and its mask, in eight groups.
const policyCIDR6 = `cidr6() { echo "$1" | awk -F/ '{p=($2==""?128:$2); m=""; for(i=0;i<8;i++){b=(p>=16?16:(p>0?p:0)); p-=b; m=m (i?":":"") sprintf("%x", 65536-2^(16-b))} print $1, m}'; }`

// policyBootScript restores the saved rules at boot, before Docker starts: the IPv6
// ones too, where they were in effect and the node still has IPv6 and ip6tables.
var policyBootScript = `#!/bin/sh
# Installed by tarmac: what containers on this node may reach. Restores the rules the
# platform last applied, before Docker starts the node's containers.
set -eu
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
iptables-restore -w --noflush < ` + policyRules + ` 2>/dev/null || iptables-restore --noflush < ` + policyRules + `
` + policyJumps + `if [ -s ` + policyRules6 + ` ] && [ -e /proc/net/if_inet6 ] && command -v ip6tables-restore >/dev/null; then
ip6tables-restore -w --noflush < ` + policyRules6 + ` 2>/dev/null || ip6tables-restore --noflush < ` + policyRules6 + `
` + policyJumps6 + `fi
`

// policySystemdUnit runs the boot script early, before networking and Docker. Docker
// requires it, so a node whose policy can't be restored doesn't start containers.
const policySystemdUnit = `[Unit]
Description=tarmac: what containers on this node may reach
DefaultDependencies=no
After=local-fs.target
Before=network-pre.target docker.service containerd.service
Wants=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh ` + policyBoot + `

[Install]
WantedBy=sysinit.target
RequiredBy=docker.service
`

// policyOpenRC is the boot script as an OpenRC service, for nodes without systemd. It's
// in the boot runlevel, and Docker's service needs it (rc_need in /etc/conf.d/docker).
const policyOpenRC = `#!/sbin/openrc-run
description="tarmac: what containers on this node may reach"
depend() { need localmount; before net docker containerd; }
start() { /bin/sh ` + policyBoot + `; }
`

// verifyScript checks that a node's policy is still in place: the jumps to its chains,
// as many rules in them as were last applied, for IPv4 and (where the node has it)
// IPv6, the boot-time unit and Docker's need of it, and that policy p (its digest) is
// both what was last applied in full and what's saved: if it's in effect but wasn't
// saved (policyApplied, not policySum), only its boot-time copy is missing
// (policyUnsaved); if it isn't what's in effect, whatever is saved, the current policy
// is. A node with IPv6 but no ip6tables is missing "IPv6 filtering". If anything is
// missing it says what and exits 5; if not, it prints the node's own addresses and
// gateways for the reachability probe (policyTargets) and "ok".
func (p egressPolicy) verifyScript() string {
	return strings.ReplaceAll(verifyTemplate, "@DIGEST@", p.digest())
}

// verifyRules is the check of family f's jumps and rules, each missing one named with
// label first ("IPv6 ", say).
func verifyRules(f family, label, saved string) string {
	return strings.NewReplacer("@IPT@", f.ipt, "@L@", label, "@SAVED@", saved).Replace(`@IPT@ -w -C INPUT -j TARMAC-INPUT 2>/dev/null || missing="$missing, the @L@INPUT jump"
@IPT@ -w -C DOCKER-USER -j TARMAC-FORWARD 2>/dev/null || missing="$missing, the @L@DOCKER-USER jump"
@IPT@ -w -C FORWARD -j DOCKER-USER 2>/dev/null || missing="$missing, the @L@FORWARD jump"
@IPT@ -w -t mangle -C PREROUTING -j TARMAC-MARK 2>/dev/null || missing="$missing, the @L@PREROUTING jump"
@IPT@ -w -t mangle -C OUTPUT -j TARMAC-MARK 2>/dev/null || missing="$missing, the @L@OUTPUT jump"
@IPT@ -w -t mangle -C POSTROUTING -j TARMAC-MARK-NAT 2>/dev/null || missing="$missing, the @L@POSTROUTING jump"
@IPT@ -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || missing="$missing, the @L@anti-spoofing jump"
if [ -f @SAVED@ ]; then
  want=$(grep -c '^-A TARMAC-' @SAVED@)
  have=$( (@IPT@ -w -S; @IPT@ -w -t mangle -S; @IPT@ -w -t raw -S) 2>/dev/null | grep -c '^-A TARMAC-')
  [ "$want" = "$have" ] || missing="$missing, @L@rules ($have of $want)"
else
  missing="$missing, the saved @L@rules"
fi
`)
}

// verifyTemplate is verifyScript's script, @DIGEST@ standing for the policy's digest.
var verifyTemplate = `set -u
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
` + policyFind6 + `missing=""
if ! [ "$(cat ` + policyApplied + ` 2>/dev/null)" = "@DIGEST@" ]; then
  missing="$missing, the current policy"
elif ! [ "$(cat ` + policySum + ` 2>/dev/null)" = "@DIGEST@" ]; then
  missing="$missing, ` + policyUnsaved + `"
fi
` + verifyRules(ipv4, "", policyRules) + `if [ -n "$no6" ]; then
  missing="$missing, ` + policyNo6Item + ` ($no6)"
elif [ "$have6" = 1 ]; then
` + verifyRules(ipv6, "IPv6 ", policyRules6) + `fi
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null; then
  systemctl is-enabled --quiet ` + policyUnit + `.service 2>/dev/null || missing="$missing, the boot-time unit"
` + policyDockerUnit + `
  if [ -z "$dunit" ]; then
    missing="$missing, Docker's systemd unit"
  else
    systemctl show -p Requires --value "$dunit" 2>/dev/null | grep -qw ` + policyUnit + `.service || missing="$missing, Docker's need of the boot-time unit"
  fi
elif command -v rc-update >/dev/null; then
  [ -x ` + policyInitFile + ` ] || missing="$missing, the boot-time service"
  rc-update show boot 2>/dev/null | grep -qw ` + policyUnit + ` || missing="$missing, the boot-time service in the boot runlevel"
  grep -qs '^rc_need=.*` + policyUnit + `' /etc/conf.d/docker || missing="$missing, Docker's need of the boot-time service"
else
  missing="$missing, a boot-time unit (neither systemd nor OpenRC is here)"
fi
if [ -n "$missing" ]; then echo "missing: ${missing#, }" >&2; exit 5; fi
` + policyDiscover + policyTargets + `echo ok
`

// policyNo6Item is what the check finds missing on a node with IPv6 but no ip6tables.
const policyNo6Item = "IPv6 filtering"

// runHelper runs script as root in node n's host namespaces (mount, network, PID, IPC
// and UTS, through nsenter into its init), from a short-lived privileged helper
// container. Unlike a chroot, systemctl there reaches the node's systemd, so the
// boot-time unit can be installed and enabled.
func runHelper(ctx context.Context, n *node, script string) (string, error) {
	out, err := dockerOutput(withNode(ctx, n), "run", "--rm", "--privileged", "--network", "host", "--pid", "host",
		"--label", "tarmac.helper=network-policy", "--entrypoint", "nsenter",
		helperImage(), "-t", "1", "-m", "-u", "-n", "-i", "-p", "--", "/bin/sh", "-c", script)
	if err != nil {
		return "", fmt.Errorf("%s", lastLine(err.Error()))
	}
	return out, nil
}

// applyNetworkPolicy puts node n's policy in place. It returns what the script found
// out about the node, for the reachability probe (policyTargets).
func applyNetworkPolicy(ctx context.Context, n *node) (string, error) {
	out, err := runHelper(ctx, n, fleet.egressPolicyFor(n).script())
	if err != nil {
		return "", err
	}
	slog.Debug("network policy applied", "node", n.ID, "result", lastLine(out))
	return out, nil
}

// verifyNetworkPolicy checks that node n's policy is still in place, returning what
// the check found out about the node, for the reachability probe (policyTargets).
func verifyNetworkPolicy(ctx context.Context, n *node) (string, error) {
	return runHelper(ctx, n, fleet.egressPolicyFor(n).verifyScript())
}

// pinnedImageRef is an image reference pinned by digest.
var pinnedImageRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[0-9a-f]{64}$`)

// helperImage is the image of the privileged helper and the storage and registry relays
// (alpine with socat: busybox's nsenter and sh): TARMAC_HELPER_IMAGE if it's pinned by
// digest, else alpine/socat by its tag.
func helperImage() string {
	if ref := strings.TrimSpace(os.Getenv("TARMAC_HELPER_IMAGE")); pinnedImageRef.MatchString(ref) {
		return ref
	}
	return registryRelayImage
}

// warnUnpinnedHelper says, at start-up, when the helper is pulled by a tag that could
// be moved rather than by digest.
func warnUnpinnedHelper() {
	ref := strings.TrimSpace(os.Getenv("TARMAC_HELPER_IMAGE"))
	switch {
	case ref == "":
		slog.Warn("TARMAC_HELPER_IMAGE isn't set: the nodes' privileged helper is pulled by tag; pin it by digest", "image", registryRelayImage)
	case !pinnedImageRef.MatchString(ref):
		slog.Error("TARMAC_HELPER_IMAGE isn't pinned by digest (name@sha256:...); ignoring it", "image", ref, "using", registryRelayImage)
	}
}
