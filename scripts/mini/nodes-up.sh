#!/usr/bin/env bash
# Brings a Mac's Colima nodes up and the Docker Swarm across them back in shape. Runs on
# that Mac (the mini): at login from the launch agent scripts/mini-nodes.sh installs, or
# by hand through it. Safe to run any time; it only changes what's wrong.
#
# Colima gives each VM two networks, neither fit for the swarm as it comes:
#  - col0 (vmnet, 192.168.64.x) keeps its address, but macOS isolates the VMs on it from
#    each other: each reaches the Mac, none reaches another.
#  - eth0 (Colima's shared user network, 192.168.5.x) connects the VMs, but its addresses
#    are handed out again on every boot, and two VMs can swap them. A swarm formed on
#    them breaks the first time the VMs restart: the workers dial a manager address that
#    now belongs to someone else, or to themselves.
# So each VM gets a fixed second address on eth0 (SWARM_NET.11, .12, ... in node order,
# from a netplan file of its own, so it's there at every boot before Docker starts), and
# the swarm lives on those. SWARM_NET is outside 10.0.0.0/8, where the swarm allocates
# its overlay networks.
set -euo pipefail
export PATH=/opt/homebrew/bin:/usr/local/bin:$PATH

read -r -a nodes <<<"${TARMAC_NODES:-node-1 node-2 node-3}"
net=${SWARM_NET:-192.168.77}
manager=${nodes[0]}

c() { colima ssh -p "$1" -- sudo "${@:2}"; }
addr() { echo "$net.$((11 + $1))"; } # the fixed address of the node at index $1
swarm() { c "$1" docker info --format "$2"; }

for n in "${nodes[@]}"; do
  if ! colima status -p "$n" >/dev/null 2>&1; then
    echo "starting $n"
    colima start "$n"
  fi
done

for i in "${!nodes[@]}"; do
  n=${nodes[$i]}
  want="network: {version: 2, ethernets: {eth0: {addresses: [$(addr "$i")/24]}}}"
  if [ "$(c "$n" cat /etc/netplan/60-tarmac-swarm.yaml 2>/dev/null)" != "$want" ]; then
    echo "giving $n the fixed address $(addr "$i")"
    printf '%s\n' "$want" | c "$n" sh -c 'umask 077; cat > /etc/netplan/60-tarmac-swarm.yaml && netplan apply'
  fi
done

mip=$(addr 0)
# The manager's address as the swarm keeps it (in its raft membership) is what workers
# dial after a restart, and nothing changes it once the swarm exists: a manager on any
# other address means making the swarm again. Tarmac keeps nothing in the swarm itself
# (no services); it makes each environment's overlay network again when it next needs it.
if [ "$(swarm "$manager" '{{.Swarm.LocalNodeState}}')" != active ] ||
  [ "$(c "$manager" docker node inspect self --format '{{.ManagerStatus.Addr}}')" != "$mip:2377" ]; then
  echo "making the swarm on $manager at $mip"
  for n in "${nodes[@]}"; do c "$n" docker swarm leave --force >/dev/null 2>&1 || true; done
  c "$manager" docker swarm init --advertise-addr "$mip" --data-path-addr "$mip" >/dev/null
fi

token=$(c "$manager" docker swarm join-token -q worker)
for i in "${!nodes[@]}"; do
  [ "$i" -eq 0 ] && continue
  n=${nodes[$i]}
  ip=$(addr "$i")
  want="active $ip $mip:2377"
  # A worker that just booted takes a few seconds to reconnect on its own.
  for _ in 1 2 3 4 5 6; do
    [ "$(swarm "$n" '{{.Swarm.LocalNodeState}} {{.Swarm.NodeAddr}} {{range .Swarm.RemoteManagers}}{{.Addr}}{{end}}')" = "$want" ] && break
    sleep 5
  done
  if [ "$(swarm "$n" '{{.Swarm.LocalNodeState}} {{.Swarm.NodeAddr}} {{range .Swarm.RemoteManagers}}{{.Addr}}{{end}}')" != "$want" ]; then
    echo "joining $n to the swarm at $ip"
    c "$n" docker swarm leave --force >/dev/null 2>&1 || true
    c "$n" docker swarm join --advertise-addr "$ip" --data-path-addr "$ip" --token "$token" "$mip:2377" >/dev/null
  fi
done

# Entries left behind by a node that rejoined: Down, with a Ready one of the same name.
c "$manager" docker node ls --format '{{.ID}} {{.Hostname}} {{.Status}}' | awk '
  $3 == "Ready" { ready[$2] = 1 } $3 == "Down" { down[$1] = $2 }
  END { for (id in down) if (ready[down[id]]) print id }' |
  while read -r id; do c "$manager" docker node rm "$id" >/dev/null && echo "removed stale node $id"; done

c "$manager" docker node ls
