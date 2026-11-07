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
	policySum      = policyDir + "/network-policy.sum"
	policyApplied  = policyDir + "/network-policy.applied"
	policyBoot     = policyDir + "/network-policy.sh"
	policyUnit     = "tarmac-network-policy"
	policyUnitFile = "/etc/systemd/system/" + policyUnit + ".service"
	policyInitFile = "/etc/init.d/" + policyUnit
)

// script is the shell script that puts the policy in place on a node. It finds the
// node's own networks, gateways and resolvers, makes sure the marking and anti-spoofing
// chains are jumped to, then replaces the TARMAC-* chains in one iptables-restore (raw
// and mangle before filter, so no connection begins unmarked between the two) and makes
// sure the filter chains are jumped to. If they changed, it drops the tracked
// connections containers had open, through NAT, to what's now denied. With the policy
// in effect, it notes its digest as applied (policyApplied). Then it saves the rules,
// with a boot-time unit that restores them before Docker starts, and last of all the
// digest again (policySum). The check compares both with the one it's given, so it
// tells a policy that changed from one in effect that can't be kept across a reboot.
func (p egressPolicy) script() string {
	return p.body() + kernelLimits(nodePidMax()) + saveDigest(policyApplied, p.digest()) + policyPersist() + saveDigest(policySum, p.digest()) +
		`echo "in place: denied $(echo $deny $nets $gws | wc -w) destinations"` + "\n"
}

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

// body is the script up to the policy being in effect, before it's saved.
func (p egressPolicy) body() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("set -eu")
	w("PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	w(`for t in iptables iptables-restore ip awk; do command -v "$t" >/dev/null || { echo "$t isn't installed" >&2; exit 3; }; done`)
	// The networks the host itself is on (not containers'), its containers' networks,
	// its gateways and its resolvers.
	// The host's own bridges named br-* (an uplink such as br-lan) aren't Docker's: the
	// policy treats them as the host's interfaces, not containers'.
	w(`uplinks=$(ip -o link show | awk -F': ' '{n=$2; sub(/@.*/, "", n); if(n~/^br-/ && n!~/%s/) print n}')`, dockerIfaceRE)
	w(`nets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d!="" && d!="lo" && d!~/%s/ && d!~/^(veth|vx-)/) print $1}')`, dockerIfaceRE)
	w(`ctrnets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d~/%s/) print $1}')`, dockerIfaceRE)
	w(`gws=$(ip -4 route show default | awk '{for(i=1;i<NF;i++) if($i=="via") print $(i+1)}')`)
	w(`ctrgws=$(ip -4 -o addr show | awk '$2~/%s/ {split($4,a,"/"); print a[1]}')`, dockerIfaceRE)
	w(`locals=$(ip -4 -o addr show | awk '$2!="lo" && $2!~/%s/ && $2!~/^(veth|vx-)/ {split($4,a,"/"); print a[1]}')`, dockerIfaceRE)
	w(`dns=$(cat /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | awk '$1=="nameserver" && $2~/^[0-9.]+$/ && $2!~/^127\./ {print $2}' | sort -u)`)
	w("deny=%q", strings.Join(p.Deny, " "))
	w("rules=$(")
	p.rules(w)
	w(")")
	b.WriteString(policyMarkFirst)
	w(`printf '%%s\n' "$rules" | iptables-restore -w --noflush 2>/dev/null || printf '%%s\n' "$rules" | iptables-restore --noflush`)
	b.WriteString(policyJumps)
	b.WriteString(policyMarkExisting)
	w(`changed=1; if [ -f %s ] && [ "$(cat %s)" = "$rules" ]; then changed=0; fi`, policyRules, policyRules)
	b.WriteString(policyFlush)
	return b.String()
}

// rules writes the commands that print the policy's chains, for iptables-restore.
// Container traffic (from the bridges) is checked in the -CTR chains, where every
// packet in a connection's original direction is: what a container itself started,
// even a connection it opened before the rules were there. Packets in the reply
// direction pass only on connections TARMAC-MARK marked as they began: those a
// container began (whose other direction these chains check), and those the node or
// the outside began with a handshake (the node's own connections, the edge reaching a
// published port). One that conntrack picked up mid-stream from the node's side (its next
// packet after the entry went) isn't marked, so a container can't turn a connection it
// opened itself into a reply that passes.
//
// UDP has no handshake, so a UDP exchange the node or the outside starts with a
// container is marked from its first packet, and the container's replies on it pass:
// from the port that was sent to, to the address and port that sent, nothing else
// (conntrack matches the whole tuple). That's what published UDP ports and the node's
// own queries need, so it stays.
//
// The host's own br-* bridges ($uplinks) are left out of every container rule: the
// traffic on them is the host's, and what containers send out through them is checked
// against the deny list like through any other interface.
func (p egressPolicy) rules(w func(string, ...any)) {
	// A container only sends from an address of the network it's on. One that sends
	// from any other (the node's, a gateway's, metadata's, another host's) is forging it,
	// to plant a "reply" for a sibling container's connection: the reverse-path check
	// drops it in raw's PREROUTING, before conntrack sees it, bridged between containers
	// or not. (Local addresses fail the check too.) rpfilter only works in PREROUTING,
	// so it has a chain of its own, not TARMAC-MARK, which OUTPUT also jumps to.
	w("echo '*raw'")
	w("echo ':TARMAC-SPOOF - [0:0]'")
	w(`for u in $uplinks; do echo "-A TARMAC-SPOOF -i $u -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-SPOOF -i %s -m rpfilter --invert -j DROP'", i)
	}
	w("echo COMMIT")
	w("echo '*mangle'")
	w("echo ':TARMAC-MARK - [0:0]'")
	w("echo '-A TARMAC-MARK -m conntrack ! --ctstate NEW -j RETURN'")
	w(`for u in $uplinks; do echo "-A TARMAC-MARK -i $u -p tcp ! --syn -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-MARK -i %s -j CONNMARK --set-xmark %s'", i, policyConnMark)
	}
	w("echo '-A TARMAC-MARK -p tcp ! --syn -j RETURN'")
	w("echo '-A TARMAC-MARK -j CONNMARK --set-xmark %s'", policyConnMark)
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
	w("echo '-A TARMAC-FORWARD-CTR -p icmp -m conntrack --ctstate RELATED -j RETURN'")
	w(`for d in $dns; do echo "-A TARMAC-FORWARD-CTR -d $d -p udp --dport 53 -j RETURN"; echo "-A TARMAC-FORWARD-CTR -d $d -p tcp --dport 53 -j RETURN"; done`)
	for _, port := range p.MirrorPorts {
		w("echo '-A TARMAC-FORWARD-CTR -i %s -p tcp -m conntrack --ctstate DNAT --ctorigdstport %d -j RETURN'", builderBridge, port)
	}
	// A port published on any of the node's addresses, reached from a container.
	w("echo '-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT'")
	// Out through one of the host's own bridges: the deny list applies.
	w(`for u in $uplinks; do for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -o $u -d $d -j REJECT"; done; done`)
	// To other containers: Docker's own rules decide, whatever the deny list says, so an
	// entry overlapping Docker's address pools can't cut traffic inside a network.
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-FORWARD-CTR -o %s -j RETURN'", i)
	}
	w(`for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`)
	// To the node itself: DNS, the storage relay (from the storage network) and the
	// mirrors (from the builders' network) only.
	w(`for u in $uplinks; do echo "-A TARMAC-INPUT -i $u -j RETURN"; done`)
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-INPUT -i %s -j TARMAC-INPUT-CTR'", i)
	}
	w("echo '-A TARMAC-INPUT-CTR -m conntrack --ctdir REPLY -m connmark --mark %s -j RETURN'", policyConnMark)
	w("echo '-A TARMAC-INPUT-CTR -p icmp -m conntrack --ctstate RELATED -j RETURN'")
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

// policyConnMark is the conntrack mark, one bit and its mask, on connections whose
// replies containers may send (TARMAC-MARK, in rules).
const policyConnMark = "0x400000/0x400000"

// dockerIfaceRE matches, as an awk regular expression, the host interfaces of Docker's
// networks: docker0, docker_gwbridge, user-defined bridges (br- and the first 12 hex
// digits of the network's ID) and the platform's fixed-name bridges (br-tm-...). Any
// other br-* interface is the host's own. (Spelled out: not every awk has {12}.)
var dockerIfaceRE = "^(docker0|docker_gwbridge|br-" + strings.Repeat("[0-9a-f]", 12) + "|br-tm-.+)$"

// policyMarkFirst notes whether marking is new on the node ($firstmark): whether
// TARMAC-MARK marks anything yet, not just whether it's there, since an apply that
// failed while restoring the rules leaves it empty. Then it makes sure the marking and
// anti-spoofing chains exist and are jumped to before the rules are restored:
// connections that begin while they are, are marked as they should be.
const policyMarkFirst = `firstmark=0; iptables -w -t mangle -S TARMAC-MARK 2>/dev/null | awk '/CONNMARK/ {f=1} END {exit !f}' || firstmark=1
iptables -w -t mangle -N TARMAC-MARK 2>/dev/null || true
iptables -w -t raw -N TARMAC-SPOOF 2>/dev/null || true
iptables -w -t mangle -C PREROUTING -j TARMAC-MARK 2>/dev/null || iptables -w -t mangle -I PREROUTING 1 -j TARMAC-MARK
iptables -w -t mangle -C OUTPUT -j TARMAC-MARK 2>/dev/null || iptables -w -t mangle -I OUTPUT 1 -j TARMAC-MARK
iptables -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || iptables -w -t raw -I PREROUTING 1 -j TARMAC-SPOOF
`

// policyMarkExisting marks, the first time marking is put in place on a node, the
// connections already open to one of its own addresses (the edge's to a published
// port, the API's pooled ones to a database), so their replies keep passing instead of
// all being cut at once. Those replies come from a container only through a published
// port: a container's own connection to the node is answered by the node, which these
// rules never check.
//
// Where Docker's userland proxy carries a published port (its default), the connection
// to the node's address ends at the proxy, which opens its own to the container from
// the node's address on the container's network ($ctrgws): those are marked too, for
// TCP only. Before the anti-spoofing chain, a container could have forged an entry
// from such an address; a forged TCP one is reset by the node at once, so nothing
// carries on through it, but a forged UDP one could, so UDP isn't marked.
const policyMarkExisting = `if [ "$firstmark" = 1 ] && command -v conntrack >/dev/null; then
  for l in $locals 127.0.0.1; do conntrack -U -d "$l" -m ` + policyConnMark + ` >/dev/null 2>&1 || true; done
  for g in $ctrgws; do conntrack -U -p tcp -s "$g" -m ` + policyConnMark + ` >/dev/null 2>&1 || true; done
fi
`

// policyJumps makes sure INPUT, DOCKER-USER and mangle's PREROUTING and OUTPUT (where
// connections begin) jump to the policy's chains. Docker
// keeps a DOCKER-USER chain that's already there, and jumps to it from FORWARD before
// its own rules accept container traffic, so at boot, before Docker starts, the chain
// is made here. A jump from FORWARD itself (where an earlier version put it) goes.
const policyJumps = `iptables -w -n -L DOCKER-USER >/dev/null 2>&1 || iptables -w -N DOCKER-USER
iptables -w -C DOCKER-USER -j TARMAC-FORWARD 2>/dev/null || iptables -w -I DOCKER-USER 1 -j TARMAC-FORWARD
iptables -w -C FORWARD -j DOCKER-USER 2>/dev/null || iptables -w -I FORWARD 1 -j DOCKER-USER
while iptables -w -D FORWARD -j TARMAC-FORWARD 2>/dev/null; do :; done
iptables -w -C INPUT -j TARMAC-INPUT 2>/dev/null || iptables -w -I INPUT 1 -j TARMAC-INPUT
iptables -w -t mangle -C PREROUTING -j TARMAC-MARK 2>/dev/null || iptables -w -t mangle -I PREROUTING 1 -j TARMAC-MARK
iptables -w -t mangle -C OUTPUT -j TARMAC-MARK 2>/dev/null || iptables -w -t mangle -I OUTPUT 1 -j TARMAC-MARK
iptables -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || iptables -w -t raw -I PREROUTING 1 -j TARMAC-SPOOF
`

// policyPersist saves the rules just applied and installs the boot-time unit that
// restores them: a systemd unit Docker's own unit requires (so the node's containers
// never come back without the policy), or an OpenRC service in the boot runlevel that
// Docker's service needs. The rules are written only when they changed ($changed). A
// node with neither, or whose Docker doesn't run from a unit or service it can find,
// can't keep the policy across a reboot: the script says so (starting "applied, but",
// policyNotKept) and fails with status 4, so the node's status shows it.
func policyPersist() string {
	return `mkdir -p ` + policyDir + `
if [ "$changed" = 1 ]; then printf '%s\n' "$rules" > ` + policyRules + `.new && mv -f ` + policyRules + `.new ` + policyRules + `; fi
cat > ` + policyBoot + `.new <<'TARMAC_EOF'
` + policyBootScript + `TARMAC_EOF
chmod 0755 ` + policyBoot + `.new && mv -f ` + policyBoot + `.new ` + policyBoot + `
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null; then
` + policyDockerUnit + `
  [ -n "$dunit" ] || { echo "` + policyNotKept + ` Docker's systemd unit isn't found, so it can't be restored before Docker starts after a reboot" >&2; exit 4; }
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
  [ -f /etc/init.d/docker ] || { echo "` + policyNotKept + ` Docker's OpenRC service isn't found, so it can't be restored before Docker starts after a reboot" >&2; exit 4; }
  cat > ` + policyInitFile + ` <<'TARMAC_EOF'
` + policyOpenRC + `TARMAC_EOF
  chmod 0755 ` + policyInitFile + `
  rc-update show boot 2>/dev/null | grep -qw ` + policyUnit + ` || rc-update add ` + policyUnit + ` boot >/dev/null
  grep -qs '^rc_need=.*` + policyUnit + `' /etc/conf.d/docker || echo 'rc_need="${rc_need:-} ` + policyUnit + `"' >> /etc/conf.d/docker
else
  echo "` + policyNotKept + ` neither systemd nor OpenRC is here to restore it after a reboot" >&2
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

// policyFlush drops, when the rules changed and conntrack is installed, the tracked
// connections from containers' networks to what's denied that go through NAT (their
// replies come back to one of the node's own addresses), so nothing a container had
// open carries on through it. The rules refuse those connections' packets anyway.
// Connections to the node itself aren't NATed and are left: dropping one would only let
// the node's next packet on it start a new entry, picked up mid-stream.
const policyFlush = `if [ "$changed" = 1 ] && command -v conntrack >/dev/null; then
` + policyCIDR + `
  for s in $ctrnets; do
    for d in $deny $nets $gws; do
      for l in $locals; do
        set -- $(cidr "$s") $(cidr "$d")
        conntrack -D -s "$1" --mask-src "$2" -d "$3" --mask-dst "$4" -q "$l" >/dev/null 2>&1 || true
      done
    done
  done
fi
`

// policyCIDR is a shell function that prints an address or CIDR as conntrack takes
// it: the address and its dotted mask.
const policyCIDR = `cidr() { echo "$1" | awk -F/ '{p=($2==""?32:$2); m=""; for(i=0;i<4;i++){b=(p>=8?8:(p>0?p:0)); p-=b; m=m (i?".":"") (256-2^(8-b))} print $1, m}'; }`

// policyBootScript restores the saved rules at boot, before Docker starts.
const policyBootScript = `#!/bin/sh
# Installed by tarmac: what containers on this node may reach. Restores the rules the
# platform last applied, before Docker starts the node's containers.
set -eu
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
iptables-restore -w --noflush < ` + policyRules + ` 2>/dev/null || iptables-restore --noflush < ` + policyRules + `
` + policyJumps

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
// as many rules in them as were last applied, the boot-time unit and Docker's need of
// it, and that what was last applied in full is policy p (its digest): if it's in
// effect but wasn't saved (policyApplied, not policySum), only its boot-time copy is
// missing (policyUnsaved). If anything is missing it says what and exits 5.
func (p egressPolicy) verifyScript() string {
	return strings.ReplaceAll(verifyTemplate, "@DIGEST@", p.digest())
}

// verifyTemplate is verifyScript's script, @DIGEST@ standing for the policy's digest.
const verifyTemplate = `set -u
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
missing=""
if ! [ "$(cat ` + policySum + ` 2>/dev/null)" = "@DIGEST@" ]; then
  if [ "$(cat ` + policyApplied + ` 2>/dev/null)" = "@DIGEST@" ]; then
    missing="$missing, ` + policyUnsaved + `"
  else
    missing="$missing, the current policy"
  fi
fi
iptables -w -C INPUT -j TARMAC-INPUT 2>/dev/null || missing="$missing, the INPUT jump"
iptables -w -C DOCKER-USER -j TARMAC-FORWARD 2>/dev/null || missing="$missing, the DOCKER-USER jump"
iptables -w -C FORWARD -j DOCKER-USER 2>/dev/null || missing="$missing, the FORWARD jump"
iptables -w -t mangle -C PREROUTING -j TARMAC-MARK 2>/dev/null || missing="$missing, the PREROUTING jump"
iptables -w -t mangle -C OUTPUT -j TARMAC-MARK 2>/dev/null || missing="$missing, the OUTPUT jump"
iptables -w -t raw -C PREROUTING -j TARMAC-SPOOF 2>/dev/null || missing="$missing, the anti-spoofing jump"
if [ -f ` + policyRules + ` ]; then
  want=$(grep -c '^-A TARMAC-' ` + policyRules + `)
  have=$( (iptables -w -S; iptables -w -t mangle -S; iptables -w -t raw -S) 2>/dev/null | grep -c '^-A TARMAC-')
  [ "$want" = "$have" ] || missing="$missing, rules ($have of $want)"
else
  missing="$missing, the saved rules"
fi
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
echo ok
`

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

// applyNetworkPolicy puts node n's policy in place.
func applyNetworkPolicy(ctx context.Context, n *node) error {
	out, err := runHelper(ctx, n, fleet.egressPolicyFor(n).script())
	if err != nil {
		return err
	}
	slog.Debug("network policy applied", "node", n.ID, "result", lastLine(out))
	return nil
}

// verifyNetworkPolicy checks that node n's policy is still in place.
func verifyNetworkPolicy(ctx context.Context, n *node) error {
	_, err := runHelper(ctx, n, fleet.egressPolicyFor(n).verifyScript())
	return err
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
