#!/usr/bin/env bash
# Third-party skills in skills/, kept in sync with upstream by a 3-way merge:
#
#   base   = upstream at the pinned rev        ours = skills/ as it is
#   theirs = upstream at the new rev           result = base + our edits + their changes
#
# Our edits live in the tree itself; `diff` prints them against the pinned upstream.
#
#   skills/vendor.sh update <source|all> [rev]   merge upstream rev (default: its HEAD), bump the pin
#   skills/vendor.sh diff   <source|all>         the edits we carry on top of the pinned upstream
set -euo pipefail

# Pins. `update` rewrites the rev column; `-` means not vendored yet.
# name      rev                                       repo
SOURCES='
pstack      eae858f3b0c8f6feb1cc2b37095d13133261fc58  https://github.com/cursor/plugins
rethink     e26e872850de59db8bfe0ee6ac65184aa407fe57  https://gist.github.com/STRML/933e0c0be07ef7f36310daec2f4e7a38
ambition    3469b24ae0713487e48d4121e47cdd81fc1fde68  https://gist.github.com/STRML/c8518592c24f55f7ca9e3face517003f
refine      8f2977f552e24e0171cbe5710f15560c23e51658                                         https://github.com/STRML/refine
swarm       dc8dcf57ff233be47efd22805b2d416ebee134b4  https://github.com/STRML/swarm
'

# Upstream path -> skills/ path. `dir/*` maps every dir under it to the same name here. An upstream
# license maps to the one skills/LICENSE: `update` checks its copyright line and text are there.
# swarm's headroom/ is left out: it scores subscription quotas, and every model here goes through
# the gateway. Retiring swarm also takes config/swarm.yaml, the swarm lines in config/devenv.nix,
# and infra/nix conf/swarm.nix with its import in src/home.nix.
# name      upstream path        skills/ path
MAPS='
pstack      pstack/skills/*      *
pstack      pstack/agents        poteto-mode/references/agents
pstack      pstack/LICENSE       LICENSE
rethink     rethink.md           rethink/SKILL.md
ambition    SKILL.md             ambition/SKILL.md
refine      skills/refine        refine
refine      LICENSE              LICENSE
swarm       skills/swarm         swarm
swarm       skills/rooms         swarm-rooms
swarm       LICENSE              LICENSE
'

# Upstream dirs a `/*` map skips. make-bot-ui wakes a Grok bot; pstack's swarm runs Cursor cloud
# agents, and STRML's holds the name; setup-pstack writes Cursor rules, paddock renders the
# models from pstack-sheet.yaml instead.
SKIP='pstack/skills/make-bot-ui pstack/skills/swarm pstack/skills/setup-pstack'

SKILLS=$(cd "$(dirname "$0")" && pwd)
SELF=$SKILLS/$(basename "$0")
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

die() { echo "vendor: $*" >&2; exit 1; }
names() { awk 'NF {print $1}' <<<"$SOURCES"; }
field() { awk -v n="$1" -v f="$2" '$1 == n {print $f}' <<<"$SOURCES"; }
maps() { awk -v n="$1" '$1 == n {print $2, $3}' <<<"$MAPS"; }
git_() { git -c user.name=vendor -c user.email=vendor@localhost -c commit.gpgsign=false "$@"; }

# fetch <name> <rev>: prints a checkout of the mapped upstream paths at rev.
fetch() {
  local dir=$WORK/up-$1-$2 repo
  [[ -d $dir ]] && { echo "$dir"; return; }
  repo=$(field "$1" 3)
  git init -q "$dir"
  git -C "$dir" remote add origin "$repo"
  # shellcheck disable=SC2046
  git -C "$dir" sparse-checkout set --no-cone $(maps "$1" | awk '{sub(/\/\*$/, "", $1); print "/" $1}')
  git -C "$dir" fetch -q --depth 1 --filter=blob:none origin "$2" 2>/dev/null ||
    git -C "$dir" fetch -q --filter=blob:none origin ||
    die "$1: cannot fetch $repo"
  git -C "$dir" -c advice.detachedHead=false checkout -q "$2" || die "$1: no rev $2 in $repo"
  echo "$dir"
}

latest() { git ls-remote "$(field "$1" 3)" HEAD | cut -f1; }

# roots <name> <checkout>: the skills/ paths a source owns at that checkout, one per line.
roots() {
  local src dst d
  while read -r src dst; do
    [[ $dst == LICENSE ]] && continue
    if [[ $src == */\* ]]; then
      for d in "$2/${src%/\*}"/*/; do
        [[ -d $d ]] || continue
        [[ " $SKIP " == *" ${src%/\*}/$(basename "$d") "* ]] && continue
        echo "$(basename "$d")"
      done
    elif [[ -e $2/$src ]]; then
      echo "$dst"
    else
      echo "vendor: $1: upstream has no $src" >&2
    fi
  done < <(maps "$1") | awk '{for (i = 1; i <= n; i++) if (index($0 "/", r[i] "/") == 1) next; r[++n] = $0; print}'
}

# put <from> <to>: copy a file or dir, the target becomes an exact copy.
put() {
  if [[ -d $1 ]]; then mkdir -p "$2" && rsync -a --delete "$1/" "$2/"
  else mkdir -p "$(dirname "$2")" && cp "$1" "$2"; fi
}

# untested <dir>: drop test/ and tests/ dirs; upstream's test suites are not ours to run.
untested() { find "$1" -path "$1/.git" -prune -o -type d \( -name test -o -name tests \) -prune -exec rm -rf {} +; }

# tree <name> <checkout> <out>: lay the upstream paths out as they sit under skills/.
tree() {
  local src dst d
  mkdir -p "$3"
  while read -r src dst; do
    [[ $dst == LICENSE ]] && continue
    if [[ $src == */\* ]]; then
      for d in "$2/${src%/\*}"/*/; do
        [[ -d $d ]] || continue
        [[ " $SKIP " == *" ${src%/\*}/$(basename "$d") "* ]] && continue
        put "${d%/}" "$3/$(basename "$d")"
      done
    elif [[ -e $2/$src ]]; then
      put "$2/$src" "$3/$dst"
    fi
  done < <(maps "$1")
  untested "$3"
}

# ours <out> <roots...>: our copy of the given roots.
ours() {
  local out=$1 r; shift
  mkdir -p "$out"
  for r in "$@"; do [[ -n $r && -e $SKILLS/$r ]] && put "$SKILLS/$r" "$out/$r"; done
  untested "$out"
  return 0
}

cmd_diff() {
  local name=$1 rev base
  rev=$(field "$name" 2)
  [[ $rev == - ]] && { echo "# $name: not vendored yet"; return; }
  base=$(fetch "$name" "$rev")
  tree "$name" "$base" "$WORK/diff-$name/upstream"
  # shellcheck disable=SC2046
  ours "$WORK/diff-$name/skills" $(roots "$name" "$base")
  echo "# $name @ ${rev:0:12}: our edits"
  (cd "$WORK/diff-$name" && diff -ruN upstream skills) || true
}

cmd_update() {
  local name=$1 old new base theirs m r conflicts dirty
  old=$(field "$name" 2)
  new=${2:-$(latest "$name")}
  [[ $new =~ ^[0-9a-f]{40}$ ]] || die "$name: need a full 40-char sha, got: $new"
  [[ $old == "$new" ]] && { echo "$name: already at ${new:0:12}"; return 0; }

  theirs=$(fetch "$name" "$new")
  local -a old_roots=() new_roots=()
  if [[ $old != - ]]; then
    base=$(fetch "$name" "$old")
    while read -r r; do old_roots+=("$r"); done < <(roots "$name" "$base")
  fi
  while read -r r; do new_roots+=("$r"); done < <(roots "$name" "$theirs")

  for r in "${new_roots[@]}"; do
    [[ " ${old_roots[*]} " == *" $r "* ]] && continue
    [[ -e $SKILLS/$r ]] && die "$name: upstream adds $r, but skills/$r is already ours; rename ours or add it to SKIP"
  done
  dirty=
  ((${#old_roots[@]})) && dirty=$(git -C "$SKILLS" status --porcelain -- "${old_roots[@]/#/$SKILLS/}")
  [[ -z $dirty ]] || die "$name: uncommitted changes under its skills; commit them first so the merge can be undone:
$dirty"

  m=$WORK/merge-$name
  git init -q "$m"
  [[ $old != - ]] && tree "$name" "$base" "$m"
  git -C "$m" add -A && git_ -C "$m" commit -q --allow-empty -m base
  git -C "$m" checkout -q -b theirs
  git -C "$m" rm -rq --ignore-unmatch . && tree "$name" "$theirs" "$m"
  git -C "$m" add -A && git_ -C "$m" commit -q --allow-empty -m theirs
  git -C "$m" checkout -q -b ours HEAD~1
  git -C "$m" rm -rq --ignore-unmatch . && ours "$m" "${old_roots[@]}"
  git -C "$m" add -A && git_ -C "$m" commit -q --allow-empty -m ours
  git_ -C "$m" -c merge.conflictStyle=diff3 merge -q --no-edit theirs >/dev/null 2>&1 || true
  conflicts=$(git -C "$m" diff --name-only --diff-filter=U)

  for r in $(printf '%s\n' "${old_roots[@]}" "${new_roots[@]}" | sort -u); do
    [[ -n $r ]] || continue
    if [[ -e $m/$r ]]; then put "$m/$r" "$SKILLS/$r"; else rm -rf "${SKILLS:?}/$r"; fi
  done
  perl -pi -e "s/^(\Q$name\E\s+)(?:[0-9a-f]{40}|-)(?=\s)/\${1}$new/" "$SELF"
  echo "$name: ${old:0:12} -> ${new:0:12}"
  [[ $name == pstack ]] && pstack_roles "$theirs"
  license "$name" "$theirs"

  [[ -z $conflicts ]] && return 0
  cat >&2 <<EOF

$name: our edits conflict with upstream in these files. The pin is already bumped, so the merge
cannot be rerun; resolve them in place:
$(sed 's|^|  skills/|' <<<"$conflicts")

For each file:
  1. <<<<<<< HEAD holds our edit, ||||||| the upstream text it was made on, ======= upstream's
     new text, up to >>>>>>> theirs.
  2. Keep upstream's new text and re-apply our edit to it. Drop our edit only where upstream now
     does the same thing.
  3. A file with no markers but listed here was deleted upstream after we edited it: keep it only
     if something still uses it.
Then check:
  grep -rln '^<<<<<<< \|^>>>>>>> ' skills/   # prints nothing
  skills/vendor.sh diff $name                # every edit left is one we mean to carry
EOF
  return 3
}

# license <name> <checkout>: warn unless skills/LICENSE carries the upstream copyright line and text.
license() {
  local src up
  src=$(maps "$1" | awk '$2 == "LICENSE" {print $1}')
  [[ -n $src ]] || return 0
  up=$2/$src
  [[ -f $up ]] || { echo "vendor: $1: upstream has no $src; check it is still licensed for us" >&2; return 0; }
  grep -qxF "$(grep -m1 '^Copyright' "$up")" "$SKILLS/LICENSE" &&
    diff -q <(sed '1,/^Copyright/d' "$up" | sed '/./,$!d') \
      <(awk 'c && !/^Copyright/; /^Copyright/ {c = 1}' "$SKILLS/LICENSE" | sed '/./,$!d') >/dev/null ||
    echo "vendor: $1: upstream $src changed; bring skills/LICENSE in line with it" >&2
}

# pstack_roles <checkout>: warn when upstream's pstack roles drift from pstack-sheet.yaml.
pstack_roles() {
  local up have
  up=$(awk '/^### 5/ {s = 1} s && /^```$/ {f++; next} f == 1 && /^[a-z][^#:]*: / {sub(/:.*/, ""); print}' \
    "$1/pstack/skills/setup-pstack/SKILL.md" 2>/dev/null | grep -vx 'description\|alwaysApply' | sort)
  have=$(awk '/^[^#[:space:]][^:]*: / {sub(/:.*/, ""); gsub(/"/, ""); print}' "$SKILLS/pstack-sheet.yaml" | grep -vx budget | sort)
  [[ -n $up && $up != "$have" ]] || return 0
  echo "pstack roles changed upstream; update skills/pstack-sheet.yaml:" >&2
  { diff <(echo "$have") <(echo "$up") || true; } | sed -n 's/^< /  - /p; s/^> /  + /p' >&2
}

case ${1:-} in
  diff | update)
    cmd=$1 target=${2:-}
    [[ -n $target ]] || die "usage: vendor.sh $cmd <$(names | paste -sd '|' -)|all>"
    [[ $target == all || -n $(field "$target" 1) ]] || die "unknown source: $target"
    [[ $target == all && -n ${3:-} ]] && die "a rev pins one source, not all"
    rc=0
    for n in $([[ $target == all ]] && names || echo "$target"); do
      "cmd_$cmd" "$n" ${3:+"$3"} || rc=$?
    done
    exit $rc
    ;;
  *) sed -n '2,10s/^# \{0,1\}//p' "$0"; exit 1 ;;
esac
