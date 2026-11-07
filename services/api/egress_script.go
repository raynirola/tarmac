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
	policyBoot     = policyDir + "/network-policy.sh"
	policyUnit     = "tarmac-network-policy"
	policyUnitFile = "/etc/systemd/system/" + policyUnit + ".service"
	policyInitFile = "/etc/init.d/" + policyUnit
)

// script is the shell script that puts the policy in place on a node. It finds the
// node's own networks, gateways and resolvers, replaces the TARMAC-* chains in one
// iptables-restore and makes sure they're jumped to. If they changed, it drops the
// tracked connections containers had open, through NAT, to what's now denied. Then it
// saves them, with a boot-time unit that restores them before Docker starts, and last
// of all the policy's digest, which the check compares with the one it's given.
func (p egressPolicy) script() string {
	return p.body() +
		"printf '%s\\n' " + p.digest() + " > " + policySum + ".new && mv -f " + policySum + ".new " + policySum + "\n" +
		`echo "in place: denied $(echo $deny $nets $gws | wc -w) destinations"` + "\n"
}

// digest identifies the policy the platform wants on a node: a hash of everything
// that puts it in place (the node's own networks are found there, as it's applied).
func (p egressPolicy) digest() string {
	sum := sha256.Sum256([]byte(p.body()))
	return hex.EncodeToString(sum[:])
}

// body is the script up to its last steps: saving the policy's digest and saying so.
func (p egressPolicy) body() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("set -eu")
	w("PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	w(`for t in iptables iptables-restore ip awk; do command -v "$t" >/dev/null || { echo "$t isn't installed" >&2; exit 3; }; done`)
	// The networks the host itself is on (not containers'), its containers' networks,
	// its gateways and its resolvers.
	w(`nets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d!="" && d!="lo" && d!="docker0" && d!="docker_gwbridge" && d!~/^(br-|veth|vx-)/) print $1}')`)
	w(`ctrnets=$(ip -4 route show scope link proto kernel | awk '{d=""; for(i=1;i<NF;i++) if($i=="dev") d=$(i+1); if(d=="docker0" || d=="docker_gwbridge" || d~/^br-/) print $1}')`)
	w(`gws=$(ip -4 route show default | awk '{for(i=1;i<NF;i++) if($i=="via") print $(i+1)}')`)
	w(`locals=$(ip -4 -o addr show | awk '$2!="lo" && $2!="docker0" && $2!="docker_gwbridge" && $2!~/^(br-|veth|vx-)/ {split($4,a,"/"); print a[1]}')`)
	w(`dns=$(cat /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null | awk '$1=="nameserver" && $2~/^[0-9.]+$/ && $2!~/^127\./ {print $2}' | sort -u)`)
	w("deny=%q", strings.Join(p.Deny, " "))
	w("rules=$(")
	p.rules(w)
	w(")")
	w(`printf '%%s\n' "$rules" | iptables-restore -w --noflush 2>/dev/null || printf '%%s\n' "$rules" | iptables-restore --noflush`)
	b.WriteString(policyJumps)
	w(`changed=1; if [ -f %s ] && [ "$(cat %s)" = "$rules" ]; then changed=0; fi`, policyRules, policyRules)
	b.WriteString(policyFlush)
	b.WriteString(policyPersist())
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
func (p egressPolicy) rules(w func(string, ...any)) {
	// A container only sends from an address of the network it's on. One that sends
	// from any other (the node's, a gateway's, metadata's, another host's) is forging it,
	// to plant a "reply" for a sibling container's connection: the reverse-path check
	// drops it in raw's PREROUTING, before conntrack sees it, bridged between containers
	// or not. (Local addresses fail the check too.) rpfilter only works in PREROUTING,
	// so it has a chain of its own, not TARMAC-MARK, which OUTPUT also jumps to.
	w("echo '*raw'")
	w("echo ':TARMAC-SPOOF - [0:0]'")
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-SPOOF -i %s -m rpfilter --invert -j DROP'", i)
	}
	w("echo COMMIT")
	w("echo '*mangle'")
	w("echo ':TARMAC-MARK - [0:0]'")
	w("echo '-A TARMAC-MARK -m conntrack ! --ctstate NEW -j RETURN'")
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
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-FORWARD -i %s -j TARMAC-FORWARD-CTR'", i)
	}
	w("echo '-A TARMAC-FORWARD-CTR -m conntrack --ctdir REPLY -m connmark --mark %s -j RETURN'", policyConnMark)
	w("echo '-A TARMAC-FORWARD-CTR -p icmp -m conntrack --ctstate RELATED -j RETURN'")
	w(`for d in $dns; do echo "-A TARMAC-FORWARD-CTR -d $d -p udp --dport 53 -j RETURN"; echo "-A TARMAC-FORWARD-CTR -d $d -p tcp --dport 53 -j RETURN"; done`)
	for _, port := range p.MirrorPorts {
		w("echo '-A TARMAC-FORWARD-CTR -i docker0 -p tcp -m conntrack --ctstate DNAT --ctorigdstport %d -j RETURN'", port)
	}
	// A port published on any of the node's addresses, reached from a container.
	w("echo '-A TARMAC-FORWARD-CTR -m conntrack --ctstate DNAT -j REJECT'")
	// To other containers: Docker's own rules decide, whatever the deny list says, so an
	// entry overlapping Docker's address pools can't cut traffic inside a network.
	for _, i := range containerIfaces {
		w("echo '-A TARMAC-FORWARD-CTR -o %s -j RETURN'", i)
	}
	w(`for d in $deny $nets $gws; do echo "-A TARMAC-FORWARD-CTR -d $d -j REJECT"; done`)
	// To the node itself: DNS, the storage relay (from the storage network) and the
	// mirrors (from the default bridge) only.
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
		w("echo '-A TARMAC-INPUT-CTR -i docker0 -p tcp --dport %d -j RETURN'", port)
	}
	w("echo '-A TARMAC-INPUT-CTR -j REJECT'")
	w("echo COMMIT")
}

// policyConnMark is the conntrack mark, one bit and its mask, on connections whose
// replies containers may send (TARMAC-MARK, in rules).
const policyConnMark = "0x400000/0x400000"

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
// restores them: a systemd unit Docker requires (so the node's containers never come
// back without the policy), or an OpenRC service that starts before docker. The rules
// are written only when they changed ($changed). A node with neither can't keep the policy
// across a reboot: the script says so and fails, so the node's status shows it.
func policyPersist() string {
	return `mkdir -p ` + policyDir + `
if [ "$changed" = 1 ]; then printf '%s\n' "$rules" > ` + policyRules + `.new && mv -f ` + policyRules + `.new ` + policyRules + `; fi
cat > ` + policyBoot + `.new <<'TARMAC_EOF'
` + policyBootScript + `TARMAC_EOF
chmod 0755 ` + policyBoot + `.new && mv -f ` + policyBoot + `.new ` + policyBoot + `
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null; then
  cat > ` + policyUnitFile + `.new <<'TARMAC_EOF'
` + policySystemdUnit + `TARMAC_EOF
  if [ "$(cat ` + policyUnitFile + `.new)" != "$(cat ` + policyUnitFile + ` 2>/dev/null)" ]; then
    mv -f ` + policyUnitFile + `.new ` + policyUnitFile + `
    systemctl daemon-reload
  else
    rm -f ` + policyUnitFile + `.new
  fi
  systemctl is-enabled --quiet ` + policyUnit + `.service 2>/dev/null || systemctl enable --quiet ` + policyUnit + `.service
elif command -v rc-update >/dev/null; then
  cat > ` + policyInitFile + ` <<'TARMAC_EOF'
` + policyOpenRC + `TARMAC_EOF
  chmod 0755 ` + policyInitFile + `
  rc-update add ` + policyUnit + ` boot >/dev/null 2>&1 || true
else
  echo "applied, but neither systemd nor OpenRC is here to restore it after a reboot" >&2
  exit 4
fi
`
}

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

// policyOpenRC is the boot script as an OpenRC service, for nodes without systemd.
const policyOpenRC = `#!/sbin/openrc-run
description="tarmac: what containers on this node may reach"
depend() { need localmount; before net docker containerd; }
start() { /bin/sh ` + policyBoot + `; }
`

// verifyScript checks that a node's policy is still in place: the jumps to its chains,
// as many rules in them as were last applied, the boot-time unit, and that what was
// last applied in full is policy p (its digest). If anything is missing it says what
// and exits 5.
func (p egressPolicy) verifyScript() string {
	return strings.Replace(verifyTemplate, "@DIGEST@", p.digest(), 1)
}

// verifyTemplate is verifyScript's script, @DIGEST@ standing for the policy's digest.
const verifyTemplate = `set -u
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
missing=""
[ "$(cat ` + policySum + ` 2>/dev/null)" = "@DIGEST@" ] || missing="$missing, the current policy"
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
elif command -v rc-update >/dev/null; then
  [ -x ` + policyInitFile + ` ] || missing="$missing, the boot-time service"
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

// helperImage is the image of the privileged helper and the storage relay (alpine
// with socat: busybox's nsenter and sh): TARMAC_HELPER_IMAGE if it's pinned by digest,
// else alpine/socat by its tag.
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
