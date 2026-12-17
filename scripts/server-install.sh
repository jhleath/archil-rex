#!/bin/sh
# Runs inside the rex-dispatch sandbox, as root: installs or updates
# rex-dispatch and what it needs, and runs it as a sandbox service. Rex
# reaches it at the usual Rex socket, so the host is just ssh://<sandbox>.
#
# Lines starting with "::step " name the step that is starting; install.sh
# shows them as progress.
set -eu

repo=${REX_DISPATCH_REPO:-jhleath/archil-rex}
export DEBIAN_FRONTEND=noninteractive

# Archil names the API key rex-dispatch makes after this machine.
hostname "${REX_DISPATCH_SANDBOX:-rex-dispatch}" 2>/dev/null || true

# From the dispatcher image (images/dispatcher) all of this is there already.
if ! command -v node >/dev/null || ! command -v python3 >/dev/null || ! command -v ssh >/dev/null; then
  echo "::step Updating packages"
  apt-get update -qq
  echo "::step Installing Node.js, ssh and Python"
  apt-get install -y -qq curl ca-certificates openssh-client nodejs npm python3 >/dev/null
fi

# Sandboxes have the Archil disk client at /usr/local/bin/archil, so the CLI
# goes in a place of its own.
if [ ! -x /opt/archil-cli/bin/archil ]; then
  echo "::step Installing the Archil CLI"
  npm install -g --silent --prefix /opt/archil-cli archil >/dev/null
fi

if ! command -v rex >/dev/null; then
  echo "::step Installing Rex"
  curl -fsSL https://pkgs.superlogical.com/rex/install.sh -o /tmp/rex-install.sh
  sh /tmp/rex-install.sh --tarball --channel preview >/dev/null
  command -v rex >/dev/null || { echo "Installing Rex failed." >&2; exit 1; }
fi

echo "::step Installing rex-dispatch"
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported machine: $(uname -m)" >&2; exit 1 ;;
esac
if [ -n "${REX_DISPATCH_BINARY:-}" ]; then
  cp "$REX_DISPATCH_BINARY" /usr/local/bin/rex-dispatch.new
else
  curl -fsSL -o /usr/local/bin/rex-dispatch.new \
    "https://github.com/$repo/releases/latest/download/rex-dispatch-linux-$arch"
fi
chmod 755 /usr/local/bin/rex-dispatch.new
mv /usr/local/bin/rex-dispatch.new /usr/local/bin/rex-dispatch

echo "::step Starting rex-dispatch"
# Its sign-in and sandboxes stay in the region it was installed from.
region_env=
[ -n "${REX_DISPATCH_REGION:-}" ] && region_env="--env ARCHIL_REGION=$REX_DISPATCH_REGION"
archil-sandbox services delete rex-dispatch >/dev/null 2>&1 || true
archil-sandbox services create rex-dispatch --dir /root $region_env \
    --env HOME=/root --env USER=root --env SHELL=/bin/bash --env LANG=C.UTF-8 \
    --env PATH=/root/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    -- /usr/local/bin/rex-dispatch -listen /root/.local/state/rex/run/server.sock \
       -address "ssh://${REX_DISPATCH_SANDBOX:-rex-dispatch}.archil" \
       -archil /opt/archil-cli/bin/archil >/dev/null
