#!/bin/sh
# paddock: build the launcher into the state dir when its sources change, then exec it.
set -eu
SRC=$(cd "$(dirname "$0")" && pwd -P)
ROOT=$(dirname "$SRC")
STATE=${HARNESS_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/harness}
BIN=$STATE/bin/paddock
if [ ! -x "$BIN" ] || [ -n "$(find "$SRC" -type f -newer "$BIN" | head -n 1)" ]; then
  (cd "$SRC" && go build -o "$BIN.$$" . && mv -f "$BIN.$$" "$BIN")
fi
HARNESS_ROOT=${HARNESS_ROOT:-$ROOT} exec "$BIN" "$@"
