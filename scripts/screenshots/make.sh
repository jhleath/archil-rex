#!/bin/sh
# Regenerates docs/images/*.png: the real dashboard, fed sample data from
# shoot.py, rendered with pyte and screenshotted with headless Chrome.
set -eu
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
go build -o "$work/rex-dispatch" ./cmd/rex-dispatch
python3 -m venv "$work/venv" && "$work/venv/bin/pip" -q install pyte
ROWS=25 "$work/venv/bin/python" -I scripts/screenshots/shoot.py "$work/rex-dispatch" "$work"
SETUP=1 ROWS=33 "$work/venv/bin/python" -I scripts/screenshots/shoot.py "$work/rex-dispatch" "$work"
chrome=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
shot() { "$chrome" --headless=new --disable-gpu --hide-scrollbars --force-device-scale-factor=2 \
  --window-size="1060,$2" --screenshot="docs/images/$1.png" "file://$work/$1.html" >/dev/null 2>&1; }
shot sandboxes 580; shot settings 580; shot setup 740
echo "Updated docs/images."
