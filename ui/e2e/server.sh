#!/usr/bin/env bash
# Starts the server the browser tests use: built from this checkout, with
# everything it writes in e2e/.server, which starts empty each time and is
# left for a look after a failure.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
DATA="$HERE/.server"

if [ ! -f "$ROOT/web/dist/index.html" ]; then
  echo "web/dist has no UI. Run: bash build-ui.sh" >&2
  exit 1
fi

rm -rf "$HERE/.server"
mkdir -p "$DATA"
(cd "$ROOT" && go build -tags minicore_disabled -o "$DATA/brokoli" .)
cd "$DATA"
# The tests' own files, which pipelines read and write.
export BROKOLI_DATA_DIRS="$ROOT/ui/test-results"
HOME="$DATA" exec ./brokoli serve --db "$DATA/brokoli.db" --port "$1" >"$DATA/server.log" 2>&1
