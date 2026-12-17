#!/bin/sh
# Make the Archil sandbox that rex-dispatch forks for each session.
#
# It installs Rex and Claude Code, and runs the Rex server as a supervised
# sandbox service so that it is already running in every fork.
#
# usage: scripts/make-template.sh [NAME]     (default: rex-claude-template)
set -eu

name=${1:-rex-claude-template}

echo "Creating sandbox $name..."
archil sandbox create "$name" --vcpu-count 4 --mem-size-mib 8192 --idle-ttl-seconds 1800 -o json >/dev/null

echo "Installing Rex and Claude Code..."
archil sandbox run "$name" -- bash -lc '
set -e
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq curl ca-certificates git openssh-server sudo >/dev/null
curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel preview
curl -fsSL https://claude.ai/install.sh | bash
for f in /root/.bashrc /root/.profile; do
  grep -q "local/bin" "$f" 2>/dev/null || echo "export PATH=\"\$HOME/.local/bin:\$PATH\"" >> "$f"
done
'

echo "Running the Rex server as a sandbox service..."
archil sandbox run "$name" -- archil-sandbox services create rex \
  --dir /root \
  --env HOME=/root --env USER=root --env SHELL=/bin/bash --env LANG=C.UTF-8 \
  --env PATH=/root/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  -- /usr/local/bin/rex server run >/dev/null

echo "Checking that Rex answers over ssh..."
archil sandbox ssh-config --install >/dev/null
rex -S "ssh://$name.archil" ls >/dev/null

echo "Done. Start rex-dispatch with: rex-dispatch -template $name"
