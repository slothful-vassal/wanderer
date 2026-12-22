#!/usr/bin/env bash
set -euo pipefail
umask 077

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)
probe="$root/probes/animation05"
target=$(go env GOHOSTOS)/$(go env GOHOSTARCH)
test "$target" = "$NATIVE_TARGET"
test "$(go env GOOS)/$(go env GOARCH)" = "$target"
case "$target:$(uname -s):$(uname -m)" in
  linux/amd64:Linux:x86_64|linux/arm64:Linux:aarch64) export CC=gcc ;;
  darwin/arm64:Darwin:arm64)
    macos=$(sw_vers -productVersion)
    [[ "$macos" == 26.* ]]
    printf 'macOS %s\n' "$macos"
    export CC=clang CGO_CFLAGS_ALLOW='-Xpreprocessor'
    test "$(brew --prefix)" = /opt/homebrew
    brew list --versions vips pkgconf
    # Match the proven Homebrew setup: leave the original path alone if
    # usable, otherwise prepend only the verified libarchive .pc directory.
    if ! pkg-config --atleast-version=8.16 vips ||
       ! pkg-config --cflags -- vips >/dev/null ||
       ! pkg-config --libs -- vips >/dev/null; then
      archive="$(brew --prefix libarchive)/lib/pkgconfig"
      [[ "$archive" =~ ^/opt/homebrew/(opt/libarchive|Cellar/libarchive/[0-9][A-Za-z0-9._+-]*)/lib/pkgconfig$ ]]
      test -f "$archive/libarchive.pc"
      export PKG_CONFIG_PATH="$archive${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
      echo 'Using verified Homebrew libarchive pkg-config directory'
    fi
    ;;
  *) echo 'unexpected native target' >&2; exit 1 ;;
esac
[[ "$(go env GOVERSION)" =~ ^go1\.26\.[0-9]+$ ]]
printf 'native target: %s\n' "$target"
go version
"$CC" --version | sed -n '1p'
pkg-config --version
pkg-config --atleast-version=8.16 vips
pkg-config --cflags -- vips >/dev/null
pkg-config --libs -- vips >/dev/null
printf 'libvips: %s\n' "$(pkg-config --modversion vips)"

work=$(mktemp -d "$RUNNER_TEMP/photo-05.XXXXXXXX")
cd "$root/db/photo-worker"
go mod download
export GOPROXY=off
go mod verify
CGO_ENABLED=1 go build -trimpath -o "$work/worker" .
CGO_ENABLED=0 go build -trimpath -o "$work/check" "$probe/check.go"
"$work/check" "$work/worker" "$probe/corpus"
