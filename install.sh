#!/bin/sh
# Installs rex-dispatch in your Archil account: one small, always-on sandbox
# that Rex connects to over ssh. Run it again to update.
#
#   curl -fsSL https://raw.githubusercontent.com/jhleath/archil-rex/main/install.sh | sh
#
# You need the Archil CLI, signed in:  npm install -g archil && archil login
set -eu

name=${REX_DISPATCH_SANDBOX:-rex-dispatch}
repo=${REX_DISPATCH_REPO:-jhleath/archil-rex}
ref=${REX_DISPATCH_REF:-main}

if ! command -v archil >/dev/null 2>&1; then
  echo "rex-dispatch needs the Archil CLI. Install it, sign in, and run this again:" >&2
  echo "  npm install -g archil && archil login" >&2
  exit 1
fi
if ! archil whoami >/dev/null 2>&1; then
  echo "Sign in to Archil first, then run this again:  archil login" >&2
  exit 1
fi

# rex-dispatch works in the region your CLI uses, which is where its sandbox
# goes. Set ARCHIL_REGION (or pick a profile) to choose another.
idle=${REX_DISPATCH_IDLE_SECONDS:-1800}
region=${ARCHIL_REGION:-$(archil whoami 2>&1 | sed -n 's/^ *Region *//p' | head -n 1)}
echo "Using the Archil region ${region:-(default)}."

status=$(archil sandbox get "$name" -o json 2>/dev/null | sed -n 's/.*"status": *"\([a-z]*\)".*/\1/p' | head -n 1)
case "$status" in
  "")
    echo "Creating the sandbox $name (1 vCPU, 2 GB)…"
    # While Rex is connected, the connection keeps it running. Once nothing
    # is connected for $idle seconds it pauses, as your sessions' sandboxes
    # do; the next time Rex connects resumes it in a few seconds.
    archil sandbox create "$name" --vcpu-count 1 --mem-size-mib 2048 \
      --idle-ttl-seconds "$idle" -o json >/dev/null ;;
  paused|pausing) echo "Resuming ${name}…"; archil sandbox resume "$name" -o json >/dev/null ;;
  stopped|stopping) echo "Starting ${name}…"; archil sandbox start "$name" --yes -o json >/dev/null ;;
  *) echo "Updating ${name}…" ;;
esac

echo "Installing rex-dispatch in it…"
# A fresh sandbox may not have curl yet.
archil sandbox run "$name" -- sh -c "command -v curl >/dev/null || { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl ca-certificates >/dev/null; }; curl -fsSL https://raw.githubusercontent.com/$repo/$ref/scripts/server-install.sh -o /tmp/rex-dispatch-install.sh && REX_DISPATCH_REPO=$repo REX_DISPATCH_SANDBOX=$name REX_DISPATCH_REGION=$region sh /tmp/rex-dispatch-install.sh"

archil sandbox ssh-config --install >/dev/null 2>&1
host="ssh://$name.archil"
if command -v rex >/dev/null 2>&1 && ! rex hosts list 2>/dev/null | grep -q "$host"; then
  rex hosts add archil "$host" >/dev/null 2>&1 || true
fi

echo
echo "Done. In Rex, choose Add Host… and enter:"
echo
echo "    $host"
echo
echo "Then open the rex-dispatch session on that host and follow the steps there."
