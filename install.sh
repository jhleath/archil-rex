#!/bin/sh
# Installs rex-dispatch in your Archil account: one small sandbox that Rex
# connects to over ssh. Run it again to update.
#
#   curl -fsSL https://raw.githubusercontent.com/jhleath/archil-rex/main/install.sh | sh
#
# You need the Archil CLI, signed in:  npm install -g archil && archil login
set -eu

name=${REX_DISPATCH_SANDBOX:-rex-dispatch}
repo=${REX_DISPATCH_REPO:-jhleath/archil-rex}
ref=${REX_DISPATCH_REF:-main}
idle=${REX_DISPATCH_IDLE_SECONDS:-1800}
image=${REX_DISPATCH_IMAGE-ghcr.io/${repo%%/*}/archil-rex-dispatcher:latest}
host="ssh://$name.archil"
log=$(mktemp "${TMPDIR:-/tmp}/rex-dispatch-install.XXXXXX")
started=$(date +%s)

# ── Output ───────────────────────────────────────────────────────────────

if [ -t 1 ]; then
  tty=1
  B=$(printf '\033[1m') D=$(printf '\033[2m') G=$(printf '\033[32m') R=$(printf '\033[31m')
  C=$(printf '\033[36m') O=$(printf '\033[0m') EL=$(printf '\033[K')
else
  tty= B= D= G= R= C= O= EL=
fi

elapsed() { # seconds -> 7s or 1m 05s
  if [ "$1" -lt 60 ]; then echo "${1}s"; else printf '%dm %02ds' $(($1 / 60)) $(($1 % 60)); fi
}
spin_frame() {
  case $(($1 % 10)) in
    0) echo ⠋ ;; 1) echo ⠙ ;; 2) echo ⠹ ;; 3) echo ⠸ ;; 4) echo ⠼ ;;
    5) echo ⠴ ;; 6) echo ⠦ ;; 7) echo ⠧ ;; 8) echo ⠇ ;; *) echo ⠏ ;;
  esac
}
ok()   { printf '\r  %s✓%s %s %s%s%s%s\n' "$G" "$O" "$1" "$D" "${2:-}" "$O" "$EL"; }
fail() {
  printf '\r  %s✗ %s%s%s\n\n' "$R" "$1" "$O" "$EL"
  grep -v '^::step ' "$log" | grep -v '^\s*$' | tail -n 15 | sed 's/^/    /'
  printf '\n  The whole log is in %s\n\n' "$log"
  exit 1
}

# step LABEL COMMAND...: runs COMMAND with its output in the log, showing
# LABEL with a spinner and a timer. If COMMAND prints "::step NEXT", the
# current step is done and NEXT begins.
step() {
  label=$1; shift
  : >"$log.part"
  ("$@" >"$log.part" 2>&1) &
  pid=$!
  t0=$(date +%s) i=0 seen=0
  while :; do
    # Steps the command has announced since we last looked.
    n=$(grep -c '^::step ' "$log.part" 2>/dev/null || true)
    while [ "$seen" -lt "$n" ]; do
      seen=$((seen + 1))
      next=$(grep '^::step ' "$log.part" | sed -n "${seen}p" | cut -c8-)
      if [ "$seen" -gt 1 ] || [ -n "$label" ]; then
        [ -n "$label" ] && ok "$label" "$(elapsed $(($(date +%s) - t0)))"
      fi
      label=$next t0=$(date +%s)
    done
    kill -0 "$pid" 2>/dev/null || break
    if [ -n "$tty" ] && [ -n "$label" ]; then
      printf '\r  %s%s%s %s %s%s%s%s' "$C" "$(spin_frame $i)" "$O" "$label" "$D" "$(elapsed $(($(date +%s) - t0)))" "$O" "$EL"
    fi
    i=$((i + 1))
    sleep 0.1
  done
  status=0
  wait "$pid" || status=$?
  cat "$log.part" >>"$log"
  rm -f "$log.part"
  [ "$status" -eq 0 ] || fail "${label:-Installing} didn't work"
  [ -z "$label" ] || ok "$label" "$(elapsed $(($(date +%s) - t0)))"
}

# ── Checks ───────────────────────────────────────────────────────────────

printf '\n  %srex-dispatch%s  %s·  every Rex session in a sandbox of its own%s\n\n' "$B" "$O" "$D" "$O"

if ! command -v archil >/dev/null 2>&1; then
  printf '  rex-dispatch needs the Archil CLI. Install it, sign in, and run this again:\n\n'
  printf '    npm install -g archil && archil login\n\n'
  exit 1
fi
who=$(archil whoami 2>&1) || {
  printf '  Sign in to Archil first, then run this again:\n\n    archil login\n\n'
  exit 1
}
# rex-dispatch works in the region your CLI uses. Set ARCHIL_REGION (or
# pick a profile) to choose another.
region=${ARCHIL_REGION:-$(echo "$who" | sed -n 's/^ *Region *//p' | head -n 1)}
account=$(echo "$who" | sed -n 's/^ *Account *//p' | head -n 1)
ok "Signed in to Archil${account:+ as $account}" "${region:-default region}"

# ── The sandbox ──────────────────────────────────────────────────────────

# From the image, everything rex-dispatch needs is in the sandbox already.
# Without it (or if it can't be pulled) server-install.sh installs it all.
create_sandbox() {
  set -- archil sandbox create "$name" --vcpu-count 1 --mem-size-mib 2048 --idle-ttl-seconds "$idle" -o json
  if [ -n "$image" ] && "$@" --base-image "$image"; then
    return
  fi
  archil sandbox delete "$name" >/dev/null 2>&1 || true
  "$@"
}

status=$(archil sandbox get "$name" -o json 2>/dev/null | sed -n 's/.*"status": *"\([a-z]*\)".*/\1/p' | head -n 1)
case "$status" in
  "")
    # While Rex is connected, the connection keeps it running. Once nothing
    # is connected for $idle seconds it pauses, like your sessions' sandboxes;
    # the next time Rex connects resumes it in a few seconds.
    step "Creating the sandbox $name" create_sandbox ;;
  paused | pausing) step "Waking the sandbox $name" archil sandbox resume "$name" -o json ;;
  stopped | stopping) step "Starting the sandbox $name" archil sandbox start "$name" --yes -o json ;;
  *) ok "Found the sandbox $name" "updating it" ;;
esac

# Inside it: the steps of scripts/server-install.sh. A fresh sandbox may not
# have curl yet.
inside="command -v curl >/dev/null || { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl ca-certificates >/dev/null; }
curl -fsSL https://raw.githubusercontent.com/$repo/$ref/scripts/server-install.sh -o /tmp/rex-dispatch-install.sh
REX_DISPATCH_REPO=$repo REX_DISPATCH_SANDBOX=$name REX_DISPATCH_REGION=$region sh /tmp/rex-dispatch-install.sh"
step "Connecting to the sandbox" archil sandbox run "$name" -- sh -ec "$inside"

# ── Rex ──────────────────────────────────────────────────────────────────

step "Letting ssh reach your sandboxes" archil sandbox ssh-config --install
added=
if command -v rex >/dev/null 2>&1; then
  if rex hosts list 2>/dev/null | grep -q "$host"; then
    added=1
  elif rex hosts add "$name" "$host" >/dev/null 2>&1; then
    added=1
  fi
fi
[ -n "$added" ] && ok "Added the host to Rex" "$host"

# ── Done ─────────────────────────────────────────────────────────────────

rm -f "$log"
printf '\n  %s%sDone%s in %s. 🎉\n\n' "$G" "$B" "$O" "$(elapsed $(($(date +%s) - started)))"
if [ -z "$added" ]; then
  printf '  In Rex, choose %sAdd Host…%s and enter %s%s%s\n' "$B" "$O" "$C" "$host" "$O"
fi
printf '  In Rex, open the %s%s%s session on the %s%s%s host, and it walks you\n' "$B" "rex-dispatch" "$O" "$B" "$name" "$O"
printf '  through the rest: sign in to Archil, build your template, sign in to Claude.\n\n'
