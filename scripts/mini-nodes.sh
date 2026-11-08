#!/usr/bin/env bash
# Keeps the remote cluster's Mac (the "mini" in var/nodes.json, over var/ssh/config) able
# to come back by itself: copies scripts/mini/nodes-up.sh there, installs a launch agent
# that runs it at login (starting the Colima nodes and putting the swarm right), and runs
# it now.
#
#   scripts/mini-nodes.sh            bring the nodes up, then install
#   scripts/mini-nodes.sh up         only bring the nodes up
#
# A launch agent runs when the Mac's user logs in, so turn on automatic login there
# (System Settings, Users & Groups) for the nodes to come back after a power cut too.
set -euo pipefail
cd "$(dirname "$0")/.."

host=${MINI_HOST:-mini}
ssh_mini() { ssh -F var/ssh/config "$host" "$@"; }

ssh_mini 'mkdir -p ~/.tarmac && cat > ~/.tarmac/nodes-up.sh && chmod 755 ~/.tarmac/nodes-up.sh' <scripts/mini/nodes-up.sh
ssh_mini '~/.tarmac/nodes-up.sh'

if [ "${1:-install}" = install ]; then
  ssh_mini 'bash -s' <<'EOF'
set -euo pipefail
label=dev.tarmac.nodes
plist=~/Library/LaunchAgents/$label.plist
mkdir -p ~/Library/LaunchAgents
cat >"$plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$label</string>
  <key>ProgramArguments</key><array><string>$HOME/.tarmac/nodes-up.sh</string></array>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key><string>$HOME/.tarmac/nodes-up.log</string>
  <key>StandardErrorPath</key><string>$HOME/.tarmac/nodes-up.log</string>
</dict>
</plist>
PLIST
# Loading it runs it once more now (RunAtLoad), which finds nothing left to do.
launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "$plist" 2>/dev/null || launchctl enable "gui/$(id -u)/$label"
echo "launch agent $label installed: the nodes come up at login (log: ~/.tarmac/nodes-up.log)"
EOF
fi
