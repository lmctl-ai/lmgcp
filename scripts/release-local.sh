#!/usr/bin/env bash
# For testing, and for an emergency. The normal release is the ci workflow (.github/workflows/ci.yml).
#   scripts/release-local.sh [REF]             build, test and checksum REF (default HEAD)
#   scripts/release-local.sh --publish [REF]   the same, then tag, push the tag and create the GitHub release
# The version is REF's VERSION file and the notes are its CHANGELOG.md section. Files are left in
# ${LMGCP_RELEASE_DIR:-~/.cache/lmgcp-release}/v<version>/dist. --publish never changes an existing release.
set -euo pipefail

publish=0 ref=HEAD
for arg in "$@"; do
  case $arg in
    --publish) publish=1 ;;
    -*) echo "usage: $0 [--publish] [REF]" >&2; exit 2 ;;
    *) ref=$arg ;;
  esac
done

repo=$(cd "$(dirname "$0")/.." && pwd)
commit=$(git -C "$repo" rev-parse --verify "$ref^{commit}")
version=$(git -C "$repo" show "$commit:VERSION" | tr -d '[:space:]')
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "VERSION of $ref is not X.Y.Z: $version" >&2; exit 1; }
tag=v$version
notes=$(git -C "$repo" show "$commit:CHANGELOG.md" | awk -v h="## $tag" '$0 == h {on=1; next} /^## / {on=0} on')
[ -n "${notes//[[:space:]]/}" ] || { echo "CHANGELOG.md has no section for $tag" >&2; exit 1; }

if ((publish)); then
  git -C "$repo" fetch -q origin main
  git -C "$repo" merge-base --is-ancestor "$commit" origin/main || { echo "$ref is not on origin/main" >&2; exit 1; }
  existing=$(git -C "$repo" ls-remote origin "refs/tags/$tag" | cut -f1)
  [ -z "$existing" ] || [ "$existing" = "$commit" ] || { echo "$tag already names another commit" >&2; exit 1; }
  releases=$(cd "$repo" && gh release list --limit 1000 --json tagName -q '.[].tagName')
  ! grep -qxF "$tag" <<<"$releases" || { echo "release $tag exists" >&2; exit 1; }
fi

out=${LMGCP_RELEASE_DIR:-$HOME/.cache/lmgcp-release}/$tag
src=$out/src dist=$out/dist logs=$out/logs
[ ! -e "$src" ] || git -C "$repo" worktree remove --force "$src"
rm -rf "$dist" "$logs" "$out/tmp"
mkdir -p "$dist" "$logs" "$out/tmp"
git -C "$repo" worktree add -q --detach "$src" "$commit"
trap 'git -C "$repo" worktree remove --force "$src"' EXIT
cd "$src"
export TMPDIR=$out/tmp GOTMPDIR=$out/tmp CGO_ENABLED=0
unset LMGCP_LIVE
scripts/stamp-version.sh "$version"
git diff --quiet || { git status --short; echo "stamping $version changed the sources; commit that first" >&2; exit 1; }

targets="linux-x64:linux:amd64 linux-arm64:linux:arm64 macos-arm64:darwin:arm64 macos-x64:darwin:amd64 windows-x64:windows:amd64"
# At most four targets at once, two compile jobs each.
each_target() { # command, run with name, GOOS and GOARCH
  local t name os arch n=0 pids=()
  for t in $targets; do
    IFS=: read -r name os arch <<<"$t"
    GOOS=$os GOARCH=$arch "$1" "$name" > "$logs/$1-$name.log" 2>&1 &
    pids+=($!)
    if ((++n % 4 == 0)); then for p in "${pids[@]}"; do wait "$p"; done; pids=(); fi
  done
  for p in "${pids[@]}"; do wait "$p"; done
}
build() {
  local ext=''
  [ "$1" != windows-x64 ] || ext=.exe
  go build -p 2 -trimpath -ldflags "-s -w" -o "$dist/lmgcp-$1$ext" ./cmd/lmgcp
}
vet() { go vet -p 2 ./...; }
echo "building $tag from ${commit:0:7}"
each_target build
echo "vetting each target"
each_target vet

# macOS on Apple silicon starts only signed files; Go's linker signs ad hoc (load command LC_CODE_SIGNATURE).
python3 -I - "$dist/lmgcp-macos-arm64" <<'PY'
import struct, sys
d = open(sys.argv[1], "rb").read()
assert d[:4] == b"\xcf\xfa\xed\xfe", "not a 64-bit Mach-O file"
at, found = 32, False
for _ in range(struct.unpack_from("<I", d, 16)[0]):
    cmd, size = struct.unpack_from("<II", d, at)
    if cmd == 0x1D:
        offset = struct.unpack_from("<I", d, at + 8)[0]
        found = d[offset:offset + 4] == b"\xfa\xde\x0c\xc0"
    at += size
assert found, "macos-arm64 has no code signature"
print("macos-arm64 is signed")
PY

echo "testing linux-x64: go test and test.sh"
go test -p 8 ./... > "$logs/go-test.log" 2>&1 || { tail -30 "$logs/go-test.log"; exit 1; }
./test.sh > "$logs/test.log" 2>&1 || { tail -30 "$logs/test.log"; exit 1; }
tail -1 "$logs/test.log"
grep '# SKIP' "$logs/test.log" || true
cmp bin/lmgcp "$dist/lmgcp-linux-x64" || { echo "the tested binary differs from the release file" >&2; exit 1; }

if command -v qemu-aarch64-static >/dev/null; then
  got=$(qemu-aarch64-static "$dist/lmgcp-linux-arm64" --version)
  [ "$got" = "lmgcp $version" ] || { echo "linux-arm64 says: $got" >&2; exit 1; }
  echo "linux-arm64 runs under qemu"
else
  echo "UNTESTED: linux-arm64 was not run (no qemu-aarch64-static)"
fi
echo "UNTESTED here: macos-arm64, macos-x64 and windows-x64 were not run"

python3 -I scripts/pack-archives.py "$dist"
(cd "$dist" && sha256sum lmgcp-* > SHA256SUMS)
printf '%s\n' "$notes" > "$out/notes.md"
ls -l "$dist"

if ((publish)); then
  git rev-parse -q --verify "refs/tags/$tag" >/dev/null || git tag "$tag" "$commit"
  [ "$(git rev-parse "$tag^{commit}")" = "$commit" ] || { echo "local $tag names another commit" >&2; exit 1; }
  git push origin "refs/tags/$tag"
  gh release create "$tag" --verify-tag --latest --title "$tag" --notes-file "$out/notes.md" "$dist"/*
else
  echo "not published; files are in $dist"
fi
