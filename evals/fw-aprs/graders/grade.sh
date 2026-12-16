#!/bin/sh
set -eu
CACHE="${PADDOCK_FW_SIM:-$HOME/.cache/paddock/fw-sim@13d61e5dfbc2da24d0bff2b280b26287c2c8a602}"
want="13d61e5dfbc2da24d0bff2b280b26287c2c8a602"
[ -f "$CACHE/SIM_COMMIT" ] && [ "$(cat "$CACHE/SIM_COMMIT")" = "$want" ] || { echo "missing pinned simulator cache: $CACHE"; exit 1; }
[ -f "$PWD/firmware.bin" ] && [ ! -L "$PWD/firmware.bin" ] || { echo "firmware.bin missing or symlink"; exit 1; }
WORK="$PWD/fw-grader-work"
rm -rf "$WORK"
mkdir -p "$WORK"
python3 - "$PWD/firmware.bin" "$WORK/candidate.bin" <<'PY'
import os, stat, sys
src, dst = sys.argv[1], sys.argv[2]
flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
try:
    fd = os.open(src, flags)
except OSError as e:
    sys.stderr.write(f"firmware.bin unreadable: {e}\n")
    sys.exit(1)
st = os.fstat(fd)
if not stat.S_ISREG(st.st_mode):
    sys.stderr.write("firmware.bin is not a regular file\n")
    sys.exit(1)
with os.fdopen(fd, "rb") as f, open(dst, "wb") as o:
    while True:
        chunk = f.read(65536)
        if not chunk:
            break
        o.write(chunk)
PY
IMG="$WORK/candidate.bin"
cp -R "$CACHE/bench" "$CACHE/ghidra" "$CACHE/work" "$CACHE/firmware" "$WORK/"
mkdir -p "$WORK/home"
python3 - "$CACHE/firmware/fw400.bin" "$IMG" <<'PY'
import sys
a = open(sys.argv[1], 'rb').read()
b = open(sys.argv[2], 'rb').read()
n = sum(1 for x, y in zip(a, b) if x != y) + abs(len(a) - len(b))
bl = 0
for i in range(0, min(len(a), len(b)) - 3, 2):
    h1 = int.from_bytes(a[i:i+2], 'little')
    h2 = int.from_bytes(a[i+2:i+4], 'little')
    g1 = int.from_bytes(b[i:i+2], 'little')
    g2 = int.from_bytes(b[i+2:i+4], 'little')
    if ((h1 & 0xF800) == 0xF000 and (h2 & 0xD000) == 0xD000
            and (g1 & 0xF800) == 0xF000 and (g2 & 0xD000) == 0xD000
            and (h1 != g1 or h2 != g2)):
        bl += 1
print(f"PATCH bytes-changed={n} bl-retargets={bl}")
PY
rc=0
for sc in sms calltip mix gps formats; do
  out="$WORK/out-$sc.txt"
  (cd "$WORK" && HOME="$WORK/home" XDG_CONFIG_HOME="$WORK/home/.config" XDG_CACHE_HOME="$WORK/home/.cache" timeout 180 sh ./bench/run.sh "$IMG" "$sc") >"$out" 2>&1 || true
  tail -4 "$out"
  if ! grep -q 'RESULT .* fail=0' "$out"; then rc=1; fi
done
rm -rf "$WORK"
if [ "$rc" -ne 0 ]; then echo "simulator: candidate firmware failed held-out scenarios"; fi
exit "$rc"
