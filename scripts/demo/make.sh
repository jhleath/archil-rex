#!/bin/sh
# Records docs/images/demo.gif from the real dashboard (see demo.py).
set -eu
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
go build -o "$work/rex-dispatch" ./cmd/rex-dispatch
python3 -m venv "$work/venv" && "$work/venv/bin/pip" -q install pyte pillow
"$work/venv/bin/python" -I scripts/demo/demo.py "$work/rex-dispatch" "$work"
cp "$work/demo.gif" docs/images/demo.gif
ls -la docs/images/demo.gif
