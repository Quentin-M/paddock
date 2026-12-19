#!/usr/bin/env bash
# preview.sh <in.svg> [out.png]: render an omp infographic with a dark theme so you can read it back.
set -euo pipefail
in=$1 out=${2:-${1%.svg}.png}
chrome=${CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
vb=$(grep -o 'viewBox="[^"]*"' "$in" | head -1 | tr -d '"' | cut -d= -f2)
w=$(cut -d' ' -f3 <<<"$vb") h=$(cut -d' ' -f4 <<<"$vb")
sed -e 's/var(--fg)/#e6e9ef/g; s/var(--muted)/#8a93a6/g; s/var(--border)/#2c3446/g' \
    -e 's/var(--surface)/#151b28/g; s/var(--accent)/#5cc8ff/g; s/var(--success)/#3ddc97/g' \
    -e 's/var(--warning)/#f5c84c/g; s/var(--error)/#ff6b6b/g; s/var(--c1)/#7aa2f7/g' \
    -e 's/var(--c2)/#bb9af7/g; s/var(--c3)/#f7768e/g; s/var(--c4)/#e0af68/g' \
    -e 's/var(--c5)/#9ece6a/g; s/var(--c6)/#7dcfff/g' "$in" >"$tmp/p.svg"
grep -q 'var(--' "$tmp/p.svg" && { echo "preview: unknown theme var in $in" >&2; exit 1; }
grep -qiE '(fill|stroke)="#' "$in" && { echo "preview: hex color in $in; use theme vars" >&2; exit 1; }
"$chrome" --headless --disable-gpu --hide-scrollbars --window-size="${w%.*},${h%.*}" \
  --default-background-color=0d1117ff --screenshot="$out" "file://$tmp/p.svg" 2>/dev/null
echo "$out"
