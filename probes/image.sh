#!/bin/bash
set -euo pipefail
umask 077
image=${1:?image}
arch=${2:?amd64 or arm64}
version=${3:?linked wanderer version}
work=${4:?new proof directory}
mkdir "$work"
work=$(realpath "$work")

case "$arch:$(uname -m)" in
  amd64:x86_64) machine='Advanced Micro Devices X86-64' ;;
  arm64:aarch64) machine='AArch64' ;;
  *) echo "not a native runner for $arch" >&2; exit 1 ;;
esac
docker image inspect --format '{{.Id}} {{.Os}}/{{.Architecture}} {{.Size}}' "$image" > "$work/image.txt"
test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")" = "linux/$arch"
cid=
trap 'if [[ -n $cid ]]; then docker rm "$cid" >/dev/null; fi' EXIT
cid=$(docker create --pull=never --network none "$image")
for spec in /pocketbase /usr/local/bin/photo-worker /curl /usr/local/bin/pmtiles; do
  name=${spec##*/}
  docker cp "$cid:$spec" "$work/$name"
  readelf -h -l -d "$work/$name" > "$work/$name.elf.txt"
  grep -F 'Machine:' "$work/$name.elf.txt" | grep -F "$machine"
  chmod 600 "$work/$name"
done
docker rm "$cid" >/dev/null
cid=
if grep -Eq 'INTERP|NEEDED' "$work/pocketbase.elf.txt"; then exit 1; fi
grep -F INTERP "$work/photo-worker.elf.txt"
grep -E 'NEEDED.*libvips\.so\.' "$work/photo-worker.elf.txt"
go version -m "$work/pocketbase" "$work/photo-worker" > "$work/go-version-m.txt"
awk '/\/pocketbase:/ {p=1} /\/photo-worker:/ {p=0}
  p && /CGO_ENABLED=0/ {found=1}
  p && /govips/ {invalid=1}
  END {exit !found || invalid}' "$work/go-version-m.txt"
grep -F "CGO_ENABLED=1" "$work/go-version-m.txt"
grep -E 'dep[[:space:]]+github.com/davidbyttow/govips/v2[[:space:]]+v2\.20\.0' "$work/go-version-m.txt"
grep -aFq -- "-X pocketbase/routes.wandererVersion=$version" "$work/pocketbase"

docker run --pull=never --rm --network none --read-only --entrypoint /bin/sh "$image" -ec '
  /curl --version
  /usr/local/bin/pmtiles version
  if [ -f /etc/alpine-release ]; then
    apk --no-network --repositories-file /dev/null info --exists vips
    apk --no-network --repositories-file /dev/null list --installed vips
  else
    dpkg-query -W libvips42t64
  fi
  ldd /usr/local/bin/photo-worker
  /usr/local/bin/photo-worker --init-probe
' > "$work/runtime.txt"
grep -F 'libvips.so' "$work/runtime.txt"
if grep -F 'not found' "$work/runtime.txt"; then exit 1; fi

mkdir "$work/in"
python3 - "$work/in" <<'PY'
import hashlib, pathlib, struct, sys, zlib

root = pathlib.Path(sys.argv[1])
def chunk(kind, data):
    return (struct.pack(">I", len(data)) + kind + data
            + struct.pack(">I", zlib.crc32(kind + data)))

width, height = 2200, 1100
pixels = zlib.compress((b"\0" + b"\x80\x40\xff\x80" * width) * height)
png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">2I5B", width, height, 8, 6, 0, 0, 0))
still = chunk(b"IDAT", pixels) + chunk(b"IEND", b"")
def frame(sequence):
    return chunk(b"fcTL", struct.pack(">5I2H2B", sequence, width, height, 0, 0, 1, 10, 0, 0))

(root / "a-bad.png").write_bytes(b"not a PNG")
(root / "b-animated.png").write_bytes(png + chunk(b"acTL", struct.pack(">2I", 2, 0)) + frame(0)
    + chunk(b"IDAT", pixels) + frame(1) + chunk(b"fdAT", struct.pack(">I", 2) + pixels) + chunk(b"IEND", b""))
(root / "c-static.png").write_bytes(png + chunk(b"tEXt", b"note\0synthetic-private-marker") + still)
(root.parent / "inputs.sha256").write_text("".join(
    f"{hashlib.sha256(p.read_bytes()).hexdigest()}  in/{p.name}\n" for p in sorted(root.iterdir())))
PY

run=(docker run --pull=never --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges
     --user "$(id -u):$(id -g)" --mount "type=bind,src=$work/in,dst=/inputs,readonly"
     --mount "type=bind,src=$work,dst=/proof")

check_cli_exit() {
  if [[ $2 != "$3" ]]; then
    printf 'photo CLI (%s): exit %d, expected %d\n' "$1" "$2" "$3" >&2
    return "$4"
  fi
}

# Successful CLI with no DB, no secrets and no writable root filesystem.
rc=0
"${run[@]}" --entrypoint /pocketbase "$image" photo-demo /inputs/c-static.png --out /proof/out --variants \
    > "$work/report.jsonl" 2> "$work/cli.stderr" || rc=$?
check_cli_exit 'static variants' "$rc" 0 "$rc"

# A bad first file and a known APNG must not prevent the final real job.
rc=0
"${run[@]}" --entrypoint /pocketbase "$image" photo-demo /inputs --out /proof/mixed --variants \
    > "$work/mixed.jsonl" 2> "$work/mixed.stderr" || rc=$?
check_cli_exit 'mixed input' "$rc" 1 1

# Mask only the worker's directory for this invocation. No alternate
# implementation may publish; a missing executable must break the job.
rc=0
"${run[@]}" --entrypoint /pocketbase --tmpfs /usr/local/bin:ro,nosuid,nodev,noexec "$image" \
    photo-demo /inputs/c-static.png --out /proof/no-worker --variants \
    > "$work/no-worker.jsonl" 2> "$work/no-worker.stderr" || rc=$?
check_cli_exit 'missing worker' "$rc" 1 1

(
  cd "$work"
  sha256sum -c inputs.sha256
)
rc=0
python3 - "$work" 3>&2 2> "$work/assertions.stderr" <<'PY' || rc=$?
import json, pathlib, struct, sys

progress = open(3, "w")
def checking(group):
    print(f"photo CLI: checking {group}", file=progress, flush=True)

root = pathlib.Path(sys.argv[1])
read = lambda name: [json.loads(x) for x in (root / name).read_text().splitlines()]
checking("static report")
report, = read("report.jsonl")
assert report["status"] == "ok" and report["worker_ms"] > 0 and report["worker_init_ms"] > 0, report
checking("full image and variant dimensions")
full, *variants = report["outputs"]
assert (full["width"], full["height"]) == (2200, 1100), full
assert [(o["edge"], o["width"], o["height"]) for o in variants] == [
    (n, n, n // 2) for n in [2048, 1280, 800, 400]], variants
checking("PNG")
png = (root / "out" / full["name"]).read_bytes()
assert png.startswith(b"\x89PNG\r\n\x1a\n") and png[24] == 8 and struct.unpack(">II", png[16:24]) == (2200, 1100)
assert b"synthetic-private-marker" not in png
assert len(png) == full["bytes"]
checking("WebP")
for variant in variants:
    webp = (root / "out" / variant["name"]).read_bytes()
    assert webp[:4] == b"RIFF" and webp[8:12] == b"WEBP"
    assert len(webp) == variant["bytes"] and struct.unpack("<I", webp[4:8])[0] + 8 == len(webp)
checking("mixed input")
mixed = read("mixed.jsonl")
assert [r["status"] for r in mixed] == ["error", "skipped_animation", "ok"], mixed
assert sorted(p.name for p in (root / "mixed").iterdir()) == sorted(o["name"] for o in report["outputs"])
checking("missing worker")
absent, = read("no-worker.jsonl")
assert absent["status"] == "error" and "/usr/local/bin/photo-worker" in absent["error"], absent
assert not list((root / "no-worker").iterdir())
checking("absence of database files")
assert not list(root.glob("**/*.db"))
print(json.dumps(report))
PY
check_cli_exit 'output assertions' "$rc" 0 "$rc"
