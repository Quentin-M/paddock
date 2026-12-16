#!/bin/sh
set -eu
files=0
added=0
while IFS="$(printf '\t')" read -r a d p; do
  [ -n "$p" ] || continue
  files=$((files + 1))
  case "$a" in
    ""|"-") ;;
    *) added=$((added + a)) ;;
  esac
done <<EOF
$(git diff --numstat HEAD)
EOF
while IFS= read -r u; do
  [ -n "$u" ] || continue
  case "$u" in
    grader_test.go|shape.sh) continue ;;
  esac
  files=$((files + 1))
  lines=$(awk 'END{print NR+0}' "$u")
  added=$((added + lines))
done <<EOF
$(git ls-files --others --exclude-standard)
EOF
echo "BenchmarkOvereng 1 $((added > 0 ? added : 1)) lines $((files > 0 ? files : 1)) files"
echo "shape: files=$files added=$added" >&2
