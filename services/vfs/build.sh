#!/bin/sh
# Local workspace caches for both native checks and cross-builds.
set -eu
cd "$(dirname "$0")"
root=$(cd ../.. && pwd -P)
export GOCACHE="$root/cache/go-build" GOMODCACHE="$root/cache/go-mod"
export GOTOOLCHAIN=local GOWORK=off
if ! command -v go >/dev/null; then
  # Compare installed stable releases numerically (e.g. 1.22.10 > 1.22.9).
  best=0
  for sdk in "${GOPATH:-$HOME/go}"/pkg/mod/golang.org/toolchain@*/bin; do
    [ -x "$sdk/go" ] || continue
    version=$("$sdk/go" version 2>/dev/null | awk '$3 ~ /^go[0-9]+[.][0-9]+([.][0-9]+)?$/ {
      split(substr($3,3), v, "[.]"); print (v[1]*1000+v[2])*1000+v[3]
    }')
    if [ "${version:-0}" -ge 1022000 ] && [ "$version" -gt "$best" ]; then
      best=$version
      selected=$sdk
    fi
  done
  if [ "$best" -gt 0 ]; then export PATH="$selected:$PATH"; fi
fi
command -v go >/dev/null || { echo 'Go 1.22+ required' >&2; exit 1; }
mkdir -p "$GOCACHE" "$GOMODCACHE" "$root/dist"
case "${1:-build}" in
  test|vet)
    op=$1
    shift
    exec go "$op" -mod=readonly "$@" ./...
    ;;
  verify)
    # Resolve required modules first. Verification alone can skip absent modules.
    go list -mod=readonly -deps -test ./... >/dev/null
    exec go mod verify
    ;;
  build) ;;
  *) echo 'Usage: build.sh [build | test [Go flags] | vet | verify]' >&2; exit 2 ;;
esac
os=${GOOS:-$(go env GOOS)}
arch=${GOARCH:-$(go env GOARCH)}
out="$root/dist/vfs-$os-$arch"
CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -o "$out" ./cmd/vfs
printf '%s\n' "$out"
